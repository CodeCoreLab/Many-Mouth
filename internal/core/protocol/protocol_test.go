package protocol

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

type sseItem struct {
	event string
	data  map[string]any
}

func parseSSE(t *testing.T, raw []byte) []sseItem {
	t.Helper()
	items := make([]sseItem, 0)
	for _, block := range strings.Split(string(raw), "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" || block == "data: [DONE]" {
			continue
		}
		eventName := ""
		dataStr := ""
		for _, line := range strings.Split(block, "\n") {
			if strings.HasPrefix(line, "event: ") {
				eventName = strings.TrimPrefix(line, "event: ")
			} else if strings.HasPrefix(line, "data: ") {
				dataStr = strings.TrimPrefix(line, "data: ")
			}
		}
		if dataStr == "" || dataStr == "[DONE]" {
			continue
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(dataStr), &data); err != nil {
			t.Fatalf("invalid SSE JSON %q: %v", dataStr, err)
		}
		items = append(items, sseItem{event: eventName, data: data})
	}
	return items
}

func asMap(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("expected object, got %T (%v)", v, v)
	}
	return m
}

func asSlice(t *testing.T, v any) []any {
	t.Helper()
	s, ok := v.([]any)
	if !ok {
		t.Fatalf("expected array, got %T (%v)", v, v)
	}
	return s
}

func TestParseOpenAIChatRequest(t *testing.T) {
	body := `{
		"model":"gpt-test",
		"stream":true,
		"messages":[
			{"role":"system","content":"sys"},
			{"role":"user","content":[{"type":"text","text":"看图"},{"type":"image_url","image_url":{"url":"https://x/a.png","detail":"high"}}]},
			{"role":"assistant","content":"好的","tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"北京\"}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"晴"},
			{"role":"user","content":[{"type":"file","file":{"filename":"a.pdf","file_data":"data:application/pdf;base64,AAA"}}]}
		],
		"tools":[{"type":"function","function":{"name":"get_weather","description":"天气","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}],
		"tool_choice":{"type":"function","function":{"name":"get_weather"}},
		"max_tokens":100,
		"max_completion_tokens":200,
		"temperature":0.7,
		"top_p":0.9,
		"stop":["END","STOP"],
		"reasoning_effort":"high",
		"metadata":{"user_id":"u1"}
	}`
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("X-Request-Id", "req_abc")
	req.Header.Set("X-Custom", "v1")
	parsed, err := ParseOpenAIChatRequest(req, 1<<20)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.Model != "gpt-test" || !parsed.Stream {
		t.Fatalf("model/stream mismatch: %+v", parsed)
	}
	if parsed.RequestID == "req_abc" || !strings.HasPrefix(parsed.RequestID, "req_") {
		t.Fatalf("request id should be generated, got %q", parsed.RequestID)
	}
	if parsed.Headers["X-Custom"] != "v1" {
		t.Fatalf("headers not captured: %+v", parsed.Headers)
	}
	if len(parsed.RawBody) == 0 {
		t.Fatal("raw body not stored")
	}
	if parsed.MaxTokens != 100 {
		t.Fatalf("max_tokens should prefer max_tokens: %d", parsed.MaxTokens)
	}
	if parsed.Temperature == nil || *parsed.Temperature != 0.7 || parsed.TopP == nil || *parsed.TopP != 0.9 {
		t.Fatalf("sampling params mismatch: %v %v", parsed.Temperature, parsed.TopP)
	}
	if len(parsed.Stop) != 2 || parsed.Stop[0] != "END" {
		t.Fatalf("stop mismatch: %+v", parsed.Stop)
	}
	if parsed.ReasoningEffort != "high" {
		t.Fatalf("reasoning_effort mismatch: %q", parsed.ReasoningEffort)
	}
	if parsed.Metadata["user_id"] != "u1" {
		t.Fatalf("metadata mismatch: %+v", parsed.Metadata)
	}
	if len(parsed.Messages) != 5 {
		t.Fatalf("messages count = %d", len(parsed.Messages))
	}
	if parsed.Messages[0].Role != model.RoleSystem || parsed.Messages[0].Text() != "sys" {
		t.Fatalf("system message mismatch: %+v", parsed.Messages[0])
	}
	user := parsed.Messages[1]
	if user.Role != model.RoleUser || len(user.Content) != 2 {
		t.Fatalf("user message mismatch: %+v", user)
	}
	if user.Content[0].Type != "text" || user.Content[0].Text != "看图" {
		t.Fatalf("user text mismatch: %+v", user.Content[0])
	}
	if user.Content[1].Type != "image_url" || user.Content[1].ImageURL != "https://x/a.png" || user.Content[1].Detail != "high" {
		t.Fatalf("user image mismatch: %+v", user.Content[1])
	}
	assistant := parsed.Messages[2]
	if assistant.Role != model.RoleAssistant || assistant.Text() != "好的" || len(assistant.ToolCalls) != 1 {
		t.Fatalf("assistant mismatch: %+v", assistant)
	}
	if assistant.ToolCalls[0].ID != "call_1" || assistant.ToolCalls[0].Function.Name != "get_weather" || assistant.ToolCalls[0].Function.Arguments != `{"city":"北京"}` {
		t.Fatalf("tool call mismatch: %+v", assistant.ToolCalls[0])
	}
	toolMsg := parsed.Messages[3]
	if toolMsg.Role != model.RoleTool || toolMsg.ToolCallID != "call_1" || toolMsg.Text() != "晴" {
		t.Fatalf("tool message mismatch: %+v", toolMsg)
	}
	filePart := parsed.Messages[4].Content[0]
	if filePart.Type != "file" || filePart.FileName != "a.pdf" || filePart.MimeType != "application/pdf" || filePart.Data != "AAA" {
		t.Fatalf("file part mismatch: %+v", filePart)
	}
	if len(parsed.Tools) != 1 || parsed.Tools[0].Function.Name != "get_weather" {
		t.Fatalf("tools mismatch: %+v", parsed.Tools)
	}
	if !strings.Contains(string(parsed.Tools[0].Function.Parameters), "city") {
		t.Fatalf("tool parameters mismatch: %s", parsed.Tools[0].Function.Parameters)
	}
	if parsed.ToolChoice == nil || parsed.ToolChoice.Mode != "function" || parsed.ToolChoice.Name != "get_weather" {
		t.Fatalf("tool_choice mismatch: %+v", parsed.ToolChoice)
	}
}

