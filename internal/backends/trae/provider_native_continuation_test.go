package trae

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// decodeCapturedNativeBody 解密测试服务器收到的 masticate 加密请求体（V3/V5 同一套协议）。
func decodeCapturedNativeBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	pin, _ := hex.DecodeString(r.Header.Get("x-request-pin"))
	master, _ := hex.DecodeString(config.TraeNativeMasterKeyHex)
	if len(master) != 32 || len(pin) != 8 {
		t.Fatalf("bad crypto headers: pin=%q master=%d", r.Header.Get("x-request-pin"), len(master))
	}
	key := append([]byte(nil), master...)
	for i := 0; i < 8; i++ {
		key[i] ^= pin[i]
	}
	s := string(raw)
	if len(s) < 16 {
		t.Fatalf("body too short: %d", len(s))
	}
	nonce, err := base64.StdEncoding.DecodeString(s[:16])
	if err != nil {
		t.Fatalf("decode nonce: %v", err)
	}
	sealed, err := base64.StdEncoding.DecodeString(s[16:])
	if err != nil {
		t.Fatalf("decode sealed: %v", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("gcm: %v", err)
	}
	plain, err := gcm.Open(nil, nonce, sealed, []byte(r.Header.Get("x-requested-at")))
	if err != nil {
		t.Fatalf("decrypt body: %v", err)
	}
	if r.Header.Get("x-trae-body-encoding") == "zstd" {
		zr, zerr := zstd.NewReader(bytes.NewReader(plain))
		if zerr != nil {
			t.Fatalf("zstd reader: %v", zerr)
		}
		dec, derr := io.ReadAll(zr)
		zr.Close()
		if derr != nil {
			t.Fatalf("zstd decode: %v", derr)
		}
		plain = dec
	}
	var body map[string]any
	if err := json.Unmarshal(plain, &body); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	return body
}

// replyNativeState 为 V3 续聊握手的两个状态接口返回明文 JSON；命中时返回 true。
func replyNativeState(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/api/agent/v3/query_history_state":
		_, _ = io.WriteString(w, `{"missing":null,"code":null,"message":null}`)
		return true
	case "/api/agent/v3/sync_history_state":
		_, _ = io.WriteString(w, `{"code":null,"message":"History state synced successfully"}`)
		return true
	}
	return false
}

