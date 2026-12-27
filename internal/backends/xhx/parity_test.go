package xhx

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestBuildChatBodyMaxTokensAndSamplingSwitch(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	temp, topP, parallel := 0.7, 0.9, true
	req := &model.ChatRequest{
		Model: "some-model", Temperature: &temp, TopP: &topP, Stop: []string{"END"},
		ParallelToolCalls: &parallel, ToolChoice: &model.ToolChoice{Mode: "required"},
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
	}
	msgs := []map[string]any{{"role": "user", "content": "hi"}}
	body := p.buildChatBody(req, "some-model", msgs)
	if body["max_tokens"] != defaultNonManagedMaxTokens {
		t.Fatalf("default max_tokens = %v, want %d", body["max_tokens"], defaultNonManagedMaxTokens)
	}
	for _, key := range []string{"temperature", "top_p", "stop", "tool_choice", "parallel_tool_calls"} {
		if _, ok := body[key]; ok {
			t.Fatalf("sampling/tool choice param %s should not be forwarded by default: %+v", key, body)
		}
	}

	p.catalogMu.Lock()
	p.catalog = []catalogModel{{Name: "main-model", MaxTokens: 0}}
	p.catalogMu.Unlock()
	body = p.buildChatBody(&model.ChatRequest{Model: "main-model"}, "main-model", msgs)
	if body["max_tokens"] != defaultDesktopMaxTokens {
		t.Fatalf("catalog default max_tokens = %v, want %d", body["max_tokens"], defaultDesktopMaxTokens)
	}
	body = p.buildChatBody(&model.ChatRequest{Model: "main-model", MaxTokens: 123}, "main-model", msgs)
	if body["max_tokens"] != 123 {
		t.Fatalf("explicit max_tokens = %v, want 123", body["max_tokens"])
	}

	p.mu.Lock()
	p.conf.ForwardSamplingParams = true
	p.mu.Unlock()
	body = p.buildChatBody(req, "some-model", msgs)
	if body["temperature"] != temp || body["top_p"] != topP || body["tool_choice"] != "required" {
		t.Fatalf("compat sampling switch should forward params: %+v", body)
	}
	if body["max_tokens"] != defaultNonManagedMaxTokens {
		t.Fatalf("max_tokens should always be present: %+v", body)
	}
}

func TestReasoningReplayRules(t *testing.T) {
	cases := []struct {
		base, model string
		want        bool
	}{
		{"https://xiaohuanxiong.com/api/web/llm/v2", "sn-glm-5-3-flash", true},
		{"https://code-stage.xiaohuanxiong.com/api/web/llm/v2", "sn-kimi-k3", true},
		{"https://xiaohuanxiong.com/api/web/llm/v2", "sn-kimi-k3", true},
		{"https://openrouter.ai/api/v1", "sn-deepseek-v4-pro", false},
		{"https://openrouter.ai/api/v1", "deepseek-v4", false},
		{"https://example.com/api/web/llm/v2", "sensenova-6-8-flash-lite", true},
		{"https://example.com/api/web/llm/v2", "sn-sensenova-6-8-flash-lite", true},
		{"https://example.com/api/web/llm/v2", "deepseek-v4-pro", true},
		{"https://example.com/api/web/llm/v2", "gpt-4o", false},
	}
	for _, tc := range cases {
		if got := shouldReplayReasoningContent(tc.base, tc.model); got != tc.want {
			t.Fatalf("shouldReplayReasoningContent(%q, %q) = %v, want %v", tc.base, tc.model, got, tc.want)
		}
	}
	t.Setenv("BOX_AGENT_SENSENOVA_MODEL_PREFIXES", "custom-model-")
	if !isSensenovaModel("custom-model-x") {
		t.Fatal("env sensenova prefix should be recognized")
	}

	p := New(nil, nil).(*Provider)
	p.api = newAPIClient("https://xiaohuanxiong.com", 5*time.Second)
	msgs := []model.Message{{
		Role: model.RoleAssistant, Reasoning: "think",
		Content: []model.ContentPart{{Type: "text", Text: "ok"}},
	}}
	out := p.buildXhxMessages("sn-glm-5-3-flash", msgs)
	if out[0]["reasoning_content"] != "think" {
		t.Fatalf("replay model should include reasoning_content: %+v", out[0])
	}
	out = p.buildXhxMessages("gpt-4o", msgs)
	if _, ok := out[0]["reasoning_content"]; ok {
		t.Fatalf("non-replay model should not include reasoning_content: %+v", out[0])
	}
}

