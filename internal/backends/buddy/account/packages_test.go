package account

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// packagesPageRequest 是资源包列表请求体里要核对的部分。
type packagesPageRequest struct {
	PageNumber         int      `json:"PageNumber"`
	PageSize           int      `json:"PageSize"`
	PackageCodes       []string `json:"PackageCodes"`
	Status             []int    `json:"Status"`
	IsDisplayTotalInfo bool     `json:"IsDisplayTotalInfo"`
	NeedRenewInfo      bool     `json:"NeedRenewInfo"`
	SlicePeriodStart   string   `json:"SlicePeriodStartTime"`
	SlicePeriodEnd     string   `json:"SlicePeriodEndTime"`
}

func decodePackagesRequest(t *testing.T, call profileCall) packagesPageRequest {
	t.Helper()
	var body packagesPageRequest
	if err := json.Unmarshal([]byte(call.Body), &body); err != nil {
		t.Fatalf("decode %s body %q: %v", call.Path, call.Body, err)
	}
	return body
}

// TestPackagesPaginatesAndNormalizes 断言两个列表各自分页取完、已过期的资源包被剔除，
// 不同写法的字段都归一成同一口径，结果按到期时间升序。
func TestPackagesPaginatesAndNormalizes(t *testing.T) {
	day := func(offset int) int64 { return time.Now().Add(time.Duration(offset) * 24 * time.Hour).Unix() }
	yesterday, inFiveDays, inTwentyDays, inThirtyDays := day(-1), day(5), day(20), day(30)
	sliceExpiry, err := time.ParseInLocation("2006-01-02 15:04:05", profileDay(10), time.FixedZone("CST", 8*3600))
	if err != nil {
		t.Fatalf("parse slice expiry: %v", err)
	}
	sec := func(value int64) string { return strconv.FormatInt(value, 10) }

	c, f := newProfileServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case billingPaidPath:
			// 付费列表共 3 条，分两页返回；第 2 页里另有一条已经过期，不在计数里。
			if strings.Contains(readBody(r), `"PageNumber":1,`) {
				_, _ = io.WriteString(w, `{"code":0,"data":{"TotalCount":3,"Accounts":[
					{"ResourceId":"r-1","PackageName":"Pro Monthly","PackageCode":"code-pro","CapacityType":1,
					 "DeductionEndTime":`+sec(inFiveDays)+`,"CycleEndTime":`+sec(inTwentyDays)+`,"AutoRenewFlag":true,
					 "CapacitySizePrecise":1000,"CapacityUsedPrecise":250,"CapacityRemainPrecise":750},
					{"ResourceId":"r-2","PackageName":"Cycle Pack","PackageCode":"code-cycle","CapacityType":1,
					 "ExpiredTime":`+strconv.FormatInt(inTwentyDays*1000, 10)+`,"AutoRenewFlag":"1",
					 "CycleCapacitySizePrecise":"500","CycleCapacityRemainPrecise":"200","CapacitySizePrecise":99999}
				]}}`)
				return
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"TotalCount":3,"Accounts":[
				{"ResourceId":"r-3","PackageName":"Slice Pack","PackageCode":"code-slice","CapacityType":4,
				 "DeductionEndTime":"`+profileDay(10)+`","CycleCapacityRemainPrecise":0,
				 "SlicePeriodUsageDetails":[{"SlicePeriodCapacitySizePrecise":100,"SlicePeriodCapacityRemainPrecise":40}]},
				{"ResourceId":"r-4","PackageName":"Old Pack","PackageCode":"code-old","CapacityType":1,
				 "DeductionEndTime":`+sec(yesterday)+`,"CapacityRemainPrecise":70}
			]}}`)
		case billingFreePath:
			// 下划线字段名、字符串写法的数值、没有名称与没有到期时间的资源包。
			_, _ = io.WriteString(w, `{"code":0,"data":{"total_count":2,"accounts":[
				{"PackageName":"Free Pack","PackageCode":"code-free","CapacityType":1,"CycleEndTime":`+sec(inThirtyDays)+`,"AutoRenewFlag":0,
				 "CapacitySizePrecise":500,"CapacityRemainPrecise":"500"},
				{"PackageCode":"code-unnamed","CapacityRemainPrecise":5}
			]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"code":404,"msg":"not found"}`)
		}
	})

	got, err := c.Packages(context.Background(), "AT-packages", "u-1", "ent-fake", "")
	if err != nil {
		t.Fatalf("Packages error: %v", err)
	}
	wants := []Package{
		{ResourceID: "r-1", Name: "Pro Monthly", Code: "code-pro", Kind: packagesKindPaid, CapacityType: 1,
			Total: 1000, Used: 250, Remaining: 750, ExpireAt: inFiveDays, CycleEndAt: inTwentyDays, AutoRenew: true},
		{ResourceID: "r-3", Name: "Slice Pack", Code: "code-slice", Kind: packagesKindPaid, CapacityType: billingSliceCapacityType,
			Total: 100, Used: 60, Remaining: 40, ExpireAt: sliceExpiry.Unix()},
		{ResourceID: "r-2", Name: "Cycle Pack", Code: "code-cycle", Kind: packagesKindPaid, CapacityType: 1,
			Total: 500, Used: 300, Remaining: 200, ExpireAt: inTwentyDays, AutoRenew: true},
		{Name: "Free Pack", Code: "code-free", Kind: packagesKindFree, CapacityType: 1,
			Total: 500, Remaining: 500, ExpireAt: inThirtyDays, CycleEndAt: inThirtyDays},
		{Name: "code-unnamed", Code: "code-unnamed", Kind: packagesKindFree, Remaining: 5},
	}
	if len(got) != len(wants) {
		t.Fatalf("got %d packages, want %d: %+v", len(got), len(wants), got)
	}
	for i := range wants {
		if got[i] != wants[i] {
			t.Fatalf("packages[%d] = %+v, want %+v", i, got[i], wants[i])
		}
	}

	// 请求形状：付费列表翻了 2 页，免费列表 1 页；每页都是 200 条、按官方的商品代码分组
	// （上游要求 PackageCodes 必填）、只取有效与已用完两种状态、要求返回总数；付费列表另要续期信息。
	paidCalls, freeCalls := f.callsFor(billingPaidPath), f.callsFor(billingFreePath)
	if len(paidCalls) != 2 || len(freeCalls) != 1 {
		t.Fatalf("unexpected package requests: paid=%d free=%d", len(paidCalls), len(freeCalls))
	}
	for i, call := range paidCalls {
		body := decodePackagesRequest(t, call)
		if call.Method != http.MethodPost || body.PageSize != packagesPageSize || !sameCodes(body.PackageCodes, billingPaidCodes) ||
			len(body.Status) != 2 || !body.IsDisplayTotalInfo || !body.NeedRenewInfo || body.PageNumber != i+1 {
			t.Fatalf("unexpected paid package request: %s %s", call.Method, call.Body)
		}
	}
	body := decodePackagesRequest(t, freeCalls[0])
	if freeCalls[0].Method != http.MethodPost || body.PageSize != packagesPageSize || !sameCodes(body.PackageCodes, billingFreeCodes) ||
		len(body.Status) != 2 || body.IsDisplayTotalInfo || body.NeedRenewInfo || body.PageNumber != 1 {
		t.Fatalf("unexpected free package request: %s %s", freeCalls[0].Method, freeCalls[0].Body)
	}
	// 免费列表动态实测带当日切片窗口（本地日界 YYYY-MM-DD HH:mm:ss），不再带 IsDisplayTotalInfo。
	now := time.Now()
	wantStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Format("2006-01-02 15:04:05")
	wantEnd := time.Date(now.Year(), now.Month(), now.Day(), 23, 59, 59, 0, now.Location()).Format("2006-01-02 15:04:05")
	if body.SlicePeriodStart != wantStart || body.SlicePeriodEnd != wantEnd {
		t.Fatalf("free package slice window=%q..%q, want %q..%q", body.SlicePeriodStart, body.SlicePeriodEnd, wantStart, wantEnd)
	}
	for _, call := range append(paidCalls, freeCalls...) {
		if call.Header.Get("Authorization") != "Bearer AT-packages" || call.Header.Get("X-User-Id") != "u-1" ||
			call.Header.Get("X-Enterprise-Id") != "ent-fake" || call.Header.Get("X-Tenant-Id") != "ent-fake" {
			t.Fatalf("unexpected package headers: %v", call.Header)
		}
	}
}

// sameCodes 判断请求里的商品代码与预期分组完全一致、顺序相同。
func sameCodes(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func readBody(r *http.Request) string {
	raw, _ := io.ReadAll(r.Body)
	return string(raw)
}

// TestPackagesFailsWithoutPartialResult 断言任一列表失败都返回错误，不返回不完整的结果。
func TestPackagesFailsWithoutPartialResult(t *testing.T) {
	ctx := context.Background()
	c, _ := newProfileServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case billingPaidPath:
			_, _ = io.WriteString(w, `{"code":0,"data":{"TotalCount":1,"Accounts":[{"PackageName":"Pro Monthly","PackageCode":"code-pro","CapacityRemainPrecise":750}]}}`)
		case billingFreePath:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"code":500,"msg":"server error","data":null}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	if _, err := c.Packages(ctx, "", "u-1", "", ""); err == nil {
		t.Fatal("want error for empty access token")
	}
	got, err := c.Packages(ctx, "AT-packages", "u-1", "", "")
	var up *UpstreamError
	if !errors.As(err, &up) || up.Status != http.StatusInternalServerError || up.Path != billingFreePath || got != nil {
		t.Fatalf("want upstream error for the free list and no result, got %+v (%v)", got, err)
	}

	// HTTP 200 但业务码非 0 同样视为失败。
	c, _ = newProfileServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":11234,"msg":"denied","data":{"Accounts":[]}}`)
	})
	if _, err = c.Packages(ctx, "AT-packages", "u-1", "", ""); !errors.As(err, &up) || up.Code != 11234 || up.Path != billingPaidPath {
		t.Fatalf("want upstream error with code 11234 for the paid list, got %v", err)
	}
}

