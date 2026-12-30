package trae

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/convkey"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// 隐式会话（无 X-Conversation-Id）：网关第 1 轮按「不含助手回复」的临时键计算 convKey，
// 第 2 轮请求历史带上助手回复后会算出不同的完整键。后端在第 1 轮完成后必须把会话同时落到完整键下，
// 否则第 2 轮找不到可续聊的服务端会话。
func TestV3ImplicitSessionPersistedUnderPostReplyKey(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if replyNativeState(w, r) {
			return
		}
		body := decodeCapturedNativeBody(t, r)
		mu.Lock()
		idx := len(bodies)
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: task_created\ndata: {\"task_id\":\"task-%d\",\"agent_run_id\":\"run-1\"}\n\n", idx+1)
		fmt.Fprintf(w, "event: history\ndata: {\"agent_type\":\"solo_agent\",\"agent_run_id\":\"run-1\",\"history_data\":{\"history_id\":\"h%d-a\",\"source\":\"user_input\"}}\n\n", idx+1)
		fmt.Fprintf(w, "event: history\ndata: {\"agent_type\":\"solo_agent\",\"agent_run_id\":\"run-1\",\"history_data\":{\"history_id\":\"h%d-b\",\"source\":\"llm_default\"}}\n\n", idx+1)
		_, _ = io.WriteString(w, "event: text_delta\ndata: {\"delta\":\"ok\"}\n\n")
		_, _ = io.WriteString(w, "event: done\ndata: {}\n\n")
	}))
	defer server.Close()

	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{
		ModelGateway: server.URL, UsageAPIHost: server.URL, NativeTools: true, NativeV5: false,
		NativeContinuation: true, NativeRetries: 0, NativeHistoryTTL: config.SecondsPerDay,
	}, db)
	p.billing = nil
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rec := addTestAccount(t, p, "user-ck", time.Now().Unix()+3600)
	// 目录里需要有 ide-m1，模型解析才能命中 chat_v3。
	catalogPayload := `{"groups":{"ide":{"models":[` +
		`{"config_name":"m1","display_name":"M1","provider_models":["m1"],"functions":["chat_v3"],"max_context":128000}` +
		`]}}}`
	if _, err := db.Write().ExecContext(ctx,
		"INSERT INTO model_catalog_snapshot(scope, payload, fetched_at, account_id) VALUES('ide',?,?,?)",
		catalogPayload, time.Now().Unix(), "acct"); err != nil {
		t.Fatalf("insert catalog: %v", err)
	}
	acct := &model.AccountRef{ID: rec.ID, Provider: "trae", UserID: rec.UserID}
	tools := v5TestTool()

	const namespace = "ns-conv"
	round1 := []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "q1"}}}}
	provisionalKey := convkey.MaterialFromMessages(namespace, "", round1).Key()
	req1 := &model.ChatRequest{RequestID: "req-ck-1", ConversationID: provisionalKey, Model: "ide-m1", Stream: true, Tools: tools,
		ConversationNamespace: namespace, Messages: round1}
	stream1, err := p.OpenChat(ctx, req1, acct)
	if err != nil {
		t.Fatalf("OpenChat turn1: %v", err)
	}
	drainTestStream(t, ctx, stream1)

	// 第 1 轮完成后：临时键与完整键（含首条助手回复 "ok"）下都必须有 native_sessions 行，且指向同一服务端会话。
	fullKey := convkey.MaterialFromMessages(namespace, "", append(round1,
		model.Message{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "ok"}}})).Key()
	if fullKey == provisionalKey {
		t.Fatalf("full key must differ from provisional key")
	}
	convID, _ := bodies[0]["conversation_id"].(string)
	for _, key := range []string{provisionalKey, fullKey} {
		list, err := p.nativeSessions.ListMeta(ctx, key)
		if err != nil || len(list) == 0 {
			t.Fatalf("no native_sessions row under key %s (err=%v, n=%d)", key, err, len(list))
		}
		if list[0].ConversationID != convID || convID == "" {
			t.Fatalf("session under %s points to %q, want %q", key, list[0].ConversationID, convID)
		}
		if list[0].ContSig != assistantTextSig("ok") {
			t.Fatalf("session under %s cont_sig mismatch", key)
		}
	}

	// 第 2 轮：网关按完整键下发，历史里带上助手回复 "ok"，应续聊同一服务端会话（conversation_id 复用 + history_id_list）。
	round2 := append(append([]model.Message(nil), round1...),
		model.Message{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "ok"}}},
		model.Message{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "q2"}}})
	req2 := &model.ChatRequest{RequestID: "req-ck-2", ConversationID: fullKey, Model: "ide-m1", Stream: true, Tools: tools,
		ConversationNamespace: namespace, Messages: round2}
	stream2, err := p.OpenChat(ctx, req2, acct)
	if err != nil {
		t.Fatalf("OpenChat turn2: %v", err)
	}
	drainTestStream(t, ctx, stream2)
	mu.Lock()
	defer mu.Unlock()
	b2 := bodies[1]
	if got, _ := b2["conversation_id"].(string); got != convID {
		t.Fatalf("turn2 should resume conversation %q under full key, got %q", convID, got)
	}
	if got := capturedStringList(b2["history_id_list"]); len(got) != 2 {
		t.Fatalf("turn2 history_id_list = %v, want 2 ids", got)
	}
	prompt := capturedUserText(b2, "user_input", "messages")
	if !strings.Contains(prompt, "q2") || strings.Contains(prompt, "q1") {
		t.Fatalf("turn2 prompt should carry only the new message, got %q", prompt)
	}
}

// 显式会话（网关未透传 namespace）不做二次落库；助手回复为空也不做。
func TestPostReplyConversationKeyGuards(t *testing.T) {
	p := &Provider{}
	if _, ok := p.postReplyConversationKey(&model.ChatRequest{ConversationID: "x"}, "text"); ok {
		t.Fatalf("explicit session (no namespace) must not produce a post-reply key")
	}
	if _, ok := p.postReplyConversationKey(&model.ChatRequest{ConversationNamespace: "ns"}, "  "); ok {
		t.Fatalf("empty assistant text must not produce a post-reply key")
	}
	key, ok := p.postReplyConversationKey(&model.ChatRequest{ConversationNamespace: "ns", ConversationUser: "u",
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "q"}}}}}, "a")
	if !ok {
		t.Fatalf("expected post-reply key")
	}
	want := convkey.MaterialFromMessages("ns", "u", []model.Message{
		{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "q"}}},
		{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "a"}}},
	}).Key()
	if key != want {
		t.Fatalf("post-reply key = %s, want %s", key, want)
	}
}