func TestSessionMetaUUIDv7(t *testing.T) {
	msgs := []map[string]any{{"role": "user", "content": "same first message"}}
	s1, turn1, title := sessionMeta(msgs)
	s2, turn2, _ := sessionMeta(msgs)
	if s1 == s2 || turn1 == turn2 {
		t.Fatalf("session/turn IDs should be independent per call: %q/%q %q/%q", s1, s2, turn1, turn2)
	}
	if len(s1) != 36 || s1[14] != '7' {
		t.Fatalf("session id should be UUIDv7, got %q", s1)
	}
	if title != "same first message" {
		t.Fatalf("title = %q", title)
	}
}

func TestRendererHeadersAndConfigDefaults(t *testing.T) {
	cfg := defaultConfig()
	if !cfg.RuntimeHeartbeat || cfg.ForwardSamplingParams {
		t.Fatalf("unexpected heartbeat/sampling defaults: %+v", cfg)
	}
	if cfg.RendererPlatform != "desktop-windows" || cfg.RendererClientVersion != "1.3.7" || cfg.RendererLanguage != "" || cfg.AccountRequestsPerHour != defaultAccountRequestsPerHour {
		t.Fatalf("unexpected renderer/rate defaults: %+v", cfg)
	}
	c := newAPIClient("https://xiaohuanxiong.com", 5*time.Second)
	h := c.rendererHeaders("org-1")
	if h["X-Client-Name"] != runtimeClientName || h["X-Client-Page"] != rendererClientPage || h["X-Client-Platform"] != "desktop-windows" || h["X-Client-Version"] != "1.3.7" || h["X-Org-Code"] != "org-1" {
		t.Fatalf("unexpected renderer headers: %+v", h)
	}
	if _, ok := h["X-Raccoon-Language"]; ok {
		t.Fatalf("default renderer headers should not send X-Raccoon-Language: %+v", h)
	}
	c.rendererLanguage = "zh"
	if c.rendererHeaders("")["X-Raccoon-Language"] != "zh" {
		t.Fatal("explicit renderer_language should still be sent")
	}
	c.rendererLanguage = ""
	c.rendererVersion = ""
	if _, ok := c.rendererHeaders("")["X-Client-Version"]; ok {
		t.Fatal("empty configured version should not be sent")
	}

	var got http.Header
	c = newAPIClient("https://xiaohuanxiong.com", 5*time.Second)
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		got = r.Header.Clone()
		return jsonHTTPResponse(200, `{"code":0,"data":{"available_points":1}}`), nil
	})}
	if _, err := c.balance(context.Background(), "tok", "org-2"); err != nil {
		t.Fatal(err)
	}
	if got.Get("X-Client-Name") != runtimeClientName || got.Get("X-Client-Page") != rendererClientPage || got.Get("X-Client-Platform") != "desktop-windows" || got.Get("X-Client-Version") != "1.3.7" || got.Get("X-Org-Code") != "org-2" || got.Get("X-Raccoon-Language") != "" {
		t.Fatalf("balance should send renderer headers: %v", got)
	}

	c = newAPIClient("https://xiaohuanxiong.com", 5*time.Second)
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		got = r.Header.Clone()
		return jsonHTTPResponse(200, `{"code":0,"data":{}}`), nil
	})}
	if _, err := c.desktopLoginGrant(context.Background(), "tok", "org-3"); err != nil {
		t.Fatal(err)
	}
	if got.Get("X-Client-Name") != runtimeClientName || got.Get("X-Client-Page") != rendererClientPage || got.Get("X-Client-Version") != "v1.3.7" || got.Get("X-Org-Code") != "org-3" || got.Get("X-Raccoon-Language") != "" {
		t.Fatalf("login grant headers mismatch: %v", got)
	}
}

