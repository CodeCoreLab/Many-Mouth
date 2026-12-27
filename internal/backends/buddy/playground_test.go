package buddy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
)

// playgroundCall 发起一次测试台请求并解析返回的流式事件。
func playgroundCall(t *testing.T, h http.Handler, body string) (int, []map[string]any, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/playground/chat", strings.NewReader(body)))
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") {
		return rec.Code, nil, rec.Body.String()
	}
	events := []map[string]any{}
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		event := map[string]any{}
		if json.Unmarshal([]byte(payload), &event) == nil {
			events = append(events, event)
		}
	}
	return rec.Code, events, rec.Body.String()
}

func playgroundText(events []map[string]any) string {
	text := ""
	for _, event := range events {
		if event["type"] == "text" {
			text += event["text"].(string)
		}
	}
	return text
}

func TestPlaygroundChat(t *testing.T) {
	srv, requests := newNativeUpstream(t, nil)
	p, db, deps := newAuthTestProvider(t, srv.URL)
	seedAccount(t, p, "u-pg", srv.URL)
	h := p.AdminHandler(deps)

	// 模型名带 buddy- 前缀，发给上游时去掉。
	code, events, raw := playgroundCall(t, h,
		`{"model":"buddy-deepseek-v4.1-flash","message":"请只回复 OK。","account_id":"u-pg","stream":true}`)
	if code != http.StatusOK {
		t.Fatalf("status=%d body=%s", code, raw)
	}
	if text := playgroundText(events); text != "Hi!" {
		t.Fatalf("unexpected text events: %q (%s)", text, raw)
	}
	var result map[string]any
	for _, event := range events {
		if event["type"] == "result" {
			result = event["result"].(map[string]any)
		}
	}
	if result == nil || result["content"] != "Hi!" || !strings.Contains(raw, "data: [DONE]") {
		t.Fatalf("missing result or done marker: %s", raw)
	}
	// 令牌在续期窗口内时接口会先换票再对话，这里只看对话请求本身。
	var chats []nativeRequest
	for _, req := range requests() {
		if req.Path == nativeChatPath {
			chats = append(chats, req)
		}
	}
	if len(chats) != 1 || !strings.Contains(chats[0].Body, `"model":"deepseek-v4.1-flash"`) ||
		strings.Contains(chats[0].Body, "buddy-") || !strings.Contains(chats[0].Body, "请只回复 OK。") {
		t.Fatalf("unexpected upstream chat body: %+v", chats)
	}

	// 1M 上下文：模型的上下文长度达到 100 万才发起测试，否则直接说明原因。
	if code, _, raw := playgroundCall(t, h,
		`{"model":"buddy-deepseek-v4.1-flash","message":"请只回复 OK。","account_id":"u-pg","one_m":true}`); code != http.StatusOK {
		t.Fatalf("1M test on a 1M model should run, got %d %s", code, raw)
	}
	if code, _, raw := playgroundCall(t, h,
		`{"model":"buddy-fast-model","message":"请只回复 OK。","account_id":"u-pg","one_m":true}`); code != http.StatusBadRequest || !strings.Contains(raw, "不支持 1M") {
		t.Fatalf("1M test on a 300K model should explain the limit, got %d %s", code, raw)
	}
	if code, _, _ := playgroundCall(t, h,
		`{"model":"buddy-deepseek-v4.1-flash","message":"hi","account_id":"u-missing"}`); code != http.StatusNotFound {
		t.Fatalf("missing account should be 404, got %d", code)
	}

	// 三端一致：测试台只做探测，不写入用量明细。
	var rows int
	if err := db.Read().QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM usage_events WHERE provider = 'buddy' AND account_id = 'u-pg' AND transport = 'playground'",
	).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("playground usage rows=%d err=%v, want 0", rows, err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage/history?range=7d", nil))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"requests":2`) {
		t.Fatalf("GET /usage/history status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestPlaygroundToolProbe(t *testing.T) {
	srv, requests := newNativeUpstream(t, func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w,
			`data: {"id":"cmb-2","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_current_time","arguments":""}}]},"finish_reason":""}],"usage":null}`+"\n\n"+
				`data: {"id":"cmb-2","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":null}`+"\n\n"+
				"data: [DONE]\n\n")
		return true
	})
	p, _, deps := newAuthTestProvider(t, srv.URL)
	seedAccount(t, p, "u-pg", srv.URL)
	h := p.AdminHandler(deps)

	code, events, raw := playgroundCall(t, h,
		`{"model":"buddy-deepseek-v4.1-flash","message":"请调用 get_current_time 工具。","account_id":"u-pg","probe":true}`)
	if code != http.StatusOK {
		t.Fatalf("status=%d body=%s", code, raw)
	}
	calls, finish := 0, ""
	lastArgs := ""
	var result map[string]any
	for _, event := range events {
		switch event["type"] {
		case "tool_call":
			calls++
			// 参数随分片累积，前几条事件里可能还是空的。
			lastArgs = event["arguments"].(string)
			if event["name"] != "get_current_time" {
				t.Fatalf("unexpected tool_call event: %v", event)
			}
		case "finish":
			finish = event["reason"].(string)
		case "result":
			result = event["result"].(map[string]any)
		}
	}
	if calls == 0 || lastArgs != "{}" || finish != "tool_calls" {
		t.Fatalf("want a complete tool call and a tool_calls finish, got calls=%d args=%q finish=%q: %s", calls, lastArgs, finish, raw)
	}
	if toolCalls := result["tool_calls"].([]any); len(toolCalls) != 1 {
		t.Fatalf("unexpected result tool_calls: %v", toolCalls)
	}
	// 工具测试请求里带上无参测试工具的定义。
	for _, req := range requests() {
		if req.Path == nativeChatPath && !strings.Contains(req.Body, `"get_current_time"`) {
			t.Fatalf("upstream body should define the test tool: %s", req.Body)
		}
	}
}

