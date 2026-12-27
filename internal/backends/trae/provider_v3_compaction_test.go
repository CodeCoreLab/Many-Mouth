package trae

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

func runV3NativePumpCollect(t *testing.T, extraSSE string, promptTokens int) (int, bool, string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if !strings.Contains(r.URL.Path, "/api/agent/v3/") {
			t.Errorf("unexpected non-V3 path hit: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: task_created\ndata: {\"task_id\":\"t-v3c\",\"conversation_id\":\"conv-v3-e2e-\u0061\",\"agent_run_id\":\"ar-1\"}\n\n")
		if extraSSE != "" {
			_, _ = io.WriteString(w, extraSSE)
		}
		_, _ = fmt.Fprintf(w, "event: token_usage\ndata: {\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":20,\"total_tokens\":%d}}\n\n", promptTokens, promptTokens+20)
		_, _ = fmt.Fprint(w, "event: text_delta\ndata: {\"delta\":\"ok\"}\n\n")
		_, _ = fmt.Fprint(w, "event: done\ndata: {}\n\n")
	}))
	defer server.Close()

	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{
		ModelGateway: server.URL, UsageAPIHost: server.URL, NativeTools: true, NativeV5: false,
		NativeV5SkipCompaction: false, NativeRetries: 0,
	}, db)
	p.billing = nil
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rec := addTestAccount(t, p, "user-"+t.Name(), time.Now().Unix()+3600)
	insertTestCatalog(t, p, "m1")
	req := &model.ChatRequest{
		RequestID: "req-" + t.Name(), ConversationID: t.Name(), Model: "ide-m1", Stream: true,
		Tools:    v5TestTool(),
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
	}
	acct := &model.AccountRef{ID: rec.ID, Provider: "trae", UserID: rec.UserID}
	stream, err := p.OpenChat(ctx, req, acct)
	if err != nil {
		t.Fatalf("OpenChat failed: %v", err)
	}
	defer stream.Close()
	if hs, ok := stream.(interface{ ChannelHint() string }); ok && hs.ChannelHint() != "" && hs.ChannelHint() != "v3" {
		t.Fatalf("channel hint = %s, want v3 native", hs.ChannelHint())
	}

	var gotPrompt int
	var gotCompacted, foundUsage bool
	for {
		ev, err := stream.Next(ctx)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Next err: %v", err)
		}
		if ev.Type == model.EventError {
			t.Fatalf("unexpected stream error: %+v", ev.Err)
		}
		if ev.Usage != nil && !foundUsage {
			foundUsage = true
			gotPrompt = ev.Usage.PromptTokens
			gotCompacted = ev.ContextCompacted
		}
	}
	if !foundUsage {
		t.Fatalf("no usage event emitted from V3 native stream")
	}
	return gotPrompt, gotCompacted, ""
}

func TestV3NativePumpMarksContextCompactedOnUpstreamCompaction(t *testing.T) {
	compactSSE := "event: compact\ndata: {\"compact_id\":\"cmp-1\"}\n\nevent: compact_finish\ndata: {\"compact_id\":\"cmp-1\"}\n\n"
	prompt, compacted, _ := runV3NativePumpCollect(t, compactSSE, 110983)
	if prompt != 110983 {
		t.Fatalf("prompt tokens=%d, want real upstream 110983", prompt)
	}
	if !compacted {
		t.Fatalf("ContextCompacted should be true when V3 upstream emits compact event")
	}
}

func TestV3NativePumpDoesNotMarkContextCompactedOnNormalTurn(t *testing.T) {
	_, compacted, _ := runV3NativePumpCollect(t, "", 694154)
	if compacted {
		t.Fatalf("ContextCompacted should be false on normal turn")
	}
}