func TestParseOpenAIToolPreservesStrictAndExtra(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],"tools":[
		{"type":"function","function":{"name":"f","description":"d","strict":true,"x-custom":"v","parameters":{"type":"object","properties":{}}}},
		{"type":"custom","name":"g","description":"gd","input_schema":{"type":"object","properties":{"q":{"type":"string"}}}}
	]}`
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	parsed, err := ParseOpenAIChatRequest(req, 1<<20)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(parsed.Tools) != 2 {
		t.Fatalf("tools count = %d: %+v", len(parsed.Tools), parsed.Tools)
	}
	first := parsed.Tools[0].Function
	if first.Name != "f" || first.Strict == nil || !*first.Strict || string(first.Extra["x-custom"]) != `"v"` {
		t.Fatalf("strict/extra not preserved: %+v", first)
	}
	second := parsed.Tools[1].Function
	if second.Name != "g" || second.Description != "gd" || !strings.Contains(string(second.Parameters), `"q"`) {
		t.Fatalf("non-function tool not converted: %+v", second)
	}
}

func TestParseOpenAIChatRequestErrors(t *testing.T) {
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{bad"))
	_, err := ParseOpenAIChatRequest(req, 1<<20)
	var apiErr *model.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 400 {
		t.Fatalf("expected 400 APIError, got %v", err)
	}

	req = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`))
	_, err = ParseOpenAIChatRequest(req, 1<<20)
	if !errors.As(err, &apiErr) || apiErr.Status != 400 {
		t.Fatalf("expected 400 for empty messages, got %v", err)
	}

	req = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	_, err = ParseOpenAIChatRequest(req, 16)
	if !errors.As(err, &apiErr) || apiErr.Status != 413 {
		t.Fatalf("expected 413 for oversized body, got %v", err)
	}

	// 无 RequestID 时自动生成。
	req = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	parsed, err := ParseOpenAIChatRequest(req, 1<<20)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasPrefix(parsed.RequestID, "req_") {
		t.Fatalf("generated request id = %q", parsed.RequestID)
	}
}

