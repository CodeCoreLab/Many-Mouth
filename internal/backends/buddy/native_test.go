package buddy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// nativeChunk 生成一条与官方接口一致的流式分片。
func nativeChunk(delta string, finish string, usage string) string {
	return `data: {"id":"cmb-1","model":"deepseek-v4.1-flash","object":"chat.completion.chunk","created":1,"choices":[{"index":0,"delta":{"role":"assistant","content":"` +
		delta + `","reasoning_content":""},"logprobs":null,"finish_reason":"` + finish + `"}],"usage":` + usage + `}` + "\n\n"
}

var nativeSSE = ": heartbeat\n\n" +
	nativeChunk("", "", "null") +
	nativeChunk("Hi", "", "null") +
	nativeChunk("!", "", "null") +
	nativeChunk("", "stop", `{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}`) +
	"data: [DONE]\n\n"

type nativeRequest struct {
	Path    string
	Headers http.Header
	Body    string
}

// newNativeUpstream 记录对话请求并返回流式响应；respond 可改写为返回其他状态。
func newNativeUpstream(t *testing.T, respond func(w http.ResponseWriter, r *http.Request) bool) (*httptest.Server, func() []nativeRequest) {
	t.Helper()
	var mu sync.Mutex
	var seen []nativeRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, nativeRequest{Path: r.URL.Path, Headers: r.Header.Clone(), Body: string(raw)})
		mu.Unlock()
		if respond != nil && respond(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, nativeSSE)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []nativeRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]nativeRequest(nil), seen...)
	}
}

func readNativeStream(t *testing.T, stream model.ChatStream) (text string, usage *model.Usage, finish string) {
	t.Helper()
	defer stream.Close()
	for {
		ev, err := stream.Next(context.Background())
		if err != nil {
			return
		}
		switch ev.Type {
		case model.EventTextDelta:
			text += ev.Text
		case model.EventUsage:
			usage = ev.Usage
		case model.EventFinish:
			finish = ev.FinishReason
		case model.EventError:
			t.Fatalf("unexpected stream error: %v", ev.Err)
		}
	}
}

func TestPickNativeAccount(t *testing.T) {
	p, _, _ := newAuthTestProvider(t, "http://example.invalid")
	ctx := context.Background()
	for _, id := range []string{"u-a", "u-b", "u-c"} {
		seedAccount(t, p, id, "http://example.invalid")
	}
	for _, id := range []string{"u-a", "u-b"} {
		if err := p.accounts.SetPool(ctx, id, "pool_1"); err != nil {
			t.Fatalf("set pool: %v", err)
		}
	}
	req := &model.ChatRequest{Model: "deepseek-v4.1-flash"}

	// 没有绑定账号池时按全池选号（任意可用账号）。
	acct, err := p.PickAccount(ctx, req, model.PickPolicy{})
	if err != nil || acct.ID == "" || acct.Provider != providerID {
		t.Fatalf("want native account without pool, got %+v (%v)", acct, err)
	}
	p.ReleaseAccount(acct.ID)
	// 绑定账号池后只在池内选号，池外的账号不会被选中。
	for i := 0; i < 6; i++ {
		acct, err = p.PickAccount(ctx, req, model.PickPolicy{PoolID: "pool_1"})
		if err != nil || (acct.ID != "u-a" && acct.ID != "u-b") {
			t.Fatalf("want an account in pool_1, got %+v (%v)", acct, err)
		}
		p.ReleaseAccount(acct.ID)
	}
	// 排除名单生效；池内账号全部被排除时返回 503，不借用其他账号。
	acct, err = p.PickAccount(ctx, req, model.PickPolicy{PoolID: "pool_1", ExcludeAccounts: []string{"u-a"}})
	if err != nil || acct.ID != "u-b" {
		t.Fatalf("want u-b after excluding u-a, got %+v (%v)", acct, err)
	}
	if _, err = p.PickAccount(ctx, req, model.PickPolicy{PoolID: "pool_1", ExcludeAccounts: []string{"u-a", "u-b"}}); apiStatus(err) != http.StatusServiceUnavailable {
		t.Fatalf("want 503 when every pool account is excluded, got %v", err)
	}
	if _, err = p.PickAccount(ctx, req, model.PickPolicy{PoolID: "pool_empty"}); apiStatus(err) != http.StatusServiceUnavailable {
		t.Fatalf("want 503 for an empty pool, got %v", err)
	}
	// 同一会话沿用上次使用的账号。
	first, err := p.PickAccount(ctx, req, model.PickPolicy{PoolID: "pool_1", ConversationKey: "conv-1"})
	if err != nil {
		t.Fatalf("pick: %v", err)
	}
	for i := 0; i < 4; i++ {
		next, err := p.PickAccount(ctx, req, model.PickPolicy{PoolID: "pool_1", ConversationKey: "conv-1"})
		if err != nil || next.ID != first.ID {
			t.Fatalf("conversation should keep its account: first=%s next=%+v (%v)", first.ID, next, err)
		}
		p.ReleaseAccount(next.ID)
	}
	p.ReleaseAccount(first.ID)
	// 停用或关闭模型请求的账号不参与选号。
	if err := p.accounts.SetEnabled(ctx, "u-a", true); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if err := p.accounts.SetModelRequests(ctx, "u-b", false); err != nil {
		t.Fatalf("disable model requests: %v", err)
	}
	if _, err = p.PickAccount(ctx, req, model.PickPolicy{PoolID: "pool_1"}); apiStatus(err) != http.StatusServiceUnavailable {
		t.Fatalf("want 503 when pool accounts are unusable, got %v", err)
	}
}

