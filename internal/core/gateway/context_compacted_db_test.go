package gateway

import (
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestRecordStreamUsagePersistsContextCompacted(t *testing.T) {
	db := newTestDB(t)
	g := New(testConfig(), db, nil, nil)
	req := &model.ChatRequest{RequestID: "req-ctx-flag", Model: "ide-m1"}
	opts := chatOptions{responseModel: "ide-m1", endpoint: "/v1/chat/completions", transport: "native", contextWindow: 1000000}
	auth := &Auth{}
	usage := &model.Usage{PromptTokens: 110983, CompletionTokens: 20, TotalTokens: 111003}

	g.recordStreamUsage(req, opts, auth, "acc-ctx", 200, usage, 110983, 10, time.Now(), "", 0, true, 2, true)
	req2 := &model.ChatRequest{RequestID: "req-ctx-normal", Model: "ide-m1"}
	g.recordStreamUsage(req2, opts, auth, "acc-ctx", 200, &model.Usage{PromptTokens: 694154, CompletionTokens: 10, TotalTokens: 694164}, 694154, 10, time.Now(), "", 0, true, 2, false)
	g.Close()

	var compacted, normal int
	if err := db.Read().QueryRow("SELECT context_compacted FROM usage_events WHERE request_id = ?", "req-ctx-flag").Scan(&compacted); err != nil {
		t.Fatalf("query compacted row: %v", err)
	}
	if err := db.Read().QueryRow("SELECT context_compacted FROM usage_events WHERE request_id = ?", "req-ctx-normal").Scan(&normal); err != nil {
		t.Fatalf("query normal row: %v", err)
	}
	if compacted != 1 || normal != 0 {
		t.Fatalf("context_compacted = %d / %d, want 1 / 0", compacted, normal)
	}
}