func TestParseAnthropicMessagesRequest(t *testing.T) {
	body := `{
		"model":"claude-test",
		"max_tokens":1024,
		"stream":true,
		"temperature":0.5,
		"top_p":0.8,
		"stop_sequences":["\n\nHuman:"],
		"system":[{"type":"text","text":"你是助手"},{"type":"text","text":"第二行"}],
		"messages":[
			{"role":"user","content":"查天气"},
			{"role":"assistant","content":[{"type":"text","text":"我查一下"},{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"北京"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"晴"}]},{"type":"text","text":"顺便看看上海"}]},
			{"role":"user","content":[{"type":"text","text":"看图"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAA"}}]}
		],
		"tools":[
			{"name":"get_weather","description":"天气","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}},
			{"type":"web_search_20250305","name":"web_search"}
		],
		"tool_choice":{"type":"tool","name":"get_weather"}
	}`
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
	parsed, err := ParseAnthropicMessagesRequest(req, 1<<20)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.Model != "claude-test" || parsed.MaxTokens != 1024 || !parsed.Stream {
		t.Fatalf("basic fields mismatch: %+v", parsed)
	}
	if len(parsed.Stop) != 1 || parsed.Stop[0] != "\n\nHuman:" {
		t.Fatalf("stop mismatch: %+v", parsed.Stop)
	}
	if parsed.Temperature == nil || *parsed.Temperature != 0.5 || parsed.TopP == nil || *parsed.TopP != 0.8 {
		t.Fatalf("sampling params mismatch")
	}
	if len(parsed.Messages) != 6 {
		t.Fatalf("messages count = %d: %+v", len(parsed.Messages), parsed.Messages)
	}
	if parsed.Messages[0].Role != model.RoleSystem || parsed.Messages[0].Text() != "你是助手\n第二行" {
		t.Fatalf("system mismatch: %+v", parsed.Messages[0])
	}
	if parsed.Messages[1].Role != model.RoleUser || parsed.Messages[1].Text() != "查天气" {
		t.Fatalf("user mismatch: %+v", parsed.Messages[1])
	}
	assistant := parsed.Messages[2]
	if assistant.Role != model.RoleAssistant || assistant.Text() != "我查一下" || len(assistant.ToolCalls) != 1 {
		t.Fatalf("assistant mismatch: %+v", assistant)
	}
	if assistant.ToolCalls[0].ID != "toolu_1" || assistant.ToolCalls[0].Function.Name != "get_weather" || assistant.ToolCalls[0].Function.Arguments != `{"city":"北京"}` {
		t.Fatalf("tool_use mismatch: %+v", assistant.ToolCalls[0])
	}
	toolMsg := parsed.Messages[3]
	if toolMsg.Role != model.RoleTool || toolMsg.ToolCallID != "toolu_1" || toolMsg.Text() != "晴" {
		t.Fatalf("tool_result mismatch: %+v", toolMsg)
	}
	if parsed.Messages[4].Role != model.RoleUser || parsed.Messages[4].Text() != "顺便看看上海" {
		t.Fatalf("pending text mismatch: %+v", parsed.Messages[4])
	}
	imageMsg := parsed.Messages[5]
	if len(imageMsg.Content) != 2 || imageMsg.Content[1].Type != "image_url" || imageMsg.Content[1].ImageURL != "data:image/png;base64,AAA" {
		t.Fatalf("image mismatch: %+v", imageMsg)
	}
	if len(parsed.Tools) != 1 || parsed.Tools[0].Function.Name != "get_weather" {
		t.Fatalf("tools mismatch: %+v", parsed.Tools)
	}
	if !strings.Contains(string(parsed.Tools[0].Function.Parameters), `"required":["city"]`) {
		t.Fatalf("schema mismatch: %s", parsed.Tools[0].Function.Parameters)
	}
	if parsed.ToolChoice == nil || parsed.ToolChoice.Mode != "function" || parsed.ToolChoice.Name != "get_weather" {
		t.Fatalf("tool_choice mismatch: %+v", parsed.ToolChoice)
	}
}

func TestParseAnthropicMessagesRequestErrors(t *testing.T) {
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	_, err := ParseAnthropicMessagesRequest(req, 1<<20)
	var apiErr *model.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 400 || !strings.Contains(apiErr.Message, "max_tokens") {
		t.Fatalf("expected max_tokens 400, got %v", err)
	}

	req = httptest.NewRequest("POST", "/v1/messages", strings.NewReader("not-json"))
	_, err = ParseAnthropicMessagesRequest(req, 1<<20)
	if !errors.As(err, &apiErr) || apiErr.Status != 400 {
		t.Fatalf("expected invalid JSON 400, got %v", err)
	}

	// 无 tools 时 tool_choice 忽略，不报错。
	req = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}],"tool_choice":{"type":"tool","name":"missing"}}`))
	parsed, err := ParseAnthropicMessagesRequest(req, 1<<20)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.ToolChoice != nil {
		t.Fatalf("tool_choice without tools should be ignored: %+v", parsed.ToolChoice)
	}

	// 有 tools 时 tool_choice=any 映射为 required。
	req = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"f","input_schema":{"type":"object"}}],"tool_choice":{"type":"any"}}`))
	parsed, err = ParseAnthropicMessagesRequest(req, 1<<20)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.ToolChoice == nil || parsed.ToolChoice.Mode != "required" {
		t.Fatalf("any choice mismatch: %+v", parsed.ToolChoice)
	}
}

