package trae

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

type fakeEventStream struct {
	events []model.ChatEvent
	idx    int
}

func (f *fakeEventStream) Next(ctx context.Context) (model.ChatEvent, error) {
	if f.idx >= len(f.events) {
		return model.ChatEvent{}, io.EOF
	}
	ev := f.events[f.idx]
	f.idx++
	return ev, nil
}

func (f *fakeEventStream) Close() error { return nil }

func TestBindOnFirstStreamPayloadOnly(t *testing.T) {
	nonPayload := []model.ChatEvent{
		{Type: model.EventQueueWait, QueuePosition: 3},
		{Type: model.EventQueueContinue},
		{Type: model.EventUsage, Usage: &model.Usage{PromptTokens: 10}},
		{Type: model.EventFinish, FinishReason: "stop"},
		{Type: model.EventTextDelta, Text: ""},
		{Type: model.EventReasoningDelta, Reasoning: ""},
		{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{}},
	}
	bound := false
	stream := &bindOnFirstStream{inner: &fakeEventStream{events: nonPayload}, bind: func() { bound = true }}
	for {
		_, err := stream.Next(context.Background())
		if err != nil {
			break
		}
	}
	if bound {
		t.Fatal("account must not bind on non-payload events")
	}

	cases := []model.ChatEvent{
		{Type: model.EventTextDelta, Text: "hi"},
		{Type: model.EventReasoningDelta, Reasoning: "think"},
		{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{ID: "c1", Name: "Read"}},
		{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Arguments: "{"}},
	}
	for i, payload := range cases {
		bound = false
		events := []model.ChatEvent{
			{Type: model.EventQueueWait},
			{Type: model.EventUsage, Usage: &model.Usage{PromptTokens: 1}},
			payload,
		}
		stream = &bindOnFirstStream{inner: &fakeEventStream{events: events}, bind: func() { bound = true }}
		for {
			_, err := stream.Next(context.Background())
			if err != nil {
				break
			}
		}
		if !bound {
			t.Fatalf("case %d: account should bind on payload %#v", i, payload)
		}
	}
}

func TestNativeBillingWeightUsesCalibratedCoefficients(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	if err := db.SetSetting(ctx, "billing:estimate_coef", `{"a":10,"b":2,"c":30}`); err != nil {
		t.Fatalf("set coef: %v", err)
	}
	got := nativeBillingWeight(db, 1000, 200, 300)
	want := 10.0*800 + 2.0*200 + 30.0*300
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("weight = %v, want %v", got, want)
	}
	if got := nativeBillingWeight(db, 0, 10, 10); got != 0 {
		t.Fatalf("prompt<=0 weight = %v, want 0", got)
	}
	if got := nativeBillingWeight(db, 100, 999, 0); got != 200 {
		t.Fatalf("cached clamp weight = %v, want 200", got)
	}
}

func TestMergeTextHistoryBudgetNoCapFloor(t *testing.T) {
	if got := mergeTextHistoryBudget(0, 10_000_000); got != 10_000_000 {
		t.Fatalf("large measured budget = %d, must not be capped", got)
	}
	if got := mergeTextHistoryBudget(0, 100); got != 100 {
		t.Fatalf("small measured budget = %d, must not be floored", got)
	}
	if got := mergeTextHistoryBudget(500_000, 100); got != 100 {
		t.Fatalf("merged min budget = %d, want 100", got)
	}
	if got := mergeTextHistoryBudget(500_000, 1_000_000); got != 500_000 {
		t.Fatalf("configured budget = %d, want 500000", got)
	}
}

func TestLoadCatalogTopLevelFields(t *testing.T) {
	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{}, db)
	ctx := context.Background()
	p.catalogCache.Put(ctx, "ide", map[string]any{
		"groups": map[string]any{"ide": map[string]any{"models": []any{}, "model_count": 2}},
		"errors": map[string]any{"ide": "bad"}, "fetched_at": int64(100),
	}, "acct")
	p.catalogCache.Put(ctx, "web", map[string]any{
		"groups": map[string]any{"remote": map[string]any{"models": []any{}, "model_count": 1}},
		"errors": map[string]any{"remote": "web-bad"}, "fetched_at": int64(200),
	}, "acct")
	catalog, err := p.loadCatalog(ctx)
	if err != nil {
		t.Fatalf("loadCatalog: %v", err)
	}
	if catalog["model_count"] != 3 {
		t.Fatalf("model_count = %#v, want 3", catalog["model_count"])
	}
	if catalog["fetched_at"] != int64(200) {
		t.Fatalf("fetched_at = %#v, want 200", catalog["fetched_at"])
	}
	errs, _ := catalog["errors"].(map[string]any)
	if errs["ide"] != "bad" || errs["remote"] != "web-bad" {
		t.Fatalf("errors = %#v", catalog["errors"])
	}
}