func TestPickNativeAccountAllowedAccounts(t *testing.T) {
	p, _, _ := newAuthTestProvider(t, "http://example.invalid")
	ctx := context.Background()
	for _, id := range []string{"u-pool", "u-other"} {
		seedAccount(t, p, id, "http://example.invalid")
	}
	if err := p.accounts.SetPool(ctx, "u-pool", "pool_1"); err != nil {
		t.Fatalf("set pool: %v", err)
	}
	req := &model.ChatRequest{Model: "deepseek-v4.1-flash"}

	// 显式指定账号（x-account-id）在未绑定池时生效。
	acct, err := p.PickAccount(ctx, req, model.PickPolicy{AllowedAccounts: []string{"u-other"}})
	if err != nil || acct.ID != "u-other" {
		t.Fatalf("want explicit account u-other, got %+v (%v)", acct, err)
	}
	p.ReleaseAccount(acct.ID)
	// 绑定了账号池时以池为准，key 里的 trae 账号白名单不会把池内账号过滤掉。
	acct, err = p.PickAccount(ctx, req, model.PickPolicy{PoolID: "pool_1", AllowedAccounts: []string{"trae-acc-1"}})
	if err != nil || acct.ID != "u-pool" {
		t.Fatalf("want pool account u-pool, got %+v (%v)", acct, err)
	}
	p.ReleaseAccount(acct.ID)
	// 白名单里没有可用账号时返回 503，不回落其他账号。
	if _, err = p.PickAccount(ctx, req, model.PickPolicy{AllowedAccounts: []string{"u-missing"}}); apiStatus(err) != http.StatusServiceUnavailable {
		t.Fatalf("want 503 when allowed accounts are unusable, got %v", err)
	}
}

func TestNativeChatStream(t *testing.T) {
	// 账号节奏在单独的测试里覆盖；这里把间隔调到最小，避免用例等待。
	t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "1ms")
	srv, requests := newNativeUpstream(t, nil)
	p, _, _ := newAuthTestProvider(t, srv.URL)
	seedAccount(t, p, "u-native", srv.URL)

	acct := &model.AccountRef{ID: "u-native", Provider: providerID}
	stream, err := p.OpenChat(context.Background(), &model.ChatRequest{
		Model:    "deepseek-v4.1-flash",
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
		Stream:   true,
	}, acct)
	if err != nil {
		t.Fatalf("OpenChat error: %v", err)
	}
	text, usage, finish := readNativeStream(t, stream)
	if text != "Hi!" || finish != "stop" || usage == nil || usage.PromptTokens != 5 || usage.CompletionTokens != 3 {
		t.Fatalf("unexpected stream result: text=%q finish=%q usage=%+v", text, finish, usage)
	}
	if active, _, _ := p.InflightStats(); active != 0 {
		t.Fatalf("inflight should return to 0 after the stream ends, got %d", active)
	}

	seen := requests()
	if len(seen) != 1 || seen[0].Path != "/v2/chat/completions" {
		t.Fatalf("unexpected upstream requests: %+v", seen)
	}
	head := seen[0].Headers
	if head.Get("Authorization") != "Bearer "+fakeAccessToken || head.Get("X-User-Id") != "u-native" ||
		head.Get("Accept") != "application/json" || head.Get("X-Agent-Purpose") != account.DefaultAgentPurpose ||
		head.Get("X-Product") != account.DefaultProduct || head.Get("X-Model-ID") != "" {
		t.Fatalf("unexpected upstream headers: %v", head)
	}
	if !strings.Contains(seen[0].Body, `"stream":true`) || !strings.Contains(seen[0].Body, `"stream_options":{"include_usage":true}`) {
		t.Fatalf("unexpected upstream body: %s", seen[0].Body)
	}
	for _, field := range []string{
		`"extra_vars"`, `"cache_retention":"long"`, `"reasoning_summary":"auto"`, `"verbosity":"high"`,
		`"temperature":0.9`, `"max_tokens":64000`, `"harnessMetadata"`,
	} {
		if !strings.Contains(seen[0].Body, field) {
			t.Fatalf("native chat body missing %s: %s", field, seen[0].Body)
		}
	}
	if strings.Contains(seen[0].Body, `"extra_fields"`) || strings.Contains(seen[0].Body, `"_meta"`) {
		t.Fatalf("native chat body must not inject extra_fields/_meta: %s", seen[0].Body)
	}
}