func TestRuntimeIDAndHeartbeat(t *testing.T) {
	uuid := "12345678-1234-4234-8234-123456789abc"
	now := int64(1767225600000)
	got := runtimeID(uuid, now)
	window := now / 300000
	mac := hmac.New(sha256.New, []byte(strings.ToLower(uuid)))
	_, _ = mac.Write([]byte(strconv.FormatInt(window, 10)))
	sum := mac.Sum(nil)
	b := append([]byte(nil), sum[:16]...)
	b[6] = (b[6] & 0x0f) | 0x80
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	want := h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
	if got != want || got[14] != '8' {
		t.Fatalf("runtimeID = %q, want %q", got, want)
	}
	if runtimeID(uuid, now+300000) == got {
		t.Fatal("runtimeID should change across 5-minute windows")
	}

	var gotReq *http.Request
	var gotHeaders http.Header
	c := newAPIClient("https://xiaohuanxiong.com", 5*time.Second)
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotReq = r
		gotHeaders = r.Header.Clone()
		return &http.Response{StatusCode: http.StatusNoContent, Status: "204", Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	dev := &DeviceProfile{ClientDeviceID: "dev-1", OsVersion: "10.0.22631"}
	if err := c.runtimeHeartbeat(context.Background(), "tok", "org-1", dev, uuid); err != nil {
		t.Fatal(err)
	}
	if gotReq.Method != http.MethodGet || gotReq.URL.Path != "/api/web/desktop/v1/runtime/hb" {
		t.Fatalf("runtime heartbeat request = %s %s", gotReq.Method, gotReq.URL.Path)
	}
	checks := map[string]string{
		"Authorization":       "Bearer tok",
		"X-Org-Code":          "org-1",
		"X-Client-Name":       runtimeClientName,
		"X-Client-Version":    "1.3.7",
		"X-Client-Platform":   "desktop-windows",
		"X-Client-Device-Id":  "dev-1",
		"X-Client-OS-Version": firstNonEmptyString(systemOSVersion(), "10.0.22631"),
		"X-Client-Channel":    "official",
	}
	for k, v := range checks {
		if gotHeaders.Get(k) != v {
			t.Fatalf("runtime heartbeat header %s = %q, want %q", k, gotHeaders.Get(k), v)
		}
	}
	if rid := gotHeaders.Get("X-Raccoon-Runtime-Id"); len(rid) != 36 || rid[14] != '8' {
		t.Fatalf("unexpected runtime id header: %q", rid)
	}

	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Status: "200", Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})}
	if err := c.runtimeHeartbeat(context.Background(), "tok", "org-1", dev, uuid); err == nil {
		t.Fatal("runtime heartbeat should require HTTP 204")
	}
}

func TestLoginAndRefreshWithoutDeviceHeaders(t *testing.T) {
	var headers http.Header
	var path string
	c := newAPIClient("https://xiaohuanxiong.com", 5*time.Second)
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		headers = r.Header.Clone()
		path = r.URL.Path
		return jsonHTTPResponse(200, `{"code":0,"data":{"access_token":"new-tok","refresh_token":"new-ref"}}`), nil
	})}
	checkNoDeviceHeaders := func(name string) {
		t.Helper()
		for _, h := range []string{"X-Client-Platform", "X-Client-Device-ID", "X-Client-Version", "X-Request-Id"} {
			if headers.Get(h) != "" {
				t.Fatalf("%s should not send %s: %v", name, h, headers)
			}
		}
	}
	if _, err := c.refreshAccount(context.Background(), "old", "ref"); err != nil {
		t.Fatal(err)
	}
	if path != "/api/web/auth/v1/refresh" || headers.Get("Authorization") != "Bearer old" || headers.Get("Content-Type") != "application/json" {
		t.Fatalf("refresh request mismatch: path=%q headers=%v", path, headers)
	}
	checkNoDeviceHeaders("refresh")

	if _, _, err := c.loginWithAuthorizationCode(context.Background(), "code-1"); err != nil {
		t.Fatal(err)
	}
	if path != "/api/web/auth/v1/login_with_authorization_code" || headers.Get("Authorization") != "" {
		t.Fatalf("auth code exchange mismatch: path=%q headers=%v", path, headers)
	}
	checkNoDeviceHeaders("auth code exchange")

	if _, err := c.loginPassword(context.Background(), "86", "13800000000", "pw"); err != nil {
		t.Fatal(err)
	}
	if path != "/api/web/auth/v1/login_with_password" {
		t.Fatalf("password login path = %q", path)
	}
	checkNoDeviceHeaders("password login")
}

