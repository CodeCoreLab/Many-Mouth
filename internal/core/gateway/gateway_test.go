package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/features"
	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/provider"
	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

func testConfig() *config.Config {
	return &config.Config{
		APIKey: "sk-static", MasterKey: make([]byte, 32), FirstTokenTimeout: 5,
		StreamHeartbeat: 1, StreamHeartbeatFailover: true, AccountFailoverLimit: 2, MaxRequestBytes: 1 << 20,
		ModelsListIDE: true, ModelsListSolo: true, GlobalIDE: true,
	}
}

func newTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func TestAuthorizeStaticAndDBKey(t *testing.T) {
	cfg := testConfig()
	db := newTestDB(t)
	g := New(cfg, db, provider.NewRegistry(), nil)
	req := httptest.NewRequest("GET", "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer sk-static")
	auth, apiErr := g.authorize(req)
	if apiErr != nil || auth == nil || !auth.Static {
		t.Fatalf("static auth failed: %+v %v", auth, apiErr)
	}

	token := "sk-db-test"
	now := time.Now().Unix()
	_, err := db.Write().Exec(`INSERT INTO api_keys(id,name,key_hash,scopes,allowed_ips,quota_tokens,quota_requests,used_tokens,used_requests,created_at,updated_at,expires_at,disabled)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, "k1", "test", security.HashToken(token), "chat,models", "127.0.0.1", 100, 10, 0, 0, now, now, now+3600, 0)
	if err != nil {
		t.Fatalf("insert key: %v", err)
	}
	req2 := httptest.NewRequest("GET", "/v1/models", nil)
	req2.RemoteAddr = "127.0.0.1:1234"
	req2.Header.Set("x-api-key", token)
	auth2, apiErr := g.authorize(req2)
	if apiErr != nil || auth2 == nil || auth2.KeyID != "k1" || !auth2.allows("chat") || !auth2.allows("models") {
		t.Fatalf("db auth failed: %+v %v", auth2, apiErr)
	}

	// IP 不允许
	req2.RemoteAddr = "10.0.0.1:1234"
	if _, apiErr := g.authorize(req2); apiErr == nil || apiErr.Status != http.StatusForbidden {
		t.Fatalf("expected ip denied, got %v", apiErr)
	}
	// 配额用尽
	_, _ = db.Write().Exec("UPDATE api_keys SET allowed_ips = '', used_requests = 10 WHERE id = 'k1'")
	req2.RemoteAddr = "127.0.0.1:1234"
	if _, apiErr := g.authorize(req2); apiErr == nil || apiErr.Status != http.StatusTooManyRequests {
		t.Fatalf("expected quota exceeded, got %v", apiErr)
	}
	// 过期
	_, _ = db.Write().Exec("UPDATE api_keys SET used_requests = 0, expires_at = 1 WHERE id = 'k1'")
	if _, apiErr := g.authorize(req2); apiErr == nil || apiErr.Status != http.StatusUnauthorized {
		t.Fatalf("expected expired, got %v", apiErr)
	}
	// 禁用
	_, _ = db.Write().Exec("UPDATE api_keys SET expires_at = NULL, disabled = 1 WHERE id = 'k1'")
	if _, apiErr := g.authorize(req2); apiErr == nil || apiErr.Status != http.StatusUnauthorized {
		t.Fatalf("expected disabled, got %v", apiErr)
	}
	// 未知 key
	req3 := httptest.NewRequest("GET", "/v1/models", nil)
	req3.Header.Set("Authorization", "Bearer unknown")
	if _, apiErr := g.authorize(req3); apiErr == nil || apiErr.Status != http.StatusUnauthorized {
		t.Fatalf("expected invalid api key, got %v", apiErr)
	}
}

// --- mock provider ---

type mockStream struct {
	events []model.ChatEvent
	idx    int
	closed bool
}

func (s *mockStream) Next(ctx context.Context) (model.ChatEvent, error) {
	if s.idx >= len(s.events) {
		return model.ChatEvent{}, io.EOF
	}
	ev := s.events[s.idx]
	s.idx++
	return ev, nil
}

func (s *mockStream) Close() error { s.closed = true; return nil }

type mockProvider struct {
	id         string
	mu         sync.Mutex
	order      []string
	models     []model.Model
	open       func(req *model.ChatRequest, acct *model.AccountRef) (model.ChatStream, error)
	released   []string
	failures   []string
	lastPolicy model.PickPolicy
}

func (m *mockProvider) ID() string          { return m.id }
func (m *mockProvider) DisplayName() string { return "Mock" }
func (m *mockProvider) Capabilities() model.ProviderCapabilities {
	return model.ProviderCapabilities{Tools: true, Multimodal: true}
}
func (m *mockProvider) Models(ctx context.Context) ([]model.Model, error) {
	if len(m.models) > 0 {
		out := make([]model.Model, len(m.models))
		copy(out, m.models)
		return out, nil
	}
	return []model.Model{{ID: "test", Name: "Test"}}, nil
}
func (m *mockProvider) PickAccount(ctx context.Context, req *model.ChatRequest, policy model.PickPolicy) (*model.AccountRef, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastPolicy = policy
	excluded := map[string]bool{}
	for _, id := range policy.ExcludeAccounts {
		excluded[id] = true
	}
	allowed := map[string]bool{}
	for _, id := range policy.AllowedAccounts {
		allowed[id] = true
	}
	for _, id := range m.order {
		if excluded[id] {
			continue
		}
		if len(allowed) > 0 && !allowed[id] {
			continue
		}
		return &model.AccountRef{ID: id, Provider: m.id}, nil
	}
	return nil, model.NewAPIError(http.StatusServiceUnavailable, "no_available_account", "no available account")
}
func (m *mockProvider) OpenChat(ctx context.Context, req *model.ChatRequest, acct *model.AccountRef) (model.ChatStream, error) {
	if m.open != nil {
		return m.open(req, acct)
	}
	return &mockStream{events: []model.ChatEvent{
		{Type: model.EventTextDelta, Text: "ok"},
		{Type: model.EventFinish, FinishReason: "stop"},
	}}, nil
}
func (m *mockProvider) ReleaseAccount(accountID string) {
	m.mu.Lock()
	m.released = append(m.released, accountID)
	m.mu.Unlock()
}
func (m *mockProvider) ReportFailure(accountID string, err error) {
	m.mu.Lock()
	m.failures = append(m.failures, accountID)
	m.mu.Unlock()
}

func TestChatFailoverAndHeaders(t *testing.T) {
	cfg := testConfig()
	db := newTestDB(t)
	reg := provider.NewRegistry()
	mp := &mockProvider{id: "mock", order: []string{"a1", "a2"}}
	mp.open = func(req *model.ChatRequest, acct *model.AccountRef) (model.ChatStream, error) {
		if acct.ID == "a1" {
			return nil, model.NewAPIError(http.StatusServiceUnavailable, "busy", "busy")
		}
		return &mockStream{events: []model.ChatEvent{
			{Type: model.EventTextDelta, Text: "hello"},
			{Type: model.EventUsage, Usage: &model.Usage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}},
			{Type: model.EventFinish, FinishReason: "stop"},
		}}, nil
	}
	if err := reg.Register(mp); err != nil {
		t.Fatal(err)
	}
	g := New(cfg, db, reg, nil)
	mux := http.NewServeMux()
	g.Routes(mux)
	body := `{"model":"mock/test","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-static")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Trae-Account-Id") != "a2" || rec.Header().Get("X-Trae-Failover") != "1" {
		t.Fatalf("headers mismatch: %+v", rec.Header())
	}
	if rec.Header().Get("X-Request-Id") == "" {
		t.Fatal("missing X-Request-Id")
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	choices := resp["choices"].([]any)
	msg := choices[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "hello" {
		t.Fatalf("content mismatch: %+v", msg)
	}
	if len(mp.failures) != 1 || mp.failures[0] != "a1" {
		t.Fatalf("expected failure reported for a1: %+v", mp.failures)
	}
}

func TestChatStreamFailoverHeartbeat(t *testing.T) {
	cfg := testConfig()
	db := newTestDB(t)
	reg := provider.NewRegistry()
	mp := &mockProvider{id: "mock", order: []string{"a1", "a2"}}
	mp.open = func(req *model.ChatRequest, acct *model.AccountRef) (model.ChatStream, error) {
		if acct.ID == "a1" {
			return nil, model.NewAPIError(http.StatusServiceUnavailable, "busy", "busy")
		}
		return &mockStream{events: []model.ChatEvent{
			{Type: model.EventTextDelta, Text: "hello"},
			{Type: model.EventFinish, FinishReason: "stop"},
		}}, nil
	}
	if err := reg.Register(mp); err != nil {
		t.Fatal(err)
	}
	g := New(cfg, db, reg, nil)
	mux := http.NewServeMux()
	g.Routes(mux)
	body := `{"model":"mock/test","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-static")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.HasPrefix(rec.Body.String(), ": ping\n\n") {
		t.Fatalf("expected failover heartbeat first, body=%q", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "hello") {
		t.Fatalf("missing stream payload after failover, body=%q", rec.Body.String())
	}
}

func TestChatStreamFailoverHeartbeatDisabled(t *testing.T) {
	cfg := testConfig()
	cfg.StreamHeartbeatFailover = false
	db := newTestDB(t)
	reg := provider.NewRegistry()
	mp := &mockProvider{id: "mock", order: []string{"a1", "a2"}}
	mp.open = func(req *model.ChatRequest, acct *model.AccountRef) (model.ChatStream, error) {
		if acct.ID == "a1" {
			return nil, model.NewAPIError(http.StatusServiceUnavailable, "busy", "busy")
		}
		return &mockStream{events: []model.ChatEvent{
			{Type: model.EventTextDelta, Text: "hello"},
			{Type: model.EventFinish, FinishReason: "stop"},
		}}, nil
	}
	if err := reg.Register(mp); err != nil {
		t.Fatal(err)
	}
	g := New(cfg, db, reg, nil)
	mux := http.NewServeMux()
	g.Routes(mux)
	body := `{"model":"mock/test","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-static")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.HasPrefix(rec.Body.String(), ": ping\n\n") {
		t.Fatalf("heartbeat must be off when disabled, body=%q", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "hello") {
		t.Fatalf("missing stream payload after failover, body=%q", rec.Body.String())
	}
}

func TestChatStreamForwarding(t *testing.T) {
	cfg := testConfig()
	db := newTestDB(t)
	reg := provider.NewRegistry()
	mp := &mockProvider{id: "mock", order: []string{"a1"}}
	mp.open = func(req *model.ChatRequest, acct *model.AccountRef) (model.ChatStream, error) {
		return &mockStream{events: []model.ChatEvent{
			{Type: model.EventTextDelta, Text: "你"},
			{Type: model.EventTextDelta, Text: "好"},
			{Type: model.EventFinish, FinishReason: "stop"},
		}}, nil
	}
	_ = reg.Register(mp)
	g := New(cfg, db, reg, nil)
	mux := http.NewServeMux()
	g.Routes(mux)
	body := `{"model":"mock/test","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-static")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("content-type=%q", rec.Header().Get("Content-Type"))
	}
	text := rec.Body.String()
	if !strings.Contains(text, `"content":"你"`) || !strings.Contains(text, "data: [DONE]") {
		t.Fatalf("unexpected stream: %s", text)
	}
	if rec.Header().Get("X-Trae-Account-Id") != "a1" || rec.Header().Get("X-Trae-Provider") != "mock" {
		t.Fatalf("headers mismatch: %+v", rec.Header())
	}
}

func TestAnthropicAndResponsesAdapters(t *testing.T) {
	cfg := testConfig()
	db := newTestDB(t)
	reg := provider.NewRegistry()
	mp := &mockProvider{id: "mock", order: []string{"a1"}}
	_ = reg.Register(mp)
	g := New(cfg, db, reg, nil)
	mux := http.NewServeMux()
	g.Routes(mux)

	anthropicBody := `{"model":"mock/test","max_tokens":50,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(anthropicBody))
	req.Header.Set("Authorization", "Bearer sk-static")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("anthropic status=%d body=%s", rec.Code, rec.Body.String())
	}
	var anth map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &anth); err != nil {
		t.Fatalf("invalid anthropic json: %v", err)
	}
	if anth["type"] != "message" || anth["model"] != "test" {
		t.Fatalf("anthropic payload mismatch: %+v", anth)
	}
	if anth["content"].([]any)[0].(map[string]any)["text"] != "ok" {
		t.Fatalf("anthropic content mismatch: %+v", anth)
	}

	// count_tokens
	ctReq := httptest.NewRequest("POST", "/v1/messages/count_tokens", strings.NewReader(anthropicBody))
	ctReq.Header.Set("Authorization", "Bearer sk-static")
	ctRec := httptest.NewRecorder()
	mux.ServeHTTP(ctRec, ctReq)
	if ctRec.Code != http.StatusOK || !strings.Contains(ctRec.Body.String(), "input_tokens") {
		t.Fatalf("count_tokens failed: %d %s", ctRec.Code, ctRec.Body.String())
	}

	// Responses 非流式 + previous_response_id
	respBody := `{"model":"mock/test","input":"hi"}`
	rReq := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(respBody))
	rReq.Header.Set("Authorization", "Bearer sk-static")
	rRec := httptest.NewRecorder()
	mux.ServeHTTP(rRec, rReq)
	if rRec.Code != http.StatusOK {
		t.Fatalf("responses status=%d body=%s", rRec.Code, rRec.Body.String())
	}
	var respObj map[string]any
	if err := json.Unmarshal(rRec.Body.Bytes(), &respObj); err != nil {
		t.Fatalf("invalid responses json: %v", err)
	}
	if respObj["object"] != "response" || respObj["status"] != "completed" {
		t.Fatalf("responses payload mismatch: %+v", respObj)
	}
	respID := respObj["id"].(string)

	getReq := httptest.NewRequest("GET", "/v1/responses/"+respID, nil)
	getReq.Header.Set("Authorization", "Bearer sk-static")
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK || !strings.Contains(getRec.Body.String(), respID) {
		t.Fatalf("retrieve failed: %d %s", getRec.Code, getRec.Body.String())
	}

	followBody := `{"model":"mock/test","input":"again","previous_response_id":"` + respID + `"}`
	fReq := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(followBody))
	fReq.Header.Set("Authorization", "Bearer sk-static")
	fRec := httptest.NewRecorder()
	mux.ServeHTTP(fRec, fReq)
	if fRec.Code != http.StatusOK {
		t.Fatalf("follow-up failed: %d %s", fRec.Code, fRec.Body.String())
	}
}