func TestPlaygroundUpstreamError(t *testing.T) {
	srv, _ := newNativeUpstream(t, func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"code":11101,"msg":"Non-stream chat request is currently not supported"}`)
		return true
	})
	p, _, deps := newAuthTestProvider(t, srv.URL)
	seedAccount(t, p, "u-pg", srv.URL)

	code, _, raw := playgroundCall(t, p.AdminHandler(deps),
		`{"model":"buddy-deepseek-v4.1-flash","message":"hi","account_id":"u-pg"}`)
	if code != http.StatusBadRequest || !strings.Contains(raw, "Non-stream") {
		t.Fatalf("upstream error should be returned before streaming, got %d %s", code, raw)
	}
}

// TestPlaygroundRefusesUnusableAccounts 断言待确认、已停用或已关闭模型请求的账号不能发起测试，
// 请求不会到达上游；冷却中的账号仍可测试，测试台正是用来确认这类账号的真实状态。
func TestPlaygroundRefusesUnusableAccounts(t *testing.T) {
	srv, requests := newNativeUpstream(t, nil)
	p, _, deps := newAuthTestProvider(t, srv.URL)
	ctx := context.Background()
	for _, id := range []string{"u-disabled", "u-model", "u-cool"} {
		seedAccount(t, p, id, srv.URL)
	}
	pending := account.PendingAccountID("RT-pending")
	if err := p.accounts.Upsert(ctx, account.Record{
		ID: pending, Label: "待确认账号", Domain: "www.workbuddy.cn", Status: account.StatusActive, ModelRequestsEnabled: true,
	}); err != nil {
		t.Fatalf("upsert pending: %v", err)
	}
	if err := p.accounts.SetEnabled(ctx, "u-disabled", true); err != nil {
		t.Fatalf("disable account: %v", err)
	}
	if err := p.accounts.SetModelRequests(ctx, "u-model", false); err != nil {
		t.Fatalf("disable model requests: %v", err)
	}
	if err := p.accounts.SetStatus(ctx, "u-cool", account.StatusCooldown, "rate limited", time.Now().Unix()+600); err != nil {
		t.Fatalf("cool down account: %v", err)
	}
	h := p.AdminHandler(deps)
	cases := []struct {
		name   string
		id     string
		reason string
	}{
		{"pending", pending, "确认身份"},
		{"disabled", "u-disabled", "已停用"},
		{"model_requests_off", "u-model", "模型请求"},
	}
	for _, tc := range cases {
		body := `{"model":"buddy-deepseek-v4.1-flash","message":"hi","account_id":"` + tc.id + `"}`
		code, _, raw := playgroundCall(t, h, body)
		if code != http.StatusBadRequest || !strings.Contains(raw, tc.reason) {
			t.Fatalf("%s: want 400 explaining the account cannot be tested, got %d %s", tc.name, code, raw)
		}
		// 1M 与工具测试走同一条入口，同样被拦截。
		code, _, raw = playgroundCall(t, h, `{"model":"buddy-deepseek-v4.1-flash","message":"hi","account_id":"`+tc.id+`","one_m":true,"probe":true}`)
		if code != http.StatusBadRequest || !strings.Contains(raw, tc.reason) {
			t.Fatalf("%s (1M probe): want the same refusal, got %d %s", tc.name, code, raw)
		}
	}
	if seen := requests(); len(seen) != 0 {
		t.Fatalf("a refused test must not reach upstream, got %+v", seen)
	}

	code, events, raw := playgroundCall(t, h,
		`{"model":"buddy-deepseek-v4.1-flash","message":"请只回复 OK。","account_id":"u-cool"}`)
	if code != http.StatusOK || playgroundText(events) != "Hi!" {
		t.Fatalf("a cooling account must still be testable, got %d %s", code, raw)
	}
}
