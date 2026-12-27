package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestApplyInputFloorSkipOnUpstreamCompaction(t *testing.T) {
	u := &model.Usage{PromptTokens: 110983, CompletionTokens: 1200, TotalTokens: 112183}

	raised := applyInputFloor(u, 400000, false)
	if raised.PromptTokens != 400000 || raised.TotalTokens != 401200 {
		t.Fatalf("normal floor should raise usage, got %+v", raised)
	}

	skipped := applyInputFloor(u, 400000, true)
	if skipped.PromptTokens != 110983 || skipped.TotalTokens != 112183 {
		t.Fatalf("skipFloor should preserve real upstream usage, got %+v", skipped)
	}
	if skipped == u {
		t.Fatalf("applyInputFloor must return a copy, not mutate original")
	}
	if u.PromptTokens != 110983 {
		t.Fatalf("original usage was mutated: %+v", u)
	}
}

func TestChatEventContextCompactedNotSerialized(t *testing.T) {
	ev := model.ChatEvent{
		Type:             model.EventUsage,
		Usage:            &model.Usage{PromptTokens: 110983, CompletionTokens: 1200, TotalTokens: 112183},
		ContextCompacted: true,
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(raw)
	if strings.Contains(s, "ContextCompacted") || strings.Contains(s, "context_compacted") {
		t.Fatalf("internal ContextCompacted leaked into client JSON: %s", s)
	}
}