func capturedStringList(v any) []string {
	switch list := v.(type) {
	case []string:
		return list
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func capturedUserText(body map[string]any, keys ...string) string {
	var cur any = body
	for _, key := range keys {
		m, _ := cur.(map[string]any)
		if m == nil {
			return ""
		}
		cur = m[key]
	}
	msgs, _ := cur.([]any)
	var b strings.Builder
	for _, raw := range msgs {
		m, _ := raw.(map[string]any)
		if m == nil {
			continue
		}
		if text, ok := m["text_content"].(string); ok {
			b.WriteString(text)
		}
	}
	return b.String()
}

func TestV3ServerContinuationUsesHistoryIDList(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	replies := []string{"answer one", "answer two", "answer three"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if replyNativeState(w, r) {
			return
		}
		if r.URL.Path != "/api/agent/v3/create_agent_task" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body := decodeCapturedNativeBody(t, r)
		mu.Lock()
		idx := len(bodies)
		bodies = append(bodies, body)
		mu.Unlock()
		reply := replies[idx%len(replies)]
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: task_created\ndata: {\"task_id\":\"task-%d\",\"agent_run_id\":\"run-1\"}\n\n", idx+1)
		fmt.Fprintf(w, "event: history\ndata: {\"agent_type\":\"solo_agent\",\"agent_run_id\":\"run-1\",\"history_data\":{\"history_id\":\"h%d-a\",\"source\":\"user_input\"}}\n\n", idx+1)
		fmt.Fprintf(w, "event: history\ndata: {\"agent_type\":\"solo_agent\",\"agent_run_id\":\"run-1\",\"history_data\":{\"history_id\":\"h%d-b\",\"source\":\"llm_default\"}}\n\n", idx+1)
		fmt.Fprintf(w, "event: text_delta\ndata: {\"delta\":%q}\n\n", reply)
		_, _ = io.WriteString(w, "event: done\ndata: {}\n\n")
	}))
	defer server.Close()

	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{
		ModelGateway: server.URL, UsageAPIHost: server.URL, NativeTools: true, NativeV5: false, NativeContinuation: true, NativeRetries: 0,
	}, db)
	p.billing = nil
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rec := addTestAccount(t, p, "user-v3-cont", time.Now().Unix()+3600)
	insertTestCatalog(t, p, "m1")
	acct := &model.AccountRef{ID: rec.ID, Provider: "trae", UserID: rec.UserID}
	tools := v5TestTool()
	convKey := "conv-v3-cont"

	req1 := &model.ChatRequest{RequestID: "req-v3-cont-1", ConversationID: convKey, Model: "ide-m1", Stream: true, Tools: tools,
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "first question"}}}}}
	stream1, err := p.OpenChat(ctx, req1, acct)
	if err != nil {
		t.Fatalf("OpenChat turn1: %v", err)
	}
	if text := drainTestStream(t, ctx, stream1); text != "answer one" {
		t.Fatalf("turn1 text = %q", text)
	}
	if len(bodies) != 1 {
		t.Fatalf("bodies after turn1 = %d", len(bodies))
	}
	convID, _ := bodies[0]["conversation_id"].(string)
	if convID == "" || len(capturedStringList(bodies[0]["history_id_list"])) != 0 {
		t.Fatalf("turn1 body should be a fresh conversation without history_id_list: %+v", bodies[0])
	}

	list, err := p.nativeSessions.List(ctx, convKey)
	if err != nil || len(list) != 1 {
		t.Fatalf("sessions after turn1 = %d err=%v", len(list), err)
	}
	sess := list[0]
	if sess.ConversationID != convID || len(sess.HistoryIDs) != 2 || sess.HistoryIDs[0] != "h1-a" || sess.HistoryIDs[1] != "h1-b" {
		t.Fatalf("session after turn1 = %+v", sess)
	}
	if sess.ContSig == "" || sess.UserMessageID == "" || len(sess.Pending) != 0 {
		t.Fatalf("session after turn1 missing continuation state: %+v", sess)
	}

	req2 := &model.ChatRequest{RequestID: "req-v3-cont-2", ConversationID: convKey, Model: "ide-m1", Stream: true, Tools: tools,
		Messages: []model.Message{
			{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "first question"}}},
			{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "answer one"}}},
			{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "second question"}}},
		}}
	stream2, err := p.OpenChat(ctx, req2, acct)
	if err != nil {
		t.Fatalf("OpenChat turn2: %v", err)
	}
	if text := drainTestStream(t, ctx, stream2); text != "answer two" {
		t.Fatalf("turn2 text = %q", text)
	}
	if len(bodies) != 2 {
		t.Fatalf("bodies after turn2 = %d", len(bodies))
	}
	b2 := bodies[1]
	if got, _ := b2["conversation_id"].(string); got != convID {
		t.Fatalf("turn2 conversation_id = %q, want reused %q", got, convID)
	}
	sessionID, _ := b2["session_id"].(string)
	if sessionID == "" || sessionID == convID {
		t.Fatalf("turn2 session_id = %q, want new per-turn session id", sessionID)
	}
	if got := capturedStringList(b2["history_id_list"]); len(got) != 2 || got[0] != "h1-a" || got[1] != "h1-b" {
		t.Fatalf("turn2 history_id_list = %v, want [h1-a h1-b]", got)
	}
	prompt := capturedUserText(b2, "user_input", "messages")
	if !strings.Contains(prompt, "second question") || strings.Contains(prompt, "first question") {
		t.Fatalf("turn2 prompt should carry only the new user message, got %q", prompt)
	}
	list, _ = p.nativeSessions.List(ctx, convKey)
	if len(list) != 1 || len(list[0].HistoryIDs) != 4 || list[0].HistoryIDs[3] != "h2-b" {
		t.Fatalf("session after turn2 = %+v", list)
	}
	if list[0].ContSig != assistantTextSig("answer two") {
		t.Fatalf("session cont_sig after turn2 = %q, want answer two signature", list[0].ContSig)
	}

	// 客户端历史对不上（最后一条助手回复不同）时不能续聊，应回退全量重放的新会话。
	req3 := &model.ChatRequest{RequestID: "req-v3-cont-3", ConversationID: convKey, Model: "ide-m1", Stream: true, Tools: tools,
		Messages: []model.Message{
			{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "first question"}}},
			{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "edited answer"}}},
			{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "third question"}}},
		}}
	stream3, err := p.OpenChat(ctx, req3, acct)
	if err != nil {
		t.Fatalf("OpenChat turn3: %v", err)
	}
	if text := drainTestStream(t, ctx, stream3); text != "answer three" {
		t.Fatalf("turn3 text = %q", text)
	}
	b3 := bodies[2]
	if got, _ := b3["conversation_id"].(string); got == convID || got == "" {
		t.Fatalf("turn3 conversation_id = %q, want a fresh conversation", got)
	}
	if got := capturedStringList(b3["history_id_list"]); len(got) != 0 {
		t.Fatalf("turn3 history_id_list = %v, want empty on full replay", got)
	}
	prompt3 := capturedUserText(b3, "user_input", "messages")
	if !strings.Contains(prompt3, "first question") || !strings.Contains(prompt3, "third question") {
		t.Fatalf("turn3 prompt should be full replay, got %q", prompt3)
	}
}

