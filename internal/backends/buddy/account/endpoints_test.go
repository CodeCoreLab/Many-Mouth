package account

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// policyRecorder 记录最近一次请求的路径与请求头；按路径返回账号列表或令牌形状的响应。
type policyRecorder struct {
	mu     sync.Mutex
	path   string
	header http.Header
}

func (r *policyRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	_, _ = io.Copy(io.Discard, req.Body)
	r.mu.Lock()
	r.path, r.header = req.URL.Path, req.Header.Clone()
	r.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if strings.HasSuffix(req.URL.Path, "/auth/token/refresh") {
		_, _ = io.WriteString(w, `{"data":{"accessToken":"AT-refreshed","refreshToken":"RT-refreshed","expiresIn":3600,"refreshExpiresIn":86400}}`)
		return
	}
	_, _ = io.WriteString(w, `{"code":0,"msg":"OK","data":{"accounts":[{"uid":"u-1"}]}}`)
}

func (r *policyRecorder) seen() (string, http.Header) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.path, r.header
}

var anonSwitchNames = []string{headerNoAuthorization, headerNoUserID, headerNoEnterpriseID, headerNoTenantID, headerNoDepartmentInfo}

// assertAnonSwitches 断言五个 X-No-* 开关都为 true。
func assertAnonSwitches(t *testing.T, head http.Header) {
	t.Helper()
	for _, name := range anonSwitchNames {
		if got := head.Get(name); got != "true" {
			t.Fatalf("%s=%q, want true", name, got)
		}
	}
}

// assertIdentitySwitches 断言只带访问令牌的请求：关闭身份头的四个开关为 true，且不带 X-No-Authorization。
func assertIdentitySwitches(t *testing.T, head http.Header) {
	t.Helper()
	for _, name := range anonSwitchNames[1:] {
		if got := head.Get(name); got != "true" {
			t.Fatalf("%s=%q, want true", name, got)
		}
	}
	assertNoHeaders(t, head, headerNoAuthorization)
}

// assertNoHeaders 断言这些请求头都没有出现。
func assertNoHeaders(t *testing.T, head http.Header, names ...string) {
	t.Helper()
	for _, name := range names {
		if got := head.Get(name); got != "" {
			t.Fatalf("%s must not be sent, got %q", name, got)
		}
	}
}