// TestPackagesStopsWhenListIsEmpty 断言列表为空时不再翻页，结果是空列表而不是 nil。
func TestPackagesStopsWhenListIsEmpty(t *testing.T) {
	c, f := newProfileServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":0,"data":{"TotalCount":0,"Accounts":null}}`)
	})
	got, err := c.Packages(context.Background(), "AT-packages", "u-1", "", "")
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("want an empty list, got %+v (%v)", got, err)
	}
	if n := len(f.callsFor(billingPaidPath)) + len(f.callsFor(billingFreePath)); n != 2 {
		t.Fatalf("each list must be requested once, got %d requests", n)
	}
}

// TestPackagesCapsPages 断言上游不给出总数、每页又都有数据时，翻页次数有上限。
func TestPackagesCapsPages(t *testing.T) {
	c, f := newProfileServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":0,"data":{"Accounts":[{"PackageCode":"code-loop","CapacityRemainPrecise":1}]}}`)
	})
	got, err := c.Packages(context.Background(), "AT-packages", "u-1", "", "")
	if err != nil {
		t.Fatalf("Packages error: %v", err)
	}
	// 两个列表各取满上限页数，每页 1 条。
	if len(got) != 2*packagesMaxPages {
		t.Fatalf("want %d packages, got %d", 2*packagesMaxPages, len(got))
	}
	if n := len(f.callsFor(billingPaidPath)); n != packagesMaxPages {
		t.Fatalf("paid list must stop after %d pages, got %d requests", packagesMaxPages, n)
	}
	for _, call := range f.calls {
		// 上游要求 PackageCodes 必填：每一页都必须带上该分组的商品代码。
		if strings.Contains(call.Body, "null") || !strings.Contains(call.Body, `"PackageCodes":["TCACA_code_`) {
			t.Fatalf("PackageCodes must list the group's codes on every page: %s", call.Body)
		}
	}
}
