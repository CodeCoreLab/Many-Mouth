package trae

import (
	"context"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestPromptRulesForcedFunctionAndRequired(t *testing.T) {
	entries := []map[string]any{{"name": "get_weather"}}
	fnRule := promptRules(&model.ToolChoice{Mode: "function", Name: "get_weather"}, nil, entries)
	if !strings.Contains(fnRule, "get_weather") || !strings.Contains(fnRule, "调用") {
		t.Fatalf("function promptRules too weak: %q", fnRule)
	}
	reqRule := promptRules(&model.ToolChoice{Mode: "required"}, nil, entries)
	if !strings.Contains(reqRule, "调用") {
		t.Fatalf("required promptRules missing: %q", reqRule)
	}
	if note := nativeRetryNote("tool_required", &model.ToolChoice{Mode: "function", Name: "get_weather"}); !strings.Contains(note, "get_weather") {
		t.Fatalf("tool_required retry note missing function name: %q", note)
	}
}

func TestNativeRewriteStreamRetriesToolRequiredWithCode(t *testing.T) {
	inner := &fakeEventStream{events: []model.ChatEvent{
		{Type: model.EventError, Err: &model.APIError{Status: 502, Code: "tool_required", Message: "model did not call a required tool"}},
	}}
	next := &fakeEventStream{events: []model.ChatEvent{
		{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{ID: "c1", Name: "get_weather", Arguments: `{"city":"北京"}`, Done: true}},
	}}
	gotCode := ""
	s := &nativeRewriteStream{
		inner: inner, max: 2,
		reopenWithCode: func(attempt int, errCode string) (model.ChatStream, bool) {
			gotCode = errCode
			return next, true
		},
	}
	ev, err := s.Next(context.Background())
	if err != nil || ev.Type != model.EventToolCallDelta || ev.ToolCall.Name != "get_weather" {
		t.Fatalf("expected rewritten tool call, got ev=%+v err=%v", ev, err)
	}
	if gotCode != "tool_required" {
		t.Fatalf("reopenWithCode errCode = %q", gotCode)
	}
}