func TestV5ServerContinuationResumesContext(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	replies := []string{"answer one", "answer two", "answer three"}
	contexts := []string{"ctx-1", "ctx-1", "ctx-3"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/v5/generate" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body := decodeCapturedNativeBody(t, r)
		mu.Lock()
		idx := len(bodies)
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		v5WriteSSE(w, "context_config", fmt.Sprintf(`{"context_id":"%s"}`, contexts[idx%len(contexts)]))
		v5WriteSSE(w, "history", fmt.Sprintf(`{"history":{"history_id":"hv%d-a"}}`, idx+1))
		v5WriteSSE(w, "history", fmt.Sprintf(`{"history":{"history_id":"hv%d-b"}}`, idx+1))
		v5WriteSSE(w, "output_text_delta", fmt.Sprintf(`{"delta":%q}`, replies[idx%len(replies)]))
		v5WriteSSE(w, "request_completion", `{"status":"completed","finish_reason":"stop"}`)
	}))
	defer server.Close()

	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{
		ModelGateway: server.URL, UsageAPIHost: server.URL, NativeTools: true, NativeV5: true, NativeContinuation: true, NativeRetries: 0,
	}, db)
	p.billing = nil
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rec := addTestAccount(t, p, "user-v5-cont", time.Now().Unix()+3600)
	insertTestCatalog(t, p, "m1")
	acct := &model.AccountRef{ID: rec.ID, Provider: "trae", UserID: rec.UserID}
	tools := v5TestTool()
	convKey := "conv-v5-cont"

	req1 := &model.ChatRequest{RequestID: "req-v5-cont-1", ConversationID: convKey, Model: "ide-m1", Stream: true, Tools: tools,
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "first question"}}}}}
	stream1, err := p.OpenChat(ctx, req1, acct)
	if err != nil {
		t.Fatalf("OpenChat turn1: %v", err)
	}
	if text := drainTestStream(t, ctx, stream1); text != "answer one" {
		t.Fatalf("turn1 text = %q", text)
	}
	if len(bodies) != 1 {
		t.Fatalf("bodies after turn1 = %d", len(bodies))
	}
	if cid, _ := bodies[0]["context_id"].(string); cid != "" {
		t.Fatalf("turn1 should be a fresh context, got context_id=%q", cid)
	}
	convID, _ := bodies[0]["turn"].(map[string]any)["conversation_id"].(string)
	if convID == "" {
		t.Fatalf("turn1 turn payload missing conversation_id: %+v", bodies[0]["turn"])
	}

	list, err := p.nativeSessions.List(ctx, convKey)
	if err != nil || len(list) != 1 {
		t.Fatalf("sessions after turn1 = %d err=%v", len(list), err)
	}
	sess := list[0]
	if sess.ContextID != "ctx-1" || len(sess.HistoryIDs) != 2 || sess.HistoryIDs[0] != "hv1-a" || sess.ContSig == "" || len(sess.Pending) != 0 {
		t.Fatalf("session after turn1 = %+v", sess)
	}

	req2 := &model.ChatRequest{RequestID: "req-v5-cont-2", ConversationID: convKey, Model: "ide-m1", Stream: true, Tools: tools,
		Messages: []model.Message{
			{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "first question"}}},
			{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "answer one"}}},
			{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "second question"}}},
		}}
	stream2, err := p.OpenChat(ctx, req2, acct)
	if err != nil {
		t.Fatalf("OpenChat turn2: %v", err)
	}
	if text := drainTestStream(t, ctx, stream2); text != "answer two" {
		t.Fatalf("turn2 text = %q", text)
	}
	if len(bodies) != 2 {
		t.Fatalf("bodies after turn2 = %d", len(bodies))
	}
	b2 := bodies[1]
	if cid, _ := b2["context_id"].(string); cid != "ctx-1" {
		t.Fatalf("turn2 context_id = %q, want ctx-1", cid)
	}
	if got := capturedStringList(b2["history_id_list"]); len(got) != 2 || got[0] != "hv1-a" || got[1] != "hv1-b" {
		t.Fatalf("turn2 history_id_list = %v, want [hv1-a hv1-b]", got)
	}
	prompt := capturedUserText(b2, "input", "user_message", "messages")
	if !strings.Contains(prompt, "second question") || strings.Contains(prompt, "first question") {
		t.Fatalf("turn2 prompt should carry only the new user message, got %q", prompt)
	}
	turn1ID, _ := bodies[0]["turn"].(map[string]any)["user_message_id"].(string)
	turn2ID, _ := b2["turn"].(map[string]any)["user_message_id"].(string)
	if turn2ID == "" || turn2ID == turn1ID {
		t.Fatalf("turn2 user_message_id = %q, want new id (turn1 %q)", turn2ID, turn1ID)
	}
	list, _ = p.nativeSessions.List(ctx, convKey)
	if len(list) != 1 || len(list[0].HistoryIDs) != 4 || list[0].HistoryIDs[3] != "hv2-b" {
		t.Fatalf("session after turn2 = %+v", list)
	}
	if list[0].ContSig != assistantTextSig("answer two") || list[0].ContextID != "ctx-1" {
		t.Fatalf("session after turn2 = %+v", list[0])
	}

	// 客户端历史对不上时回退全新上下文。
	req3 := &model.ChatRequest{RequestID: "req-v5-cont-3", ConversationID: convKey, Model: "ide-m1", Stream: true, Tools: tools,
		Messages: []model.Message{
			{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "first question"}}},
			{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "edited answer"}}},
			{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "third question"}}},
		}}
	stream3, err := p.OpenChat(ctx, req3, acct)
	if err != nil {
		t.Fatalf("OpenChat turn3: %v", err)
	}
	if text := drainTestStream(t, ctx, stream3); text != "answer three" {
		t.Fatalf("turn3 text = %q", text)
	}
	b3 := bodies[2]
	if cid, _ := b3["context_id"].(string); cid != "" {
		t.Fatalf("turn3 context_id = %q, want fresh context", cid)
	}
	if got := capturedStringList(b3["history_id_list"]); len(got) != 0 {
		t.Fatalf("turn3 history_id_list = %v, want empty", got)
	}
	prompt3 := capturedUserText(b3, "input", "user_message", "messages")
	if !strings.Contains(prompt3, "first question") || !strings.Contains(prompt3, "third question") {
		t.Fatalf("turn3 prompt should be full replay, got %q", prompt3)
	}
}