func TestNativeChatNonStreamRequest(t *testing.T) {
	t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "1ms")
	srv, requests := newNativeUpstream(t, nil)
	p, _, _ := newAuthTestProvider(t, srv.URL)
	seedAccount(t, p, "u-native", srv.URL)

	// 上游只支持流式：非流式请求同样以流式获取，返回事件流交给网关汇总。
	stream, err := p.OpenChat(context.Background(), &model.ChatRequest{
		Model:    "deepseek-v4.1-flash",
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
	}, &model.AccountRef{ID: "u-native", Provider: providerID})
	if err != nil {
		t.Fatalf("OpenChat error: %v", err)
	}
	text, _, finish := readNativeStream(t, stream)
	if text != "Hi!" || finish != "stop" {
		t.Fatalf("unexpected stream result: text=%q finish=%q", text, finish)
	}
	if seen := requests(); len(seen) != 1 || !strings.Contains(seen[0].Body, `"stream":true`) {
		t.Fatalf("upstream should always be asked for a stream: %+v", seen)
	}
}

func TestNativeChatRetriesAfterTokenRefresh(t *testing.T) {
	t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "1ms")
	const freshToken = "fresh-access-token"
	srv, requests := newNativeUpstream(t, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/auth/token/refresh") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"code":0,"data":{"accessToken":"`+freshToken+`","refreshToken":"fresh-refresh-token","expiresIn":7200}}`)
			return true
		}
		if r.Header.Get("Authorization") != "Bearer "+freshToken {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"code":401,"msg":"unauthorized"}`)
			return true
		}
		return false
	})
	p, _, _ := newAuthTestProvider(t, srv.URL)
	seedAccount(t, p, "u-native", srv.URL)

	stream, err := p.OpenChat(context.Background(), &model.ChatRequest{
		Model:    "deepseek-v4.1-flash",
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
		Stream:   true,
	}, &model.AccountRef{ID: "u-native", Provider: providerID})
	if err != nil {
		t.Fatalf("OpenChat should succeed after refreshing the token: %v", err)
	}
	if text, _, _ := readNativeStream(t, stream); text != "Hi!" {
		t.Fatalf("unexpected stream text: %q", text)
	}
	var chats, refreshes int
	for _, req := range requests() {
		switch {
		case strings.HasSuffix(req.Path, "/auth/token/refresh"):
			refreshes++
		case req.Path == nativeChatPath:
			chats++
		}
	}
	if chats != 2 || refreshes != 1 {
		t.Fatalf("want 1 refresh and 2 chat attempts, got refreshes=%d chats=%d", refreshes, chats)
	}
}

func TestNativeChatErrors(t *testing.T) {
	t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "1ms")
	status, body := http.StatusBadRequest, `{"code":11101,"msg":"Non-stream chat request is currently not supported"}`
	srv, _ := newNativeUpstream(t, func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
		return true
	})
	p, _, _ := newAuthTestProvider(t, srv.URL)
	ctx := context.Background()
	seedAccount(t, p, "u-native", srv.URL)
	req := &model.ChatRequest{Model: "deepseek-v4.1-flash",
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}}}
	acct := &model.AccountRef{ID: "u-native", Provider: providerID}

	_, err := p.OpenChat(ctx, req, acct)
	apiErr, ok := err.(*model.APIError)
	if !ok || apiErr.Status != http.StatusBadRequest || apiErr.Code != "11101" || !strings.Contains(apiErr.Message, "Non-stream") {
		t.Fatalf("want upstream error with code 11101, got %v", err)
	}
	// 业务错误不改账号状态。
	if rec, _ := p.accounts.Get(ctx, "u-native"); rec == nil || rec.EffectiveStatus() != account.StatusActive {
		t.Fatalf("business error must not change account status: %+v", rec)
	}

	// 限流进入冷却，冷却结束后恢复可用。
	p.ReportFailure("u-native", model.NewAPIError(http.StatusTooManyRequests, "429", "rate limited"))
	if rec, _ := p.accounts.Get(ctx, "u-native"); rec == nil || rec.EffectiveStatus() != account.StatusCooldown || rec.CooldownUntil <= 0 {
		t.Fatalf("rate limit should cool the account down: %+v", rec)
	}
	// 鉴权失败标记为需要重新登录；风控拒绝标记为风控状态。
	p.ReportFailure("u-native", model.NewAPIError(http.StatusUnauthorized, "401", "unauthorized"))
	if rec, _ := p.accounts.Get(ctx, "u-native"); rec == nil || rec.Status != account.StatusRelogin {
		t.Fatalf("auth failure should require relogin: %+v", rec)
	}
	p.ReportFailure("u-native", model.NewAPIError(http.StatusForbidden, "11140", "risk"))
	if rec, _ := p.accounts.Get(ctx, "u-native"); rec == nil || rec.Status != account.StatusRisk {
		t.Fatalf("risk rejection should mark the account: %+v", rec)
	}
}

func TestNativeStreamSurfacesErrorEnvelope(t *testing.T) {
	t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "1ms")
	srv, _ := newNativeUpstream(t, func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"code":11140,"msg":"risk rejected"}`+"\n\n")
		return true
	})
	p, _, _ := newAuthTestProvider(t, srv.URL)
	seedAccount(t, p, "u-native", srv.URL)

	stream, err := p.OpenChat(context.Background(), &model.ChatRequest{Model: "m",
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}}, Stream: true},
		&model.AccountRef{ID: "u-native", Provider: providerID})
	if err != nil {
		t.Fatalf("OpenChat error: %v", err)
	}
	for {
		ev, err := stream.Next(context.Background())
		if err != nil {
			break
		}
		if ev.Type == model.EventError {
			if ev.Err == nil || ev.Err.Code != "11140" || ev.Err.Message != "risk rejected" {
				t.Fatalf("unexpected stream error: %v", ev.Err)
			}
			_ = stream.Close()
			return
		}
	}
	t.Fatalf("stream should surface the upstream error envelope")
}