func TestParseResponsesRequestStringInput(t *testing.T) {
	body := `{"model":"gpt-5","instructions":"你是助手","input":"你好","stream":true,"max_output_tokens":512,"reasoning":{"effort":"high"},"previous_response_id":"resp_prev","tool_choice":"auto"}`
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(body))
	parsed, err := ParseResponsesRequest(req, 1<<20)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.Model != "gpt-5" || !parsed.Stream || parsed.MaxTokens != 512 || parsed.ReasoningEffort != "high" {
		t.Fatalf("basic fields mismatch: %+v", parsed)
	}
	if len(parsed.Messages) != 2 || parsed.Messages[0].Role != model.RoleSystem || parsed.Messages[0].Text() != "你是助手" || parsed.Messages[1].Role != model.RoleUser || parsed.Messages[1].Text() != "你好" {
		t.Fatalf("messages mismatch: %+v", parsed.Messages)
	}
	if parsed.Metadata["previous_response_id"] != "resp_prev" {
		t.Fatalf("previous_response_id not in metadata: %+v", parsed.Metadata)
	}
	if parsed.ToolChoice != nil {
		t.Fatalf("tool_choice without tools should be ignored: %+v", parsed.ToolChoice)
	}
}

func TestParseResponsesRequestArrayInput(t *testing.T) {
	body := `{
		"model":"m",
		"input":[
			{"role":"developer","content":"遵循规则"},
			{"role":"user","content":[{"type":"input_text","text":"查天气"},{"type":"input_image","image_url":"data:image/png;base64,AAA"}]},
			{"type":"function_call","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"北京\"}"},
			{"type":"function_call","call_id":"call_2","name":"get_weather","arguments":"{\"city\":\"上海\"}"},
			{"type":"function_call_output","call_id":"call_1","output":"晴"},
			{"type":"custom_tool_call","call_id":"call_c","name":"apply_patch","input":"*** Begin Patch"},
			{"type":"custom_tool_call_output","call_id":"call_c","output":"done"},
			{"role":"user","content":"总结"}
		],
		"tools":[
			{"type":"function","name":"get_weather","description":"天气","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}},
			{"type":"custom","name":"apply_patch","description":"Patch files","format":{"type":"grammar","definition":"start: patch"}},
			{"type":"web_search"}
		],
		"tool_choice":{"type":"function","name":"get_weather"}
	}`
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(body))
	parsed, err := ParseResponsesRequest(req, 1<<20)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(parsed.Messages) != 7 {
		t.Fatalf("messages count = %d: %+v", len(parsed.Messages), parsed.Messages)
	}
	if parsed.Messages[0].Role != model.RoleSystem || parsed.Messages[0].Text() != "遵循规则" {
		t.Fatalf("developer role mismatch: %+v", parsed.Messages[0])
	}
	user := parsed.Messages[1]
	if len(user.Content) != 2 || user.Content[1].Type != "image_url" || user.Content[1].ImageURL != "data:image/png;base64,AAA" {
		t.Fatalf("user content mismatch: %+v", user)
	}
	calls := parsed.Messages[2]
	if calls.Role != model.RoleAssistant || len(calls.ToolCalls) != 2 || calls.ToolCalls[0].ID != "call_1" || calls.ToolCalls[1].ID != "call_2" {
		t.Fatalf("grouped calls mismatch: %+v", calls)
	}
	if parsed.Messages[3].Role != model.RoleTool || parsed.Messages[3].ToolCallID != "call_1" || parsed.Messages[3].Text() != "晴" {
		t.Fatalf("tool output mismatch: %+v", parsed.Messages[3])
	}
	customCall := parsed.Messages[4]
	if len(customCall.ToolCalls) != 1 || customCall.ToolCalls[0].ID != "call_c" {
		t.Fatalf("custom call mismatch: %+v", customCall)
	}
	if customCall.ToolCalls[0].Function.Arguments != `{"input":"*** Begin Patch"}` {
		t.Fatalf("custom call args = %s", customCall.ToolCalls[0].Function.Arguments)
	}
	if parsed.Messages[5].Role != model.RoleTool || parsed.Messages[5].ToolCallID != "call_c" || parsed.Messages[5].Text() != "done" {
		t.Fatalf("custom output mismatch: %+v", parsed.Messages[5])
	}
	if parsed.Messages[6].Role != model.RoleUser || parsed.Messages[6].Text() != "总结" {
		t.Fatalf("final user mismatch: %+v", parsed.Messages[6])
	}
	if len(parsed.Tools) != 2 || parsed.Tools[0].Function.Name != "get_weather" || parsed.Tools[1].Function.Name != "apply_patch" {
		t.Fatalf("tools mismatch: %+v", parsed.Tools)
	}
	if !strings.Contains(parsed.Tools[1].Function.Description, "start: patch") {
		t.Fatalf("custom tool description = %q", parsed.Tools[1].Function.Description)
	}
	if !strings.Contains(string(parsed.Tools[1].Function.Parameters), `"input"`) {
		t.Fatalf("custom tool parameters = %s", parsed.Tools[1].Function.Parameters)
	}
	if parsed.ToolChoice == nil || parsed.ToolChoice.Mode != "function" || parsed.ToolChoice.Name != "get_weather" {
		t.Fatalf("tool_choice mismatch: %+v", parsed.ToolChoice)
	}
}

