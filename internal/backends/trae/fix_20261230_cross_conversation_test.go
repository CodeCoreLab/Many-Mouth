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

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestContinuationTailRejectsSameReplyDifferentHistory(t *testing.T) {
	histA := []model.Message{
		{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "对话A的秘密代号是ALPHA"}}},
		{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "好的"}}},
	}
	histB := []model.Message{
		{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "对话B的秘密代号是BETA"}}},
		{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "好的"}}},
	}
	reqA := append(append([]model.Message(nil), histA...), model.Message{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "代号是什么？"}}})
	reqB := append(append([]model.Message(nil), histB...), model.Message{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "代号是什么？"}}})

	contSig := assistantTextSig("好的")
	chainA := historyChainSig(histA)

	if tail, ok := continuationTail(reqA, contSig, chainA); !ok || len(tail) != 1 {
		t.Fatalf("matching chain must continue, ok=%v tail=%d", ok, len(tail))
	}
	if _, ok := continuationTail(reqB, contSig, chainA); ok {
		t.Fatal("same assistant text with different earlier history must NOT continue")
	}
	if _, ok := continuationTail(reqA, contSig, ""); ok {
		t.Fatal("legacy session without chain_sig must NOT continue")
	}
}

func TestAcquireUpstreamSessionMutualExclusion(t *testing.T) {
	p := &Provider{}
	r1 := p.acquireUpstreamSession("acct-1", "srv-conv-1")
	if r1 == nil {
		t.Fatal("first acquire should succeed")
	}
	if r2 := p.acquireUpstreamSession("acct-1", "srv-conv-1"); r2 != nil {
		t.Fatal("second acquire on same upstream conversation must be blocked")
	}
	// 不同账号的同名会话互不影响
	rOther := p.acquireUpstreamSession("acct-2", "srv-conv-1")
	if rOther == nil {
		t.Fatal("same conversation id on different account should not conflict")
	}
	rOther()
	r1()
	r1() // 幂等
	r3 := p.acquireUpstreamSession("acct-1", "srv-conv-1")
	if r3 == nil {
		t.Fatal("re-acquire after release should succeed")
	}
	r3()
}

func TestV3SameKeyBranchesDoNotCrossTalkOrBlockEachOther(t *testing.T) {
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
		fmt.Fprintf(w, "event: history\ndata: {\"agent_type\":\"solo_agent\",\"agent_run_id\":\"run-1\",\"history_data\":{\"history_id\":\"new-h%d-a\",\"source\":\"user_input\"}}\n\n", idx+1)
		fmt.Fprintf(w, "event: history\ndata: {\"agent_type\":\"solo_agent\",\"agent_run_id\":\"run-1\",\"history_data\":{\"history_id\":\"new-h%d-b\",\"source\":\"llm_default\"}}\n\n", idx+1)
		_, _ = io.WriteString(w, "event: text_delta\ndata: {\"delta\":\"答\"}\n\n")
		_, _ = io.WriteString(w, "event: done\ndata: {}\n\n")
	}))
	defer server.Close()

	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{
		ModelGateway: server.URL, UsageAPIHost: server.URL, NativeTools: true, NativeV5: false,
		NativeContinuation: true, NativeRetries: 0, NativeHistoryTTL: config.SecondsPerDay,
	}, db)
	p.billing = nil
	ctx := context.Background()
	acctID := "acct-branch"
	device := account.DeviceProfile{DeviceID: "dev"}
	resolved := &upstream.ResolvedModel{ConfigName: "m1"}
	tools := v5TestTool()
	convKey := "shared-conv-key"

	seed := func(convID, firstMsg string, withChain bool) {
		msgs := []model.Message{
			{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: firstMsg}}},
			{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "好的"}}},
		}
		chain := ""
		if withChain {
			chain = historyChainSig(msgs)
		}
		if err := p.nativeSessions.Save(ctx, &upstream.NativeSession{
			ConversationKey: convKey, ConversationID: convID, TaskID: "task-" + convID, AgentRunID: "run-" + convID,
			AccountID: acctID, RequestSeq: 1, Protocol: "v3", HistoryIDs: []string{"h-" + convID},
			Model: "ide-m1", ContSig: assistantTextSig("好的"), ChainSig: chain, UpdatedAt: time.Now().Unix(),
		}); err != nil {
			t.Fatalf("seed session %s: %v", convID, err)
		}
	}
	seed("conv-A", "对话A的秘密代号是ALPHA", true)
	seed("conv-B", "对话B的秘密代号是BETA", true)
	seed("conv-legacy", "旧会话没有链签名", false)

	acct := &model.AccountRef{ID: acctID, UserID: "user-1"}
	send := func(tag, firstMsg string, reqID string) map[string]any {
		before := len(bodies)
		req := &model.ChatRequest{
			RequestID: reqID, ConversationID: convKey, Model: "ide-m1", Tools: tools,
			Messages: []model.Message{
				{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: firstMsg}}},
				{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "好的"}}},
				{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: tag + "代号是什么？"}}},
			},
		}
		s, ok := p.openNativeV3Chat(ctx, req, acct, "tok", device, resolved, nil)
		if !ok || s == nil {
			t.Fatalf("openNativeV3Chat %s failed", reqID)
		}
		drainTestStream(t, ctx, s)
		mu.Lock()
		defer mu.Unlock()
		if len(bodies) != before+1 {
			t.Fatalf("expected 1 upstream create for %s, got %d", reqID, len(bodies)-before)
		}
		return bodies[before]
	}

	// 1. 分支 A 命中自己的 conv-A，不能串到同 assistant 回复的 conv-B。
	bA := send("A的", "对话A的秘密代号是ALPHA", "req-A")
	if got := bA["conversation_id"]; got != "conv-A" {
		t.Fatalf("branch A resumed %v, want conv-A", got)
	}
	if prompt := capturedUserText(bA, "user_input", "messages"); !strings.Contains(prompt, "A的代号是什么？") || strings.Contains(prompt, "BETA") {
		t.Fatalf("branch A prompt polluted: %q", prompt)
	}

	// 2. 分支 A 完成落库后，分支 B 的会话仍在且能续上自己的 conv-B。
	bB := send("B的", "对话B的秘密代号是BETA", "req-B")
	if got := bB["conversation_id"]; got != "conv-B" {
		t.Fatalf("branch B resumed %v, want conv-B", got)
	}

	// 3. 无 chain_sig 的旧会话记录不做服务端续聊，回退全量重放（新 conversation_id + 完整历史）。
	bLegacy := send("旧", "旧会话没有链签名", "req-legacy")
	if got := bLegacy["conversation_id"]; got == "conv-legacy" {
		t.Fatal("legacy session without chain_sig must not resume")
	}
	if prompt := capturedUserText(bLegacy, "user_input", "messages"); !strings.Contains(prompt, "旧会话没有链签名") {
		t.Fatalf("legacy fallback should replay full history, got %q", prompt)
	}
}

