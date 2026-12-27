package upstream

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

const contextLengthMsg = "We're sorry, your context length has exceeded the maximum limit. (code 4026)"

func TestContextLengthErrorClassification(t *testing.T) {
	if !IsContextLengthExceeded("4026", contextLengthMsg) {
		t.Fatal("code 4026 must be context length exceeded")
	}
	if !IsContextLengthExceeded("", "context_length_exceeded") {
		t.Fatal("context_length_exceeded marker must be recognized")
	}
	if !IsContextLengthExceeded("context_length_exceeded", "prompt too long: estimated 900000 tokens exceeds limit 864000") {
		t.Fatal("local context_length_exceeded code must be recognized")
	}
	if ErrorIsAccountFault("4026", contextLengthMsg) {
		t.Fatal("4026 must not be account fault")
	}
	if ErrorIsAccountFault("", "context_length_exceeded") {
		t.Fatal("context_length_exceeded must not be account fault")
	}
	err := ErrorFromPayload(map[string]any{
		"code":    "4026",
		"message": "We're sorry, your context length has exceeded the maximum limit.",
	})
	if err.Status != 400 || err.AccountFault == nil || *err.AccountFault {
		t.Fatalf("ErrorFromPayload(4026) = %+v, want status 400 account_fault false", err)
	}
}

func TestV5RaiseErrorContextLengthNoFallback(t *testing.T) {
	err := V5RaiseError(map[string]any{"code": "4026", "message": contextLengthMsg})
	var ue *UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("error = %T %v, want *UpstreamError", err, err)
	}
	if ue.Status != 400 || ue.AccountFault || ue.Code != "4026" {
		t.Fatalf("upstream error = %+v, want status 400 code 4026 account_fault false", ue)
	}
	for _, emitted := range []bool{false, true} {
		ev := v5ErrorEvent(err, emitted)
		if ev["event"] != "error" {
			t.Fatalf("event = %#v, want error", ev)
		}
		data, _ := ev["data"].(map[string]any)
		if data["status"] != 400 || data["account_fault"] != false || data["fallback"] == true {
			t.Fatalf("emitted=%v data=%#v, want status 400 account_fault false no fallback", emitted, data)
		}
	}
}

func TestNativeAdaptContextLength400(t *testing.T) {
	in := make(chan NativeSSEEvent, 1)
	in <- NativeSSEEvent{Event: "error", Data: map[string]any{
		"code":    "4026",
		"message": "We're sorry, your context length has exceeded the maximum limit.",
	}}
	close(in)
	var out map[string]any
	for item := range NativeAdapt(context.Background(), in, &NativeTurn{}, map[string]string{}, NativeAdaptOptions{}) {
		out = item
	}
	if out == nil || out["event"] != "error" {
		t.Fatalf("adapted event = %#v, want error", out)
	}
	data, _ := out["data"].(map[string]any)
	if data["status"] != 400 || data["account_fault"] != false || data["fallback"] == true {
		t.Fatalf("adapted error data = %#v, want status 400 account_fault false no fallback", data)
	}
}

func TestNativeStreamErrorDataContextLengthNoFault(t *testing.T) {
	data := nativeStreamErrorData(&UpstreamError{
		Message: contextLengthMsg, Status: 502, AccountFault: true, Code: "4026",
	}, true)
	if data["status"] != 400 || data["account_fault"] != false {
		t.Fatalf("nativeStreamErrorData = %#v, want status 400 account_fault false", data)
	}
}