func TestRefreshCatalogRotatesAndReturnsTopLevelFields(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/models"):
			_, _ = w.Write([]byte(`{"data":{"list":[{"function":"solo_agent_remote","models":[{"config_name":"web-m1"}]}]}}`))
		case strings.Contains(r.URL.Path, "batch_get_detail_param"):
			_, _ = w.Write([]byte(`{"function_configs":[{"function":"chat_v3","config_info_list":[{"usage":"chat_completion","config_name":"ide-m1"}]},{"function":"solo_agent","config_info_list":[]},{"function":"builder_v3","config_info_list":[]}]}`))
		default:
			_, _ = w.Write([]byte(`{"config_info_list":[]}`))
		}
	}))
	defer server.Close()
	db := newTestDB(t)
	cfg := &config.Config{
		ModelGateway: server.URL, WebAPIBase: server.URL, UsageAPIHost: server.URL,
		IDEVersionCode: "20261216", SoloVersionCode: "20261216", RemoteVersionCode: "0", WorkVersionCode: "0",
	}
	p := newTestProvider(t, cfg, db)
	ctx := context.Background()
	rec1 := addTestAccount(t, p, "user-1", time.Now().Unix()+3600)
	rec2 := addTestAccount(t, p, "user-2", time.Now().Unix()+3600)
	orderRaw, _ := json.Marshal(map[string]any{"order": []string{rec2.ID, rec1.ID}, "cursor": 0})
	if err := p.accounts.SetSetting(ctx, "catalog:rotate", string(orderRaw)); err != nil {
		t.Fatalf("set catalog order: %v", err)
	}
	result, err := p.RefreshCatalog(ctx, true)
	if err != nil {
		t.Fatalf("RefreshCatalog: %v", err)
	}
	if result["account_id"] != rec2.ID {
		t.Fatalf("account_id = %v, want rotated %s", result["account_id"], rec2.ID)
	}
	if result["model_count"] != 3 {
		t.Fatalf("model_count = %#v, want 3", result["model_count"])
	}
	if _, ok := result["errors"].(map[string]any); !ok {
		t.Fatalf("errors missing or wrong type: %#v", result["errors"])
	}
	if ts := catalogTimestamp(result["fetched_at"]); ts <= 0 {
		t.Fatalf("fetched_at = %#v, want positive", result["fetched_at"])
	}
	raw := p.accounts.GetSetting(ctx, "catalog:rotate")
	if !strings.Contains(raw, rec1.ID) || !strings.Contains(raw, rec2.ID) {
		t.Fatalf("catalog order not persisted: %q", raw)
	}
}

func TestCreateBodyPromptChars(t *testing.T) {
	prompt := "你好abc"
	body := map[string]any{"user_input": map[string]any{"messages": []map[string]any{{"type": "text", "text_content": prompt}}}}
	if got := createBodyPromptChars(body); got != len([]rune(prompt)) {
		t.Fatalf("prompt chars = %d, want %d", got, len([]rune(prompt)))
	}
}

func TestV3CreateRecordsMeasuredHistoryRatio(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: token_usage\ndata: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n"))
		_, _ = w.Write([]byte("event: done\ndata: {}\n\n"))
	}))
	defer server.Close()
	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{ModelGateway: server.URL, NativeTools: true, NativeRetries: 0}, db)
	p.billing = nil
	ctx := context.Background()
	key := "round3-v3-ratio"
	prompt := "1234567890abcdefghijklmn"
	body := upstream.NativeCreateBody(&upstream.ResolvedModel{ConfigName: "cfg"}, p.cfg, account.DeviceProfile{DeviceID: "dev"}, "conv-v3", prompt, nil, "", nil, "conv-v3")
	turn := &upstream.NativeTurn{ConversationID: "conv-v3", SessionID: "conv-v3", RequestSeq: 1, Protocol: "v3"}
	req := &model.ChatRequest{ConversationID: key, RequestID: "req-v3", Model: "ide-m"}
	acct := &model.AccountRef{ID: "acct-1", UserID: "user-1"}
	stream, ok := p.startNativeV3Stream(ctx, req, acct, "tok", account.DeviceProfile{DeviceID: "dev"}, key, "ide-m", turn, body, upstream.NativeCreatePath, false, nil, nil, 0, nil)
	if !ok || stream == nil {
		t.Fatalf("startNativeV3Stream ok=%v stream=%v", ok, stream)
	}
	_ = stream.Close()
	ratio, source := upstream.TextHistoryRatioFor(key)
	if source != "measured" || math.Abs(ratio-2.4) > 1e-6 {
		t.Fatalf("ratio = %v source=%s, want measured 2.4", ratio, source)
	}
}

