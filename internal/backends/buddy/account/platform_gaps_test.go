package account

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// codeBuddyRecorder 记录请求路径、查询、请求头与请求体。
type codeBuddyRecorder struct {
	mu       sync.Mutex
	path     string
	query    string
	method   string
	header   http.Header
	body     string
	requests int
}

func (r *codeBuddyRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	raw, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.path, r.query, r.method, r.header, r.body = req.URL.Path, req.URL.RawQuery, req.Method, req.Header.Clone(), string(raw)
	r.requests++
	r.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"code":0,"msg":"OK","data":{"ok":true,"state":"st-1","authUrl":"https://example.invalid/login?state=st-1"}}`))
}

func (r *codeBuddyRecorder) reset() {
	r.mu.Lock()
	r.path, r.query, r.method, r.body = "", "", "", ""
	r.header = nil
	r.mu.Unlock()
}

func (r *codeBuddyRecorder) last() (path, query, method string, header http.Header, body string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.path, r.query, r.method, r.header, r.body
}

func TestCodeBuddyLoginStateAndPlatformDefaults(t *testing.T) {
	rec := &codeBuddyRecorder{}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)
	c := NewClient(Config{Endpoint: srv.URL, Platform: "ide", Qimei36: "qimei-fake", ClickID: "click-fake", DeviceName: "My Host"}, srv.Client())
	if c.PlatformKind() != PlatformCodeBuddy || c.AuthType() != DefaultCodeBuddyAuthType || c.ProductCode() != "codebuddy" ||
		c.ActivityBannerPath() != "/v2/activity/banner" || c.ChatPath() != "/v2/chat/completions" {
		t.Fatalf("unexpected CodeBuddy platform methods: kind=%s auth=%s banner=%s", c.PlatformKind(), c.AuthType(), c.ActivityBannerPath())
	}
	if _, err := c.CreateState(context.Background()); err != nil {
		t.Fatalf("CreateState: %v", err)
	}
	path, query, method, head, _ := rec.last()
	if path != "/v2/plugin/auth/state" || method != http.MethodPost || query != "platform=ide" {
		t.Fatalf("CodeBuddy auth state request: method=%s path=%s query=%s", method, path, query)
	}
	if head.Get("X-IDE-Type") != DefaultCodeBuddyIDEType || head.Get("X-IDE-Name") != DefaultCodeBuddyIDEType ||
		head.Get("User-Agent") != DefaultCodeBuddyUserAgent || head.Get("X-Env-ID") != DefaultEnvID ||
		head.Get("X-Product") != DefaultProduct || head.Get("X-Product-Version") != DefaultCodeBuddyProductVersion ||
		len(head.Get("X-Request-Trace-Id")) != 36 || head.Get("Accept") != "application/json, text/plain, */*" ||
		head.Get("Content-Type") != "application/json;charset=UTF-8" ||
		head.Get(headerClientVersion) != DefaultCodeBuddyClientVersion || head.Get(headerClientPlatform) != "windows" ||
		head.Get(headerClientProduct) != DefaultCodeBuddyClientProduct {
		t.Fatalf("CodeBuddy platform headers mismatch: %v", head)
	}
	// 动态实测：无 x-codebuddy-request/W3C/B3，无渠道头与设备归因列表；设备标识与设备名照常。
	assertNoHeaders(t, head, "x-codebuddy-request", "traceparent", "b3", "X-B3-TraceId", "X-Trace-ID", headerCustomChannelID, headerDeviceIDList)
	if id := head.Get(headerDeviceID); id == "" || head.Get(headerChannelDeviceID) != id {
		t.Fatalf("CodeBuddy login state must carry device id: %q / %q", id, head.Get(headerChannelDeviceID))
	}
	if head.Get(headerDeviceName) != "My%20Host" {
		t.Fatalf("X-Device-Name=%q", head.Get(headerDeviceName))
	}
}

func TestPlatformDefaultsWorkBuddyAndCodeBuddy(t *testing.T) {
	wb := Config{}.withDefaults()
	if wb.Endpoint != DefaultEndpoint || wb.Platform != DefaultPlatform || wb.AuthType != DefaultWorkBuddyAuthType ||
		wb.UserAgent != DefaultWorkBuddyUserAgent || wb.ChatUserAgent != DefaultWorkBuddyUserAgent || wb.IDEVersion != DefaultIDEVersion ||
		wb.TuringChannelID != DefaultWorkBuddyTuringChannelID || wb.DeviceWaitScenario != 2*time.Second ||
		wb.DeviceWaitDefault != 3*time.Second || wb.FallbackIP != DefaultFallbackIP {
		t.Fatalf("unexpected WorkBuddy defaults: %+v", wb)
	}
	if len(wb.HTTPDNSBootstrapIPs) != 2 || wb.HTTPDNSBootstrapIPs[0] != DefaultHTTPDNSBootstrapIP1 || wb.HTTPDNSBootstrapIPs[1] != DefaultHTTPDNSBootstrapIP2 {
		t.Fatalf("unexpected HTTPDNS bootstrap IPs: %v", wb.HTTPDNSBootstrapIPs)
	}
	cb := Config{Platform: "codebuddy"}.withDefaults()
	if cb.Endpoint != DefaultCodeBuddyEndpoint || cb.Platform != DefaultCodeBuddyPlatform || cb.AuthType != DefaultCodeBuddyAuthType ||
		cb.UserAgent != DefaultCodeBuddyUserAgent || cb.ChatUserAgent != DefaultCodeBuddyChatUserAgent ||
		cb.ClientProduct != DefaultCodeBuddyClientProduct || cb.ClientVersion != DefaultCodeBuddyClientVersion ||
		cb.IDEVersion != DefaultCodeBuddyIDEVersion ||
		cb.TuringChannelID != DefaultCodeBuddyTuringChannelID || cb.TuringOverseaChannelID != DefaultCodeBuddyTuringOverseaChannelID ||
		cb.TuringServerURL != DefaultCodeBuddyTuringServerURL || cb.DeviceInitWait != DefaultCodeBuddyInitWait ||
		cb.DeviceTotalWait != DefaultCodeBuddyTotalWait || cb.FallbackIP != "" || len(cb.Endpoints) != 1 || cb.Endpoints[0] != DefaultCodeBuddyEndpoint {
		t.Fatalf("unexpected CodeBuddy defaults: %+v", cb)
	}
	c := NewClient(Config{}, nil)
	if c.fallbackIPForHost("www.workbuddy.cn") != DefaultFallbackIP || c.fallbackIPForHost("copilot.tencent.com") != DefaultFallbackIP ||
		c.fallbackIPForHost("mirror.example.invalid") != "" || c.fallbackIPForHost("162.14.3.241") != "" {
		t.Fatal("fallback IP must only apply to official first-party hosts")
	}
	if got := sanitizeDeviceName(strings.Repeat("a b", 40)); len(got) > 64 || strings.HasSuffix(got, "%") {
		t.Fatalf("device name must be truncated safely to 64 chars: len=%d %q", len(got), got)
	}
	if got := sanitizeDeviceName("主机\n"); got == "" || strings.ContainsAny(got, "\r\n ") {
		t.Fatalf("device name must be URL encoded and cleaned: %q", got)
	}
	// 无 qimei36/clickId 来源时省略整个 X-Device-Id-List，不发送仅含 mediaCode 的多余头。
	if list := c.deviceIDListHeader(); list != "" {
		t.Fatalf("default device id list=%q, want omitted without qimei/click", list)
	}
	// 仅配置 qimei36 时不附带 mediaCode；仅配置 clickId 时附带 mediaCode，且按账号 seed 派生。
	qOnly := NewClient(Config{Qimei36: "qimei-fake"}, nil)
	if list := qOnly.deviceIDListHeaderFor("acct-a", "acct-a"); !strings.Contains(list, `"qimei36"`) || strings.Contains(list, `"mediaCode"`) || strings.Contains(list, "qimei-fake") {
		t.Fatalf("qimei-only device id list=%q", list)
	}
	cOnly := NewClient(Config{ClickID: "click-fake"}, nil)
	listA := cOnly.deviceIDListHeaderFor("acct-a", "acct-a")
	listB := cOnly.deviceIDListHeaderFor("acct-b", "acct-b")
	if !strings.Contains(listA, `"clickId"`) || !strings.Contains(listA, `"mediaCode":"yyb"`) || listA == listB || strings.Contains(listA, "click-fake") {
		t.Fatalf("click-only device id list=%q / %q", listA, listB)
	}
	// CodeBuddy 不发送 X-Device-Id-List。
	cbList := NewClient(Config{Platform: "ide", Qimei36: "q", ClickID: "c"}, nil)
	if list := cbList.deviceIDListHeaderFor("acct-a", "acct-a"); list != "" {
		t.Fatalf("CodeBuddy device id list must be omitted, got %q", list)
	}
}

// TestDeviceWaitBudgets 覆盖设备令牌等待预算：场景接口超时发 TIMEOUT，其余超时省略；
// CodeBuddy 使用 sdk_not_initialized / empty_token，企业账号跳过设备令牌。
func TestDeviceWaitBudgets(t *testing.T) {
	rec := &codeBuddyRecorder{}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)
	missing := t.TempDir() + "/device-token-missing"

	// WorkBuddy 场景接口（令牌轮询）：超时带 TIMEOUT。
	c := NewClient(Config{Endpoint: srv.URL, DeviceTokenFile: missing, DeviceWaitScenario: 40 * time.Millisecond, DeviceWaitDefault: 30 * time.Millisecond}, srv.Client())
	started := time.Now()
	if _, status, err := c.Do(context.Background(), EndpointLoginToken, url.Values{"state": {"st-1"}}, nil, c.anonHeaders("")); err != nil || status != http.StatusOK {
		t.Fatalf("scenario request: status=%d err=%v", status, err)
	}
	if elapsed := time.Since(started); elapsed < 30*time.Millisecond {
		t.Fatalf("scenario request must wait for the device token budget, waited %v", elapsed)
	}
	_, _, _, head, _ := rec.last()
	if head.Get(headerDeviceToken) != "" || head.Get(headerDeviceTokenError) != "TIMEOUT" {
		t.Fatalf("scenario timeout headers: token=%q error=%q", head.Get(headerDeviceToken), head.Get(headerDeviceTokenError))
	}

	// WorkBuddy 默认接口：超时省略设备令牌与错误头。
	rec.reset()
	if _, status, err := c.Do(context.Background(), EndpointConsoleAccounts, nil, nil, c.billingHeaders("AT", "u-1", "", "")); err != nil || status != http.StatusOK {
		t.Fatalf("default request: status=%d err=%v", status, err)
	}
	_, _, _, head, _ = rec.last()
	if head.Get(headerDeviceToken) != "" || head.Get(headerDeviceTokenError) != "" {
		t.Fatalf("default timeout must omit device headers: token=%q error=%q", head.Get(headerDeviceToken), head.Get(headerDeviceTokenError))
	}

	// CodeBuddy 默认接口：empty_token；场景接口：sdk_not_initialized。
	cb := NewClient(Config{Endpoint: srv.URL, Platform: "ide", DeviceTokenFile: missing, DeviceInitWait: 25 * time.Millisecond, DeviceTotalWait: 25 * time.Millisecond}, srv.Client())
	rec.reset()
	if _, status, err := cb.Do(context.Background(), EndpointConsoleAccounts, nil, nil, cb.billingHeaders("AT", "u-1", "", "")); err != nil || status != http.StatusOK {
		t.Fatalf("CodeBuddy default request: status=%d err=%v", status, err)
	}
	_, _, _, head, _ = rec.last()
	if head.Get(headerDeviceTokenError) != "empty_token" {
		t.Fatalf("CodeBuddy default timeout error=%q, want empty_token", head.Get(headerDeviceTokenError))
	}
	rec.reset()
	if _, status, err := cb.Do(context.Background(), EndpointLoginToken, url.Values{"state": {"st-1"}}, nil, cb.anonHeaders("")); err != nil || status != http.StatusOK {
		t.Fatalf("CodeBuddy scenario request: status=%d err=%v", status, err)
	}
	_, _, _, head, _ = rec.last()
	if head.Get(headerDeviceTokenError) != "sdk_not_initialized" {
		t.Fatalf("CodeBuddy scenario timeout error=%q, want sdk_not_initialized", head.Get(headerDeviceTokenError))
	}

	// CodeBuddy 企业账号（非 auth-token 且带企业 ID）跳过设备令牌，不等待。
	rec.reset()
	started = time.Now()
	if _, status, err := cb.Do(context.Background(), EndpointConsoleAccounts, nil, nil, cb.billingHeaders("AT", "u-1", "ent-1", "")); err != nil || status != http.StatusOK {
		t.Fatalf("CodeBuddy enterprise request: status=%d err=%v", status, err)
	}
	if elapsed := time.Since(started); elapsed >= 20*time.Millisecond {
		t.Fatalf("enterprise account must skip device token waiting, waited %v", elapsed)
	}
	_, _, _, head, _ = rec.last()
	if head.Get(headerDeviceToken) != "" || head.Get(headerDeviceTokenError) != "" {
		t.Fatalf("enterprise account must skip device headers, got token=%q error=%q", head.Get(headerDeviceToken), head.Get(headerDeviceTokenError))
	}
}

// TestLocalPlatformEndpoints 覆盖本地可确认的新接口路径、方法、请求体与 X-Product-Code 头。
func TestLocalPlatformEndpoints(t *testing.T) {
	rec := &codeBuddyRecorder{}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)
	ctx := context.Background()
	c := NewClient(Config{Endpoint: srv.URL}, srv.Client())

	getCases := []struct {
		name string
		call func() error
		path string
	}{
		{"buddy_info", func() error { _, err := c.GrowthBuddyInfo(ctx, "AT", "u-1", "", ""); return err }, "/v2/activity/growth/buddy/info"},
		{"invite_my_code", func() error { _, err := c.InviteMyCode(ctx, "AT", "u-1", "", ""); return err }, "/activity/workbuddy/invitation/v2/my-code"},
		{"invite_records", func() error { _, err := c.InviteRecords(ctx, "AT", "u-1", "", ""); return err }, "/activity/workbuddy/invitation/v2/invite-records"},
		{"ambassador_status", func() error { _, err := c.AmbassadorStatus(ctx, "AT", "u-1", "", ""); return err }, "/v2/activity/ambassador/status"},
		{"msg_summary", func() error { _, err := c.MsgCenterSummary(ctx, "AT", "u-1", "", ""); return err }, "/v2/msg-center/message/summary"},
		{"msg_list", func() error { _, err := c.MsgCenterList(ctx, "AT", "u-1", "", "", nil); return err }, "/v2/msg-center/message/list"},
	}
	for _, tc := range getCases {
		rec.reset()
		if err := tc.call(); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		path, _, method, head, _ := rec.last()
		if method != http.MethodGet || path != tc.path {
			t.Fatalf("%s: method=%s path=%s want GET %s", tc.name, method, path, tc.path)
		}
		if strings.HasPrefix(tc.path, "/v2/msg-center/") && head.Get(headerProductCode) != "workbuddy" {
			t.Fatalf("%s: X-Product-Code=%q want workbuddy", tc.name, head.Get(headerProductCode))
		}
	}

	postCases := []struct {
		name string
		call func() error
		path string
		body string
	}{
		{"buddy_visible", func() error { _, err := c.GrowthBuddyVisible(ctx, "AT", "u-1", "", "", true); return err }, "/activity/growth/buddy/visible", `{"visible":true}`},
		{"pay_price", func() error {
			_, err := c.BillingPayPrice(ctx, "AT", "u-1", "", "", map[string]any{"x": 1})
			return err
		}, "/billing/pay/get-price", `{"x":1}`},
		{"pay_order", func() error { _, err := c.BillingPayCreateOrder(ctx, "AT", "u-1", "", "", nil); return err }, "/billing/pay/create-order", `{}`},
		{"pay_renew", func() error { _, err := c.BillingPaySetRenewFlag(ctx, "AT", "u-1", "", "", nil); return err }, "/billing/pay/set-renew-flag", `{}`},
		{"msg_shown", func() error {
			_, err := c.MsgCenterNotifyShown(ctx, "AT", "u-1", "", "", map[string]any{"id": "m1"})
			return err
		}, "/v2/msg-center/message/notify-shown", `{"id":"m1"}`},
		{"msg_read", func() error {
			_, err := c.MsgCenterRead(ctx, "AT", "u-1", "", "", map[string]any{"id": "m1"})
			return err
		}, "/v2/msg-center/message/read", `{"id":"m1"}`},
	}
	for _, tc := range postCases {
		rec.reset()
		if err := tc.call(); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		path, _, method, head, body := rec.last()
		if method != http.MethodPost || path != tc.path || body != tc.body {
			t.Fatalf("%s: method=%s path=%s body=%s", tc.name, method, path, body)
		}
		if strings.HasPrefix(tc.path, "/v2/msg-center/") && head.Get(headerProductCode) != "workbuddy" {
			t.Fatalf("%s: X-Product-Code=%q", tc.name, head.Get(headerProductCode))
		}
	}

	// 待展示消息刷新：POST，WorkBuddy 用 JSON 体 {"display":[...],"limit":n}，带 X-Product-Code。
	rec.reset()
	if _, err := c.MsgCenterPendingDisplays(ctx, "AT", "u-1", "", "", "", 0); err != nil {
		t.Fatalf("msg pending: %v", err)
	}
	var head http.Header
	var body string
	path, query, method, head, body := rec.last()
	if method != http.MethodPost || path != "/v2/msg-center/message/pending-displays/refresh" || query != "" ||
		body != `{"display":["in_app","system"],"limit":20}` || head.Get(headerProductCode) != "workbuddy" {
		t.Fatalf("msg pending: method=%s path=%s query=%s body=%s product=%q", method, path, query, body, head.Get(headerProductCode))
	}

	// WorkBuddy 活动横幅 GET；CodeBuddy GET/POST 通用路径与 {activity_id} 体。
	rec.reset()
	if _, err := c.ActivityBanner(ctx, "AT", "u-1", "", ""); err != nil {
		t.Fatalf("workbuddy banner: %v", err)
	}
	path, _, method, head, _ = rec.last()
	if method != http.MethodGet || path != "/v2/activity/workbuddy/banner" {
		t.Fatalf("workbuddy banner: method=%s path=%s", method, path)
	}
	if head.Get("X-IDE-Type") != DefaultIDEType || head.Get("X-Product") != DefaultIDEType || head.Get("User-Agent") != "WorkBuddy/"+DefaultIDEVersion {
		t.Fatalf("workbuddy banner headers: %v", head)
	}

	cb := NewClient(Config{Endpoint: srv.URL, Platform: "ide"}, srv.Client())
	rec.reset()
	if _, err := cb.ActivityBanner(ctx, "AT", "u-1", "", ""); err != nil {
		t.Fatalf("codebuddy banner get: %v", err)
	}
	path, _, method, head, _ = rec.last()
	if method != http.MethodGet || path != "/v2/activity/banner" || head.Get("X-IDE-Type") != DefaultCodeBuddyIDEType {
		t.Fatalf("codebuddy banner get: method=%s path=%s headers=%v", method, path, head)
	}
	assertNoHeaders(t, head, "x-codebuddy-request", headerProductCode, "traceparent", "b3", "X-B3-TraceId", "X-Trace-ID")
	rec.reset()
	if _, err := cb.ActivityBannerRead(ctx, "AT", "u-1", "", "", "act-1"); err != nil {
		t.Fatalf("codebuddy banner read: %v", err)
	}
	path, _, method, head, body = rec.last()
	if method != http.MethodPost || path != "/v2/activity/banner" || body != `{"activity_id":"act-1"}` {
		t.Fatalf("codebuddy banner read: method=%s path=%s body=%s", method, path, body)
	}
	assertNoHeaders(t, head, headerProductCode)
	// CodeBuddy 待展示消息刷新：POST + query(display,limit) + 空对象体。
	rec.reset()
	if _, err := cb.MsgCenterPendingDisplays(ctx, "AT", "u-1", "", "", "", 0); err != nil {
		t.Fatalf("codebuddy msg pending: %v", err)
	}
	path, query, method, head, body = rec.last()
	if method != http.MethodPost || path != "/v2/msg-center/message/pending-displays/refresh" ||
		query != "display=in_app%2Csystem&limit=20" || body != "{}" || head.Get(headerProductCode) != "codebuddy" {
		t.Fatalf("codebuddy msg pending: method=%s path=%s query=%s body=%s product=%q", method, path, query, body, head.Get(headerProductCode))
	}
	rec.reset()
	if _, err := cb.MsgCenterSummary(ctx, "AT", "u-1", "", ""); err != nil {
		t.Fatalf("codebuddy msg summary: %v", err)
	}
	_, _, _, head, _ = rec.last()
	if head.Get(headerProductCode) != "codebuddy" {
		t.Fatalf("codebuddy msg-center X-Product-Code=%q", head.Get(headerProductCode))
	}
}

// TestWorkBuddyActivityBannerGenericFallback 覆盖 WorkBuddy 官方横幅路径失败时回退 GET /v2/activity/banner。
func TestWorkBuddyActivityBannerGenericFallback(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	headers := map[string]http.Header{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		headers[r.URL.Path] = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v2/activity/banner" {
			_, _ = w.Write([]byte(`{"code":0,"data":{"activity_id":"campaign-1"}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":404,"msg":"not found"}`))
	}))
	t.Cleanup(srv.Close)
	c := NewClient(Config{Endpoint: srv.URL}, srv.Client())
	data, err := c.ActivityBanner(context.Background(), "AT", "u-1", "", "")
	if err != nil || !strings.Contains(string(data), "campaign-1") {
		t.Fatalf("banner fallback: data=%s err=%v", data, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 2 || paths[0] != "/v2/activity/workbuddy/banner" || paths[1] != "/v2/activity/banner" {
		t.Fatalf("want official then generic banner path, got %v", paths)
	}
	// 特化头只用于 workbuddy 特化路径，回退通用路径改用通用头。
	special := headers["/v2/activity/workbuddy/banner"]
	if special.Get("X-Product") != DefaultIDEType || special.Get("User-Agent") != "WorkBuddy/"+DefaultIDEVersion || special.Get("X-IDE-Version") != DefaultIDEVersion {
		t.Fatalf("special banner headers mismatch: %v", special)
	}
	fallback := headers["/v2/activity/banner"]
	if fallback.Get("X-Product") != DefaultProduct || fallback.Get("User-Agent") != DefaultUserAgent || fallback.Get("X-IDE-Version") != "" {
		t.Fatalf("fallback banner must use generic headers: %v", fallback)
	}
}
