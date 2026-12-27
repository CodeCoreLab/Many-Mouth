package account

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// billingRecorder 记录计费接口收到的请求，并按路径返回预设的响应。
type billingRecorder struct {
	responses map[string]string
	paths     []string
	headers   []http.Header
	bodies    []string
}

func (f *billingRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.paths = append(f.paths, r.URL.Path)
	f.headers = append(f.headers, r.Header.Clone())
	f.bodies = append(f.bodies, string(raw))
	w.Header().Set("Content-Type", "application/json")
	body, ok := f.responses[r.URL.Path]
	if !ok {
		http.Error(w, `{"code":404,"msg":"not found"}`, http.StatusNotFound)
		return
	}
	_, _ = io.WriteString(w, body)
}

func billingDay(offset int) string {
	return time.Now().In(time.FixedZone("CST", 8*3600)).AddDate(0, 0, offset).Format("2006-01-02 15:04:05")
}

func TestBillingPersonal(t *testing.T) {
	f := &billingRecorder{responses: map[string]string{
		billingSummaryPath: `{"code":0,"data":{"Packages":[
			{"PackageCode":"free","CycleTotalCapacity":1000,"CycleRemainCapacity":120.5,"CycleUsedCapacity":879.5},
			{"PackageCode":"pro","CycleTotalCapacity":"500","CycleRemainCapacity":"200"},
			{"PackageCode":"empty","CycleTotalCapacity":null,"CycleRemainCapacity":-3}
		],"SubscriptionPackageCode":"pro","IsPaidUser":true}}`,
		billingPaidPath: `{"code":0,"data":{"TotalCount":2,"Accounts":[
			{"PackageName":"Pro Monthly","PackageCode":"pro","CapacityType":1,"DeductionEndTime":"` + billingDay(5) + `","CycleCapacitySizePrecise":1000,"CycleCapacityRemainPrecise":300},
			{"PackageName":"Slice Pack","PackageCode":"slice","CapacityType":4,"DeductionEndTime":"` + billingDay(6) + `","CycleCapacityRemainPrecise":0,"SlicePeriodUsageDetails":[{"SlicePeriodCapacitySizePrecise":100,"SlicePeriodCapacityRemainPrecise":40}]}
		]}}`,
		billingFreePath: `{"code":0,"data":{"TotalCount":2,"Accounts":[
			{"PackageName":"Expired Pack","PackageCode":"old","CapacityType":1,"DeductionEndTime":"` + billingDay(-1) + `","CycleCapacityRemainPrecise":50},
			{"PackageName":"Far Pack","PackageCode":"far","CapacityType":1,"CycleCapacityRemainPrecise":70,"CycleEndTime":"` + billingDay(30) + `"},
			{"PackageName":"Used Up","PackageCode":"used","CapacityType":1,"DeductionEndTime":"` + billingDay(2) + `","CycleCapacityRemainPrecise":0}
		]}}`,
	}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	c := NewClient(Config{Endpoint: srv.URL}, srv.Client())
	got, err := c.Billing(context.Background(), "tok-1", "u-1", "", "www.workbuddy.cn")
	if err != nil {
		t.Fatalf("Billing error: %v", err)
	}
	// 剩余与总额都是各资源包之和，负数与空值不计入。
	if got.Available != 320.5 || got.Total != 1500 || got.Unlimited {
		t.Fatalf("unexpected billing: %+v", got)
	}
	// 只保留 7 天内到期的资源包，按到期时间升序；按片段计量的取片段剩余。
	want := []BillingPack{{Name: "Pro Monthly", Remaining: 300}, {Name: "Slice Pack", Remaining: 40}}
	if len(got.Expiring) != len(want) {
		t.Fatalf("unexpected expiring packs: %+v", got.Expiring)
	}
	for i, pack := range got.Expiring {
		if pack.Name != want[i].Name || pack.Remaining != want[i].Remaining {
			t.Fatalf("expiring[%d] = %+v, want %+v", i, pack, want[i])
		}
	}
	for i := 1; i < len(got.Expiring); i++ {
		if got.Expiring[i-1].ExpireAt >= got.Expiring[i].ExpireAt {
			t.Fatalf("expiring packs are not sorted: %+v", got.Expiring)
		}
	}
	// 汇总里的订阅信息与全部有效资源包一并带出：已用完但未到期的仍在列表里，已过期的不在。
	if got.Plan != (PlanInfo{Code: "pro", IsPaid: true}) || len(got.Packages) != 4 {
		t.Fatalf("unexpected plan or packages: %+v %+v", got.Plan, got.Packages)
	}
	if got.PackagesError != "" {
		t.Fatalf("unexpected packages error: %v", got.PackagesError)
	}

	// 请求形状：汇总在根路径、空对象请求体；带 Bearer 与账号 ID，个人账号不带企业头。
	if len(f.paths) != 3 || f.paths[0] != billingSummaryPath || f.paths[1] != billingPaidPath || f.paths[2] != billingFreePath {
		t.Fatalf("unexpected request paths: %v", f.paths)
	}
	if f.bodies[0] != "{}" {
		t.Fatalf("summary body = %q", f.bodies[0])
	}
	head := f.headers[0]
	if head.Get("Authorization") != "Bearer tok-1" || head.Get("X-User-Id") != "u-1" ||
		head.Get("X-Enterprise-Id") != "" || head.Get("X-Tenant-Id") != "" || head.Get("X-Domain") != "www.workbuddy.cn" {
		t.Fatalf("unexpected summary headers: %v", head)
	}
	var page struct {
		PageNumber   int      `json:"PageNumber"`
		PackageCodes []string `json:"PackageCodes"`
		Status       []int    `json:"Status"`
	}
	if err := json.Unmarshal([]byte(f.bodies[1]), &page); err != nil || page.PageNumber != 1 ||
		len(page.PackageCodes) != len(billingPaidCodes) || len(page.Status) != 2 {
		t.Fatalf("unexpected paid packages body: %s (%v)", f.bodies[1], err)
	}
}

func TestBillingEnterprise(t *testing.T) {
	f := &billingRecorder{responses: map[string]string{billingEnterprisePath: `{"code":0,"data":{"limit_num":5000,"used_num":1234.5}}`}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	c := NewClient(Config{Endpoint: srv.URL}, srv.Client())
	got, err := c.Billing(context.Background(), "tok-2", "u-2", "ent-1", "")
	if err != nil {
		t.Fatalf("Billing error: %v", err)
	}
	if got.Available != 3765.5 || got.Total != 5000 || got.Unlimited {
		t.Fatalf("unexpected billing: %+v", got)
	}
	// 企业账号只请求用量额度，并带企业头。
	if len(f.paths) != 1 || f.paths[0] != billingEnterprisePath {
		t.Fatalf("unexpected request paths: %v", f.paths)
	}
	if head := f.headers[0]; head.Get("X-Enterprise-Id") != "ent-1" || head.Get("X-Tenant-Id") != "ent-1" {
		t.Fatalf("unexpected headers: %v", head)
	}

	f.responses[billingEnterprisePath] = `{"code":0,"data":{"limit_num":-1,"used_num":12}}`
	got, err = c.Billing(context.Background(), "tok-2", "u-2", "ent-1", "")
	if err != nil || !got.Unlimited {
		t.Fatalf("want unlimited enterprise billing, got %+v (%v)", got, err)
	}
}

func TestBillingErrors(t *testing.T) {
	f := &billingRecorder{responses: map[string]string{
		billingSummaryPath:    `{"code":0,"data":{"Packages":[]}}`,
		billingEnterprisePath: `{"code":11234,"msg":"denied","data":null}`,
	}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	c := NewClient(Config{Endpoint: srv.URL}, srv.Client())
	if _, err := c.Billing(context.Background(), "", "u-3", "", ""); err == nil {
		t.Fatal("want error for empty access token")
	}
	// 业务码非 0 视为失败，即使 HTTP 状态是 200。
	_, err := c.Billing(context.Background(), "tok-3", "u-3", "ent-3", "")
	up, ok := err.(*UpstreamError)
	if !ok || up.Code != 11234 || up.Status != http.StatusOK {
		t.Fatalf("want upstream error with code 11234, got %v", err)
	}
	// 明细查询失败不影响余额：汇总成功时仍返回余额，临期资源包为空并带上失败原因。
	got, err := c.Billing(context.Background(), "tok-3", "u-3", "", "")
	if err != nil || got.Available != 0 || len(got.Expiring) != 0 || !strings.Contains(got.PackagesError, billingPaidPath) {
		t.Fatalf("unexpected billing: %+v (%v)", got, err)
	}
}