// TestNativeStreamSurfacesNestedErrorEnvelope 覆盖 SSE 错误帧把业务码包在 error.data 里的情况。
func TestNativeStreamSurfacesNestedErrorEnvelope(t *testing.T) {
	t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "1ms")
	srv, _ := newNativeUpstream(t, func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"error":{"data":{"code":14018,"msg":"额度已用尽"}}}`+"\n\n")
		return true
	})
	p, _, _ := newAuthTestProvider(t, srv.URL)
	seedAccount(t, p, "u-native-nested", srv.URL)

	stream, err := p.OpenChat(context.Background(), &model.ChatRequest{Model: "m",
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}}, Stream: true},
		&model.AccountRef{ID: "u-native-nested", Provider: providerID})
	if err != nil {
		t.Fatalf("OpenChat error: %v", err)
	}
	for {
		ev, err := stream.Next(context.Background())
		if err != nil {
			break
		}
		if ev.Type == model.EventError {
			if ev.Err == nil || ev.Err.Code != "14018" || ev.Err.Message != "额度已用尽" {
				t.Fatalf("unexpected stream error: %v", ev.Err)
			}
			_ = stream.Close()
			return
		}
	}
	t.Fatalf("stream should surface the nested upstream error envelope")
}

func apiStatus(err error) int {
	if apiErr, ok := err.(*model.APIError); ok {
		return apiErr.Status
	}
	return 0
}

func nativeTestRequest(text, conversationID string) *model.ChatRequest {
	return &model.ChatRequest{
		Model:          "deepseek-v4.1-flash",
		ConversationID: conversationID,
		Messages:       []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: text}}}},
		Stream:         true,
	}
}

// nativeReply 是路由假上游对一个路径的预设响应。
type nativeReply struct {
	status      int
	body        string
	contentType string
	retryAfter  string
}

// routeFake 按路径返回预设响应并记录命中次数；没有预设的路径返回 404。绝不连真实上游。
type routeFake struct {
	mu      sync.Mutex
	hits    map[string]int
	routes  map[string]nativeReply
	headers map[string]http.Header
}

func newRouteFake(t *testing.T) (*httptest.Server, *routeFake) {
	t.Helper()
	f := &routeFake{hits: map[string]int{}, routes: map[string]nativeReply{}, headers: map[string]http.Header{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hits[r.URL.Path]++
		f.headers[r.URL.Path] = r.Header.Clone()
		reply, ok := f.routes[r.URL.Path]
		f.mu.Unlock()
		if !ok {
			reply = nativeReply{status: http.StatusNotFound, body: `{"code":404,"msg":"not found"}`}
		}
		w.Header().Set("Content-Type", firstNonEmpty(reply.contentType, "application/json"))
		if reply.retryAfter != "" {
			w.Header().Set("Retry-After", reply.retryAfter)
		}
		w.WriteHeader(reply.status)
		_, _ = io.WriteString(w, reply.body)
	}))
	t.Cleanup(srv.Close)
	return srv, f
}

func (f *routeFake) set(path string, reply nativeReply) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[path] = reply
}

func (f *routeFake) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[path]
}

var (
	nativeRefreshOK = nativeReply{status: http.StatusOK,
		body: `{"code":0,"data":{"accessToken":"AT-refreshed","refreshToken":"RT-refreshed","expiresIn":7200}}`}
	nativeConsoleOK     = nativeReply{status: http.StatusOK, body: `{"code":0,"data":{"accounts":[{"uid":"u-1"}]}}`}
	consoleAccountsPath = "/console/accounts"
)

func nativeChatError(status int, body string) nativeReply {
	return nativeReply{status: status, body: body}
}

// openNative 对指定账号发起一次对话请求。
func openNative(p *Provider, accountID, conversationID string) (model.ChatStream, error) {
	return p.OpenChat(context.Background(), nativeTestRequest("hi", conversationID), &model.AccountRef{ID: accountID, Provider: providerID})
}

// TestNativeChatPreselectNoCrossOriginReplay 覆盖官方 chatPreselect 行为：对话按预选来源发送，
// 基础设施故障与业务错误都不把流式聊天重放到候选来源。
func TestNativeChatPreselectNoCrossOriginReplay(t *testing.T) {
	t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "1ms")
	good, requests := newNativeUpstream(t, nil)
	broken, fake := newRouteFake(t)
	fake.set(nativeChatPath, nativeReply{status: http.StatusServiceUnavailable, body: `{"code":503,"msg":"unavailable"}`})
	// 账号保存的接口地址是故障的来源；候选来源依次是它和健康的来源。
	t.Setenv("BUDDY_ENDPOINTS", broken.URL+","+good.URL)
	p, _, _ := newAuthTestProvider(t, broken.URL)
	seedAccount(t, p, "u-preselect", broken.URL)

	_, err := openNative(p, "u-preselect", "")
	if err == nil || apiStatus(err) != http.StatusServiceUnavailable {
		t.Fatalf("chat must return the preselected origin's 503, got %v", err)
	}
	if fake.count(nativeChatPath) != 1 || len(requests()) != 0 {
		t.Fatalf("chat must not fail over across origins, got broken=%d good=%d", fake.count(nativeChatPath), len(requests()))
	}

	// 业务错误（4xx）同样原样返回，不切换来源。
	fake.set(nativeChatPath, nativeChatError(http.StatusBadRequest, `{"code":11101,"msg":"bad request"}`))
	_, err = openNative(p, "u-preselect", "")
	if apiStatus(err) != http.StatusBadRequest {
		t.Fatalf("a business error must be returned as is, got %v", err)
	}
	if fake.count(nativeChatPath) != 2 || len(requests()) != 0 {
		t.Fatalf("4xx must not fail over, good origin got %d requests", len(requests()))
	}
}

// TestNativeChatRisk403IsNotAuthFailure 覆盖：带风控码的 403 不换票、不重试，上报后标记为风控。
func TestNativeChatRisk403IsNotAuthFailure(t *testing.T) {
	t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "1ms")
	srv, fake := newRouteFake(t)
	fake.set(nativeChatPath, nativeChatError(http.StatusForbidden, `{"code":11140,"msg":"request illegal"}`))
	fake.set(refreshPath, nativeRefreshOK)
	p, _, _ := newAuthTestProvider(t, srv.URL)
	seedAccount(t, p, "u-risk", srv.URL)

	_, err := openNative(p, "u-risk", "")
	if apiStatus(err) != http.StatusForbidden {
		t.Fatalf("want the upstream 403, got %v", err)
	}
	if fake.count(nativeChatPath) != 1 || fake.count(refreshPath) != 0 || fake.count(consoleAccountsPath) != 0 {
		t.Fatalf("a risk 403 must not be retried or refreshed: chat=%d refresh=%d console=%d",
			fake.count(nativeChatPath), fake.count(refreshPath), fake.count(consoleAccountsPath))
	}
	p.ReportFailure("u-risk", err)
	if rec, _ := p.accounts.Get(context.Background(), "u-risk"); rec == nil || rec.Status != account.StatusRisk {
		t.Fatalf("a risk code must block the account, got %+v", rec)
	}
}

// TestNativeChatQuotaFailuresCoolDown 覆盖：限流与额度类失败让账号进入冷却，冷却时长优先取 Retry-After；
// 额度耗尽（14001 等）固定冷却一天（与 Trae 积分耗尽一致），不采用 Retry-After；
// 只影响本次请求的额度错误不改账号状态。
func TestNativeChatQuotaFailuresCoolDown(t *testing.T) {
	cases := []struct {
		name       string
		reply      nativeReply
		wantStatus string
		minSeconds int64
		maxSeconds int64
		daily      bool
	}{
		{"rate_limit_with_retry_after", nativeReply{status: http.StatusTooManyRequests, body: `{"code":0,"msg":"too many requests"}`, retryAfter: "120"}, account.StatusCooldown, 119, 121, false},
		{"rate_limit_default", nativeChatError(http.StatusTooManyRequests, `{"code":0,"msg":"too many requests"}`), account.StatusCooldown, 59, 61, false},
		{"balance_exhausted_with_retry_after", nativeReply{status: http.StatusForbidden, body: `{"code":14001,"msg":"balance exhausted"}`, retryAfter: "45"}, account.StatusDisabled, 0, 0, true},
		{"balance_exhausted_default", nativeChatError(http.StatusForbidden, `{"code":14024,"msg":"balance exhausted"}`), account.StatusDisabled, 0, 0, true},
		{"not_activated_default", nativeChatError(http.StatusForbidden, `{"code":14016,"msg":"quota not activated"}`), account.StatusCooldown, 299, 301, false},
		{"active_session_scope_keeps_account", nativeChatError(http.StatusBadRequest, `{"code":10105,"msg":"too many active sessions"}`), account.StatusActive, 0, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "1ms")
			srv, fake := newRouteFake(t)
			fake.set(nativeChatPath, tc.reply)
			p, _, _ := newAuthTestProvider(t, srv.URL)
			seedAccount(t, p, "u-quota", srv.URL)

			_, err := openNative(p, "u-quota", "")
			if err == nil {
				t.Fatal("want the upstream error")
			}
			p.ReportFailure("u-quota", err)
			ctx := context.Background()
			rec, _ := p.accounts.Get(ctx, "u-quota")
			if rec == nil || rec.Status != tc.wantStatus {
				t.Fatalf("status=%+v, want %q", rec, tc.wantStatus)
			}
			if tc.maxSeconds == 0 && !tc.daily {
				if rec.CooldownUntil != 0 {
					t.Fatalf("request-scoped errors must not cool the account down: %+v", rec)
				}
				return
			}
			remaining := rec.CooldownUntil - time.Now().Unix()
			if tc.daily {
				// 积分/额度耗尽固定冷却 7 天。
				if remaining < 7*24*3600-5 || remaining > 7*24*3600+5 {
					t.Fatalf("cooldown_remaining=%ds, want 604800", remaining)
				}
				return
			}
			if remaining < tc.minSeconds || remaining > tc.maxSeconds {
				t.Fatalf("cooldown_remaining=%ds, want %d-%d", remaining, tc.minSeconds, tc.maxSeconds)
			}
		})
	}
}

// TestNativeChat401RevalidatedBeforeRelogin 覆盖：鉴权类失败先强制换票，再用账号列表复核登录态，
// 复核明确不通过才要求重新登录；换票遇到基础设施故障时不判死。
func TestNativeChat401RevalidatedBeforeRelogin(t *testing.T) {
	cases := []struct {
		name        string
		chat        nativeReply
		refresh     nativeReply
		console     *nativeReply
		tokenStale  bool
		wantStatus  string
		wantChat    int
		wantRefresh int
		wantConsole int
	}{
		{"session_still_valid_keeps_account", nativeChatError(http.StatusUnauthorized, `{"code":401,"msg":"unauthorized"}`),
			nativeRefreshOK, &nativeConsoleOK, false, account.StatusActive, 2, 1, 1},
		{"session_rejected_requires_relogin", nativeChatError(http.StatusUnauthorized, `{"code":401,"msg":"unauthorized"}`),
			nativeRefreshOK, &nativeReply{status: http.StatusUnauthorized, body: `{"code":401,"msg":"invalid token"}`}, false, account.StatusRelogin, 2, 1, 1},
		{"auth_expired_code_forces_refresh_first", nativeChatError(http.StatusUnauthorized, `{"code":14015,"msg":"auth expired"}`),
			nativeRefreshOK, &nativeConsoleOK, false, account.StatusActive, 2, 1, 1},
		{"forbidden_without_risk_code_is_rechecked", nativeChatError(http.StatusForbidden, `{"code":0,"msg":"forbidden"}`),
			nativeRefreshOK, &nativeReply{status: http.StatusForbidden, body: `{"code":403,"msg":"forbidden"}`}, false, account.StatusRelogin, 2, 1, 1},
		{"refresh_infra_failure_on_expired_token_is_not_relogin", nativeChatError(http.StatusUnauthorized, `{"code":401,"msg":"unauthorized"}`),
			nativeReply{status: http.StatusServiceUnavailable, body: `{"code":503,"msg":"unavailable"}`}, nil, true, account.StatusActive, 1, 1, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "1ms")
			srv, fake := newRouteFake(t)
			fake.set(nativeChatPath, tc.chat)
			fake.set(refreshPath, tc.refresh)
			if tc.console != nil {
				fake.set(consoleAccountsPath, *tc.console)
			}
			p, _, _ := newAuthTestProvider(t, srv.URL)
			seedAccount(t, p, "u-auth", srv.URL)
			ctx := context.Background()
			if tc.tokenStale {
				// 本地记录的访问令牌已到期：换票失败多半是一时故障。
				rec, _ := p.accounts.Get(ctx, "u-auth")
				rec.TokenExpiresAt = time.Now().Unix() - 10
				if err := p.accounts.Upsert(ctx, *rec); err != nil {
					t.Fatalf("expire token: %v", err)
				}
			}

			_, err := openNative(p, "u-auth", "")
			if apiStatus(err) != tc.chat.status {
				t.Fatalf("want the upstream %d, got %v", tc.chat.status, err)
			}
			// 网关拿到错误后上报失败，账号状态在这里才落地。
			p.ReportFailure("u-auth", err)
			if got := fake.count(nativeChatPath); got != tc.wantChat {
				t.Fatalf("chat requests=%d, want %d", got, tc.wantChat)
			}
			if got := fake.count(refreshPath); got != tc.wantRefresh {
				t.Fatalf("refresh requests=%d, want %d", got, tc.wantRefresh)
			}
			if got := fake.count(consoleAccountsPath); got != tc.wantConsole {
				t.Fatalf("console account checks=%d, want %d", got, tc.wantConsole)
			}
			rec, _ := p.accounts.Get(ctx, "u-auth")
			if rec == nil || rec.Status != tc.wantStatus {
				t.Fatalf("status=%+v, want %q", rec, tc.wantStatus)
			}
		})
	}
}

// TestNativeChatHeadersAndConversationIDs 覆盖对话请求头：会话标识稳定、请求标识唯一，客户端标识与官方取值一致。
func TestNativeChatHeadersAndConversationIDs(t *testing.T) {
	t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "1ms")
	srv, requests := newNativeUpstream(t, nil)
	p, _, _ := newAuthTestProvider(t, srv.URL)
	seedAccount(t, p, "u-native", srv.URL)

	for i, conversation := range []string{"conv-1", "conv-1", "conv-2"} {
		stream, err := openNative(p, "u-native", conversation)
		if err != nil {
			t.Fatalf("chat %d: %v", i, err)
		}
		readNativeStream(t, stream)
	}
	seen := requests()
	if len(seen) != 3 {
		t.Fatalf("want 3 upstream requests, got %d", len(seen))
	}
	first, second, third := seen[0].Headers, seen[1].Headers, seen[2].Headers
	// 同一会话的 X-Conversation-ID 保持不变，不同会话各不相同，且不透传下游原值。
	if first.Get("X-Conversation-ID") == "" || first.Get("X-Conversation-ID") != second.Get("X-Conversation-ID") ||
		first.Get("X-Conversation-ID") == third.Get("X-Conversation-ID") || first.Get("X-Conversation-ID") == "conv-1" {
		t.Fatalf("conversation ids must be stable per conversation and derived: %q %q %q",
			first.Get("X-Conversation-ID"), second.Get("X-Conversation-ID"), third.Get("X-Conversation-ID"))
	}
	for _, head := range []http.Header{first, second, third} {
		messageID := head.Get("X-Conversation-Message-ID")
		convRequestID := head.Get("X-Conversation-Request-ID")
		if messageID == "" || strings.Contains(messageID, "-") || head.Get("X-Request-ID") != messageID ||
			convRequestID == "" || strings.Contains(convRequestID, "-") || convRequestID == messageID ||
			head.Get("X-Root-Request-ID") != convRequestID {
			t.Fatalf("request ids mismatch: message=%q conv=%q req=%q root=%q",
				messageID, convRequestID, head.Get("X-Request-ID"), head.Get("X-Root-Request-ID"))
		}
		for name, want := range map[string]string{
			"Authorization": "Bearer " + fakeAccessToken, "X-User-Id": "u-native",
			"X-IDE-Type": "WorkBuddy", "X-IDE-Name": "WorkBuddy", "X-IDE-Version": account.DefaultIDEVersion,
			"X-Product":        account.DefaultProduct,
			"X-Client-Version": account.DefaultIDEVersion, "X-Client-Product": account.DefaultWorkBuddyClientProduct,
			"X-Agent-Intent": "craft", "X-Agent-Purpose": account.DefaultAgentPurpose, "X-Agent-Type": "main",
			"X-Agent-Runtime": account.DefaultAgentRuntime, "X-Agent-Core": "agent-cli",
			"X-Department-Info": "Engineering", "X-Auth-Method": "password",
			"X-Feature-Module": account.DefaultFeatureModule, "X-Private-Data": account.DefaultPrivateData,
			"Accept": "application/json", "User-Agent": account.DefaultUserAgent,
		} {
			if got := head.Get(name); got != want {
				t.Fatalf("%s=%q, want %q", name, got, want)
			}
		}
		if head.Get("X-Client-Platform") == "" {
			t.Fatal("X-Client-Platform missing")
		}
		raw := head.Get("X-Userinfo")
		if raw == "" || head.Get("traceparent") == "" || head.Get("b3") == "" || head.Get("X-B3-TraceId") == "" || head.Get("X-Trace-ID") == "" {
			t.Fatalf("official identity/trace headers missing: %v", head)
		}
		decoded, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			t.Fatalf("X-Userinfo not base64: %v", err)
		}
		var userinfo map[string]string
		if err := json.Unmarshal(decoded, &userinfo); err != nil {
			t.Fatalf("X-Userinfo not json: %v", err)
		}
		if len(userinfo) != 2 || userinfo["uin"] != "u-native" || userinfo["token_source"] != "password" {
			t.Fatalf("X-Userinfo=%v, want only uin/token_source", userinfo)
		}
		b3 := strings.Split(head.Get("b3"), "-")
		if len(b3) != 4 || b3[3] == "0000000000000000" || head.Get("X-B3-ParentSpanId") != b3[3] {
			t.Fatalf("trace headers mismatch: b3=%q parent=%q", head.Get("b3"), head.Get("X-B3-ParentSpanId"))
		}
		// 动态 0 次出现的头与未配置的设备头不得发送。
		for _, name := range []string{
			"X-Model-ID", "X-Session-ID", "X-Device-Token", "X-Device-Token-Error",
			"X-Product-Version", "X-WB-UA", "X-Language", "X-Id-Source", "X-Requested-With",
			"x-codebuddy-request", "X-Compaction", "X-Context-Compacted", "X-Parent-Conversation-ID",
		} {
			if got := head.Get(name); got != "" {
				t.Fatalf("%s must not be sent, got %q", name, got)
			}
		}
	}
	if first.Get("X-Conversation-Message-ID") == second.Get("X-Conversation-Message-ID") {
		t.Fatal("message ids must be unique per request")
	}
}

// TestNativeChatPacing 覆盖：同一账号连续两次上游调用至少间隔 BUDDY_ACCOUNT_MIN_INTERVAL；间隔已过且没有在途请求时不等待。
func TestNativeChatPacing(t *testing.T) {
	t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "150ms")
	srv, _ := newNativeUpstream(t, nil)
	p, _, _ := newAuthTestProvider(t, srv.URL)
	seedAccount(t, p, "u-pace", srv.URL)
	if got := p.acctClient.AccountMinInterval(); got != 150*time.Millisecond {
		t.Fatalf("interval=%v, want 150ms", got)
	}

	if stream, err := openNative(p, "u-pace", ""); err != nil {
		t.Fatalf("first chat: %v", err)
	} else {
		readNativeStream(t, stream)
	}
	started := time.Now()
	stream, err := openNative(p, "u-pace", "")
	if err != nil {
		t.Fatalf("second chat: %v", err)
	}
	elapsed := time.Since(started)
	readNativeStream(t, stream)
	if elapsed < 120*time.Millisecond || elapsed > account.MaxPaceWait {
		t.Fatalf("a call inside the interval must wait for it, waited %v", elapsed)
	}

	// 间隔已过、账号空闲：不再等待。
	time.Sleep(200 * time.Millisecond)
	started = time.Now()
	stream, err = openNative(p, "u-pace", "")
	if err != nil {
		t.Fatalf("third chat: %v", err)
	}
	if elapsed := time.Since(started); elapsed >= 150*time.Millisecond {
		t.Fatalf("an idle account past the interval must not wait, waited %v", elapsed)
	}
	readNativeStream(t, stream)
}

func TestNativeModelRateLimitDoesNotCoolAccount(t *testing.T) {
	t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "1ms")
	srv, _ := newNativeUpstream(t, nil)
	p, _, _ := newAuthTestProvider(t, srv.URL)
	seedAccount(t, p, "u-model", srv.URL)
	ctx := context.Background()
	const msg = "您的使用量已超出频率限制，将在 2026-12-26 14:24:15 UTC+8 重置，您也可以切换其他模型继续使用。"
	p.ReportFailure("u-model", model.NewAPIError(http.StatusTooManyRequests, "6004", msg))
	rec, _ := p.accounts.Get(ctx, "u-model")
	if rec == nil || rec.EffectiveStatus() != account.StatusActive || rec.CooldownUntil != 0 {
		t.Fatalf("6004 must not cool account: %+v", rec)
	}
	p.ReportFailure("u-model", model.NewAPIError(http.StatusTooManyRequests, "6005", "request limit"))
	rec, _ = p.accounts.Get(ctx, "u-model")
	if rec == nil || rec.EffectiveStatus() != account.StatusCooldown || rec.CooldownUntil <= 0 {
		t.Fatalf("6005 should still cool account: %+v", rec)
	}
}
