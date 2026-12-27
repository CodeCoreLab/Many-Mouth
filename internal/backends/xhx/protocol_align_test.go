package xhx

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/egress"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestEgressErrorChainAndConfigRewrap(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	if _, ok := p.api.http.Transport.(*egress.Router); !ok {
		t.Fatalf("New should wrap transport with egress router, got %T", p.api.http.Transport)
	}
	if _, _, err := p.updateConfig(context.Background(), map[string]any{"origin": "https://xiaohuanxiong.com"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.api.http.Transport.(*egress.Router); !ok {
		t.Fatalf("updateConfig should re-wrap transport with egress router, got %T", p.api.http.Transport)
	}
	base := &egress.UnavailableError{Profile: "p1", Reason: "disabled"}
	if isRetryableError(base) {
		t.Fatal("egress unavailable error must not be retryable")
	}
	mapped := p.toModelError(base)
	if mapped == nil || !egress.IsUnavailable(mapped) {
		t.Fatalf("toModelError should preserve egress error chain: %v", mapped)
	}

	ctx := context.Background()
	if err := p.store.saveAccount(ctx, &Account{AccountID: "u-egress", AccessToken: "tok-egress"}); err != nil {
		t.Fatal(err)
	}
	p.api = newAPIClient("https://xiaohuanxiong.com", 5*time.Second)
	p.api.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, &egress.UnavailableError{Profile: "p1", Reason: "disabled"}
	})
	_, err := p.OpenChat(ctx, &model.ChatRequest{
		Model:    "m1",
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
	}, &model.AccountRef{ID: "u-egress"})
	if err == nil || !egress.IsUnavailable(err) {
		t.Fatalf("OpenChat should return egress.UnavailableError directly, got %v", err)
	}
}

func TestMessageTransformReasoningPlaceholderAndTools(t *testing.T) {
	p := New(nil, nil).(*Provider)
	p.api = newAPIClient("https://xiaohuanxiong.com", 5*time.Second)
	msgs := []model.Message{
		{Role: model.RoleUser, Name: "alice", Content: []model.ContentPart{{Type: "text", Text: "hi"}}},
		{Role: model.RoleAssistant, Name: "bot", Reasoning: "think"},
		{Role: model.RoleAssistant},
		{Role: model.RoleAssistant, Reasoning: "r2"},
		{Role: model.RoleTool, ToolCallID: "call_1", Content: []model.ContentPart{{Type: "text", Text: "ok"}}},
		{Role: model.Role("unknown"), Content: []model.ContentPart{{Type: "text", Text: "skip"}}},
	}
	out := p.buildXhxMessages("gpt-4o", msgs)
	if len(out) != 5 {
		t.Fatalf("unknown role should be skipped, got %d messages: %+v", len(out), out)
	}
	if _, ok := out[0]["name"]; ok {
		t.Fatalf("message name should not be sent: %+v", out[0])
	}
	if _, ok := out[0]["tool_call_id"]; ok {
		t.Fatalf("only tool messages may carry tool_call_id: %+v", out[0])
	}
	details, ok := out[1]["reasoning_details"].([]map[string]any)
	if !ok || len(details) != 1 || details[0]["type"] != "text" || details[0]["text"] != "think" {
		t.Fatalf("non-replay thinking should use reasoning_details: %+v", out[1])
	}
	if _, ok := out[1]["reasoning_content"]; ok {
		t.Fatalf("non-replay model should not send reasoning_content: %+v", out[1])
	}
	if out[1]["content"] != "" {
		t.Fatalf("assistant with thinking should keep empty content: %+v", out[1])
	}
	if out[2]["content"] != emptyAssistantPlaceholder {
		t.Fatalf("empty assistant should get placeholder, got %+v", out[2]["content"])
	}
	if out[3]["content"] != "" {
		t.Fatalf("assistant with thinking must not get placeholder: %+v", out[3])
	}
	if out[4]["role"] != "tool" || out[4]["tool_call_id"] != "call_1" {
		t.Fatalf("tool message mismatch: %+v", out[4])
	}

	replay := p.buildXhxMessages("sn-glm-5-3-flash", msgs)
	if replay[1]["reasoning_content"] != "think" {
		t.Fatalf("replay model should use reasoning_content: %+v", replay[1])
	}
	if _, ok := replay[1]["reasoning_details"]; ok {
		t.Fatalf("replay model should not send reasoning_details: %+v", replay[1])
	}

	strict := true
	body := p.buildChatBody(&model.ChatRequest{
		Model: "m1",
		Tools: []model.Tool{
			{Type: "function", Function: model.ToolFunctionDefinition{
				Name: "f", Description: "d", Strict: &strict,
				Extra:      map[string]json.RawMessage{"x-custom": json.RawMessage(`"v"`)},
				Parameters: json.RawMessage(`{"type":"object"}`),
			}},
			{Type: "function", Function: model.ToolFunctionDefinition{Name: "empty"}},
		},
	}, "m1", nil)
	tools, _ := body["tools"].([]map[string]any)
	if len(tools) != 2 {
		t.Fatalf("tools = %+v", body["tools"])
	}
	fn0, _ := tools[0]["function"].(map[string]any)
	if fn0["strict"] != true || fn0["x-custom"] != "v" {
		t.Fatalf("tool strict/extra not preserved: %+v", fn0)
	}
	params0, _ := fn0["parameters"].(map[string]any)
	if _, ok := params0["properties"]; !ok {
		t.Fatalf("object schema should get properties default: %+v", params0)
	}
	fn1, _ := tools[1]["function"].(map[string]any)
	params1, _ := fn1["parameters"].(map[string]any)
	if params1["type"] != "object" {
		t.Fatalf("empty tool parameters should default to object schema: %+v", params1)
	}
	if props, ok := params1["properties"].(map[string]any); !ok || len(props) != 0 {
		t.Fatalf("empty tool parameters should include empty properties: %+v", params1)
	}
}

