package trae

import (
	"context"
	"fmt"
	"io"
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

func v5TestTool() []model.Tool {
	return []model.Tool{{Type: "function", Function: model.ToolFunctionDefinition{Name: "f", Parameters: []byte("{\"type\":\"object\",\"properties\":{}}")}}}
}

func v5WriteSSE(w http.ResponseWriter, ev, payload string) {
	fmt.Fprintf(w, "event: %s\n"+"data: %s\n\n", ev, payload)
}

func TestV5CancelMidStreamDropsDirtySession(t *testing.T) {
	var stopHits, genHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.Contains(r.URL.Path, "/stop") {
			stopHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{\"code\":0}")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if genHits.Add(1) == 1 {
			v5WriteSSE(w, "context_config", "{\"context_id\":\"ctx-dirty\"}")
			v5WriteSSE(w, "history", "{\"history\":{\"history_id\":\"h_new\"}}")
			v5WriteSSE(w, "output_text_delta", "{\"delta\":\"PARTIAL\"}")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
			return
		}
		v5WriteSSE(w, "context_config", "{\"context_id\":\"ctx-clean\"}")
		v5WriteSSE(w, "history", "{\"history\":{\"history_id\":\"h_clean\"}}")
		v5WriteSSE(w, "output_text_delta", "{\"delta\":\"CLEAN_OK\"}")
		v5WriteSSE(w, "request_completion", "{\"status\":\"completed\",\"finish_reason\":\"stop\"}")
	}))
	defer server.Close()

	p := newTestProvider(t, &config.Config{ModelGateway: server.URL, NativeTools: true, NativeV5: true, NativeV5SkipCompaction: true, NativeRetries: 0}, newTestDB(t))
	p.billing = nil
	ctx := context.Background()
	convKey := "conv-v5-cancel-clean"
	req := &model.ChatRequest{RequestID: "req-1", ConversationID: convKey, Model: "ide-m1", Tools: v5TestTool(), Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}}}
	acct := &model.AccountRef{ID: "acct-1", UserID: "user-1"}
	c1, cancel1 := context.WithCancel(ctx)
	s1, ok := p.openNativeV5Chat(c1, req, acct, "tok", account.DeviceProfile{DeviceID: "dev"}, &upstream.ResolvedModel{ConfigName: "m1"}, nil)
	if !ok || s1 == nil {
		t.Fatalf("open first ok=%v", ok)
	}
	gotPartial := false
	for i := 0; i < 20; i++ {
		ev, err := s1.Next(c1)
		if err != nil {
			break
		}
		if ev.Type == model.EventTextDelta && ev.Text != "" {
			gotPartial = true
			break
		}
	}
	if !gotPartial {
		t.Fatal("did not receive partial payload")
	}
	cancel1()
	_ = s1.Close()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && stopHits.Load() == 0 {
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	list, _ := p.nativeSessions.List(ctx, convKey)
	for _, it := range list {
		if it.ContextID == "ctx-dirty" {
			t.Fatalf("dirty context leaked into session store")
		}
	}
	req.RequestID = "req-2"
	s2, ok := p.openNativeV5Chat(ctx, req, acct, "tok", account.DeviceProfile{DeviceID: "dev"}, &upstream.ResolvedModel{ConfigName: "m1"}, nil)
	if !ok || s2 == nil {
		t.Fatalf("open second ok=%v", ok)
	}
	text := drainTestStream(t, ctx, s2)
	if !strings.Contains(text, "CLEAN_OK") {
		t.Fatalf("second text mismatch")
	}
	list, _ = p.nativeSessions.List(ctx, convKey)
	foundClean := false
	for _, it := range list {
		if it.ContextID == "ctx-clean" {
			foundClean = true
		}
	}
	if !foundClean {
		t.Fatalf("completed clean context not saved: %+v", list)
	}
}

func runV5Late409Recovery(t *testing.T, busy bool) {
	var v5Hits, fallbackHits atomic.Int32
	wantCtx, wantText := "ctx-after-rebuild", "REBUILD_OK"
	errPayload := "{\"code\":5100010,\"message\":\"context is unavailable\",\"recovery_action\":\"rebuild_context\"}"
	if busy {
		wantCtx, wantText = "ctx-after-busy", "BUSY_OK"
		errPayload = "{\"code\":5200000,\"message\":\"context is busy\",\"recovery_action\":\"retry_request\"}"
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.Contains(r.URL.Path, "/api/agent/v5/") {
			if v5Hits.Add(1) == 1 {
				time.Sleep(420 * time.Millisecond)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, errPayload)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			v5WriteSSE(w, "context_config", fmt.Sprintf("{\"context_id\":\"%s\"}", wantCtx))
			v5WriteSSE(w, "output_text_delta", fmt.Sprintf("{\"delta\":\"%s\"}", wantText))
			v5WriteSSE(w, "request_completion", "{\"status\":\"completed\",\"finish_reason\":\"stop\"}")
			return
		}
		fallbackHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
	}))
	defer server.Close()
	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{ModelGateway: server.URL, UsageAPIHost: server.URL, NativeTools: true, NativeV5: true, NativeV5SkipCompaction: true, NativeRetries: 0, FirstTokenTimeout: 30}, db)
	p.billing = nil
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	rec := addTestAccount(t, p, "user-late409", time.Now().Unix()+3600)
	insertTestCatalog(t, p, "m1")
	convKey := fmt.Sprintf("conv-late409-%v", busy)
	if !busy {
		_ = p.nativeSessions.Save(ctx, &upstream.NativeSession{ConversationKey: convKey, ConversationID: "conv-old-seed", AccountID: rec.ID, Protocol: "v5", ContextID: "ctx-dead-old", HistoryIDs: []string{"h1"}, Histories: []map[string]any{{"history_id": "h1"}}})
	}
	req := &model.ChatRequest{RequestID: "req-late409", ConversationID: convKey, Model: "ide-m1", Stream: true, Tools: v5TestTool(), Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}}}
	stream, err := p.OpenChat(ctx, req, &model.AccountRef{ID: rec.ID, Provider: "trae", UserID: rec.UserID})
	if err != nil {
		t.Fatalf("OpenChat err: %v", err)
	}
	text := drainTestStream(t, ctx, stream)
	if !strings.Contains(text, wantText) {
		t.Fatalf("text=%q want %q", text, wantText)
	}
	if fallbackHits.Load() != 0 {
		t.Fatalf("unexpected V3/text fallback hits=%d", fallbackHits.Load())
	}
	if v5Hits.Load() < 2 {
		t.Fatalf("expected V5 retry hits>=2 got %d", v5Hits.Load())
	}
	list, _ := p.nativeSessions.List(context.Background(), convKey)
	for _, it := range list {
		if it.ContextID == "ctx-dead-old" {
			t.Fatalf("stale dead context still stored")
		}
	}
}

func TestV5LateBusy409RetriesWithoutV3Fallback(t *testing.T)     { runV5Late409Recovery(t, true) }
func TestV5LateRebuild409RebuildsWithoutV3Fallback(t *testing.T) { runV5Late409Recovery(t, false) }
