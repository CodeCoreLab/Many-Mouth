package xhx

import (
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

	"github.com/many-mouth/many-mouth/internal/core/model"
)

const v1CompletionBody = `{"id":"v1-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","reasoning_content":"v1想","content":"v1 ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`

const deniedBody = `{"error":{"code":200114,"message":"当前请求无权访问模型服务","type":"invalid_request_error"}}`

type fallbackUpstream struct {
	mu         sync.Mutex
	v2Calls    int
	v1Calls    int
	v2Bodies   []map[string]any
	v1Bodies   []map[string]any
	v1Auth     []string
	v1Accept   []string
	unexpected []string
}

func (u *fallbackUpstream) recordV2(body map[string]any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.v2Calls++
	u.v2Bodies = append(u.v2Bodies, body)
}

func (u *fallbackUpstream) recordV1(body map[string]any, auth, accept string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.v1Calls++
	u.v1Bodies = append(u.v1Bodies, body)
	u.v1Auth = append(u.v1Auth, auth)
	u.v1Accept = append(u.v1Accept, accept)
}

func (u *fallbackUpstream) recordUnexpected(path string) {
	// New() 会异步触发模型目录刷新，与本用例无关，不计入意外请求。
	if path == "/api/web/llm/v2/model_catalog" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.unexpected = append(u.unexpected, path)
}

func (u *fallbackUpstream) counts() (v2, v1 int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.v2Calls, u.v1Calls
}

func (u *fallbackUpstream) lastV2Body(t *testing.T) map[string]any {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.v2Bodies) == 0 {
		t.Fatal("no v2 request captured")
	}
	return u.v2Bodies[len(u.v2Bodies)-1]
}

func (u *fallbackUpstream) lastV1Request(t *testing.T) (map[string]any, string, string) {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.v1Bodies) == 0 {
		t.Fatal("no v1 request captured")
	}
	i := len(u.v1Bodies) - 1
	return u.v1Bodies[i], u.v1Auth[i], u.v1Accept[i]
}

func (u *fallbackUpstream) unexpectedPaths() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.unexpected...)
}

func newFallbackTestProvider(t *testing.T, handler http.HandlerFunc) (*Provider, *model.AccountRef) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	t.Cleanup(p.Close)
	p.api = newAPIClient(srv.URL, 10*time.Second)
	// 打开重试以证明 200114 不会原地重试 v2。
	p.mu.Lock()
	p.conf.RequestRetries = 3
	p.conf.V1FallbackOn200114 = true
	p.mu.Unlock()
	ctx := context.Background()
	if err := p.store.saveAccount(ctx, &Account{AccountID: "u1", AccessToken: "tok-1"}); err != nil {
		t.Fatal(err)
	}
	ref, err := p.PickAccount(ctx, &model.ChatRequest{Model: "m1"}, model.PickPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	return p, ref
}

func drainChatEvents(ctx context.Context, stream model.ChatStream) (text, reasoning string, usage *model.Usage, finish string, gotErr error) {
	for {
		ev, err := stream.Next(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			gotErr = err
			return
		}
		switch ev.Type {
		case model.EventTextDelta:
			text += ev.Text
		case model.EventReasoningDelta:
			reasoning += ev.Reasoning
		case model.EventUsage:
			usage = ev.Usage
		case model.EventFinish:
			finish = ev.FinishReason
		case model.EventError:
			if ev.Err != nil {
				gotErr = ev.Err
			}
		}
	}
}