func TestActivityChainAndConsent(t *testing.T) {
	today := activityDate(time.Now())
	localTurns := 0
	var gotLocalHeaders http.Header
	var gotCaseAuth string
	var consentMethod, consentBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/web/community/v1/activities/2026-winter/checkin/calendar":
			fmt.Fprintf(w, `{"biz_code":"success","data":{"activity_status":"active","cycles":[{"days":[{"date":%q,"status":"today"}]}]}}`, today)
		case "/api/web/community/v1/winter/consent":
			if r.Method == http.MethodPost {
				raw, _ := io.ReadAll(r.Body)
				consentMethod = r.Method
				consentBody = string(raw)
				_, _ = w.Write([]byte(`{"biz_code":"success","data":{"accepted":true}}`))
				return
			}
			_, _ = w.Write([]byte(`{"biz_code":"success","data":{"accepted":false}}`))
		case "/api/web/office/v3/activity_cases":
			gotCaseAuth = r.Header.Get("Authorization")
			fmt.Fprintf(w, `{"code":0,"data":{"activity_code":"2026-winter","cases":[{"activity_code":"2026-winter","date":%q,"available":true,"example_id":"ex-1","prompt":"do it","files":[]}]}}`, today)
		case "/api/web/office/v3/activity_cases/local_turns":
			localTurns++
			gotLocalHeaders = r.Header.Clone()
			if localTurns == 1 {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"code":502,"message":"bad gateway"}`))
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
				"activity_code": body["activity_code"], "session_id": body["session_id"], "turn_id": body["turn_id"],
				"checkin": map[string]any{"status": "first_success", "receipt_id": "r-1", "checkin_date": today},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	p.api = newAPIClient(srv.URL, 10*time.Second)
	ctx := context.Background()
	acc := &Account{AccountID: "u-act", AccessToken: "tok-act"}
	if err := p.store.saveAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	done, handled, detail := p.tryActivityCheckin(ctx, acc)
	if !handled || !done {
		t.Fatalf("activity checkin should settle: handled=%v done=%v detail=%q", handled, done, detail)
	}
	if localTurns != 2 {
		t.Fatalf("local_turns attempts = %d, want 2 (retry once on 502)", localTurns)
	}
	if gotCaseAuth != "" {
		t.Fatalf("activity_cases should not send Authorization: %q", gotCaseAuth)
	}
	if gotLocalHeaders.Get("X-Client-Name") != runtimeClientName || gotLocalHeaders.Get("X-Client-Platform") != "desktop-windows" ||
		gotLocalHeaders.Get("X-Client-Version") != "1.3.7" || gotLocalHeaders.Get("X-Client-Page") != activityClientPage ||
		gotLocalHeaders.Get("Authorization") != "Bearer tok-act" || gotLocalHeaders.Get("Content-Type") != "application/json" {
		t.Fatalf("local_turns headers mismatch: %v", gotLocalHeaders)
	}
	accepted, err := p.api.communityConsent(ctx, "tok-act")
	if err != nil || accepted {
		t.Fatalf("consent GET = %v, %v", accepted, err)
	}
	accepted, err = p.api.acceptCommunityConsent(ctx, "tok-act")
	if err != nil || !accepted || consentMethod != http.MethodPost || consentBody != `{"accepted":true}` {
		t.Fatalf("consent POST mismatch: accepted=%v err=%v method=%q body=%q", accepted, err, consentMethod, consentBody)
	}
}

func TestCheckinFallsBackToLegacyPathWhenActivityInactive(t *testing.T) {
	settingCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/web/community/v1/activities/2026-winter/checkin/calendar":
			_, _ = w.Write([]byte(`{"biz_code":"success","data":{"activity_status":"ended"}}`))
		case "/api/web/office/v3/setting_info":
			settingCalls++
			_, _ = w.Write([]byte(`{"code":0,"data":{"daily_point_claim":{"enabled":true,"status":"claimed","points":300}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	p.api = newAPIClient(srv.URL, 10*time.Second)
	ctx := context.Background()
	acc := &Account{AccountID: "u-fallback", AccessToken: "tok"}
	if err := p.store.saveAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	ok, status, _ := p.checkinOneAccount(ctx, acc)
	if !ok || status != "signed" || settingCalls == 0 {
		t.Fatalf("legacy fallback should run: ok=%v status=%q settingCalls=%d", ok, status, settingCalls)
	}
}

func TestOnlineActivitiesHeadersAndStatus(t *testing.T) {
	var gotHeaders http.Header
	var gotPath string
	c := newAPIClient("https://xiaohuanxiong.com", 5*time.Second)
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotPath = r.URL.Path
		gotHeaders = r.Header.Clone()
		if strings.HasSuffix(r.URL.Path, "/current") {
			return jsonHTTPResponse(200, `{"code":0,"data":{"status":"active","start_at":"2026-12-01T00:00:00+08:00","end_at":"2027-01-01T00:00:00+08:00","server_time":"2026-12-25T00:00:00+08:00"}}`), nil
		}
		return jsonHTTPResponse(200, `{"code":0,"data":{"online_activities":[{"code":"x"}]}}`), nil
	})}
	list, err := c.onlineActivities(context.Background(), "tok", "org-9")
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/web/office/v3/online_activities" || gotHeaders.Get("X-Client-Name") != runtimeClientName || gotHeaders.Get("X-Client-Page") != rendererClientPage || gotHeaders.Get("X-Client-Platform") != "desktop-windows" || gotHeaders.Get("X-Client-Version") != "1.3.7" || gotHeaders.Get("X-Raccoon-Language") != "" || gotHeaders.Get("X-Org-Code") != "org-9" {
		t.Fatalf("online activities request mismatch: path=%q headers=%v", gotPath, gotHeaders)
	}
	if items, _ := list["online_activities"].([]any); len(items) != 1 {
		t.Fatalf("online activities list mismatch: %+v", list)
	}
	cur, err := c.currentOnlineActivity(context.Background(), "tok", "org-9")
	if err != nil || strValue(cur["status"]) != "active" {
		t.Fatalf("current online activity mismatch: %+v err=%v", cur, err)
	}
}