func TestParseResponsesRequestTextFormatAndErrors(t *testing.T) {
	body := `{"model":"m","input":"输出 JSON","text":{"format":{"type":"json_schema","name":"x","schema":{"type":"object","properties":{"a":{"type":"string"}}}}}}`
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(body))
	parsed, err := ParseResponsesRequest(req, 1<<20)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(parsed.Messages) != 2 || parsed.Messages[0].Role != model.RoleSystem || !strings.Contains(parsed.Messages[0].Text(), "JSON Schema") {
		t.Fatalf("format instruction mismatch: %+v", parsed.Messages)
	}

	req = httptest.NewRequest("POST", "/v1/responses", strings.NewReader("{bad"))
	_, err = ParseResponsesRequest(req, 1<<20)
	var apiErr *model.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 400 {
		t.Fatalf("expected 400, got %v", err)
	}
}

func TestOpenAIStreamEncoder(t *testing.T) {
	enc := NewOpenAIStreamEncoder(Options{Model: "test-model"})
	var raw []byte
	write := func(ev model.ChatEvent) {
		chunk, err := enc.Encode(ev)
		if err != nil {
			t.Fatalf("encode error: %v", err)
		}
		raw = append(raw, chunk...)
	}
	write(model.ChatEvent{Type: model.EventReasoningDelta, Reasoning: "想"})
	write(model.ChatEvent{Type: model.EventTextDelta, Text: "你好"})
	write(model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 0, ID: "call_1", Name: "get_weather"}})
	write(model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 0, Arguments: `{"city":`}})
	write(model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 0, Arguments: `"北京"}`}})
	write(model.ChatEvent{Type: model.EventUsage, Usage: &model.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15, CachedTokens: 2, ReasoningTokens: 1}})
	write(model.ChatEvent{Type: model.EventFinish, FinishReason: "tool_calls"})
	tail, err := enc.Finish()
	if err != nil {
		t.Fatalf("finish error: %v", err)
	}
	raw = append(raw, tail...)
	if !strings.Contains(string(raw), "data: [DONE]") {
		t.Fatal("missing [DONE]")
	}
	items := parseSSE(t, raw)
	if len(items) != 7 {
		t.Fatalf("chunk count = %d", len(items))
	}
	first := items[0].data
	if first["object"] != "chat.completion.chunk" || first["model"] != "test-model" {
		t.Fatalf("chunk header mismatch: %+v", first)
	}
	if !strings.HasPrefix(first["id"].(string), "chatcmpl-") {
		t.Fatalf("chunk id = %v", first["id"])
	}
	if asMap(t, asSlice(t, first["choices"])[0])["delta"].(map[string]any)["role"] != "assistant" {
		t.Fatalf("role chunk mismatch: %+v", first)
	}
	reasonDelta := asMap(t, asSlice(t, items[1].data["choices"])[0])["delta"].(map[string]any)
	if reasonDelta["reasoning_content"] != "想" {
		t.Fatalf("reasoning delta mismatch: %+v", reasonDelta)
	}
	textDelta := asMap(t, asSlice(t, items[2].data["choices"])[0])["delta"].(map[string]any)
	if textDelta["content"] != "你好" {
		t.Fatalf("text delta mismatch: %+v", textDelta)
	}
	toolHeader := asMap(t, asSlice(t, asSlice(t, items[3].data["choices"])[0].(map[string]any)["delta"].(map[string]any)["tool_calls"])[0])
	if toolHeader["id"] != "call_1" || toolHeader["type"] != "function" || toolHeader["index"] != float64(0) {
		t.Fatalf("tool header mismatch: %+v", toolHeader)
	}
	if asMap(t, toolHeader["function"])["name"] != "get_weather" {
		t.Fatalf("tool name mismatch: %+v", toolHeader)
	}
	toolDelta1 := asMap(t, asSlice(t, asSlice(t, items[4].data["choices"])[0].(map[string]any)["delta"].(map[string]any)["tool_calls"])[0])
	if asMap(t, toolDelta1["function"])["arguments"] != `{"city":` {
		t.Fatalf("tool args delta1 mismatch: %+v", toolDelta1)
	}
	toolDelta2 := asMap(t, asSlice(t, asSlice(t, items[5].data["choices"])[0].(map[string]any)["delta"].(map[string]any)["tool_calls"])[0])
	if asMap(t, toolDelta2["function"])["arguments"] != `"北京"}` {
		t.Fatalf("tool args delta2 mismatch: %+v", toolDelta2)
	}
	finalChoice := asMap(t, asSlice(t, items[6].data["choices"])[0])
	if finalChoice["finish_reason"] != "tool_calls" {
		t.Fatalf("finish_reason mismatch: %+v", finalChoice)
	}
	usage := asMap(t, items[6].data["usage"])
	if usage["prompt_tokens"] != float64(10) || usage["completion_tokens"] != float64(5) || usage["total_tokens"] != float64(15) {
		t.Fatalf("usage mismatch: %+v", usage)
	}
	if asMap(t, usage["prompt_tokens_details"])["cached_tokens"] != float64(2) {
		t.Fatalf("cached tokens mismatch: %+v", usage)
	}
	if asMap(t, usage["completion_tokens_details"])["reasoning_tokens"] != float64(1) {
		t.Fatalf("reasoning tokens mismatch: %+v", usage)
	}
}