func TestV3CommitRequestRejectionFallsBack(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: error\ndata: {\"code\":\"4001\",\"message\":\"invalid parameter\"}\n\n"))
	}))
	defer server.Close()
	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{ModelGateway: server.URL, NativeTools: true, NativeRetries: 0}, db)
	p.billing = nil
	ctx := context.Background()
	turn := &upstream.NativeTurn{ConversationID: "conv-commit", SessionID: "conv-commit", TaskID: "task-1", RequestSeq: 2, Protocol: "v3"}
	req := &model.ChatRequest{ConversationID: "conv-commit", RequestID: "req-commit", Model: "ide-m"}
	acct := &model.AccountRef{ID: "acct-1", UserID: "user-1"}
	fallback := &fakeEventStream{events: []model.ChatEvent{{Type: model.EventTextDelta, Text: "fallback"}}}
	stream, ok := p.startNativeV3Stream(ctx, req, acct, "tok", account.DeviceProfile{DeviceID: "dev"}, "conv-commit", "ide-m", turn, map[string]any{}, upstream.NativeCommitPath, true, nil, nil, 0, func() (model.ChatStream, error) {
		return fallback, nil
	})
	if !ok || stream != fallback {
		t.Fatalf("commit request rejection should return text fallback: ok=%v stream=%v", ok, stream)
	}
}

func TestRequestUpstreamSessionIDPrefersGatewayValue(t *testing.T) {
	if got := requestUpstreamSessionID(&model.ChatRequest{UpstreamSessionID: "  sess-round3  ", ConversationID: "conv", RequestID: "req"}); got != "sess-round3" {
		t.Fatalf("session id = %q, want gateway value", got)
	}
	validUUID := func(s string) bool {
		parts := strings.Split(s, "-")
		if len(parts) != 5 {
			return false
		}
		for i, size := range []int{8, 4, 4, 4, 12} {
			if len(parts[i]) != size {
				return false
			}
			for _, ch := range parts[i] {
				if !strings.ContainsRune("0123456789abcdef", ch) {
					return false
				}
			}
		}
		return true
	}
	a := requestUpstreamSessionID(&model.ChatRequest{ConversationID: "conv", RequestID: "req"})
	b := requestUpstreamSessionID(nil)
	if !validUUID(a) || !validUUID(b) {
		t.Fatalf("generated ids must be UUIDs: %q %q", a, b)
	}
	if a == b {
		t.Fatalf("generated ids should differ: %q", a)
	}
}

func TestTextFallbackUsesUpstreamSessionID(t *testing.T) {
	captured := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "llm_raw_chat") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		select {
		case captured <- body:
		default:
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: text_delta\ndata: {\"delta\":\"ok\"}\n\nevent: done\ndata: {}\n\n")
	}))
	defer server.Close()
	db := newTestDB(t)
	cfg := &config.Config{ModelGateway: server.URL}
	p := newTestProvider(t, cfg, db)
	p.billing = nil
	ctx := context.Background()
	rec := addTestAccount(t, p, "user-text", time.Now().Unix()+3600)
	payload := `{"groups":{"ide":{"models":[{"config_name":"m1","display_name":"M1","provider_models":["m1"],"functions":["chat_v3"],"max_context":128000}]}}}`
	if _, err := db.Write().ExecContext(ctx,
		"INSERT INTO model_catalog_snapshot(scope, payload, fetched_at, account_id) VALUES('ide',?,?,?)",
		payload, time.Now().Unix(), rec.ID); err != nil {
		t.Fatalf("insert catalog: %v", err)
	}
	req := &model.ChatRequest{
		RequestID: "req-text", ConversationID: "conv-text", UpstreamSessionID: "upstream-session-round3",
		Model: "ide-m1", Stream: true, Provider: "trae",
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
	}
	acct := &model.AccountRef{ID: rec.ID, Provider: "trae", UserID: rec.UserID}
	stream, err := p.OpenChat(ctx, req, acct)
	if err != nil {
		t.Fatalf("OpenChat: %v", err)
	}
	defer stream.Close()
	for {
		if _, err := stream.Next(ctx); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatalf("stream.Next: %v", err)
		}
	}
	var body map[string]any
	select {
	case body = <-captured:
	default:
		t.Fatal("text channel request was not observed")
	}
	if body["session_id"] != "upstream-session-round3" || body["conversation_id"] != "upstream-session-round3" {
		t.Fatalf("body session = %v/%v, want upstream session id", body["session_id"], body["conversation_id"])
	}
}