func countAccountEvents(t *testing.T, p *Provider, accountID, event string) int {
	t.Helper()
	events, _, _, err := p.store.accountEvents(context.Background(), accountID, "", 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, ev := range events {
		if ev["event"] == event {
			count++
		}
	}
	return count
}

func assertNotCooled(t *testing.T, p *Provider, accountID string) {
	t.Helper()
	now := float64(time.Now().UnixNano()) / 1e9
	st := p.statFor(accountID)
	if st.cooling(now) || st.hard || st.authFailed || st.failures != 0 {
		t.Fatalf("200114 must not cool/mark account: %+v", st)
	}
}

func TestModelServiceDeniedFallsBackToV1NonStreamAndMarksAccount(t *testing.T) {
	u := &fallbackUpstream{}
	handler := func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Method == http.MethodPost {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		switch r.URL.Path {
		case "/api/web/llm/v2/chat/completions":
			u.recordV2(body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(deniedBody))
		case "/api/web/llm/v1/chat/completions":
			u.recordV1(body, r.Header.Get("Authorization"), r.Header.Get("Accept"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(v1CompletionBody))
		default:
			u.recordUnexpected(r.URL.Path)
			http.NotFound(w, r)
		}
	}
	p, ref := newFallbackTestProvider(t, handler)
	ctx := context.Background()
	req := func(id string) *model.ChatRequest {
		return &model.ChatRequest{
			RequestID: id, Model: "m1", MaxTokens: 64, ReasoningEffort: "high",
			Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
		}
	}
	stream, err := p.OpenChat(ctx, req("req-1"), ref)
	if err != nil {
		t.Fatalf("OpenChat should fall back to v1: %v", err)
	}
	text, reasoning, usage, finish, gotErr := drainChatEvents(ctx, stream)
	_ = stream.Close()
	if gotErr != nil || text != "v1 ok" || reasoning != "v1想" || finish != "stop" || usage == nil || usage.TotalTokens != 7 {
		t.Fatalf("v1 fallback events mismatch: err=%v text=%q reasoning=%q finish=%q usage=%+v", gotErr, text, reasoning, finish, usage)
	}
	if v2, v1 := u.counts(); v2 != 1 || v1 != 1 {
		t.Fatalf("calls v2=%d v1=%d, want 1/1 (no v2 retry)", v2, v1)
	}
	if paths := u.unexpectedPaths(); len(paths) != 0 {
		t.Fatalf("unexpected upstream paths (e.g. token refresh): %v", paths)
	}
	v2Body := u.lastV2Body(t)
	if v2Body["raccoon_thinking_level"] != "level_4" {
		t.Fatalf("v2 body should keep raccoon_thinking_level: %+v", v2Body)
	}
	v1Body, auth, accept := u.lastV1Request(t)
	for _, forbidden := range []string{"stream", "stream_options", "raccoon_thinking_level"} {
		if _, ok := v1Body[forbidden]; ok {
			t.Fatalf("v1 body must not contain %q: %+v", forbidden, v1Body)
		}
	}
	if v1Body["model"] != "m1" || v1Body["max_tokens"] != float64(64) {
		t.Fatalf("v1 body model/max_tokens mismatch: %+v", v1Body)
	}
	if auth != "Bearer tok-1" || accept != "application/json" {
		t.Fatalf("v1 headers mismatch: auth=%q accept=%q", auth, accept)
	}
	assertNotCooled(t, p, "u1")
	if !p.v2Unavailable("u1") {
		t.Fatal("account should have short-lived v2-unavailable marker")
	}
	if n := countAccountEvents(t, p, "u1", "upstream_model_service_denied"); n != 1 {
		t.Fatalf("upstream_model_service_denied events=%d, want 1", n)
	}
	if n := countAccountEvents(t, p, "u1", "status_cooldown"); n != 0 {
		t.Fatalf("200114 must not record cooldown event, got %d", n)
	}

	// 标记期内第二次请求直接走 v1，不再撞 v2 403。
	stream2, err := p.OpenChat(ctx, req("req-2"), ref)
	if err != nil {
		t.Fatalf("second OpenChat should use v1 directly: %v", err)
	}
	text2, _, _, _, gotErr2 := drainChatEvents(ctx, stream2)
	_ = stream2.Close()
	if gotErr2 != nil || text2 != "v1 ok" {
		t.Fatalf("second v1 result mismatch: err=%v text=%q", gotErr2, text2)
	}
	if v2, v1 := u.counts(); v2 != 1 || v1 != 2 {
		t.Fatalf("marker window calls v2=%d v1=%d, want 1/2", v2, v1)
	}
	if n := countAccountEvents(t, p, "u1", "upstream_model_service_denied"); n != 1 {
		t.Fatalf("marker-window request should not duplicate event, got %d", n)
	}

	// 标记过期后重新尝试 v2。
	p.statsMu.Lock()
	p.stats["u1"].v2DeniedUntil = 0
	p.statsMu.Unlock()
	stream3, err := p.OpenChat(ctx, req("req-3"), ref)
	if err != nil {
		t.Fatalf("OpenChat after marker expiry: %v", err)
	}
	_, _, _, _, gotErr3 := drainChatEvents(ctx, stream3)
	_ = stream3.Close()
	if gotErr3 != nil {
		t.Fatalf("after marker expiry fallback failed: %v", gotErr3)
	}
	if v2, v1 := u.counts(); v2 != 2 || v1 != 3 {
		t.Fatalf("after marker expiry calls v2=%d v1=%d, want 2/3", v2, v1)
	}
	assertNotCooled(t, p, "u1")
}

func TestModelServiceDeniedFallsBackToV1ForStreamRequest(t *testing.T) {
	u := &fallbackUpstream{}
	handler := func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Method == http.MethodPost {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		switch r.URL.Path {
		case "/api/web/llm/v2/chat/completions":
			u.recordV2(body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(deniedBody))
		case "/api/web/llm/v1/chat/completions":
			u.recordV1(body, r.Header.Get("Authorization"), r.Header.Get("Accept"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(v1CompletionBody))
		default:
			u.recordUnexpected(r.URL.Path)
			http.NotFound(w, r)
		}
	}
	p, ref := newFallbackTestProvider(t, handler)
	ctx := context.Background()
	stream, err := p.OpenChat(ctx, &model.ChatRequest{
		RequestID: "req-stream", Model: "m1", MaxTokens: 32, Stream: true, ReasoningEffort: "high",
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
	}, ref)
	if err != nil {
		t.Fatalf("stream OpenChat should fall back to v1: %v", err)
	}
	text, reasoning, usage, finish, gotErr := drainChatEvents(ctx, stream)
	_ = stream.Close()
	if gotErr != nil || text != "v1 ok" || reasoning != "v1想" || finish != "stop" || usage == nil || usage.TotalTokens != 7 {
		t.Fatalf("stream fallback events mismatch: err=%v text=%q reasoning=%q finish=%q usage=%+v", gotErr, text, reasoning, finish, usage)
	}
	if v2, v1 := u.counts(); v2 != 1 || v1 != 1 {
		t.Fatalf("calls v2=%d v1=%d, want 1/1", v2, v1)
	}
	v2Body := u.lastV2Body(t)
	if v2Body["stream"] != true {
		t.Fatalf("v2 stream body should keep stream=true: %+v", v2Body)
	}
	v1Body, auth, accept := u.lastV1Request(t)
	if v1Body["stream"] != nil || v1Body["stream_options"] != nil || v1Body["raccoon_thinking_level"] != nil {
		t.Fatalf("v1 body must be non-stream without v2-only params: %+v", v1Body)
	}
	if auth != "Bearer tok-1" || accept != "application/json" {
		t.Fatalf("v1 headers mismatch: auth=%q accept=%q", auth, accept)
	}
	if paths := u.unexpectedPaths(); len(paths) != 0 {
		t.Fatalf("unexpected upstream paths: %v", paths)
	}
	assertNotCooled(t, p, "u1")
	if n := countAccountEvents(t, p, "u1", "upstream_model_service_denied"); n != 1 {
		t.Fatalf("upstream_model_service_denied events=%d, want 1", n)
	}
}

func TestModelServiceDeniedStreamFrameFallsBackToV1(t *testing.T) {
	u := &fallbackUpstream{}
	handler := func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Method == http.MethodPost {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		switch r.URL.Path {
		case "/api/web/llm/v2/chat/completions":
			u.recordV2(body)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + deniedBody + "\n\n"))
		case "/api/web/llm/v1/chat/completions":
			u.recordV1(body, r.Header.Get("Authorization"), r.Header.Get("Accept"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(v1CompletionBody))
		default:
			u.recordUnexpected(r.URL.Path)
			http.NotFound(w, r)
		}
	}
	p, ref := newFallbackTestProvider(t, handler)
	ctx := context.Background()
	stream, err := p.OpenChat(ctx, &model.ChatRequest{
		RequestID: "req-frame", Model: "m1", MaxTokens: 32, Stream: true,
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
	}, ref)
	if err != nil {
		t.Fatalf("OpenChat stream open failed: %v", err)
	}
	text, reasoning, usage, finish, gotErr := drainChatEvents(ctx, stream)
	_ = stream.Close()
	if gotErr != nil || text != "v1 ok" || reasoning != "v1想" || finish != "stop" || usage == nil || usage.TotalTokens != 7 {
		t.Fatalf("in-stream 200114 fallback mismatch: err=%v text=%q reasoning=%q finish=%q usage=%+v", gotErr, text, reasoning, finish, usage)
	}
	if v2, v1 := u.counts(); v2 != 1 || v1 != 1 {
		t.Fatalf("calls v2=%d v1=%d, want 1/1", v2, v1)
	}
	v1Body, _, _ := u.lastV1Request(t)
	if v1Body["stream"] != nil || v1Body["stream_options"] != nil {
		t.Fatalf("v1 body must be non-stream: %+v", v1Body)
	}
	if paths := u.unexpectedPaths(); len(paths) != 0 {
		t.Fatalf("unexpected upstream paths: %v", paths)
	}
	assertNotCooled(t, p, "u1")
	if n := countAccountEvents(t, p, "u1", "upstream_model_service_denied"); n != 1 {
		t.Fatalf("upstream_model_service_denied events=%d, want 1", n)
	}
}

func TestModelServiceDeniedV1FailureReturnsRawUpstreamError(t *testing.T) {
	const v1RawBody = `{"error":{"code":"v1_overloaded","message":"v1 上游原文：服务暂不可用","type":"server_error"}}`
	cases := []struct {
		name     string
		stream   bool
		frameErr bool
	}{
		{name: "non-stream 403", stream: false},
		{name: "stream http 403", stream: true},
		{name: "stream in-frame 200114", stream: true, frameErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := &fallbackUpstream{}
			handler := func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if r.Method == http.MethodPost {
					_ = json.NewDecoder(r.Body).Decode(&body)
				}
				switch r.URL.Path {
				case "/api/web/llm/v2/chat/completions":
					u.recordV2(body)
					if tc.frameErr {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = w.Write([]byte("data: " + deniedBody + "\n\n"))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(deniedBody))
				case "/api/web/llm/v1/chat/completions":
					u.recordV1(body, r.Header.Get("Authorization"), r.Header.Get("Accept"))
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(v1RawBody))
				default:
					u.recordUnexpected(r.URL.Path)
					http.NotFound(w, r)
				}
			}
			p, ref := newFallbackTestProvider(t, handler)
			ctx := context.Background()
			stream, err := p.OpenChat(ctx, &model.ChatRequest{
				RequestID: "req-fail", Model: "m1", MaxTokens: 32, Stream: tc.stream,
				Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
			}, ref)
			var apiErr *model.APIError
			if err == nil {
				_, _, _, _, err = drainChatEvents(ctx, stream)
				_ = stream.Close()
			}
			if !errors.As(err, &apiErr) || apiErr == nil {
				t.Fatalf("expected *model.APIError, got %T: %v", err, err)
			}
			if apiErr.Status != http.StatusServiceUnavailable {
				t.Fatalf("status=%d, want upstream 503 raw", apiErr.Status)
			}
			if apiErr.Code != "200114" {
				t.Fatalf("code=%q, want preserved 200114", apiErr.Code)
			}
			if !strings.Contains(apiErr.Message, "当前请求无权访问模型服务") || !strings.Contains(apiErr.Message, "v1 上游原文：服务暂不可用") {
				t.Fatalf("message should keep 200114 original and v1 raw text, got %q", apiErr.Message)
			}
			if apiErr.AccountFault == nil || *apiErr.AccountFault {
				t.Fatalf("fallback failure must not be account fault: %+v", apiErr.AccountFault)
			}
			if v2, v1 := u.counts(); v2 != 1 || v1 != 1 {
				t.Fatalf("calls v2=%d v1=%d, want 1/1 (no v2 retry)", v2, v1)
			}
			if paths := u.unexpectedPaths(); len(paths) != 0 {
				t.Fatalf("unexpected upstream paths: %v", paths)
			}
			assertNotCooled(t, p, "u1")
			if !p.v2Unavailable("u1") {
				t.Fatal("account should keep short-lived v2-unavailable marker even when v1 fails")
			}
			if n := countAccountEvents(t, p, "u1", "upstream_model_service_denied"); n != 1 {
				t.Fatalf("upstream_model_service_denied events=%d, want 1", n)
			}
			if n := countAccountEvents(t, p, "u1", "status_cooldown"); n != 0 {
				t.Fatalf("200114 must not record cooldown event, got %d", n)
			}
		})
	}
}