func TestAnthropicStreamEncoder(t *testing.T) {
	enc := NewAnthropicStreamEncoder(Options{Model: "test-model"})
	var raw []byte
	write := func(ev model.ChatEvent) {
		chunk, err := enc.Encode(ev)
		if err != nil {
			t.Fatalf("encode error: %v", err)
		}
		raw = append(raw, chunk...)
	}
	write(model.ChatEvent{Type: model.EventTextDelta, Text: "你好"})
	write(model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 0, ID: "call_1", Name: "get_weather"}})
	write(model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 0, Arguments: `{"city":"北京"}`}})
	write(model.ChatEvent{Type: model.EventUsage, Usage: &model.Usage{PromptTokens: 10, CompletionTokens: 5}})
	write(model.ChatEvent{Type: model.EventFinish, FinishReason: "tool_calls"})
	tail, err := enc.Finish()
	if err != nil {
		t.Fatalf("finish error: %v", err)
	}
	raw = append(raw, tail...)
	items := parseSSE(t, raw)
	names := make([]string, len(items))
	for i, item := range items {
		names[i] = item.event
	}
	want := []string{
		"message_start",
		"content_block_start",
		"content_block_delta",
		"content_block_stop",
		"content_block_start",
		"content_block_delta",
		"content_block_stop",
		"message_delta",
		"message_stop",
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("event names = %v", names)
	}
	for _, item := range items {
		if item.data["type"] != item.event {
			t.Fatalf("event type mismatch: %s vs %v", item.event, item.data["type"])
		}
	}
	startMsg := asMap(t, items[0].data["message"])
	if !strings.HasPrefix(startMsg["id"].(string), "msg_") || startMsg["model"] != "test-model" || startMsg["role"] != "assistant" {
		t.Fatalf("message_start mismatch: %+v", startMsg)
	}
	if asMap(t, items[1].data["content_block"])["type"] != "text" {
		t.Fatalf("text block mismatch: %+v", items[1].data)
	}
	if asMap(t, items[2].data["delta"])["text"] != "你好" || asMap(t, items[2].data["delta"])["type"] != "text_delta" {
		t.Fatalf("text delta mismatch: %+v", items[2].data)
	}
	toolStart := asMap(t, items[4].data["content_block"])
	if toolStart["type"] != "tool_use" || toolStart["id"] != "call_1" || toolStart["name"] != "get_weather" {
		t.Fatalf("tool block mismatch: %+v", toolStart)
	}
	toolDelta := asMap(t, items[5].data["delta"])
	if toolDelta["type"] != "input_json_delta" || toolDelta["partial_json"] != `{"city":"北京"}` {
		t.Fatalf("tool delta mismatch: %+v", toolDelta)
	}
	if asMap(t, items[7].data["delta"])["stop_reason"] != "tool_use" {
		t.Fatalf("stop_reason mismatch: %+v", items[7].data)
	}
	usage := asMap(t, items[7].data["usage"])
	if usage["input_tokens"] != float64(10) || usage["output_tokens"] != float64(5) || usage["cache_creation_input_tokens"] != float64(0) || usage["cache_read_input_tokens"] != float64(0) {
		t.Fatalf("usage mismatch: %+v", usage)
	}
}