func TestModelsCatalogAndAlias(t *testing.T) {
	cfg := testConfig()
	db := newTestDB(t)
	now := time.Now().Unix()
	payload := map[string]any{
		"groups": map[string]any{
			"ide": map[string]any{"label": "IDE Agent", "models": []any{map[string]any{
				"config_name": "claude-x", "display_name": "Claude X",
				"max_context": 200000, "max_output": 8192, "multimodal": true,
				"reasoning":       map[string]any{"supported": true, "levels": []any{"low", "high", "extra_high"}, "default": "high"},
				"provider_models": []any{"claude-x__dev", "claude-x__max"}, "functions": []any{"chat_v3"},
			}}},
			"solo": map[string]any{"label": "Solo", "models": []any{map[string]any{
				"config_name": "claude-x", "display_name": "Claude X",
				"max_context": 200000, "max_output": 8192,
				"reasoning":       map[string]any{"supported": true, "levels": []any{"high"}, "default": "high"},
				"provider_models": []any{"claude-x__dev"}, "functions": []any{"solo_agent"},
			}}},
		},
		"fetched_at": 1700000000,
	}
	raw, _ := json.Marshal(payload)
	if _, err := db.Write().Exec("INSERT INTO model_catalog_snapshot(scope,payload,fetched_at,account_id) VALUES(?,?,?,?)", "ide", string(raw), now, "acc1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Write().Exec("INSERT INTO accounts(id,user_id,label,status,concurrency_limit,created_at,updated_at) VALUES(?,?,?,?,?,?,?)", "acc1", "u1", "A", "active", 2, now, now); err != nil {
		t.Fatal(err)
	}
	reg := provider.NewRegistry()
	p := trae.NewProvider(cfg, db)
	if err := reg.Register(p); err != nil {
		t.Fatal(err)
	}
	g := New(cfg, db, reg, nil)
	mux := http.NewServeMux()
	g.Routes(mux)

	req := httptest.NewRequest("GET", "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer sk-static")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("models status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	data := body["data"].([]any)
	ids := map[string]map[string]any{}
	for _, raw := range data {
		item := raw.(map[string]any)
		ids[item["id"].(string)] = item
	}
	ide, ok := ids["ide-claude-x"]
	if !ok {
		t.Fatalf("missing ide model: %+v", ids)
	}
	if ide["context_length"] != float64(200000) || ide["owned_by"] != "trae" {
		t.Fatalf("model fields mismatch: %+v", ide)
	}
	if _, ok := ids["solo-claude-x"]; !ok {
		t.Fatalf("missing solo model: %+v", ids)
	}
	reasoning := ide["reasoning"].(map[string]any)
	efforts := reasoning["supported_efforts"].([]any)
	foundXHigh := false
	for _, e := range efforts {
		if e == "xhigh" {
			foundXHigh = true
		}
	}
	if !foundXHigh {
		t.Fatalf("expected xhigh effort: %+v", efforts)
	}

	// 别名解析
	if _, err := features.Save(context.Background(), db, []features.Alias{{Alias: "myalias", Target: "ide-claude-x"}}); err != nil {
		t.Fatal(err)
	}
	cp, ok := any(p).(provider.CatalogProvider)
	if !ok {
		t.Fatal("trae provider should implement CatalogProvider")
	}
	catalog := catalogOf(context.Background(), p)
	resolved := resolveCatalogModel(cp, catalog, "myalias", false)
	if resolved == nil || resolved.ConfigName != "claude-x" || resolved.Channel != "ide" {
		t.Fatalf("alias resolution failed: %+v", resolved)
	}
	maxResolved := resolveCatalogModel(cp, catalog, "ide-claude-x:1m", false)
	if maxResolved == nil || maxResolved.ModelName != "claude-x__max" || !maxResolved.MaxModeApplied {
		t.Fatalf("1m max resolution failed: %+v", maxResolved)
	}
	// 未知模型 / 缺通道前缀
	if resolveCatalogModel(cp, catalog, "claude-x", false) != nil {
		t.Fatal("unprefixed model should not resolve")
	}
}

func TestMediaSignedURL(t *testing.T) {
	cfg := testConfig()
	cfg.PublicBaseURL = "https://example.com/"
	g := New(cfg, nil, nil, nil)
	r := httptest.NewRequest("GET", "http://internal/v1/media/job1", nil)
	url := g.mediaURL(r, "job1", false)
	if !strings.HasPrefix(url, "https://example.com/v1/media/job1?token=") {
		t.Fatalf("unexpected url: %s", url)
	}
	token := strings.SplitN(url, "token=", 2)[1]
	if !g.mediaTokenValid("job1", token) {
		t.Fatal("token should be valid")
	}
	if g.mediaTokenValid("job2", token) {
		t.Fatal("token should not validate for other job")
	}
	if g.mediaTokenValid("job1", "9999999999.deadbeef") {
		t.Fatal("forged token should be rejected")
	}
	for _, bad := range []string{"", "no-dot", "abc.deadbeef", ".", "99999999999999999999.deadbeef"} {
		if g.mediaTokenValid("job1", bad) {
			t.Fatalf("malformed token %q should be rejected", bad)
		}
	}
	posterURL := g.mediaURL(r, "job1", true)
	if !strings.Contains(posterURL, "/v1/media/job1/poster?token=") {
		t.Fatalf("unexpected poster url: %s", posterURL)
	}
}

func TestReasoningMappingAndUUID(t *testing.T) {
	if got := nearestReasoningLevel("light", []string{"high", "max"}, "high"); got != "high" {
		t.Fatalf("light -> %q, want high", got)
	}
	if got := nearestReasoningLevel("extra_high", []string{"low", "medium", "high"}, "medium"); got != "high" {
		t.Fatalf("extra_high -> %q, want high", got)
	}
	if got := nearestReasoningLevel("", []string{"low", "high"}, "high"); got != "high" {
		t.Fatalf("default -> %q, want high", got)
	}
	u1 := asUUID("test-session")
	u2 := asUUID("test-session")
	if u1 == "" || u1 != u2 {
		t.Fatalf("uuid not deterministic: %q %q", u1, u2)
	}
	if _, ok := parseUUID("6ba7b811-9dad-11d1-80b4-00c04fd430c8"); !ok {
		t.Fatal("valid uuid rejected")
	}
}

func TestUsageEndpointAndRecord(t *testing.T) {
	cfg := testConfig()
	db := newTestDB(t)
	g := New(cfg, db, nil, nil)
	g.recordUsage(usageRecord{
		RequestID: "req_test", APIKeyID: "", AccountID: "a1", Model: "ide-x",
		Endpoint: "/v1/chat/completions", Status: 200, PromptTokens: 10, CompletionTokens: 5,
		CachedTokens: 2, FirstToken: 12, LatencyMS: 20, SourceIP: "127.0.0.1", Client: "api",
	})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if row, err := queryRowMap(db.Read(), "SELECT * FROM usage_events WHERE request_id = 'req_test'"); err == nil && row != nil {
			if asInt64(row["total_tokens"]) != 15 || asInt64(row["cached_tokens"]) != 2 {
				t.Fatalf("usage row mismatch: %+v", row)
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mux := http.NewServeMux()
	g.Routes(mux)
	req := httptest.NewRequest("GET", "/v1/usage/req_test", nil)
	req.Header.Set("Authorization", "Bearer sk-static")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("usage endpoint status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"total_tokens":15`) {
		t.Fatalf("unexpected usage payload: %s", rec.Body.String())
	}
	var _ = errors.New
	var _ = sql.ErrNoRows
}
