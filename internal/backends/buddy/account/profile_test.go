package account

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// profileCall 是假上游收到的一次请求。
type profileCall struct {
	Method string
	Path   string
	Body   string
	Header http.Header
}

// profileRecorder 是测试用的假上游：记录每个请求，响应由 respond 决定，绝不连真实上游。
type profileRecorder struct {
	mu      sync.Mutex
	calls   []profileCall
	respond func(w http.ResponseWriter, r *http.Request)
}

func (f *profileRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	// 请求体记录完后放回去，respond 里还可以按请求体应答。
	r.Body = io.NopCloser(bytes.NewReader(raw))
	f.mu.Lock()
	f.calls = append(f.calls, profileCall{Method: r.Method, Path: r.URL.Path, Body: string(raw), Header: r.Header.Clone()})
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	f.respond(w, r)
}

// callsFor 返回命中某个路径的请求，按先后顺序。
func (f *profileRecorder) callsFor(path string) []profileCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []profileCall
	for _, call := range f.calls {
		if call.Path == path {
			out = append(out, call)
		}
	}
	return out
}

// newProfileServer 起一个假上游并返回指向它的客户端。
func newProfileServer(t *testing.T, respond func(w http.ResponseWriter, r *http.Request)) (*Client, *profileRecorder) {
	t.Helper()
	f := &profileRecorder{respond: respond}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return NewClient(Config{Endpoint: srv.URL}, srv.Client()), f
}

func profileDay(offset int) string {
	return time.Now().In(time.FixedZone("CST", 8*3600)).AddDate(0, 0, offset).Format("2006-01-02 15:04:05")
}

// TestProfileFetchMatchesUID 断言账号列表按 uid 匹配，只保留套餐与归属字段，手机号、邮箱、令牌一律不进入结果。
func TestProfileFetchMatchesUID(t *testing.T) {
	const accounts = `{"code":0,"data":{"accounts":[
		{"uid":"u-other","nickname":"other","isPro":false,"phone":"PII-SHOULD-NOT-LEAK"},
		{"uid":"u-prof","uin":"000","nickname":"tester","type":"personal","editionType":"pro-edition",
		 "accountType":"standard","isPro":true,"expireAt":1800000000000,"refreshAt":"2030-01-01 10:00:00",
		 "renewFlag":1,"PackageCode":"code-pro","enterpriseId":"","enterpriseName":"Fake Enterprise",
		 "avatarUrl":"https://example.invalid/avatar.png","email":"PII-SHOULD-NOT-LEAK","accessToken":"SECRET-SHOULD-NOT-LEAK"}
	]}}`
	c, f := newProfileServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, accounts)
	})

	got, err := c.Profile(context.Background(), "AT-profile", "u-prof", "", "www.workbuddy.cn")
	if err != nil {
		t.Fatalf("Profile error: %v", err)
	}
	want := Profile{
		UID: "u-prof", Nickname: "tester", IsPro: true, Edition: "pro-edition", Type: "personal",
		AccountType: "standard", PackageCode: "code-pro", ExpireAt: 1800000000,
		RefreshAt: time.Date(2030, 1, 1, 10, 0, 0, 0, time.FixedZone("CST", 8*3600)).Unix(),
		AutoRenew: true, EnterpriseName: "Fake Enterprise",
	}
	if got != want {
		t.Fatalf("profile = %+v, want %+v", got, want)
	}
	// 毫秒时间戳已转成秒；序列化结果里不能出现手机号、邮箱、头像地址与令牌。
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal profile: %v", err)
	}
	for _, leak := range []string{"PII-SHOULD-NOT-LEAK", "SECRET-SHOULD-NOT-LEAK", "avatarUrl", "example.invalid"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("profile leaks %q: %s", leak, raw)
		}
	}

	// 请求形状：GET、不带请求体、地址在根路径下；请求头与积分查询一致，个人账号不带企业头。
	calls := f.callsFor(profileAccountsPath)
	if len(calls) != 1 {
		t.Fatalf("want one account list request, got %+v", f.calls)
	}
	call := calls[0]
	if call.Method != http.MethodGet || call.Body != "" {
		t.Fatalf("account list request = %s %q", call.Method, call.Body)
	}
	if call.Header.Get("Authorization") != "Bearer AT-profile" || call.Header.Get("X-User-Id") != "u-prof" ||
		call.Header.Get("X-Enterprise-Id") != "" || call.Header.Get("X-Tenant-Id") != "" ||
		call.Header.Get("X-Domain") != "www.workbuddy.cn" {
		t.Fatalf("unexpected account list headers: %v", call.Header)
	}
}

