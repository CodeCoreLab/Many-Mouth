package account

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

const (
	// packagesPageSize 是资源包列表的单页条数，取上游允许的最大值。
	packagesPageSize = 200
	// packagesMaxPages 是单个列表最多翻的页数：上游分页信息异常时不会无限请求。
	packagesMaxPages = 10

	// packagesKindPaid / packagesKindFree 标记资源包来自付费还是免费列表。
	packagesKindPaid = "paid"
	packagesKindFree = "free"
)

// Package 是一个有效资源包。容量统一保留 4 位小数；时间为 Unix 秒，写法与 Profile 相同。
// ExpireAt 依次取扣减截止时间、过期时间、周期结束时间，都没有时为 0；CycleEndAt 是当前周期结束时间。
type Package struct {
	ResourceID   string  `json:"resource_id"`
	Name         string  `json:"name"`
	Code         string  `json:"code"`
	Kind         string  `json:"kind"`
	CapacityType int64   `json:"capacity_type"`
	Total        float64 `json:"total"`
	Used         float64 `json:"used"`
	Remaining    float64 `json:"remaining"`
	ExpireAt     int64   `json:"expire_at"`
	CycleEndAt   int64   `json:"cycle_end_at"`
	AutoRenew    bool    `json:"auto_renew"`
}

// Packages 查询账号全部有效资源包：付费与免费两个列表各自分页取完后合并，按到期时间升序（无到期时间的排在最后）。
// 已经过期的资源包不计入；任一列表查询失败都返回错误，不返回不完整的结果。请求头与积分查询相同。
func (c *Client) Packages(ctx context.Context, accessToken, uid, enterpriseID, domain string) ([]Package, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, errors.New("buddy: access token is empty")
	}
	return c.resourcePackages(ctx, c.billingHeaders(accessToken, uid, enterpriseID, domain))
}

