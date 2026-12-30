package protocol

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestCustomToolStreamFragmentedWrapperInput(t *testing.T) {
	enc := NewResponsesStreamEncoder(Options{Model: "m", CustomTools: []string{"apply_patch"}})
	var raw []byte
	write := func(ev model.ChatEvent) {
		b, err := enc.Encode(ev)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		raw = append(raw, b...)
	}
	write(model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 0, ID: "call_c", Name: "apply_patch"}})
	frags := []string{`{"input":"`, `abcdef`, `"}`}
	for _, f := range frags {
		write(model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 0, Arguments: f}})
	}
	write(model.ChatEvent{Type: model.EventToolCallDone, ToolCall: &model.ToolCallDelta{Index: 0, Done: true}})
	write(model.ChatEvent{Type: model.EventFinish, FinishReason: "tool_calls"})
	tail, err := enc.Finish()
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	raw = append(raw, tail...)
	var deltaJoined, doneInput, itemInput, completedInput string
	for _, it := range parseSSE(t, raw) {
		switch it.event {
		case "response.custom_tool_call_input.delta":
			deltaJoined += it.data["delta"].(string)
		case "response.custom_tool_call_input.done":
			doneInput = it.data["input"].(string)
		case "response.output_item.done":
			if m := it.data["item"].(map[string]any); m["type"] == "custom_tool_call" {
				itemInput = m["input"].(string)
			}
		case "response.completed":
			resp := it.data["response"].(map[string]any)
			for _, o := range resp["output"].([]any) {
				m := o.(map[string]any)
				if m["type"] == "custom_tool_call" {
					completedInput = m["input"].(string)
				}
			}
		}
	}
	if deltaJoined != "abcdef" || doneInput != "abcdef" || itemInput != "abcdef" || completedInput != "abcdef" {
		t.Fatalf("custom input mismatch: delta=%q done=%q item=%q completed=%q", deltaJoined, doneInput, itemInput, completedInput)
	}
}

func TestAnthropicInterleavedParallelToolBlocksContiguous(t *testing.T) {
	enc := NewAnthropicStreamEncoder(Options{Model: "m"})
	var raw []byte
	write := func(ev model.ChatEvent) {
		b, err := enc.Encode(ev)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		raw = append(raw, b...)
	}
	write(model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 0, ID: "c1", Name: "fa"}})
	write(model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 0, Arguments: `{"a":`}})
	write(model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 1, ID: "c2", Name: "fb"}})
	write(model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 1, Arguments: `{"b":2}`}})
	write(model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 0, Arguments: `1}`}})
	write(model.ChatEvent{Type: model.EventToolCallDone, ToolCall: &model.ToolCallDelta{Index: 0, Done: true}})
	write(model.ChatEvent{Type: model.EventToolCallDone, ToolCall: &model.ToolCallDelta{Index: 1, Done: true}})
	write(model.ChatEvent{Type: model.EventFinish, FinishReason: "tool_calls"})
	tail, err := enc.Finish()
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	raw = append(raw, tail...)
	openIdx := -1
	blockNames := map[int]string{}
	blockJSON := map[int]string{}
	for _, it := range parseSSE(t, raw) {
		switch it.event {
		case "content_block_start":
			if openIdx != -1 {
				t.Fatalf("started block %v while block %d still open", it.data["index"], openIdx)
			}
			idx := int(it.data["index"].(float64))
			openIdx = idx
			blk := it.data["content_block"].(map[string]any)
			if blk["type"] == "tool_use" {
				blockNames[idx] = blk["name"].(string)
			}
		case "content_block_delta":
			if openIdx == -1 || int(it.data["index"].(float64)) != openIdx {
				t.Fatalf("delta sent to non-open block: %v (open=%d)", it.data["index"], openIdx)
			}
			d := it.data["delta"].(map[string]any)
			if d["type"] == "input_json_delta" {
				blockJSON[openIdx] += d["partial_json"].(string)
			}
		case "content_block_stop":
			if openIdx == -1 || int(it.data["index"].(float64)) != openIdx {
				t.Fatalf("stop mismatch: %v open=%d", it.data["index"], openIdx)
			}
			openIdx = -1
		}
	}
	got := map[string]string{}
	for idx, name := range blockNames {
		got[name] = blockJSON[idx]
	}
	if got["fa"] != `{"a":1}` || got["fb"] != `{"b":2}` || len(got) != 2 {
		t.Fatalf("reconstructed tool json = %+v", got)
	}
}