// TestProfileAcceptsSnakeCaseAndLooseTypes 断言下划线字段名、数值写法的 uid、字符串写法的时间与开关都能解析。
func TestProfileAcceptsSnakeCaseAndLooseTypes(t *testing.T) {
	c, f := newProfileServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":0,"data":{"accounts":[
			{"uid":12345678901234567890,"nickname":"numeric","edition_type":"free-edition","account_type":"personal",
			 "is_pro":"true","expire_at":"1800000000","renew_flag":"1","package_code":"code-free","enterprise_id":"ent-fake",
			 "enterprise_name":"Fake Enterprise"},
			{"uid":"u-free","is_pro":false,"renew_flag":0}
		]}}`)
	})
	// uid 按原文比较：大整数不经过浮点转换，不会因为精度丢失而对不上。
	got, err := c.Profile(context.Background(), "AT-profile", "12345678901234567890", "ent-fake", "")
	if err != nil {
		t.Fatalf("Profile error: %v", err)
	}
	if got.UID != "12345678901234567890" || got.Edition != "free-edition" || got.AccountType != "personal" ||
		!got.IsPro || got.ExpireAt != 1800000000 || !got.AutoRenew || got.PackageCode != "code-free" ||
		got.EnterpriseID != "ent-fake" || got.EnterpriseName != "Fake Enterprise" || got.Nickname != "numeric" {
		t.Fatalf("unexpected profile: %+v", got)
	}
	// 企业账号带企业头与租户头。
	calls := f.callsFor(profileAccountsPath)
	if len(calls) != 1 {
		t.Fatalf("want one account list request, got %+v", f.calls)
	}
	if call := calls[0]; call.Header.Get("X-Enterprise-Id") != "ent-fake" ||
		call.Header.Get("X-Tenant-Id") != "ent-fake" || call.Header.Get("X-User-Id") != "12345678901234567890" {
		t.Fatalf("enterprise headers missing: %v", call.Header)
	}
	free, err := c.Profile(context.Background(), "AT-profile", "u-free", "", "")
	if err != nil {
		t.Fatalf("Profile error: %v", err)
	}
	// 缺失的字段取零值，不报错。
	if zero := (Profile{UID: "u-free"}); free != zero {
		t.Fatalf("missing fields must decode to zero values, got %+v", free)
	}
}

// TestProfileErrors 断言参数缺失、列表里没有该账号、上游拒绝时都返回错误。
func TestProfileErrors(t *testing.T) {
	accounts := `{"code":0,"data":{"accounts":[{"uid":"u-1","nickname":"tester"}]}}`
	status, body := http.StatusOK, accounts
	c, _ := newProfileServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	ctx := context.Background()
	if _, err := c.Profile(ctx, "AT-profile", "", "", ""); err == nil {
		t.Fatal("want error for empty uid")
	}
	if _, err := c.Profile(ctx, "", "u-1", "", ""); err == nil {
		t.Fatal("want error for empty access token")
	}
	if _, err := c.Profile(ctx, "AT-profile", "u-missing", "", ""); err == nil ||
		!strings.Contains(err.Error(), "not found") {
		t.Fatalf("want not-found error for unknown uid, got %v", err)
	}
	// HTTP 200 但业务码非 0：按上游错误返回。
	body = `{"code":11234,"msg":"denied","data":null}`
	_, err := c.Profile(ctx, "AT-profile", "u-1", "", "")
	var up *UpstreamError
	if !errors.As(err, &up) || up.Code != 11234 || up.Status != http.StatusOK || up.Path != profileAccountsPath {
		t.Fatalf("want upstream error with code 11234, got %v", err)
	}
	// HTTP 401：同样按上游错误返回。
	status, body = http.StatusUnauthorized, `{"code":401,"msg":"unauthorized","data":null}`
	if _, err = c.Profile(ctx, "AT-profile", "u-1", "", ""); !errors.As(err, &up) || up.Status != http.StatusUnauthorized {
		t.Fatalf("want upstream error with status 401, got %v", err)
	}
	// 响应不是合法 JSON：信封里没有 data，按上游响应异常返回错误，而不是给出一份空资料。
	status, body = http.StatusOK, `{not json`
	if _, err = c.Profile(ctx, "AT-profile", "u-1", "", ""); err == nil {
		t.Fatal("want error for malformed response")
	}
}

// TestProfilePlanName 断言套餐名称的取法：先找套餐代码对应的资源包名称，找不到时按是否付费记为 pro / free。
func TestProfilePlanName(t *testing.T) {
	packs := []Package{{Code: "code-pro", Name: "Pro Monthly"}, {Code: "code-free", Name: "Free Pack"}}
	cases := []struct {
		profile Profile
		want    string
	}{
		{Profile{PackageCode: "code-pro", IsPro: true}, "Pro Monthly"},
		{Profile{PackageCode: " code-free ", IsPro: false}, "Free Pack"},
		{Profile{PackageCode: "code-unknown", IsPro: true}, "pro"},
		{Profile{PackageCode: "", IsPro: false}, "free"},
		{Profile{}, "free"},
	}
	for _, tc := range cases {
		if got := tc.profile.PlanName(packs); got != tc.want {
			t.Fatalf("PlanName(%+v) = %q, want %q", tc.profile, got, tc.want)
		}
	}
}