func TestActivityCheckinCompletesPendingTurn(t *testing.T) {
	today := activityDate(time.Now())
	var registerBody map[string]any
	completeCalls, statusCalls := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/web/community/v1/activities/2026-winter/checkin/calendar":
			fmt.Fprintf(w, `{"biz_code":"success","data":{"activity_status":"active","cycles":[{"days":[{"date":%q,"status":"today"}]}]}}`, today)
		case "/api/web/community/v1/winter/consent":
			_, _ = w.Write([]byte(`{"biz_code":"success","data":{"accepted":true}}`))
		case "/api/web/office/v3/activity_cases":
			fmt.Fprintf(w, `{"code":0,"data":{"activity_code":"2026-winter","cases":[{"activity_code":"2026-winter","date":%q,"available":true,"example_id":"ex-1","prompt":"do it"}]}}`, today)
		case "/api/web/office/v3/activity_cases/local_turns":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			registerBody = body
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
				"activity_code": body["activity_code"], "session_id": body["session_id"], "turn_id": body["turn_id"],
				"checkin": map[string]any{"status": "pending"},
			}})
		case "/api/web/office/v3/activity_cases/local_turns/complete":
			completeCalls++
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
				"activity_code": body["activity_code"], "session_id": body["session_id"], "turn_id": body["turn_id"],
				"checkin": map[string]any{"status": "first_success", "receipt_id": "r-1", "checkin_date": today},
			}})
		case "/api/web/office/v3/activity_cases/local_turns/status":
			statusCalls++
			http.Error(w, "unexpected status poll", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	p.api = newAPIClient(srv.URL, 10*time.Second)
	ctx := context.Background()
	acc := &Account{AccountID: "u-pending", AccessToken: "tok-pending"}
	if err := p.store.saveAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	done, handled, detail := p.tryActivityCheckin(ctx, acc)
	if !handled || !done {
		t.Fatalf("pending turn should settle after complete: handled=%v done=%v detail=%q", handled, done, detail)
	}
	if completeCalls != 1 || statusCalls != 0 {
		t.Fatalf("complete=%d status=%d, want 1/0", completeCalls, statusCalls)
	}
	sessionID := strValue(registerBody["session_id"])
	if sessionID == "" || strValue(registerBody["turn_id"]) != activityTurnID(sessionID) {
		t.Fatalf("turn_id should follow UUIDv5 formula: body=%v", registerBody)
	}
}