// resourcePackages 按官方的分组取完付费与免费两个资源包列表并合并，排序与过滤规则同 Packages。
// PackageCodes 必填：上游对空的 PackageCodes 返回业务码 10001（PackageCodes required）。
func (c *Client) resourcePackages(ctx context.Context, headers map[string]string) ([]Package, error) {
	now := time.Now().Unix()
	out := []Package{}
	// 免费列表动态实测带当日切片窗口（本地日界 YYYY-MM-DD HH:mm:ss），付费列表要求返回续期信息与总数。
	start, end := packagesSliceWindow(time.Now())
	groups := []struct {
		path  string
		codes []string
		kind  string
		extra map[string]any
	}{
		{billingPaidPath, billingPaidCodes, packagesKindPaid, map[string]any{"NeedRenewInfo": true, "IsDisplayTotalInfo": true}},
		{billingFreePath, billingFreeCodes, packagesKindFree, map[string]any{"SlicePeriodStartTime": start, "SlicePeriodEndTime": end}},
	}
	for _, group := range groups {
		list, err := c.packagesPages(ctx, group.path, group.codes, group.extra, headers)
		if err != nil {
			return nil, err
		}
		for _, res := range list {
			pack := res.toPackage(group.kind)
			if pack.ExpireAt > 0 && pack.ExpireAt <= now {
				continue
			}
			out = append(out, pack)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].ExpireAt == 0) != (out[j].ExpireAt == 0) {
			return out[j].ExpireAt == 0
		}
		if out[i].ExpireAt != out[j].ExpireAt {
			return out[i].ExpireAt < out[j].ExpireAt
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// packagesPages 按页取完一个资源包列表：以 TotalCount 判断是否取完，取不到条数时以空页为准。
// 请求体与官方一致：按商品代码分组、只取有效与已用完两种状态；extra 是该分组独有的参数。
func (c *Client) packagesPages(ctx context.Context, path string, codes []string, extra map[string]any, headers map[string]string) ([]packagesResource, error) {
	var out []packagesResource
	for page := 1; page <= packagesMaxPages; page++ {
		body := map[string]any{
			"PageNumber": page, "PageSize": packagesPageSize, "PackageCodes": codes,
			"Status": billingPackageStatus,
		}
		for key, value := range extra {
			body[key] = value
		}
		data, err := c.billingData(ctx, http.MethodPost, path, body, headers)
		if err != nil {
			return nil, err
		}
		raw, err := profileCamelKeys(data)
		if err != nil {
			return nil, fmt.Errorf("buddy: decode packages: %w", err)
		}
		var payload struct {
			Accounts   []packagesResource `json:"Accounts"`
			TotalCount flexInt64          `json:"TotalCount"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, fmt.Errorf("buddy: decode packages: %w", err)
		}
		out = append(out, payload.Accounts...)
		if len(payload.Accounts) == 0 || (payload.TotalCount > 0 && int64(len(out)) >= int64(payload.TotalCount)) {
			return out, nil
		}
	}
	return out, nil
}

// packagesSliceWindow 返回当日本地日界切片窗口，格式与动态实测一致（YYYY-MM-DD HH:mm:ss）。
func packagesSliceWindow(now time.Time) (string, string) {
	loc := now.Location()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	end := time.Date(now.Year(), now.Month(), now.Day(), 23, 59, 59, 0, loc)
	const layout = "2006-01-02 15:04:05"
	return start.Format(layout), end.Format(layout)
}

// packagesResource 是资源包列表里的一条，字段名接受驼峰与下划线两种写法（见 profileCamelKeys）。
type packagesResource struct {
	ResourceID                 profileText `json:"ResourceId"`
	PackageName                profileText `json:"PackageName"`
	PackageCode                profileText `json:"PackageCode"`
	CapacityType               flexInt64   `json:"CapacityType"`
	DeductionEndTime           flexTime    `json:"DeductionEndTime"`
	ExpiredTime                flexTime    `json:"ExpiredTime"`
	CycleEndTime               flexTime    `json:"CycleEndTime"`
	AutoRenewFlag              profileBool `json:"AutoRenewFlag"`
	CapacitySizePrecise        flexFloat64 `json:"CapacitySizePrecise"`
	CapacityUsedPrecise        flexFloat64 `json:"CapacityUsedPrecise"`
	CapacityRemainPrecise      flexFloat64 `json:"CapacityRemainPrecise"`
	CycleCapacitySizePrecise   flexFloat64 `json:"CycleCapacitySizePrecise"`
	CycleCapacityUsedPrecise   flexFloat64 `json:"CycleCapacityUsedPrecise"`
	CycleCapacityRemainPrecise flexFloat64 `json:"CycleCapacityRemainPrecise"`
	SlicePeriodUsageDetails    []struct {
		SlicePeriodCapacitySizePrecise   flexFloat64 `json:"SlicePeriodCapacitySizePrecise"`
		SlicePeriodCapacityUsedPrecise   flexFloat64 `json:"SlicePeriodCapacityUsedPrecise"`
		SlicePeriodCapacityRemainPrecise flexFloat64 `json:"SlicePeriodCapacityRemainPrecise"`
	} `json:"SlicePeriodUsageDetails"`
}

// expireAt 返回资源包的到期时间：扣减截止时间优先，其次过期时间，最后周期结束时间。
func (r packagesResource) expireAt() int64 {
	for _, value := range []flexTime{r.DeductionEndTime, r.ExpiredTime, r.CycleEndTime} {
		if value > 0 {
			return int64(value)
		}
	}
	return 0
}

// capacity 返回资源包的总量、已用与剩余。按片段计量的取第一个片段周期（当前周期），与临期资源包口径一致；
// 其余优先取周期容量，没有周期容量时取总容量，三个数始终取自同一组，避免口径混用。
func (r packagesResource) capacity() (total, used, remaining float64) {
	switch {
	case r.CapacityType == billingSliceCapacityType && len(r.SlicePeriodUsageDetails) > 0:
		period := r.SlicePeriodUsageDetails[0]
		total = float64(period.SlicePeriodCapacitySizePrecise)
		used = float64(period.SlicePeriodCapacityUsedPrecise)
		remaining = float64(period.SlicePeriodCapacityRemainPrecise)
	case r.CycleCapacitySizePrecise != 0 || r.CycleCapacityUsedPrecise != 0 || r.CycleCapacityRemainPrecise != 0:
		total = float64(r.CycleCapacitySizePrecise)
		used = float64(r.CycleCapacityUsedPrecise)
		remaining = float64(r.CycleCapacityRemainPrecise)
	default:
		total = float64(r.CapacitySizePrecise)
		used = float64(r.CapacityUsedPrecise)
		remaining = float64(r.CapacityRemainPrecise)
	}
	total, remaining = positive(total), positive(remaining)
	// 上游没有给已用量时按总量减剩余推算。
	if used <= 0 && total > remaining {
		used = total - remaining
	}
	return round4(total), round4(positive(used)), round4(remaining)
}

// toPackage 把列表里的一条转成要保存的资源包。
func (r packagesResource) toPackage(kind string) Package {
	total, used, remaining := r.capacity()
	return Package{
		ResourceID:   string(r.ResourceID),
		Name:         firstNonEmpty(string(r.PackageName), string(r.PackageCode)),
		Code:         string(r.PackageCode),
		Kind:         kind,
		CapacityType: int64(r.CapacityType),
		Total:        total,
		Used:         used,
		Remaining:    remaining,
		ExpireAt:     r.expireAt(),
		CycleEndAt:   int64(r.CycleEndTime),
		AutoRenew:    bool(r.AutoRenewFlag),
	}
}