func TestMessageTooLong4044Classification(t *testing.T) {
	msg := "这条消息的文字太长。请将长文本保存为文件，作为附件添加，或精简内容后再发送。 (code 4044)"
	if !IsMessageTooLong("4044", msg) {
		t.Fatal("code 4044 must be message too long")
	}
	if ErrorIsAccountFault("4044", msg) {
		t.Fatal("4044 must not be account fault")
	}
	err := V5RaiseError(map[string]any{"code": "4044", "message": msg})
	var ue *UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("error = %T %v, want *UpstreamError", err, err)
	}
	if ue.Status != 400 || ue.AccountFault || ue.Code != "4044" {
		t.Fatalf("upstream error = %+v, want status 400 code 4044 account_fault false", ue)
	}
	for _, emitted := range []bool{false, true} {
		ev := v5ErrorEvent(err, emitted)
		data, _ := ev["data"].(map[string]any)
		if ev["event"] != "error" || data["status"] != 400 || data["account_fault"] != false || data["fallback"] == true {
			t.Fatalf("emitted=%v event=%#v, want error status 400 no fallback", emitted, ev)
		}
	}
}

func TestV5BuildNewBodySplitsLongPrompt(t *testing.T) {
	prompt := strings.Repeat("长文本内容 line\n", 3000)
	if utf8.RuneCountInString(prompt) <= v5TextMessageChunkRunes {
		t.Fatal("test prompt must exceed chunk budget")
	}
	body := V5BuildNewBody(&ResolvedModel{ConfigName: "cfg"}, nil, prompt, &NativeTurn{UserMessageID: "u", ConversationID: "c", AgentRunID: "r"}, V5BodyOptions{ImageIDs: []string{"img-1"}})
	input, _ := body["input"].(map[string]any)
	userMsg, _ := input["user_message"].(map[string]any)
	messages, _ := userMsg["messages"].([]map[string]any)
	if len(messages) < 2 {
		t.Fatalf("messages = %d, want multiple chunks", len(messages))
	}
	var rebuilt strings.Builder
	for i, msg := range messages {
		if msg["type"] == "image" {
			if i != len(messages)-1 || msg["image_id"] != "img-1" {
				t.Fatalf("unexpected image message %#v at %d", msg, i)
			}
			continue
		}
		text, _ := msg["text_content"].(string)
		if n := utf8.RuneCountInString(text); n == 0 || n > v5TextMessageChunkRunes {
			t.Fatalf("chunk %d runes = %d, want 1..%d", i, n, v5TextMessageChunkRunes)
		}
		rebuilt.WriteString(text)
	}
	if rebuilt.String() != prompt {
		t.Fatal("split chunks must reconstruct original prompt")
	}
	short := V5BuildNewBody(&ResolvedModel{ConfigName: "cfg"}, nil, "short", &NativeTurn{UserMessageID: "u", ConversationID: "c", AgentRunID: "r"}, V5BodyOptions{})
	shortMsgs, _ := short["input"].(map[string]any)["user_message"].(map[string]any)["messages"].([]map[string]any)
	if len(shortMsgs) != 1 || shortMsgs[0]["text_content"] != "short" {
		t.Fatalf("short messages = %#v, want single text", shortMsgs)
	}
}

func TestV5BuildNewBodySplitsLongCJKPromptByBytes(t *testing.T) {
	prompt := strings.Repeat("长文本内容测试\n", 2000)
	body := V5BuildNewBody(&ResolvedModel{ConfigName: "cfg"}, nil, prompt, &NativeTurn{UserMessageID: "u", ConversationID: "c", AgentRunID: "r"}, V5BodyOptions{})
	messages, _ := body["input"].(map[string]any)["user_message"].(map[string]any)["messages"].([]map[string]any)
	if len(messages) < 2 {
		t.Fatalf("messages = %d, want multiple chunks", len(messages))
	}
	var rebuilt strings.Builder
	for i, msg := range messages {
		text, _ := msg["text_content"].(string)
		if len(text) > v5TextMessageChunkBytes || utf8.RuneCountInString(text) > v5TextMessageChunkRunes {
			t.Fatalf("chunk %d bytes=%d runes=%d, want <= %d bytes and <= %d runes", i, len(text), utf8.RuneCountInString(text), v5TextMessageChunkBytes, v5TextMessageChunkRunes)
		}
		rebuilt.WriteString(text)
	}
	if rebuilt.String() != prompt {
		t.Fatal("split chunks must reconstruct original prompt")
	}
}