func TestActivityCheckinSkipsOrgAccount(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	ctx := context.Background()
	acc := &Account{AccountID: "u-org", AccessToken: "tok-org", OfficeIdentity: "org-123"}
	if done, handled, detail := p.tryActivityCheckin(ctx, acc); handled || done || detail != "" {
		t.Fatalf("org account should skip activity chain: done=%v handled=%v detail=%q", done, handled, detail)
	}
}

func TestCheckinNextRunIncludesRetry(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	p.mu.Lock()
	p.conf.ScheduleJitterMinutes = 0
	p.mu.Unlock()
	local := time.Date(2026, 12, 27, 10, 0, 0, 0, checkinZone)
	slots := []string{"09:00", "21:00"}
	eligible := []Account{{AccountID: "u1"}}
	day := local.Format("2006-01-02")
	// 已到 09:00 时段且有未签账号：按 30 分钟补签间隔计算下一次重试。
	lastAttempt := local.Add(-10 * time.Minute).Unix()
	if got := p.checkinNextRun(local, slots, eligible, map[string]bool{}, checkinAutoState{Day: day, LastAttemptAt: lastAttempt}); got != lastAttempt+int64(checkinRetrySeconds) {
		t.Fatalf("next_run retry = %v, want %d", got, lastAttempt+int64(checkinRetrySeconds))
	}
	// 补签时间已过：下一次就是现在。
	if got := p.checkinNextRun(local, slots, eligible, map[string]bool{}, checkinAutoState{Day: day, LastAttemptAt: local.Add(-40 * time.Minute).Unix()}); got != local.Unix() {
		t.Fatalf("next_run overdue retry = %v, want %d", got, local.Unix())
	}
	// 已到时段账号都已签：等下一个配置时段。
	nextSlot := time.Date(2026, 12, 27, 21, 0, 0, 0, checkinZone).Unix()
	if got := p.checkinNextRun(local, slots, eligible, map[string]bool{"u1": true}, checkinAutoState{Day: day}); got != nextSlot {
		t.Fatalf("next_run next slot = %v, want %d", got, nextSlot)
	}
	// 23:30 之后不再补签，指向次日第一个时段。
	late := time.Date(2026, 12, 27, 23, 40, 0, 0, checkinZone)
	wantNextDay := time.Date(2026, 12, 28, 9, 0, 0, 0, checkinZone).Unix()
	if got := p.checkinNextRun(late, slots, eligible, map[string]bool{}, checkinAutoState{Day: day, LastAttemptAt: late.Add(-5 * time.Minute).Unix()}); got != wantNextDay {
		t.Fatalf("next_run after cutoff = %v, want %d", got, wantNextDay)
	}
}