func TestErrorCodeParsingAndClassification(t *testing.T) {
	p := New(nil, nil).(*Provider)
	cases := []struct {
		status   int
		raw      string
		code     string
		kind     string
		wantCode int
		penalize bool
	}{
		{403, `{"error":{"code":200114,"message":"当前请求无权访问模型服务","type":"invalid_request_error"}}`, "200114", "模型服务无权限", 403, false},
		{429, `{"error":{"code":200108,"message":"系统检测到当前账号存在异常调用"}}`, "200108", "受限", 429, true},
		{429, `{"error":{"code":"user_model_rate_limited","message":"您的模型请求频率超限，请稍后重试"}}`, "user_model_rate_limited", "请求速率超限", 429, false},
		{400, `{"code":200822,"message":"refresh_conflict"}`, "200822", "刷新令牌冲突", 400, false},
		{400, `{"error":{"code":2013,"message":"invalid parameter"}}`, "2013", "请求参数错误", 400, false},
		{403, `{"code":81011,"message":"content blocked"}`, "81011", "内容审核", 403, false},
		{403, `{"error":{"code":100041,"message":"moderation"}}`, "100041", "内容审核", 403, false},
		{400, `{"code":1026,"message":"COMMON_SENSITIVE_WORDS"}`, "1026", "内容审核", 403, false},
		{400, `{"error":{"code":1000204,"message":"already_claimed"}}`, "1000204", "今日已领取", 400, false},
		{400, `{"error":{"code":"1000202","message":"component unavailable"}}`, "1000202", "每日领取不可用", 400, false},
		{400, `{"code":1000007,"message":"积分余额不足，请充值后重试"}`, "1000007", "积分不足", 429, true},
	}
	for _, tc := range cases {
		err := decodeOpenAIError(tc.status, []byte(tc.raw), "/chat/completions")
		var ae *apiError
		if !errors.As(err, &ae) {
			t.Fatalf("decodeOpenAIError should return *apiError, got %T", err)
		}
		if ae.Code != tc.code {
			t.Fatalf("code = %q, want %q (raw=%s)", ae.Code, tc.code, tc.raw)
		}
		rule := classifyError(err)
		if rule.Kind != tc.kind || rule.Penalize != tc.penalize {
			t.Fatalf("code %s rule = %+v, want kind=%q penalize=%v", tc.code, rule, tc.kind, tc.penalize)
		}
		mapped := p.toModelError(err)
		if mapped.Status != tc.wantCode {
			t.Fatalf("code %s status = %d, want %d", tc.code, mapped.Status, tc.wantCode)
		}
	}

	sseErr := decodeSSEFrameError(map[string]any{"error": map[string]any{"code": float64(200114), "message": "当前请求无权访问模型服务"}})
	if sseErr == nil || sseErr.Code != "200114" || sseErr.Status != http.StatusForbidden {
		t.Fatalf("SSE error.frame 200114 = %+v", sseErr)
	}
	topErr := decodeSSEFrameError(map[string]any{"code": float64(200113), "message": "短时间内使用量较高"})
	if topErr == nil || topErr.Code != "200113" || topErr.Status != http.StatusTooManyRequests {
		t.Fatalf("SSE top-level 200113 = %+v", topErr)
	}
	if normal := decodeSSEFrameError(map[string]any{"code": float64(0), "choices": []any{}}); normal != nil {
		t.Fatalf("normal frame should not be error: %+v", normal)
	}

	stream := &xhxStream{toolCalls: map[int]*model.ToolCallDelta{}}
	stream.handleFrame(map[string]any{"error": map[string]any{"code": float64(200114), "message": "当前请求无权访问模型服务"}})
	if len(stream.pending) != 1 || stream.pending[0].Type != model.EventError || stream.pending[0].Err == nil || stream.pending[0].Err.Code != "200114" || stream.pending[0].Err.Status != http.StatusForbidden {
		t.Fatalf("handleFrame error event mismatch: %+v", stream.pending)
	}

	c := newAPIClient("https://xiaohuanxiong.com", 5*time.Second)
	c.http = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonHTTPResponse(200, `{"error":{"code":200114,"message":"当前请求无权访问模型服务"}}`), nil
	})}
	_, err := c.requestJSON(context.Background(), http.MethodGet, "/api/test", nil, "tok", nil, nil)
	var ae *apiError
	if !errors.As(err, &ae) || ae.Code != "200114" || !strings.Contains(ae.Message, "无权访问") {
		t.Fatalf("requestJSON should parse error.code, got %v", err)
	}
}