// TestEndpointCatalog 覆盖后端用到的每个接口：路径能查到定义，鉴权方式与设备令牌档位符合官方规则。
func TestEndpointCatalog(t *testing.T) {
	cases := []struct {
		path    string
		wantID  EndpointID
		auth    AuthMode
		wait    DeviceWaitClass
		failove bool
	}{
		{"/v2/plugin/auth/state", EndpointLoginState, AuthAnonymous, DeviceWaitDefault, true},
		{"/v2/plugin/auth/token", EndpointLoginToken, AuthAnonymous, DeviceWaitScenario, true},
		{"/v2/auth/token/wxide", EndpointLoginTokenWxide, AuthAnonymous, DeviceWaitScenario, true},
		{"/v2/plugin/auth/token/refresh", EndpointTokenRefresh, AuthRefreshToken, DeviceWaitScenario, false},
		{"/v2/plugin/auth/logout", EndpointLogout, AuthRefreshToken, DeviceWaitDefault, false},
		{"/v2/plugin/account", EndpointCurrentAccount, AuthBearer, DeviceWaitDefault, true},
		{"/v2/plugin/login/account", EndpointLoginAccount, AuthBearer, DeviceWaitDefault, true},
		{"/v2/plugin/accounts", EndpointPluginAccounts, AuthBearer, DeviceWaitDefault, true},
		{"/console/accounts", EndpointConsoleAccounts, AuthIdentity, DeviceWaitDefault, true},
		{"/billing/meter/get-user-resource-summary", EndpointBillingSummary, AuthIdentity, DeviceWaitDefault, true},
		{"/billing/meter/get-user-resource-paid-packages", EndpointBillingPaid, AuthIdentity, DeviceWaitDefault, true},
		{"/billing/meter/get-user-resource-free-packages", EndpointBillingFree, AuthIdentity, DeviceWaitDefault, true},
		{"/billing/meter/get-enterprise-user-usage", EndpointBillingEnterprise, AuthIdentity, DeviceWaitDefault, true},
		{"/v2/billing/meter/get-enterprise-user-usage", EndpointBillingEnterprise, AuthIdentity, DeviceWaitDefault, true},
		{"/v2/billing/meter/daily-checkin", EndpointCheckin, AuthIdentity, DeviceWaitScenario, true},
		{"/billing/meter/daily-checkin", EndpointCheckin, AuthIdentity, DeviceWaitScenario, true},
		{"/v2/billing/meter/checkin-activity-status", EndpointCheckinActivity, AuthIdentity, DeviceWaitScenario, true},
		{"/billing/meter/checkin-status", EndpointCheckinStatus, AuthIdentity, DeviceWaitDefault, true},
		{"/v2/billing/meter/checkin-status", EndpointCheckinStatus, AuthIdentity, DeviceWaitDefault, true},
		{"/v2/chat/completions", EndpointChat, AuthIdentity, DeviceWaitDefault, false},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			spec, ok := EndpointForPath(DefaultPrefixPath, tc.path)
			if !ok || spec.ID != tc.wantID || spec.Auth != tc.auth || spec.DeviceWait != tc.wait || spec.Failover != tc.failove {
				t.Fatalf("unexpected spec for %s: %+v (found=%v)", tc.path, spec, ok)
			}
			if spec.Method != http.MethodPost && spec.Method != http.MethodGet {
				t.Fatalf("method=%q", spec.Method)
			}
		})
	}
	// 自定义前缀按客户端配置展开；清单外的路径查不到定义。
	if _, ok := EndpointForPath("/custom", "/v2/custom/auth/state"); !ok {
		t.Fatal("custom prefix path must resolve to the login state endpoint")
	}
	if _, ok := EndpointForPath(DefaultPrefixPath, "/not-in-catalog/unknown"); ok {
		t.Fatal("unknown path must not match the catalog")
	}
	if spec, ok := EndpointForPath(DefaultPrefixPath, "/billing/pay/create-order"); !ok || spec.ID != EndpointBillingPayCreateOrder || spec.Failover {
		t.Fatalf("payment order endpoint must be registered without failover: %+v (found=%v)", spec, ok)
	}
	if spec, ok := EndpointForPath(DefaultPrefixPath, "/v2/activity/banner"); !ok || spec.ID != EndpointActivityBanner {
		t.Fatalf("activity banner path must resolve: %+v (found=%v)", spec, ok)
	}
	// 返回的是副本，改动不会污染清单。
	specs := Endpoints()
	specs[0].Paths[0] = "/tampered"
	if fresh, _ := EndpointByID(EndpointLoginState); fresh.Paths[0] == "/tampered" {
		t.Fatal("Endpoints() must return a copy of the catalog")
	}
}

