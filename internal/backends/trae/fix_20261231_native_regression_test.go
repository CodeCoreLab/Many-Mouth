package trae

import (
	"context"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestToolResultFailedMessageAvoidsDocumentFalsePositive(t *testing.T) {
	mk := func(text string) model.Message {
		return model.Message{Role: model.RoleTool, Content: []model.ContentPart{{Type: "text", Text: text}}}
	}
	cases := []struct {
		text string
		want bool
	}{
		{"Exit code 1: command not found", true},
		{"Process exited with code 137", true},
		{`{"exit_code": 2, "stdout": ""}`, true},
		{"Error handling best practices in Go services...", false},
		{"func run() { // exits with exit code 1 when invalid\n}", false},
		{"1. check exit code 1 in logs before restarting", false},
		{"error: connection refused", true},
	}
	for _, tc := range cases {
		if got := toolResultFailedMessage(mk(tc.text)); got != tc.want {
			t.Errorf("toolResultFailedMessage(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}

func TestNativeRewriteStreamDoesNotSpliceAfterToolHeader(t *testing.T) {
	inner := &fakeEventStream{events: []model.ChatEvent{
		{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{ID: "c1", Name: "get_weather", Arguments: `{"city":`}},
		{Type: model.EventError, Err: &model.APIError{Status: 502, Code: "reasoning_only", Message: "reasoning"}},
	}}
	reopened := false
	s := &nativeRewriteStream{
		inner: inner, max: 2,
		reopen: func(attempt int) (model.ChatStream, bool) {
			reopened = true
			return &fakeEventStream{events: []model.ChatEvent{{Type: model.EventTextDelta, Text: "should not splice"}}}, true
		},
	}
	ev1, err1 := s.Next(context.Background())
	if err1 != nil || ev1.Type != model.EventToolCallDelta || ev1.ToolCall == nil || ev1.ToolCall.Name != "get_weather" {
		t.Fatalf("ev1 = %+v err=%v", ev1, err1)
	}
	ev2, err2 := s.Next(context.Background())
	if ev2.Type != model.EventError || reopened || err2 != nil {
		t.Fatalf("expected passthrough error without splicing, got ev=%+v err=%v reopened=%v", ev2, err2, reopened)
	}
}