func TestCooldownPersistenceAndRateLimit(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	ctx := context.Background()
	if err := p.store.saveAccount(ctx, &Account{AccountID: "u-cool", AccessToken: "tok"}); err != nil {
		t.Fatal(err)
	}
	p.ReportFailure("u-cool", &apiError{Status: http.StatusTooManyRequests, Code: "200109", Message: "异常调用"})
	now := float64(time.Now().Unix())
	st := p.statFor("u-cool")
	if !st.hard || st.cooldownLeft(now) < 2*3600 {
		t.Fatalf("200109 should hard cooldown ~3h: %+v", st)
	}
	p2 := New(cfg, db).(*Provider)
	st2 := p2.statFor("u-cool")
	if !st2.hard || st2.cooldownLeft(float64(time.Now().Unix())) < 2*3600 {
		t.Fatalf("cooldown should be restored after restart: %+v", st2)
	}
	p2.markSuccess("u-cool", nil)
	p3 := New(cfg, db).(*Provider)
	if p3.statFor("u-cool").cooling(float64(time.Now().Unix())) {
		t.Fatal("persisted cooldown should be cleared after success")
	}

	p3.mu.Lock()
	p3.conf.AccountRequestsPerHour = 2
	p3.mu.Unlock()
	for i := 0; i < 2; i++ {
		if !p3.allowAccountRequest("u-rate") {
			t.Fatalf("request #%d should be allowed", i+1)
		}
	}
	if p3.allowAccountRequest("u-rate") {
		t.Fatal("third request within one hour should be rate limited")
	}
	if !p3.allowAccountRequest("u-other") {
		t.Fatal("rate limit must be per account")
	}
}