// TestEndpointHeaderPolicy 逐个接口核对实际发出的请求头：鉴权方式、专用头与设备令牌。
func TestEndpointHeaderPolicy(t *testing.T) {
	rec := &policyRecorder{}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)

	cases := []struct {
		name    string
		id      EndpointID
		headers func(c *Client) map[string]string
		check   func(t *testing.T, head http.Header)
	}{
		{"login_state_anonymous", EndpointLoginState,
			func(c *Client) map[string]string { return c.anonHeaders("") },
			func(t *testing.T, head http.Header) {
				assertAnonSwitches(t, head)
				assertNoHeaders(t, head, "Authorization", headerUserID, headerEnterpriseID, headerTenantID, headerDepartmentInfo, headerRefreshToken)
				// 登录建态与官方一致：渠道头固定为 unknown，并带上安装标识。
				if head.Get(headerCustomChannelID) != "unknown" {
					t.Fatalf("X-Custom-Channel-Id=%q, want unknown", head.Get(headerCustomChannelID))
				}
				if id := head.Get(headerDeviceID); id == "" || head.Get(headerChannelDeviceID) != id {
					t.Fatalf("login state must carry the device id on both headers, got %q / %q", id, head.Get(headerChannelDeviceID))
				}
			}},
		{"login_state_strips_bearer", EndpointLoginState,
			func(c *Client) map[string]string { return c.accountHeaders("AT-misused", "") },
			func(t *testing.T, head http.Header) {
				assertAnonSwitches(t, head)
				assertNoHeaders(t, head, "Authorization")
			}},
		{"login_token_anonymous", EndpointLoginToken,
			func(c *Client) map[string]string { return c.anonHeaders("") },
			func(t *testing.T, head http.Header) {
				assertAnonSwitches(t, head)
				assertNoHeaders(t, head, "Authorization", headerUserID, headerCustomChannelID, headerDeviceID)
			}},
		{"logout_refresh_token", EndpointLogout,
			func(c *Client) map[string]string {
				headers := c.anonHeaders("www.workbuddy.cn")
				headers[headerRefreshToken], headers[headerRefreshSource] = "RT-fake-logout", "plugin"
				return headers
			},
			func(t *testing.T, head http.Header) {
				assertAnonSwitches(t, head)
				assertNoHeaders(t, head, "Authorization")
				if head.Get(headerRefreshToken) != "RT-fake-logout" || head.Get(headerRefreshSource) != "plugin" {
					t.Fatalf("logout must carry the refresh headers, got %q / %q", head.Get(headerRefreshToken), head.Get(headerRefreshSource))
				}
			}},
		{"current_account_bearer", EndpointCurrentAccount,
			func(c *Client) map[string]string { return c.accountHeaders("AT-current", "") },
			func(t *testing.T, head http.Header) {
				if head.Get("Authorization") != "Bearer AT-current" {
					t.Fatalf("Authorization=%q", head.Get("Authorization"))
				}
				assertIdentitySwitches(t, head)
				assertNoHeaders(t, head, headerUserID, headerEnterpriseID, headerTenantID, headerDepartmentInfo)
			}},
		{"login_account_bearer", EndpointLoginAccount,
			func(c *Client) map[string]string { return c.accountHeaders("AT-login", "") },
			func(t *testing.T, head http.Header) {
				if head.Get("Authorization") != "Bearer AT-login" {
					t.Fatalf("Authorization=%q", head.Get("Authorization"))
				}
				assertNoHeaders(t, head, headerUserID, headerEnterpriseID, headerTenantID, headerDepartmentInfo)
			}},
		{"plugin_accounts_bearer", EndpointPluginAccounts,
			func(c *Client) map[string]string { return c.accountHeaders("AT-accounts", "") },
			func(t *testing.T, head http.Header) {
				if head.Get("Authorization") != "Bearer AT-accounts" {
					t.Fatalf("Authorization=%q", head.Get("Authorization"))
				}
				assertNoHeaders(t, head, headerUserID, headerEnterpriseID, headerTenantID, headerDepartmentInfo)
			}},
		{"console_accounts_identity", EndpointConsoleAccounts,
			func(c *Client) map[string]string {
				headers := c.accountHeaders("AT-console", "")
				headers[headerUserID], headers[headerEnterpriseID] = "u-1", "ent-1"
				return headers
			},
			func(t *testing.T, head http.Header) {
				if head.Get("Authorization") != "Bearer AT-console" || head.Get(headerUserID) != "u-1" {
					t.Fatalf("console accounts must carry bearer and uid: %v", head)
				}
				assertNoHeaders(t, head, anonSwitchNames...)
			}},
		{"console_accounts_strips_switches", EndpointConsoleAccounts,
			func(c *Client) map[string]string { return c.anonHeaders("") },
			func(t *testing.T, head http.Header) {
				assertNoHeaders(t, head, anonSwitchNames...)
			}},
		{"billing_summary_identity", EndpointBillingSummary,
			func(c *Client) map[string]string {
				return c.billingHeaders("AT-billing", "u-1", "ent-1", "www.workbuddy.cn")
			},
			func(t *testing.T, head http.Header) {
				if head.Get("Authorization") != "Bearer AT-billing" || head.Get(headerUserID) != "u-1" ||
					head.Get(headerEnterpriseID) != "ent-1" || head.Get(headerTenantID) != "ent-1" {
					t.Fatalf("billing must carry account and enterprise headers: %v", head)
				}
				assertNoHeaders(t, head, anonSwitchNames...)
			}},
		{"checkin_identity", EndpointCheckin,
			func(c *Client) map[string]string { return c.billingHeaders("AT-checkin", "u-1", "", "") },
			func(t *testing.T, head http.Header) {
				if head.Get("Authorization") != "Bearer AT-checkin" || head.Get(headerUserID) != "u-1" {
					t.Fatalf("checkin must carry bearer and uid: %v", head)
				}
				assertNoHeaders(t, head, headerEnterpriseID, headerTenantID)
			}},
		{"checkin_activity_identity", EndpointCheckinActivity,
			func(c *Client) map[string]string { return c.billingHeaders("AT-activity", "u-1", "ent-1", "") },
			func(t *testing.T, head http.Header) {
				if head.Get("X-Enterprise-Id") != "ent-1" || head.Get("X-Tenant-Id") != "ent-1" {
					t.Fatalf("checkin activity must carry enterprise headers: %v", head)
				}
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := NewClient(Config{Endpoint: srv.URL, DeviceToken: "fake-device-token"}, srv.Client())
			if _, status, err := c.Do(context.Background(), tc.id, nil, map[string]any{}, tc.headers(c)); err != nil || status != http.StatusOK {
				t.Fatalf("Do %s: status=%d err=%v", tc.id, status, err)
			}
			path, head := rec.seen()
			spec, _ := EndpointByID(tc.id)
			if want := strings.ReplaceAll(spec.Path(), "{prefix}", DefaultPrefixPath); path != want {
				t.Fatalf("path=%q, want %q", path, want)
			}
			if head.Get("User-Agent") != DefaultUserAgent || !compactUUIDShape.MatchString(head.Get(headerRequestID)) ||
				head.Get(headerClientVersion) != DefaultIDEVersion || head.Get(headerClientProduct) != DefaultWorkBuddyClientProduct ||
				head.Get(headerProduct) != DefaultProduct {
				t.Fatalf("client identification headers missing: %v", head)
			}
			assertNoHeaders(t, head, headerIDEVersion)
			// 设备令牌对所有第一方来源的接口都附带（这里配置了固定令牌）。
			if head.Get(headerDeviceToken) != "fake-device-token" {
				t.Fatalf("X-Device-Token=%q, want the configured token", head.Get(headerDeviceToken))
			}
			tc.check(t, head)
		})
	}
}

