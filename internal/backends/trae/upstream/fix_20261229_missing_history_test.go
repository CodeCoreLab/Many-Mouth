package upstream

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
)

func TestV5MissingHistoryFallsBackWithoutInlineHistories(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		p1, _ := json.Marshal(map[string]any{"history_ids": []string{"h-miss"}})
		p2, _ := json.Marshal(map[string]any{"status": "history_required"})
		fmt.Fprintln(w, "event: missing_history")
		fmt.Fprintln(w, "data: "+string(p1))
		fmt.Fprintln(w)
		fmt.Fprintln(w, "event: request_completion")
		fmt.Fprintln(w, "data: "+string(p2))
		fmt.Fprintln(w)
	}))
	defer srv.Close()

	turn := &NativeTurn{
		ConversationID: "conv-mh", SessionID: "sess-mh", ContextID: "ctx-mh", UserMessageID: "u-mh",
		Protocol: "v5", RequestSeq: 1,
		HistoryIDs: []string{"h-miss"},
		Histories:  []map[string]any{{"history_id": "h-miss"}},
	}
	body := map[string]any{
		"context_id": "ctx-mh", "history_id_list": []string{"h-miss"},
		"input": map[string]any{"tool_results": map[string]any{"results": []map[string]any{{"tool_call_id": "t1"}}}},
	}
	cfg := &config.Config{IDEVersion: "3.4.46", ModelGateway: srv.URL, UsageAPIHost: srv.URL}
	ch := V5AdaptFull(context.Background(), srv.Client(), cfg, Endpoints{ModelGateway: srv.URL, IDEVersion: "3.4.46"}, "tok", "u1", account.DeviceProfile{DeviceID: "d1"}, turn, body, nil, 0, V5AdaptOptions{})
	gotErr := false
	for ev := range ch {
		if name, _ := ev["event"].(string); name == "error" {
			data, _ := ev["data"].(map[string]any)
			if strings.Contains(fmt.Sprint(data["message"]), "missing history") {
				gotErr = true
				if code, _ := data["code"].(string); code != "history_missing" {
					t.Fatalf("missing history error code = %q, want history_missing", code)
				}
				if fallback, _ := data["fallback"].(bool); fallback {
					t.Fatal("missing history must switch account, not fall back on the same account")
				}
				if fault, ok := data["account_fault"].(bool); !ok || fault {
					t.Fatalf("missing history must carry account_fault=false: %#v", data)
				}
			}
		}
	}
	if !gotErr {
		t.Fatal("expected missing history error event")
	}
	if hits.Load() != 1 {
		t.Fatalf("expected single upstream request without inline histories retry, hits=%d", hits.Load())
	}
}