func TestStreamFrameAndInterruptedEOF(t *testing.T) {
	withDone := &chatSSEStream{scan: bufio.NewScanner(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"))}
	if _, err := withDone.Next(); err != nil {
		t.Fatal(err)
	}
	if _, err := withDone.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("[DONE] should return io.EOF, got %v", err)
	}
	withoutDone := &chatSSEStream{scan: bufio.NewScanner(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))}
	if _, err := withoutDone.Next(); err != nil {
		t.Fatal(err)
	}
	if _, err := withoutDone.Next(); !errors.Is(err, errStreamInterrupted) {
		t.Fatalf("missing [DONE] should return errStreamInterrupted, got %v", err)
	}

	partial := newXhxStream(nil, "", "m1", "", &chatSSEStream{scan: bufio.NewScanner(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))})
	var sawText, sawErr bool
	for {
		ev, err := partial.Next(context.Background())
		if err != nil {
			break
		}
		switch ev.Type {
		case model.EventTextDelta:
			sawText = true
		case model.EventError:
			if ev.Err != nil && ev.Err.Code == "stream_interrupted" && ev.Err.Status == http.StatusBadGateway {
				sawErr = true
			}
		}
	}
	if !sawText || !sawErr {
		t.Fatalf("partial interrupted stream should emit text then stream_interrupted error: text=%v err=%v", sawText, sawErr)
	}

	empty := newXhxStream(nil, "", "m1", "", &chatSSEStream{scan: bufio.NewScanner(strings.NewReader("data: {\"choices\":[]}\n\n"))})
	_, err := empty.Next(context.Background())
	var ae *apiError
	if !errors.As(err, &ae) || ae.Code != "stream_interrupted" || ae.Status != http.StatusBadGateway {
		t.Fatalf("interrupted stream before output should return stream_interrupted, got %v", err)
	}
}

func TestClaimGrantsAndLogoutUseEmptyBody(t *testing.T) {
	var bodies []string
	var headers []http.Header
	c := newAPIClient("https://xiaohuanxiong.com", 5*time.Second)
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var raw []byte
		if r.Body != nil {
			raw, _ = io.ReadAll(r.Body)
		}
		bodies = append(bodies, string(raw))
		headers = append(headers, r.Header.Clone())
		return jsonHTTPResponse(200, `{"code":0,"data":{"granted":false,"revoked":true}}`), nil
	})}
	ctx := context.Background()
	if _, err := c.claimGrants(ctx, "tok", false, "personal"); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 1 || bodies[0] != "" {
		t.Fatalf("claimGrants desktop body = %q, want 0-byte", bodies[0])
	}
	h := headers[0]
	if h.Get("X-Client-Name") != runtimeClientName || h.Get("X-Client-Page") != rendererClientPage || h.Get("X-Client-Version") != "v1.3.7" || h.Get("X-Raccoon-Language") != "" {
		t.Fatalf("claimGrants headers = %v", h)
	}
	if h.Get("User-Agent") != desktopBrowserUA || h.Get("Origin") != "raccoon-desktop://shell" || h.Get("Accept-Language") != "zh-CN" {
		t.Fatalf("renderer/browser headers = %v", h)
	}
	if err := c.Logout(ctx, "legacy-tok"); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 2 || bodies[1] != "" {
		t.Fatalf("legacy logout body = %q, want 0-byte", bodies[1])
	}
}

func TestMaxTokensFallbackRequiresExactError(t *testing.T) {
	c := newAPIClient("https://xiaohuanxiong.com", 5*time.Second)
	calls := 0
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		_, _ = io.ReadAll(r.Body)
		return jsonHTTPResponse(400, `{"error":{"code":"invalid_request_error","message":"use max_completion_tokens instead"}}`), nil
	})}
	_, err := c.chat(context.Background(), "tok", map[string]any{
		"model": "deepseek-v4.1-flash", "messages": []any{}, "max_tokens": 32,
	}, "s1", "t1", "title", "personal", "")
	if err == nil {
		t.Fatal("expected 400 error")
	}
	if calls != 1 {
		t.Fatalf("loose 400 must not trigger fallback, calls=%d", calls)
	}
	var ae *apiError
	if !errors.As(err, &ae) || ae.Code != "invalid_request_error" {
		t.Fatalf("unexpected error: %v", err)
	}
}