func TestV3HistoryMissingSwitchesAccountWithoutSameAccountReplay(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if replyNativeState(w, r) {
			return
		}
		if r.URL.Path != "/api/agent/v3/create_agent_task" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body := decodeCapturedNativeBody(t, r)
		mu.Lock()
		idx := len(bodies)
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if idx == 1 && len(capturedStringList(body["history_id_list"])) > 0 {
			// 第二次续聊请求：模拟服务端 history 失效。
			_, _ = io.WriteString(w, "event: missing_history\ndata: {\"history_ids\":[\"h1-a\"]}\n\n")
			return
		}
		fmt.Fprintf(w, "event: task_created\ndata: {\"task_id\":\"task-%d\",\"agent_run_id\":\"run-1\"}\n\n", idx+1)
		fmt.Fprintf(w, "event: history\ndata: {\"history_data\":{\"history_id\":\"h%d-a\"}}\n\n", idx+1)
		fmt.Fprintf(w, "event: history\ndata: {\"history_data\":{\"history_id\":\"h%d-b\"}}\n\n", idx+1)
		reply := "answer one"
		if idx > 0 {
			reply = "answer replay"
		}
		fmt.Fprintf(w, "event: text_delta\ndata: {\"delta\":%q}\n\n", reply)
		_, _ = io.WriteString(w, "event: done\ndata: {}\n\n")
	}))
	defer server.Close()

	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{
		ModelGateway: server.URL, UsageAPIHost: server.URL, NativeTools: true, NativeV5: false, NativeContinuation: true, NativeRetries: 0,
	}, db)
	p.billing = nil
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rec := addTestAccount(t, p, "user-v3-hm", time.Now().Unix()+3600)
	insertTestCatalog(t, p, "m1")
	acct := &model.AccountRef{ID: rec.ID, Provider: "trae", UserID: rec.UserID}
	tools := v5TestTool()
	convKey := "conv-v3-history-missing"

	req1 := &model.ChatRequest{RequestID: "req-hm-1", ConversationID: convKey, Model: "ide-m1", Stream: true, Tools: tools,
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "first question"}}}}}
	stream1, err := p.OpenChat(ctx, req1, acct)
	if err != nil {
		t.Fatalf("OpenChat turn1: %v", err)
	}
	if text := drainTestStream(t, ctx, stream1); text != "answer one" {
		t.Fatalf("turn1 text = %q", text)
	}

	req2 := &model.ChatRequest{RequestID: "req-hm-2", ConversationID: convKey, Model: "ide-m1", Stream: true, Tools: tools,
		Messages: []model.Message{
			{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "first question"}}},
			{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "answer one"}}},
			{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "second question"}}},
		}}
	stream2, err := p.OpenChat(ctx, req2, acct)
	if err != nil {
		t.Fatalf("OpenChat turn2: %v", err)
	}
	var gotErr *model.APIError
	for {
		ev, nerr := stream2.Next(ctx)
		if nerr == io.EOF {
			break
		}
		if nerr != nil {
			t.Fatalf("turn2 Next: %v", nerr)
		}
		if ev.Type == model.EventError {
			gotErr = ev.Err
		}
	}
	_ = stream2.Close()
	// 服务端找不到上下文：不再同账号重放，返回可换号错误交给网关换号后裁切重放。
	if gotErr == nil || gotErr.Code != "history_missing" || gotErr.Status != http.StatusBadGateway {
		t.Fatalf("turn2 error = %+v, want history_missing 502", gotErr)
	}
	if gotErr.AccountFault == nil || *gotErr.AccountFault {
		t.Fatalf("history_missing must not be account fault: %+v", gotErr)
	}
	if len(bodies) != 2 {
		t.Fatalf("bodies = %d, want 2 (initial create, continuation attempt) — no same-account replay", len(bodies))
	}
	if got := capturedStringList(bodies[1]["history_id_list"]); len(got) == 0 {
		t.Fatalf("second request should have used history_id_list: %+v", bodies[1])
	}
	// 本地坏会话应已清理，避免下次再续接同一个已丢的上游上下文。
	if list, lerr := p.nativeSessions.ListMeta(ctx, convKey); lerr != nil || len(list) != 0 {
		t.Fatalf("native sessions after missing_history = %v (err=%v), want empty", list, lerr)
	}
}

