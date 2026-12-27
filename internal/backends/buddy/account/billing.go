package account

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 计费接口路径，相对 endpoint 根路径，与官方客户端一致（不带 /v2{prefixPath} 前缀）。
const (
	billingSummaryPath    = "/billing/meter/get-user-resource-summary"
	billingEnterprisePath = "/billing/meter/get-enterprise-user-usage"
	billingPaidPath       = "/billing/meter/get-user-resource-paid-packages"
	billingFreePath       = "/billing/meter/get-user-resource-free-packages"
)

// billingExpiringWindow 是「临期资源包」的提前量，默认只提醒 7 天内到期的积分。
const billingExpiringWindow = 7 * config.Day

// billingSliceCapacityType 是按片段计量的资源包类型；其余类型按周期容量计量。
const billingSliceCapacityType = 4

// billingPackageStatus 是资源包明细要查的状态，与官方一致：0 有效、3 已用完。
var billingPackageStatus = []int{0, 3}

// 资源包明细按商品代码分两个接口查询，分组与官方客户端一致。
var (
	billingPaidCodes = []string{
		"TCACA_code_002_AkiJS3ZHF5", "TCACA_code_005_maRGyrHhw1", "TCACA_code_003_FAnt7lcmRT",
		"TCACA_code_023_4xbGhMrE6q", "TCACA_code_026_BaESVICNoi", "TCACA_code_027_0FCGVA6vSa",
		"TCACA_code_043_6oIkxT7Z0S", "TCACA_code_009_0XmEQc2xOf", "TCACA_code_038_OhvqZtiPKr",
		"TCACA_code_036_lupO5WgNdG",
	}
	billingFreeCodes = []string{
		"TCACA_code_001_PqouKr6QWV", "TCACA_code_008_cfWoLwvjU4", "TCACA_code_035_ArVxJcGDsm",
		"TCACA_code_006_DbXS0lrypC", "TCACA_code_039_KRcQj7wUat", "TCACA_code_040_mi9rCYg46x",
		"TCACA_code_007_nzdH5h4Nl0", "TCACA_code_028_NtpWi0jzXs", "TCACA_code_037_WxOD3MpI2o",
		"TCACA_code_029_6wCGEWquYy", "TCACA_code_030_BjSt89qTvr",
	}
)

// Billing 是一次积分查询的结果。
// Available 是剩余积分；Unlimited 为 true 表示企业账号不限量，此时余额没有意义。
// Packages 是个人账号的全部有效资源包（企业账号为空），Plan 是资源包汇总给出的订阅信息。
// PackagesError 非空表示资源包明细查询失败，此时 Expiring 与 Packages 都为空，不影响余额。
type Billing struct {
	Available float64       `json:"available"`
	Total     float64       `json:"total"`
	Unlimited bool          `json:"unlimited"`
	Expiring  []BillingPack `json:"expiring"`

	Packages      []Package `json:"-"`
	Plan          PlanInfo  `json:"-"`
	PackagesError string    `json:"-"`
}

// PlanInfo 是资源包汇总里给出的订阅（套餐）信息；Name 是订阅的资源包名称，个人免费账号通常为空。
type PlanInfo struct {
	Code   string `json:"code"`
	Name   string `json:"name"`
	IsPaid bool   `json:"is_paid"`
}

// BillingPack 是一个临期资源包。
type BillingPack struct {
	Name      string  `json:"name"`
	Remaining float64 `json:"remaining"`
	ExpireAt  int64   `json:"expire_at"`
}

// Billing 查询账号积分：企业账号查用量额度，个人账号查资源包汇总并补充临期资源包。
func (c *Client) Billing(ctx context.Context, accessToken, uid, enterpriseID, domain string) (Billing, error) {
	if strings.TrimSpace(accessToken) == "" {
		return Billing{}, errors.New("buddy: access token is empty")
	}
	headers := c.billingHeaders(accessToken, uid, enterpriseID, domain)
	if strings.TrimSpace(enterpriseID) != "" {
		return c.enterpriseBilling(ctx, headers)
	}
	return c.personalBilling(ctx, headers)
}

// billingHeaders 构造带 Bearer 与身份头的请求头；官方客户端对计费接口带账号 ID 与企业头。
func (c *Client) billingHeaders(accessToken, uid, enterpriseID, domain string) map[string]string {
	headers := c.identityHeaders(accessToken, uid, enterpriseID, domain)
	if c.PlatformKind() != PlatformCodeBuddy {
		// WorkBuddy 计费动态实测带 Accept-Language: zh；CodeBuddy 计费不带。
		headers["Accept-Language"] = "zh"
	}
	return headers
}

// identityHeaders 构造带 Bearer 与身份头的基础请求头（计费/成长/消息中心共用，不带语言头）。
func (c *Client) identityHeaders(accessToken, uid, enterpriseID, domain string) map[string]string {
	headers := map[string]string{"Authorization": "Bearer " + accessToken}
	if uid = strings.TrimSpace(uid); uid != "" {
		headers[headerUserID] = uid
	}
	if enterpriseID = strings.TrimSpace(enterpriseID); enterpriseID != "" {
		headers[headerEnterpriseID] = enterpriseID
		headers[headerTenantID] = enterpriseID
	}
	if d := firstNonEmpty(domain, c.domain); d != "" {
		headers[headerDomain] = d
	}
	return headers
}