// TestRefreshHeadersPerPlatform 覆盖换票请求的请求头：
// WorkBuddy 带旧会话 Authorization + 身份头且不带 X-No-*；CodeBuddy 保持匿名（全套 X-No-*、无 Authorization）。
func TestRefreshHeadersPerPlatform(t *testing.T) {
	rec := &policyRecorder{}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)

	wb := NewClient(Config{Endpoint: srv.URL, DeviceToken: "fake-device-token"}, srv.Client())
	if _, failure := wb.Refresh(context.Background(), "RT-fake-refresh", RefreshSession{
		AccessToken: "AT-old-access", UID: "u-1", EnterpriseID: "ent-1", DepartmentFullName: "Engineering", Domain: "www.workbuddy.cn",
	}); failure != nil {
		t.Fatalf("workbuddy refresh: %v", failure)
	}
	_, head := rec.seen()
	if head.Get("Authorization") != "Bearer AT-old-access" || head.Get(headerUserID) != "u-1" ||
		head.Get(headerEnterpriseID) != "ent-1" || head.Get(headerTenantID) != "ent-1" || head.Get(headerDepartmentInfo) != "Engineering" {
		t.Fatalf("workbuddy refresh must carry old access and identity headers: %v", head)
	}
	assertNoHeaders(t, head, anonSwitchNames...)
	assertNoHeaders(t, head, headerIDEVersion, "traceparent", "b3", "X-B3-TraceId", "X-Trace-ID", headerRequestTraceID)
	if head.Get(headerRefreshToken) != "RT-fake-refresh" || head.Get(headerRefreshSource) != "plugin" ||
		head.Get(headerDomain) != "www.workbuddy.cn" || head.Get(headerDeviceToken) != "fake-device-token" ||
		head.Get(headerProduct) != DefaultProduct || !compactUUIDShape.MatchString(head.Get(headerRequestID)) ||
		head.Get(headerClientVersion) != DefaultIDEVersion || head.Get(headerClientProduct) != DefaultWorkBuddyClientProduct {
		t.Fatalf("workbuddy refresh headers mismatch: %v", head)
	}

	cb := NewClient(Config{Endpoint: srv.URL, Platform: "ide", DeviceToken: "fake-device-token"}, srv.Client())
	if _, failure := cb.Refresh(context.Background(), "RT-fake-refresh", RefreshSession{
		AccessToken: "AT-old-access", UID: "u-1", Domain: "copilot.tencent.com",
	}); failure != nil {
		t.Fatalf("codebuddy refresh: %v", failure)
	}
	_, head = rec.seen()
	assertAnonSwitches(t, head)
	assertNoHeaders(t, head, "Authorization", headerUserID, headerEnterpriseID, headerTenantID, headerDepartmentInfo)
	if head.Get(headerRefreshToken) != "RT-fake-refresh" || head.Get(headerRefreshSource) != "plugin" ||
		head.Get(headerDomain) != "copilot.tencent.com" || head.Get(headerIDEVersion) != DefaultCodeBuddyIDEVersion {
		t.Fatalf("codebuddy refresh headers mismatch: %v", head)
	}
}