func TestForceNativeBypassesNativeToolsGates(t *testing.T) {
	tool := model.Tool{Type: "function", Function: model.ToolFunctionDefinition{Name: "get_current_time"}}
	cfg := &config.Config{NativeTools: false}
	resolved := &upstream.ResolvedModel{Channel: "ide"}
	req := &model.ChatRequest{Model: "ide-m", Tools: []model.Tool{tool}}
	if nativeChannelAllowed(cfg, req, resolved) {
		t.Fatal("native channel must stay disabled when native_tools=false")
	}
	req.ForceNative = true
	if !nativeChannelAllowed(cfg, req, resolved) {
		t.Fatal("ForceNative should allow native channel even when native_tools=false")
	}
	req.ToolChoice = &model.ToolChoice{Mode: "none"}
	if nativeChannelAllowed(cfg, req, resolved) {
		t.Fatal("tool_choice=none must still disable native channel")
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: token_usage\ndata: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n"))
		_, _ = w.Write([]byte("event: done\ndata: {}\n\n"))
	}))
	defer server.Close()
	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{ModelGateway: server.URL, NativeTools: false, NativeRetries: 0}, db)
	p.billing = nil
	ctx := context.Background()
	body := upstream.NativeCreateBody(&upstream.ResolvedModel{ConfigName: "cfg"}, p.cfg, account.DeviceProfile{DeviceID: "dev"}, "conv-force", "hi", nil, "", nil, "conv-force")
	turn := &upstream.NativeTurn{ConversationID: "conv-force", SessionID: "conv-force", RequestSeq: 1, Protocol: "v3"}
	acct := &model.AccountRef{ID: "acct-1", UserID: "user-1"}
	forceReq := &model.ChatRequest{ConversationID: "conv-force", RequestID: "req-force", Model: "ide-m", ForceNative: true}
	stream, ok := p.startNativeV3Stream(ctx, forceReq, acct, "tok", account.DeviceProfile{DeviceID: "dev"}, "conv-force", "ide-m", turn, body, upstream.NativeCreatePath, false, nil, nil, 0, nil)
	if !ok || stream == nil {
		t.Fatalf("ForceNative should bypass NativeTools guard: ok=%v stream=%v", ok, stream)
	}
	_ = stream.Close()
	disabledReq := &model.ChatRequest{ConversationID: "conv-disabled", RequestID: "req-disabled", Model: "ide-m"}
	if stream, ok := p.startNativeV3Stream(ctx, disabledReq, acct, "tok", account.DeviceProfile{DeviceID: "dev"}, "conv-disabled", "ide-m", turn, body, upstream.NativeCreatePath, false, nil, nil, 0, nil); ok || stream != nil {
		t.Fatalf("NativeTools guard should still reject when ForceNative=false: ok=%v stream=%v", ok, stream)
	}
}

func TestRefreshAccountTokenHonorsDisabledSwitch(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer server.Close()
	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{TokenRefreshEnabled: false}, db)
	ctx := context.Background()
	rec, _, err := p.accounts.AddManual(ctx, account.ManualAccount{
		UserID: "user-refresh", Token: "tok", RefreshToken: "ref", Host: server.URL,
		TokenExpiresAt: time.Now().Unix() + 30, RefreshExpiresAt: time.Now().Unix() + 3600,
	})
	if err != nil {
		t.Fatalf("add account: %v", err)
	}
	if res, err := p.refresher.Refresh(ctx, rec.ID, false); err != nil || !res.Skipped || res.Message != "token refresh disabled" {
		t.Fatalf("background refresh should honor switch: res=%+v err=%v", res, err)
	}
	res, err := p.RefreshAccountToken(ctx, rec.ID, false)
	if err != nil {
		t.Fatalf("RefreshAccountToken: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("RefreshAccountToken must honor token_refresh_enabled, got %d upstream attempt(s): %+v", hits.Load(), res)
	}
	if !res.Skipped || res.Message != "token refresh disabled" {
		t.Fatalf("RefreshAccountToken should be skipped by disabled switch: %+v", res)
	}
}