func TestAnthropicStreamEncoderError(t *testing.T) {
	enc := NewAnthropicStreamEncoder(Options{Model: "m"})
	raw, err := enc.Encode(model.ChatEvent{Type: model.EventError, Err: &model.APIError{Status: 502, Message: "upstream exploded"}})
	if err != nil {
		t.Fatalf("encode error: %v", err)
	}
	tail, err := enc.Finish()
	if err != nil {
		t.Fatalf("finish error: %v", err)
	}
	if len(tail) != 0 {
		t.Fatalf("finish after error should be empty, got %q", tail)
	}
	items := parseSSE(t, raw)
	if len(items) < 2 || items[len(items)-1].event != "error" {
		t.Fatalf("expected trailing error event, got %+v", items)
	}
	errObj := asMap(t, items[len(items)-1].data["error"])
	if errObj["message"] != "upstream exploded" || errObj["type"] != "api_error" {
		t.Fatalf("error payload mismatch: %+v", errObj)
	}
}

func TestResponsesStreamEncoder(t *testing.T) {
	enc := NewResponsesStreamEncoder(Options{Model: "test-model"})
	var raw []byte
	write := func(ev model.ChatEvent) {
		chunk, err := enc.Encode(ev)
		if err != nil {
			t.Fatalf("encode error: %v", err)
		}
		raw = append(raw, chunk...)
	}
	write(model.ChatEvent{Type: model.EventReasoningDelta, Reasoning: "想"})
	write(model.ChatEvent{Type: model.EventTextDelta, Text: "你好"})
	write(model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 0, ID: "call_1", Name: "get_weather"}})
	write(model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 0, Arguments: `{"city":"北京"}`}})
	write(model.ChatEvent{Type: model.EventUsage, Usage: &model.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15, ReasoningTokens: 2}})
	write(model.ChatEvent{Type: model.EventFinish, FinishReason: "tool_calls"})
	tail, err := enc.Finish()
	if err != nil {
		t.Fatalf("finish error: %v", err)
	}
	raw = append(raw, tail...)
	items := parseSSE(t, raw)
	names := make([]string, len(items))
	for i, item := range items {
		names[i] = item.event
	}
	want := []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.reasoning_summary_part.added",
		"response.reasoning_summary_text.delta",
		"response.output_item.added",
		"response.content_part.added",
		"response.output_text.delta",
		"response.output_item.added",
		"response.function_call_arguments.delta",
		"response.reasoning_summary_text.done",
		"response.reasoning_summary_part.done",
		"response.output_item.done",
		"response.output_text.done",
		"response.content_part.done",
		"response.output_item.done",
		"response.function_call_arguments.done",
		"response.output_item.done",
		"response.completed",
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("event names = %v", names)
	}
	for i, item := range items {
		if item.data["sequence_number"] != float64(i) {
			t.Fatalf("sequence mismatch at %d: %v", i, item.data["sequence_number"])
		}
		if item.data["type"] != item.event {
			t.Fatalf("event type mismatch: %s vs %v", item.event, item.data["type"])
		}
	}
	if asMap(t, items[7].data)["delta"] != "你好" {
		t.Fatalf("text delta mismatch: %+v", items[7].data)
	}
	if asMap(t, items[9].data)["delta"] != `{"city":"北京"}` {
		t.Fatalf("args delta mismatch: %+v", items[9].data)
	}
	completed := asMap(t, items[len(items)-1].data["response"])
	if completed["object"] != "response" || completed["status"] != "completed" {
		t.Fatalf("completed response mismatch: %+v", completed)
	}
	if !strings.HasPrefix(completed["id"].(string), "resp_") {
		t.Fatalf("response id = %v", completed["id"])
	}
	usage := asMap(t, completed["usage"])
	if usage["input_tokens"] != float64(10) || usage["output_tokens"] != float64(5) || usage["total_tokens"] != float64(15) {
		t.Fatalf("usage mismatch: %+v", usage)
	}
	if asMap(t, usage["output_tokens_details"])["reasoning_tokens"] != float64(2) {
		t.Fatalf("reasoning usage mismatch: %+v", usage)
	}
	output := asSlice(t, completed["output"])
	if len(output) != 3 {
		t.Fatalf("output count = %d: %+v", len(output), output)
	}
	if asMap(t, output[0])["type"] != "reasoning" || asMap(t, output[1])["type"] != "message" || asMap(t, output[2])["type"] != "function_call" {
		t.Fatalf("output kinds mismatch: %+v", output)
	}
	call := asMap(t, output[2])
	if call["call_id"] != "call_1" || call["name"] != "get_weather" || call["arguments"] != `{"city":"北京"}` {
		t.Fatalf("function call output mismatch: %+v", call)
	}
}