func TestNonStreamTruncatedToolCallNotReportedCompleted(t *testing.T) {
	events := []model.ChatEvent{
		{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 0, ID: "c1", Name: "fn", Arguments: `{"city":"北京"}`, Done: true}},
		{Type: model.EventFinish, FinishReason: "tool_calls", Truncated: true},
	}
	oaiBody, err := EncodeOpenAINonStream(&model.ChatRequest{Model: "m"}, events)
	if err != nil {
		t.Fatalf("openai: %v", err)
	}
	var oai map[string]any
	_ = json.Unmarshal(oaiBody, &oai)
	ch0 := oai["choices"].([]any)[0].(map[string]any)
	if ch0["finish_reason"] != "length" {
		t.Fatalf("openai finish_reason = %v, want length", ch0["finish_reason"])
	}
	anthBody, err := EncodeAnthropicNonStream(&model.ChatRequest{Model: "m"}, events, 0)
	if err != nil {
		t.Fatalf("anth: %v", err)
	}
	var anth map[string]any
	_ = json.Unmarshal(anthBody, &anth)
	if anth["stop_reason"] != "max_tokens" {
		t.Fatalf("anth stop_reason = %v, want max_tokens", anth["stop_reason"])
	}
	rResult, err := EncodeResponsesNonStream(&model.ChatRequest{Model: "m"}, events, ResponsesNonStreamOptions{Model: "m"})
	if err != nil {
		t.Fatalf("responses: %v", err)
	}
	if rResult.Response["status"] != "incomplete" {
		t.Fatalf("responses status = %v, want incomplete", rResult.Response["status"])
	}
}

func TestParseResponsesInterleavedUserAndImageOutput(t *testing.T) {
	rawBody := `{"model":"m","input":[` +
		`{"type":"function_call","call_id":"cA","name":"get_img","arguments":"{}"},` +
		`{"type":"message","role":"user","content":"插话：顺便说下颜色"},` +
		`{"type":"function_call_output","call_id":"cA","output":[{"type":"input_text","text":"截图如下"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}` +
		`]}`
	req, err := parseResponsesRequestBytes([]byte(rawBody))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var roles []string
	for _, m := range req.Messages {
		roles = append(roles, string(m.Role))
	}
	joined := strings.Join(roles, ",")
	if joined != "assistant,tool,user" {
		t.Fatalf("roles = %s, want assistant,tool,user (msgs=%+v)", joined, req.Messages)
	}
	var toolMsg model.Message
	for _, m := range req.Messages {
		if m.Role == model.RoleTool {
			toolMsg = m
		}
		if m.Role == model.RoleUser {
			if len(m.Content) == 0 || !strings.Contains(m.Content[0].Text, "插话：顺便说下颜色") {
				t.Fatalf("interjection text lost: %+v", m)
			}
		}
	}
	hasImg := false
	for _, p := range toolMsg.Content {
		if p.Type == "image_url" && p.ImageURL != "" {
			hasImg = true
		}
	}
	if !hasImg {
		t.Fatalf("image part in function_call_output lost: %+v", toolMsg.Content)
	}
}

func parseResponsesRequestBytes(body []byte) (*model.ChatRequest, error) {
	req := &responsesBody{}
	if err := json.Unmarshal(body, req); err != nil {
		return nil, err
	}
	msgs := appendResponsesItems(nil, mustItems(body))
	return &model.ChatRequest{Model: req.Model, Messages: msgs}, nil
}

func mustItems(body []byte) []json.RawMessage {
	var w struct {
		Input []json.RawMessage `json:"input"`
	}
	_ = json.Unmarshal(body, &w)
	return w.Input
}

func TestParseAnthropicToolResultsGroupedBeforeUserText(t *testing.T) {
	msgs, err := parseAnthropicMessage(json.RawMessage(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"r1"},{"type":"text","text":"中途插话"},{"type":"tool_result","tool_use_id":"c2","content":"r2"}]}`))
	if err != nil {
		t.Fatalf("parse anth: %v", err)
	}
	if len(msgs) != 3 || msgs[0].Role != model.RoleTool || msgs[1].Role != model.RoleTool || msgs[2].Role != model.RoleUser {
		t.Fatalf("unexpected message sequence: %+v", msgs)
	}
}

func TestParseOpenAISingleObjectContent(t *testing.T) {
	m, err := parseOpenAIMessage(json.RawMessage(`{"role":"user","content":{"type":"text","text":"单对象插话"}}`))
	if err != nil || len(m.Content) == 0 || m.Content[0].Text != "单对象插话" {
		t.Fatalf("single object content dropped: %+v err=%v", m, err)
	}
}

func TestParseResponsesStrictPreserved(t *testing.T) {
	tool, ok := parseResponsesTool(json.RawMessage(`{"type":"function","name":"f","strict":true,"parameters":{"type":"object"}}`))
	if !ok || tool.Function.Strict == nil || !*tool.Function.Strict {
		t.Fatalf("strict field lost: %+v", tool.Function.Strict)
	}
}
