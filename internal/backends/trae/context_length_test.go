package trae

import (
	"context"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestClassifyNativeErrorContextLength(t *testing.T) {
	msg := "We're sorry, your context length has exceeded the maximum limit. (code 4026)"
	if got := classifyNativeError("4026", msg); got != 400 {
		t.Fatalf("classifyNativeError(4026) = %d, want 400", got)
	}
	if got := classifyNativeError("", "context_length_exceeded"); got != 400 {
		t.Fatalf("classifyNativeError(context_length_exceeded) = %d, want 400", got)
	}
	apiErr := nativeV5ErrorAPIError(map[string]any{
		"code": "4026", "message": msg, "status": 400, "account_fault": false,
	})
	if apiErr.Status != 400 || apiErr.AccountFault == nil || *apiErr.AccountFault {
		t.Fatalf("nativeV5ErrorAPIError = %+v, want status 400 account_fault false", apiErr)
	}
}

func TestV5TooLongRetryStreamRetriesOn4044(t *testing.T) {
	first := &fakeEventStream{events: []model.ChatEvent{{
		Type: model.EventError,
		Err:  model.NewAPIError(400, "4044", "这条消息的文字太长 (code 4044)"),
	}}}
	retry := &fakeEventStream{events: []model.ChatEvent{
		{Type: model.EventTextDelta, Text: "ok"},
		{Type: model.EventFinish, FinishReason: "stop"},
	}}
	gotCap := 0
	s := &v5TooLongRetryStream{
		inner: first, maxAttempts: 3,
		promptChars: func() int { return 40000 },
		reopen: func(capRunes int) (model.ChatStream, bool) {
			gotCap = capRunes
			return retry, true
		},
	}
	ev, err := s.Next(context.Background())
	if err != nil || ev.Type != model.EventTextDelta || ev.Text != "ok" {
		t.Fatalf("Next = %+v err=%v, want retry text delta", ev, err)
	}
	if gotCap != 10000 {
		t.Fatalf("retry prompt cap = %d, want 10000", gotCap)
	}
}

func TestV5TooLongRetryStreamRetriesOn4026(t *testing.T) {
	first := &fakeEventStream{events: []model.ChatEvent{{
		Type: model.EventError,
		Err:  model.NewAPIError(400, "4026", "We're sorry, your context length has exceeded the maximum limit. (code 4026)"),
	}}}
	retry := &fakeEventStream{events: []model.ChatEvent{
		{Type: model.EventTextDelta, Text: "ok"},
		{Type: model.EventFinish, FinishReason: "stop"},
	}}
	gotCap := 0
	cleared := 0
	s := &v5TooLongRetryStream{
		inner: first, maxAttempts: 3,
		promptChars:  func() int { return 40000 },
		clearSession: func() { cleared++ },
		reopen: func(capRunes int) (model.ChatStream, bool) {
			gotCap = capRunes
			return retry, true
		},
	}
	ev, err := s.Next(context.Background())
	if err != nil || ev.Type != model.EventTextDelta || ev.Text != "ok" {
		t.Fatalf("Next = %+v err=%v, want retry text delta", ev, err)
	}
	if gotCap != 20000 {
		t.Fatalf("retry prompt cap = %d, want 20000", gotCap)
	}
	if cleared == 0 {
		t.Fatal("stale session must be cleared before rebuild")
	}
}

func TestV5TooLongRetryStreamClearsSessionWhenCannotRetry(t *testing.T) {
	first := &fakeEventStream{events: []model.ChatEvent{{
		Type: model.EventError,
		Err:  model.NewAPIError(400, "4026", "context length exceeded (code 4026)"),
	}}}
	cleared := 0
	s := &v5TooLongRetryStream{
		inner: first, maxAttempts: 0,
		promptChars:  func() int { return 0 },
		clearSession: func() { cleared++ },
		reopen: func(capRunes int) (model.ChatStream, bool) {
			t.Fatal("reopen must not be called when attempts exhausted")
			return nil, false
		},
	}
	ev, err := s.Next(context.Background())
	if err != nil || ev.Type != model.EventError {
		t.Fatalf("Next = %+v err=%v, want error event", ev, err)
	}
	if cleared != 1 {
		t.Fatalf("cleared = %d, want 1", cleared)
	}
}

func TestClassifyNativeErrorMessageTooLong(t *testing.T) {
	msg := "这条消息的文字太长。请将长文本保存为文件，作为附件添加，或精简内容后再发送。 (code 4044)"
	if got := classifyNativeError("4044", msg); got != 400 {
		t.Fatalf("classifyNativeError(4044) = %d, want 400", got)
	}
	apiErr := nativeV5ErrorAPIError(map[string]any{
		"code": "4044", "message": msg, "status": 400, "account_fault": false,
	})
	if apiErr.Status != 400 || apiErr.AccountFault == nil || *apiErr.AccountFault {
		t.Fatalf("nativeV5ErrorAPIError = %+v, want status 400 account_fault false", apiErr)
	}
}