// TestApplyAuthPolicy 覆盖请求头规整规则本身。
func TestApplyAuthPolicy(t *testing.T) {
	full := map[string]string{
		"Authorization": "Bearer x", headerUserID: "u", headerEnterpriseID: "e", headerTenantID: "e", headerDepartmentInfo: "d",
		headerRefreshToken: "r", headerRefreshSource: "plugin",
	}
	anon := applyAuthPolicy(AuthAnonymous, full)
	if _, ok := anon["Authorization"]; ok {
		t.Fatal("anonymous must drop Authorization")
	}
	for _, name := range noAuthSwitches {
		if anon[name] != "true" {
			t.Fatalf("anonymous must set %s=true", name)
		}
	}
	for _, name := range identityHeaderNames {
		if _, ok := anon[name]; ok {
			t.Fatalf("anonymous must drop %s", name)
		}
	}
	if anon[headerRefreshToken] != "r" {
		t.Fatal("anonymous keeps unrelated headers")
	}
	identity := applyAuthPolicy(AuthIdentity, anon)
	for _, name := range noAuthSwitches {
		if _, ok := identity[name]; ok {
			t.Fatalf("identity must drop %s", name)
		}
	}
	// 未知接口（空鉴权方式）原样保留调用方给的请求头。
	unknown := applyAuthPolicy(AuthMode(""), full)
	if len(unknown) != len(full) {
		t.Fatalf("unknown endpoint must keep headers untouched: %v", unknown)
	}
}
