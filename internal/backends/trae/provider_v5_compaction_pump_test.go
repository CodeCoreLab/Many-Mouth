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

func runV5NativePumpCollect(t *testing.T, extraSSE string, promptTokens int) (int, bool) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.Contains(r.URL.Path, "/api/agent/v5/stop") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{\"code\":0}")
			return
		}
		if !strings.Contains(r.URL.Path, "/api/agent/v5/generate") {
			t.Errorf("unexpected non-V5 path hit: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: context_config\ndata: {\"context_id\":\"ctx-v5-e2e\",\"conversation_id\":\"conv-v5-e2e\",\"user_message_id\":\"um-1\"}\n\n")
		_, _ = fmt.Fprint(w, "event: history\ndata: {\"history\":{\"history_id\":\"h-v5-1\"}}\n\n")
		if extraSSE != "" {
			_, _ = io.WriteString(w, extraSSE)
		}
		_, _ = fmt.Fprintf(w, "event: token_usage\ndata: {\"prompt_tokens\":%d,\"completion_tokens\":20,\"total_tokens\":%d}\n\n", promptTokens, promptTokens+20)
		_, _ = fmt.Fprint(w, "event: output_text_delta\ndata: {\"delta\":\"ok\"}\n\n")
		_, _ = fmt.Fprint(w, "event: request_completion\ndata: {\"status\":\"completed\",\"finish_reason\":\"stop\"}\n\n")
	}))
	defer server.Close()

	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{
		ModelGateway: server.URL, UsageAPIHost: server.URL, NativeTools: true, NativeV5: true,
		NativeV5SkipCompaction: true, NativeRetries: 0,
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
		t.Fatalf("no usage event emitted from V5 native stream")
	}
	return gotPrompt, gotCompacted
}

func TestV5NativePumpMarksContextCompactedEndToEnd(t *testing.T) {
	compSSE := "event: compaction\ndata: {\"updates\":[{\"history_id\":\"h-v5-1\",\"summary\":\"s\",\"token_usage\":10000}]}\n\n"
	prompt, compacted := runV5NativePumpCollect(t, compSSE, 110983)
	if prompt != 110983 || !compacted {
		t.Fatalf("V5 compacted turn: prompt=%d compacted=%v, want 110983 and true", prompt, compacted)
	}
}

func TestV5NativePumpNormalTurnNotMarkedEndToEnd(t *testing.T) {
	_, compacted := runV5NativePumpCollect(t, "", 694154)
	if compacted {
		t.Fatalf("V5 normal turn should not have ContextCompacted=true")
	}
}