func TestResponsesStreamEncoderError(t *testing.T) {
	enc := NewResponsesStreamEncoder(Options{Model: "m"})
	raw, err := enc.Encode(model.ChatEvent{Type: model.EventError, Err: &model.APIError{Status: 502, Message: "upstream exploded"}})
	if err != nil {
		t.Fatalf("encode error: %v", err)
	}
	tail, err := enc.Finish()
	if err != nil {
		t.Fatalf("finish error: %v", err)
	}
	if len(tail) != 0 {
		t.Fatalf("finish after error should be empty, got %q", tail)
	}
	items := parseSSE(t, raw)
	if items[len(items)-1].event != "error" || items[len(items)-1].data["message"] != "upstream exploded" {
		t.Fatalf("error event mismatch: %+v", items)
	}
}

func TestEncodeOpenAINonStream(t *testing.T) {
	req := &model.ChatRequest{Model: "test-model"}
	events := []model.ChatEvent{
		{Type: model.EventReasoningDelta, Reasoning: "think"},
		{Type: model.EventTextDelta, Text: "Hel"},
		{Type: model.EventTextDelta, Text: "lo"},
		{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 0, ID: "call_1", Name: "get_weather"}},
		{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 0, Arguments: `{"city":`}},
		{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 0, Arguments: `"北京"}`}},
		{Type: model.EventUsage, Usage: &model.Usage{PromptTokens: 3, CompletionTokens: 4, TotalTokens: 7, CachedTokens: 1}},
		{Type: model.EventFinish, FinishReason: "tool_calls"},
	}
	raw, err := EncodeOpenAINonStream(req, events)
	if err != nil {
		t.Fatalf("encode error: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("invalid response JSON: %v", err)
	}
	if body["object"] != "chat.completion" || body["model"] != "test-model" {
		t.Fatalf("response header mismatch: %+v", body)
	}
	if !strings.HasPrefix(body["id"].(string), "chatcmpl-") {
		t.Fatalf("response id = %v", body["id"])
	}
	choice := asMap(t, asSlice(t, body["choices"])[0])
	if choice["finish_reason"] != "tool_calls" {
		t.Fatalf("finish_reason mismatch: %+v", choice)
	}
	msg := asMap(t, choice["message"])
	if msg["role"] != "assistant" || msg["content"] != "Hello" || msg["reasoning_content"] != "think" {
		t.Fatalf("message mismatch: %+v", msg)
	}
	calls := asSlice(t, msg["tool_calls"])
	if len(calls) != 1 {
		t.Fatalf("tool_calls count = %d", len(calls))
	}
	call := asMap(t, calls[0])
	if call["id"] != "call_1" || call["type"] != "function" {
		t.Fatalf("tool call mismatch: %+v", call)
	}
	fn := asMap(t, call["function"])
	if fn["name"] != "get_weather" || fn["arguments"] != `{"city":"北京"}` {
		t.Fatalf("tool function mismatch: %+v", fn)
	}
	usage := asMap(t, body["usage"])
	if usage["prompt_tokens"] != float64(3) || usage["completion_tokens"] != float64(4) || usage["total_tokens"] != float64(7) {
		t.Fatalf("usage mismatch: %+v", usage)
	}
}

func TestWriteOpenAIError(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteOpenAIError(rec, model.NewAPIError(400, "bad_param", "bad request"))
	if rec.Code != 400 {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("content-type = %q", rec.Header().Get("Content-Type"))
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid error JSON: %v", err)
	}
	if len(body) != 1 {
		t.Fatalf("unexpected error body keys: %+v", body)
	}
	errObj := asMap(t, body["error"])
	if errObj["message"] != "bad request" || errObj["type"] != "invalid_request_error" || errObj["code"] != "bad_param" {
		t.Fatalf("error body mismatch: %+v", errObj)
	}
}