func TestV5BuildResumeBodyShape(t *testing.T) {
	turn := &upstream.NativeTurn{ContextID: "ctx", ConversationID: "conv", AgentRunID: "run", UserMessageID: "m1", HistoryIDs: []string{"h1", "h2"}}
	body := upstream.V5BuildResumeBody(turn, "hello", nil, upstream.V5BodyOptions{Effort: "high"})
	if body["context_id"] != "ctx" {
		t.Fatalf("context_id = %v", body["context_id"])
	}
	if got := capturedStringList(body["history_id_list"]); len(got) != 2 || got[0] != "h1" {
		t.Fatalf("history_id_list = %v", got)
	}
	input, _ := body["input"].(map[string]any)
	um, _ := input["user_message"].(map[string]any)
	msgs, _ := um["messages"].([]map[string]any)
	if len(msgs) != 1 || msgs[0]["text_content"] != "hello" {
		t.Fatalf("input.user_message.messages = %#v", um["messages"])
	}
	opts, _ := body["options"].(map[string]any)
	if opts["reasoning_effort_level"] != "high" {
		t.Fatalf("options = %v", body["options"])
	}
}

func TestNativeHistoryIDPlainAndEncrypted(t *testing.T) {
	plain := map[string]any{"history_data": map[string]any{"history_id": "h-plain"}}
	if got := upstream.NativeHistoryID(plain); got != "h-plain" {
		t.Fatalf("plain history id = %q", got)
	}
	if got := upstream.NativeHistoryID(map[string]any{"history_data": map[string]any{"source": "x"}}); got != "" {
		t.Fatalf("missing history id = %q", got)
	}
}

