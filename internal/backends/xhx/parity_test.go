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
	"sync"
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
	if cfg.DeviceHeartbeat || cfg.RuntimeHeartbeat || cfg.ForwardSamplingParams || cfg.V1FallbackOn200114 || cfg.Origin != "https://www.xiaohuanxiong.com" {
		t.Fatalf("unexpected heartbeat/fallback/origin defaults: %+v", cfg)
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
	if path != "/api/web/auth/v1/refresh" || headers.Get("Authorization") != "" || headers.Get("Origin") != "" || headers.Get("X-Client-Name") != "" || headers.Get("Content-Type") != "application/json" || headers.Get("Accept") != "application/json" || strings.Contains(headers.Get("User-Agent"), "Electron") {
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

func TestPluginAlignedChatHeadersAndTurnLifecycle(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	defer p.Close()
	ctx := context.Background()
	paidCat := `{"code":0,"data":{"categories":[{"type":"chat","models":[{"name":"sn-kimi-k3-1-pro-p","description":"Kimi-K3.1-Pro","params":{"max_tokens":50000,"raccoon_thinking":{"supported":true,"managed":true,"can_disable":true,"display_levels":[{"value":"level_4"}]}}},{"name":"sn-glm-5-3-p","description":"GLM-5-3","params":{"max_tokens":80000}}]}]}}`
	freeCat := `{"code":0,"data":{"categories":[{"type":"chat","models":[{"name":"sn-kimi-k3-1-pro"},{"name":"sn-paid-only"}]}]}}`
	completion := `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	p.api = newAPIClient("https://www.xiaohuanxiong.com", 5*time.Second)
	type chatCall struct {
		headers http.Header
		body    map[string]any
	}
	var mu sync.Mutex
	var calls []chatCall
	p.api.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/web/llm/v2/model_catalog" {
			if r.Header.Get("Authorization") == "Bearer tok-2" {
				return jsonHTTPResponse(200, freeCat), nil
			}
			return jsonHTTPResponse(200, paidCat), nil
		}
		if r.URL.Path == "/api/web/llm/v2/chat/completions" {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			calls = append(calls, chatCall{headers: r.Header.Clone(), body: body})
			mu.Unlock()
			return jsonHTTPResponse(200, completion), nil
		}
		return jsonHTTPResponse(200, `{"code":0,"data":{}}`), nil
	})
	if err := p.store.saveAccount(ctx, &Account{AccountID: "u1", AccessToken: "tok-1", OfficeIdentity: "org-secret"}); err != nil {
		t.Fatal(err)
	}
	if err := p.store.saveAccount(ctx, &Account{AccountID: "u2", AccessToken: "tok-2"}); err != nil {
		t.Fatal(err)
	}
	send := func(accountID, modelName, conv string, msgs []model.Message) chatCall {
		t.Helper()
		stream, err := p.OpenChat(ctx, &model.ChatRequest{
			Model: modelName, MaxTokens: 999999, ReasoningEffort: "high", ConversationID: conv, Messages: msgs,
		}, &model.AccountRef{ID: accountID})
		if err != nil {
			t.Fatalf("OpenChat(%s) failed: %v", modelName, err)
		}
		_ = stream.Close()
		mu.Lock()
		defer mu.Unlock()
		return calls[len(calls)-1]
	}
	userMsg := func(s string) model.Message {
		return model.Message{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: s}}}
	}
	c1 := send("u1", "sn-kimi-k3-1-pro", "conv-1", []model.Message{userMsg("hello")})
	if c1.body["model"] != "sn-kimi-k3-1-pro-p" || intFromAny(c1.body["max_tokens"]) != 50000 || c1.body["raccoon_thinking_level"] != "level_4" {
		t.Fatalf("model/cap/thinking mismatch: %+v", c1.body)
	}
	h := c1.headers
	sid := h.Get("X-RACCOON-Session-ID")
	if sid != xhxSessionIDFor("u1", "conv-1") || h.Get("X-RACCOON-Turn-ID") != sid+"-turn-1" || h.Get("X-RACCOON-Call-Kind") != "session_turn" {
		t.Fatalf("session/turn headers mismatch: %v", h)
	}
	if h.Get("User-Agent") != "AsyncOpenAI/Python 2.8.0" || h.Get("X-Stainless-Runtime-Version") != "3.12.13" || h.Get("x-stainless-read-timeout") != "1200.0" {
		t.Fatalf("SDK headers mismatch: %v", h)
	}
	if h.Get("x-client-name") != "@raccoon/office-desktop" || h.Get("x-client-version") != "v1.3.0" || h.Get("x-client-platform") != "desktop-windows-x64" || h.Get("x-client-channel") != "official" || h.Get("x-client-os-version") == "" {
		t.Fatalf("client identity headers mismatch: %v", h)
	}
	if h.Get("X-RACCOON-Title") != "" || h.Get("X-Org-Code") != "" || h.Get("X-Client-Page") != "" || h.Get("X-Client-Device-ID") != "" {
		t.Fatalf("chat must not carry title/org/renderer page/device headers: %v", h)
	}
	c2 := send("u1", "sn-kimi-k3-1-pro", "conv-1", []model.Message{
		userMsg("hello"),
		{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "tool"}}},
		{Role: model.RoleTool, ToolCallID: "call_1", Content: []model.ContentPart{{Type: "text", Text: "ok"}}},
	})
	if c2.headers.Get("X-RACCOON-Turn-ID") != sid+"-turn-1" || c2.headers.Get("X-RACCOON-Session-ID") != sid {
		t.Fatalf("tool steps in same user turn must reuse session/turn: %v", c2.headers)
	}
	c3 := send("u1", "sn-kimi-k3-1-pro", "conv-1", []model.Message{userMsg("hello"), {Role: model.RoleAssistant}, userMsg("second")})
	if c3.headers.Get("X-RACCOON-Turn-ID") != sid+"-turn-2" || c3.headers.Get("X-RACCOON-Session-ID") != sid {
		t.Fatalf("next user message should advance turn suffix: %v", c3.headers)
	}
	fa := send("u1", "sn-glm-5-3", "", []model.Message{userMsg("first prompt")})
	fb := send("u1", "sn-glm-5-3", "", []model.Message{userMsg("first prompt"), userMsg("next")})
	fsid := fa.headers.Get("X-RACCOON-Session-ID")
	parts := strings.Split(fsid, "-")
	if len(fsid) != 36 || len(parts) != 5 || parts[2][0] != '4' || fb.headers.Get("X-RACCOON-Session-ID") != fsid {
		t.Fatalf("fallback session must be stable UUIDv4: %q / %q", fsid, fb.headers.Get("X-RACCOON-Session-ID"))
	}
	mu.Lock()
	before := len(calls)
	mu.Unlock()
	_, err := p.OpenChat(ctx, &model.ChatRequest{Model: "sn-paid-only", Messages: []model.Message{userMsg("hi")}}, &model.AccountRef{ID: "u1"})
	apiErr, ok := err.(*model.APIError)
	if !ok || apiErr.Status != http.StatusNotFound || apiErr.Code != "xhx_model_unserved" || apiErr.AccountFault == nil || *apiErr.AccountFault {
		t.Fatalf("unserved model must fail locally without account fault: %T %v", err, err)
	}
	mu.Lock()
	after := len(calls)
	mu.Unlock()
	if after != before {
		t.Fatalf("unserved model must not reach upstream chat: before=%d after=%d", before, after)
	}
	free1 := send("u2", "sn-paid-only", "", []model.Message{userMsg("hi")})
	free2 := send("u2", "sn-kimi-k3-1-pro-p", "", []model.Message{userMsg("hi")})
	if free1.body["model"] != "sn-paid-only" || free2.body["model"] != "sn-kimi-k3-1-pro" {
		t.Fatalf("free account catalog mapping wrong: %v / %v", free1.body["model"], free2.body["model"])
	}
}

func TestQuietDefaultsMigrationAndRefresh401(t *testing.T) {
	db, cfg := adminTestStore(t)
	ctx := context.Background()
	legacy := `{"origin":"https://xiaohuanxiong.com","device_heartbeat":true,"runtime_heartbeat":true}`
	if err := db.SetSetting(ctx, configSettingKey, legacy); err != nil {
		t.Fatal(err)
	}
	got := loadConfig(ctx, db)
	if got.Origin != "https://www.xiaohuanxiong.com" || got.DeviceHeartbeat || got.RuntimeHeartbeat || got.V1FallbackOn200114 || !got.QuietDefaultsV2 {
		t.Fatalf("legacy config migration mismatch: %+v", got)
	}
	p := New(cfg, db).(*Provider)
	defer p.Close()
	if _, _, err := p.updateConfig(ctx, map[string]any{"device_heartbeat": true}); err != nil {
		t.Fatal(err)
	}
	after := loadConfig(ctx, db)
	if !after.DeviceHeartbeat || after.RuntimeHeartbeat || after.Origin != "https://www.xiaohuanxiong.com" {
		t.Fatalf("explicit post-migration heartbeat choice must persist: %+v", after)
	}
	p.api = newAPIClient("https://www.xiaohuanxiong.com", 5*time.Second)
	var mu sync.Mutex
	var refreshHeaders []http.Header
	p.api.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/web/auth/v1/refresh":
			mu.Lock()
			refreshHeaders = append(refreshHeaders, r.Header.Clone())
			mu.Unlock()
			return jsonHTTPResponse(401, `{"code":200001,"message":"invalid refresh token"}`), nil
		case "/api/web/llm/v2/chat/completions":
			return jsonHTTPResponse(401, `{"code":200003,"message":"token expired"}`), nil
		default:
			return jsonHTTPResponse(200, `{"code":0,"data":{"categories":[]}}`), nil
		}
	})
	if err := p.store.saveAccount(ctx, &Account{AccountID: "u-auth", AccessToken: "exp-tok", RefreshToken: "bad-ref", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	_, err := p.OpenChat(ctx, &model.ChatRequest{Model: "m1", Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}}}, &model.AccountRef{ID: "u-auth"})
	if err == nil {
		t.Fatal("401 chat with failing refresh should return error")
	}
	acc, _ := p.store.getAccount(ctx, "u-auth")
	if acc == nil || acc.Disabled {
		t.Fatalf("401 + refresh 401 must not permanently disable account: %+v", acc)
	}
	if _, rerr := p.renewAccount(ctx, "u-auth", false); rerr == nil {
		t.Fatal("expected renewAccount error")
	}
	acc2, _ := p.store.getAccount(ctx, "u-auth")
	if acc2 == nil || acc2.Disabled {
		t.Fatal("renewAccount 401 must not disable account")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(refreshHeaders) == 0 {
		t.Fatal("expected refresh attempts")
	}
	for _, rh := range refreshHeaders {
		if rh.Get("Authorization") != "" || rh.Get("Origin") != "" || rh.Get("X-Client-Name") != "" || rh.Get("Content-Type") != "application/json" {
			t.Fatalf("refresh must only send JSON headers: %v", rh)
		}
	}
}

func TestCheckinOneAccountDoesNotFakeActivityTurns(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	defer p.Close()
	ctx := context.Background()
	p.api = newAPIClient("https://www.xiaohuanxiong.com", 5*time.Second)
	var mu sync.Mutex
	var paths []string
	p.api.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/api/web/office/v3/setting_info":
			return jsonHTTPResponse(200, `{"code":0,"data":{"daily_point_claim":{"enabled":true,"status":"claimable","points":300}}}`), nil
		case "/api/web/desktop/v1/login/points/grant":
			return jsonHTTPResponse(200, `{"code":0,"data":{"granted":false}}`), nil
		default:
			return jsonHTTPResponse(200, `{"code":0,"data":{}}`), nil
		}
	})
	acc := &Account{AccountID: "u-ck", AccessToken: "tok-ck"}
	if err := p.store.saveAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	_, outcome, _ := p.checkinOneAccount(ctx, acc)
	if outcome != "pending" {
		t.Fatalf("claimable credits without captcha should stay pending, got %q", outcome)
	}
	mu.Lock()
	defer mu.Unlock()
	var sawSetting, sawGrant bool
	for _, pth := range paths {
		if pth == "/api/web/office/v3/setting_info" {
			sawSetting = true
		}
		if pth == "/api/web/desktop/v1/login/points/grant" {
			sawGrant = true
		}
		if strings.Contains(pth, "activity_cases") || strings.Contains(pth, "community") || strings.Contains(pth, "daily-claim") {
			t.Fatalf("checkin must not call activity/consent/daily-claim endpoints: %s", pth)
		}
	}
	if !sawSetting || !sawGrant {
		t.Fatalf("expected setting_info and desktop login grant calls: %v", paths)
	}
}
