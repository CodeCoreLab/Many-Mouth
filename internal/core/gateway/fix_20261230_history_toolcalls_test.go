package gateway

import (
	"encoding/json"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestAssistantMapToMessageTypedToolCalls(t *testing.T) {
	typed := map[string]any{
		"role":    "assistant",
		"content": nil,
		"tool_calls": []map[string]any{{
			"id": "call_1", "type": "function",
			"function": map[string]any{"name": "get_weather", "arguments": `{"city":"北京"}`},
		}},
	}
	msg := assistantMapToMessage(typed)
	if msg == nil || len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Function.Name != "get_weather" || msg.ToolCalls[0].Function.Arguments != `{"city":"北京"}` {
		t.Fatalf("typed tool_calls lost: %+v", msg)
	}

	// 模拟真实写库再读库链路：json.Marshal(*model.Message) -> decodeHistoryMessage
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	decoded, err := decodeHistoryMessage(raw)
	if err != nil || len(decoded.ToolCalls) != 1 || decoded.ToolCalls[0].ID != "call_1" {
		t.Fatalf("decoded history lost tool_calls: %+v err=%v", decoded, err)
	}

	anySlice := map[string]any{
		"role": "assistant",
		"tool_calls": []any{
			map[string]any{"id": "c2", "function": map[string]any{"name": "f2", "arguments": "{}"}},
		},
	}
	msg2 := assistantMapToMessage(anySlice)
	if msg2 == nil || len(msg2.ToolCalls) != 1 || msg2.ToolCalls[0].Function.Name != "f2" {
		t.Fatalf("[]any tool_calls lost: %+v", msg2)
	}
}

func TestAssistantMapToMessageMixedContentAndCalls(t *testing.T) {
	m := map[string]any{
		"role":    "assistant",
		"content": "先查一下",
		"tool_calls": []map[string]any{{
			"id": "call_9", "function": map[string]any{"name": "search", "arguments": `{"q":"go"}`},
		}},
	}
	msg := assistantMapToMessage(m)
	if msg == nil || len(msg.Content) != 1 || len(msg.ToolCalls) != 1 {
		t.Fatalf("mixed content+calls lost: %+v", msg)
	}
	_ = model.RoleAssistant
}