func TestModelServiceDeniedDefaultDoesNotCallV1(t *testing.T) {
	cases := []struct {
		name     string
		stream   bool
		frameErr bool
	}{
		{name: "non-stream 403", stream: false},
		{name: "stream http 403", stream: true},
		{name: "stream in-frame 200114", stream: true, frameErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := &fallbackUpstream{}
			handler := func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/web/llm/v2/chat/completions" {
					u.recordV2(nil)
					if tc.frameErr {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = w.Write([]byte("data: " + deniedBody + "\n\n"))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(deniedBody))
					return
				}
				if r.URL.Path == "/api/web/llm/v1/chat/completions" {
					u.recordV1(nil, "", "")
					_, _ = w.Write([]byte(v1CompletionBody))
					return
				}
				_, _ = w.Write([]byte(`{"code":0,"data":{"categories":[{"type":"chat","models":[{"name":"m1"}]}]}}`))
			}
			p, ref := newFallbackTestProvider(t, handler)
			p.mu.Lock()
			p.conf.V1FallbackOn200114 = false
			p.mu.Unlock()
			ctx := context.Background()
			stream, err := p.OpenChat(ctx, &model.ChatRequest{
				RequestID: "req-default", Model: "m1", MaxTokens: 32, Stream: tc.stream,
				Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
			}, ref)
			if err == nil && stream != nil {
				_, _, _, _, err = drainChatEvents(ctx, stream)
				_ = stream.Close()
			}
			var apiErr *model.APIError
			if !errors.As(err, &apiErr) || apiErr == nil {
				t.Fatalf("expected *model.APIError, got %T: %v", err, err)
			}
			if apiErr.Status != http.StatusForbidden || apiErr.Code != "200114" {
				t.Fatalf("want 403 code 200114, got status=%d code=%q err=%v", apiErr.Status, apiErr.Code, apiErr)
			}
			if apiErr.AccountFault != nil && *apiErr.AccountFault {
				t.Fatalf("200114 must have AccountFault=false: %+v", apiErr)
			}
			if v2, v1 := u.counts(); v2 != 1 || v1 != 0 {
				t.Fatalf("default 200114 must only hit v2 once and never call v1: v2=%d v1=%d", v2, v1)
			}
			if p.v2Unavailable("u1") {
				t.Fatal("default 200114 must not mark v2Unavailable")
			}
			assertNotCooled(t, p, "u1")
			if n := countAccountEvents(t, p, "u1", "upstream_model_service_denied"); n != 0 {
				t.Fatalf("default 200114 fallback event count=%d, want 0", n)
			}
		})
	}
}