func TestV3ResumeLeaseSkipsBusyUpstreamConversation(t *testing.T) {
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
		fmt.Fprintf(w, "event: history\ndata: {\"agent_type\":\"solo_agent\",\"agent_run_id\":\"run-1\",\"history_data\":{\"history_id\":\"h%d\",\"source\":\"user_input\"}}\n\n", idx+1)
		_, _ = io.WriteString(w, "event: text_delta\ndata: {\"delta\":\"ok\"}\n\nevent: done\ndata: {}\n\n")
	}))
	defer server.Close()

	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{
		ModelGateway: server.URL, UsageAPIHost: server.URL, NativeTools: true, NativeV5: false,
		NativeContinuation: true, NativeRetries: 0, NativeHistoryTTL: config.SecondsPerDay,
	}, db)
	p.billing = nil
	ctx := context.Background()
	convKey := "conv-lease-e2e"
	baseMsgs := []model.Message{
		{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "前缀"}}},
		{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "答1"}}},
	}
	if err := p.nativeSessions.Save(ctx, &upstream.NativeSession{
		ConversationKey: convKey, ConversationID: "srv-busy-conv", TaskID: "task-1", AgentRunID: "run-1",
		AccountID: "acct-1", Protocol: "v3", HistoryIDs: []string{"h1"},
		Model: "ide-m1", ContSig: assistantTextSig("答1"), ChainSig: historyChainSig(baseMsgs), UpdatedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// 模拟另一个正在跑的请求持有 srv-busy-conv 的租约。
	holdRelease := p.acquireUpstreamSession("acct-1", "srv-busy-conv")
	if holdRelease == nil {
		t.Fatal("expected to acquire lease")
	}

	msgs := append(append([]model.Message(nil), baseMsgs...), model.Message{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "新问题"}}})
	req := &model.ChatRequest{RequestID: "req-busy-1", ConversationID: convKey, Model: "ide-m1", Tools: v5TestTool(), Messages: msgs}
	acct := &model.AccountRef{ID: "acct-1", UserID: "user-1"}
	device := account.DeviceProfile{DeviceID: "dev"}
	resolved := &upstream.ResolvedModel{ConfigName: "m1"}

	s1, ok := p.openNativeV3Chat(ctx, req, acct, "tok", device, resolved, nil)
	if !ok || s1 == nil {
		t.Fatal("open busy turn failed")
	}
	drainTestStream(t, ctx, s1)
	// 租约被占用时不能往 srv-busy-conv 续写，必须开新会话全量重放。
	if got := bodies[0]["conversation_id"]; got == "srv-busy-conv" {
		t.Fatal("busy upstream conversation was resumed concurrently")
	}

	holdRelease()
	msgs2 := append(append([]model.Message(nil), baseMsgs...), model.Message{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "再问一次"}}})
	req2 := &model.ChatRequest{RequestID: "req-free-2", ConversationID: convKey, Model: "ide-m1", Tools: v5TestTool(), Messages: msgs2}
	s2, ok := p.openNativeV3Chat(ctx, req2, acct, "tok", device, resolved, nil)
	if !ok || s2 == nil {
		t.Fatal("open free turn failed")
	}
	drainTestStream(t, ctx, s2)
	if got := bodies[1]["conversation_id"]; got != "srv-busy-conv" {
		t.Fatalf("after lease release want resume srv-busy-conv, got %v", got)
	}
}