// billingData 发起计费请求并返回信封里的 data；非 2xx、业务码非 0 或缺少 data 都视为失败。
func (c *Client) billingData(ctx context.Context, method, path string, body any, headers map[string]string) (json.RawMessage, error) {
	env, status, err := c.doURL(ctx, method, c.cfg.Endpoint+path, body, headers)
	if err != nil {
		return nil, err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices || (env.Code != nil && *env.Code != 0) {
		return nil, newUpstreamError(method, path, status, env)
	}
	if !isJSONObject(env.Data) {
		return nil, fmt.Errorf("buddy: %s response has no data", path)
	}
	return env.Data, nil
}

// billingResourceSummary 对应个人账号的资源包汇总响应。
type billingResourceSummary struct {
	Packages []struct {
		PackageCode         string      `json:"PackageCode"`
		CycleTotalCapacity  flexFloat64 `json:"CycleTotalCapacity"`
		CycleRemainCapacity flexFloat64 `json:"CycleRemainCapacity"`
	} `json:"Packages"`
	SubscriptionPackageCode string      `json:"SubscriptionPackageCode"`
	SubscriptionPackageName string      `json:"SubscriptionPackageName"`
	IsPaidUser              profileBool `json:"IsPaidUser"`
}

// personalBilling 汇总个人账号各资源包的剩余额度；剩余积分是各包剩余之和，与官方客户端一致。
// 资源包明细只请求一次：全部有效资源包留给账号资料展示，其中即将到期的另列为临期积分。
func (c *Client) personalBilling(ctx context.Context, headers map[string]string) (Billing, error) {
	out := Billing{Expiring: []BillingPack{}, Packages: []Package{}}
	data, err := c.billingData(ctx, http.MethodPost, billingSummaryPath, map[string]any{}, headers)
	if err != nil {
		return out, err
	}
	var summary billingResourceSummary
	if err := json.Unmarshal(data, &summary); err != nil {
		return out, fmt.Errorf("buddy: decode resource summary: %w", err)
	}
	out.Plan = PlanInfo{
		Code: strings.TrimSpace(summary.SubscriptionPackageCode), Name: strings.TrimSpace(summary.SubscriptionPackageName),
		IsPaid: bool(summary.IsPaidUser),
	}
	for _, pack := range summary.Packages {
		if pack.CycleTotalCapacity > 0 {
			out.Total += float64(pack.CycleTotalCapacity)
		}
		if pack.CycleRemainCapacity > 0 {
			out.Available += float64(pack.CycleRemainCapacity)
		}
	}
	// 上游的容量带浮点误差，统一保留 4 位小数。
	out.Available, out.Total = round4(out.Available), round4(out.Total)
	packs, packsErr := c.resourcePackages(ctx, headers)
	out.Packages, out.Expiring = packs, expiringPacks(packs, time.Now())
	if packsErr != nil {
		out.PackagesError = packsErr.Error()
	}
	return out, nil
}

// expiringPacks 从全部有效资源包里挑出窗口内到期的，作为「临期积分」；入参已按到期时间升序。
func expiringPacks(packs []Package, now time.Time) []BillingPack {
	deadline := now.Add(billingExpiringWindow).Unix()
	out := []BillingPack{}
	for _, pack := range packs {
		if pack.Remaining <= 0 || pack.ExpireAt <= now.Unix() || pack.ExpireAt > deadline {
			continue
		}
		out = append(out, BillingPack{Name: pack.Name, Remaining: pack.Remaining, ExpireAt: pack.ExpireAt})
	}
	return out
}

// enterpriseBilling 查询企业账号的用量额度；limit_num 为 -1 表示不限量。
func (c *Client) enterpriseBilling(ctx context.Context, headers map[string]string) (Billing, error) {
	out := Billing{Expiring: []BillingPack{}}
	data, err := c.billingData(ctx, http.MethodPost, billingEnterprisePath, map[string]any{}, headers)
	if err != nil {
		return out, err
	}
	var payload struct {
		LimitNum flexFloat64 `json:"limit_num"`
		UsedNum  flexFloat64 `json:"used_num"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return out, fmt.Errorf("buddy: decode enterprise usage: %w", err)
	}
	if payload.LimitNum == -1 {
		out.Unlimited = true
		return out, nil
	}
	out.Total = positive(float64(payload.LimitNum))
	out.Available = positive(float64(payload.LimitNum) - float64(payload.UsedNum))
	return out, nil
}

func positive(value float64) float64 {
	if value > 0 {
		return value
	}
	return 0
}

func round4(value float64) float64 {
	return math.Round(value*10000) / 10000
}

// flexFloat64 容忍数值、字符串与 null 三种写法的数。
type flexFloat64 float64

func (f *flexFloat64) UnmarshalJSON(raw []byte) error {
	text := strings.TrimSpace(string(raw))
	*f = 0
	if text == "" || text == "null" {
		return nil
	}
	if strings.HasPrefix(text, `"`) {
		if err := json.Unmarshal(raw, &text); err != nil {
			return err
		}
		text = strings.TrimSpace(text)
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return nil
	}
	*f = flexFloat64(value)
	return nil
}

var billingTimeLayouts = []string{"2006-01-02 15:04:05", time.RFC3339, "2006-01-02"}

// flexTime 容忍时间戳（秒或毫秒）与日期字符串两种写法，统一为 Unix 秒；日期按北京时间解析。
type flexTime int64

func (t *flexTime) UnmarshalJSON(raw []byte) error {
	*t = 0
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return nil
	}
	if strings.HasPrefix(text, `"`) {
		if err := json.Unmarshal(raw, &text); err != nil {
			return err
		}
		text = strings.TrimSpace(text)
		if text == "" {
			return nil
		}
	}
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		*t = flexTime(normalizeExpiry(0, 0, n))
		return nil
	}
	loc := time.FixedZone("CST", 8*3600)
	for _, layout := range billingTimeLayouts {
		if parsed, err := time.ParseInLocation(layout, text, loc); err == nil {
			*t = flexTime(parsed.Unix())
			return nil
		}
	}
	return nil
}