// 关闭 native_continuation 后保持原无状态行为：完成轮不落库、下轮不续聊。
func TestV5ContinuationDisabledKeepsStatelessBehavior(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeCapturedNativeBody(t, r)
		mu.Lock()
		idx := len(bodies)
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		v5WriteSSE(w, "context_config", `{"context_id":"ctx-off"}`)
		v5WriteSSE(w, "history", `{"history":{"history_id":"h-off-1"}}`)
		v5WriteSSE(w, "output_text_delta", `{"delta":"answer off"}`)
		v5WriteSSE(w, "request_completion", `{"status":"completed","finish_reason":"stop"}`)
		_ = idx
	}))
	defer server.Close()

	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{
		ModelGateway: server.URL, UsageAPIHost: server.URL, NativeTools: true, NativeV5: true, NativeRetries: 0,
	}, db) // NativeContinuation 未开启
	p.billing = nil
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rec := addTestAccount(t, p, "user-v5-off", time.Now().Unix()+3600)
	insertTestCatalog(t, p, "m1")
	acct := &model.AccountRef{ID: rec.ID, Provider: "trae", UserID: rec.UserID}
	tools := v5TestTool()
	convKey := "conv-v5-off"

	req1 := &model.ChatRequest{RequestID: "req-v5-off-1", ConversationID: convKey, Model: "ide-m1", Stream: true, Tools: tools,
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "first question"}}}}}
	stream1, err := p.OpenChat(ctx, req1, acct)
	if err != nil {
		t.Fatalf("OpenChat turn1: %v", err)
	}
	if text := drainTestStream(t, ctx, stream1); text != "answer off" {
		t.Fatalf("turn1 text = %q", text)
	}
	if list, _ := p.nativeSessions.List(ctx, convKey); len(list) != 0 {
		t.Fatalf("disabled continuation must not save completed turns: %+v", list)
	}

	req2 := &model.ChatRequest{RequestID: "req-v5-off-2", ConversationID: convKey, Model: "ide-m1", Stream: true, Tools: tools,
		Messages: []model.Message{
			{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "first question"}}},
			{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "answer off"}}},
			{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "second question"}}},
		}}
	stream2, err := p.OpenChat(ctx, req2, acct)
	if err != nil {
		t.Fatalf("OpenChat turn2: %v", err)
	}
	if text := drainTestStream(t, ctx, stream2); text != "answer off" {
		t.Fatalf("turn2 text = %q", text)
	}
	if len(bodies) != 2 {
		t.Fatalf("bodies = %d", len(bodies))
	}
	b2 := bodies[1]
	if cid, _ := b2["context_id"].(string); cid != "" {
		t.Fatalf("disabled continuation sent context_id %q", cid)
	}
	if got := capturedStringList(b2["history_id_list"]); len(got) != 0 {
		t.Fatalf("disabled continuation sent history_id_list = %v", got)
	}
	prompt := capturedUserText(b2, "input", "user_message", "messages")
	if !strings.Contains(prompt, "first question") || !strings.Contains(prompt, "second question") {
		t.Fatalf("disabled continuation should full replay, got %q", prompt)
	}
}
