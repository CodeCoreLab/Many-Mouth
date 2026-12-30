package protocol

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

var customToolParameters = json.RawMessage(`{"type":"object","properties":{"input":{"type":"string","description":"Raw tool input text."}},"required":["input"]}`)

var defaultToolParameters = json.RawMessage(`{"type":"object","properties":{}}`)

type responsesBody struct {
	Model             string            `json:"model"`
	Input             json.RawMessage   `json:"input"`
	Instructions      string            `json:"instructions"`
	Tools             []json.RawMessage `json:"tools"`
	ToolChoice        json.RawMessage   `json:"tool_choice"`
	ParallelToolCalls *bool             `json:"parallel_tool_calls"`
	MaxOutputTokens   *int              `json:"max_output_tokens"`
	MaxTokens         *int              `json:"max_tokens"`
	Reasoning         *struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
	Stream             bool            `json:"stream"`
	Temperature        *float64        `json:"temperature"`
	TopP               *float64        `json:"top_p"`
	PreviousResponseID string          `json:"previous_response_id"`
	Text               json.RawMessage `json:"text"`
	Metadata           map[string]any  `json:"metadata"`
}

type responsesItemWire struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	ID        string          `json:"id"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Input     json.RawMessage `json:"input"`
	Output    json.RawMessage `json:"output"`
}

func parseResponsesRequest(r *http.Request, maxBytes int64) (*model.ChatRequest, error) {
	raw, err := readBody(r, maxBytes)
	if err != nil {
		return nil, err
	}
	var body responsesBody
	if err := decodeJSONObject(raw, &body); err != nil {
		return nil, badRequest("invalid_json", "invalid JSON body")
	}
	if strings.TrimSpace(body.Model) == "" {
		return nil, badRequest("invalid_request_error", "model is required")
	}
	messages, err := parseResponsesMessages(body)
	if err != nil {
		return nil, badRequest("invalid_json", "invalid JSON body")
	}
	if len(messages) == 0 {
		return nil, badRequest("invalid_request_error", "messages is required")
	}
	req := &model.ChatRequest{
		Model:             body.Model,
		Stream:            body.Stream,
		Messages:          messages,
		Temperature:       body.Temperature,
		TopP:              body.TopP,
		Metadata:          body.Metadata,
		ParallelToolCalls: body.ParallelToolCalls,
	}
	fillRequestMeta(req, r, raw)
	// max_output_tokens 优先，其次 max_tokens。
	if body.MaxOutputTokens != nil && *body.MaxOutputTokens > 0 {
		req.MaxTokens = *body.MaxOutputTokens
	} else if body.MaxTokens != nil && *body.MaxTokens > 0 {
		req.MaxTokens = *body.MaxTokens
	}
	if body.Reasoning != nil {
		req.ReasoningEffort = strings.TrimSpace(body.Reasoning.Effort)
	}
	for _, rawTool := range body.Tools {
		if tool, ok := parseResponsesTool(rawTool); ok {
			req.Tools = append(req.Tools, tool)
		}
	}
	if len(req.Tools) > 0 {
		req.ToolChoice = parseResponsesToolChoice(body.ToolChoice)
	} else {
		req.ParallelToolCalls = nil
	}
	if body.PreviousResponseID != "" {
		if req.Metadata == nil {
			req.Metadata = make(map[string]any)
		}
		req.Metadata["previous_response_id"] = body.PreviousResponseID
	}
	return req, nil
}

func parseResponsesMessages(body responsesBody) ([]model.Message, error) {
	messages := make([]model.Message, 0)
	if strings.TrimSpace(body.Instructions) != "" {
		messages = append(messages, model.Message{
			Role:    model.RoleSystem,
			Content: []model.ContentPart{{Type: "text", Text: body.Instructions}},
		})
	}
	input := bytes.TrimSpace(body.Input)
	if len(input) > 0 && !bytes.Equal(input, []byte("null")) {
		switch input[0] {
		case '"':
			var s string
			if err := json.Unmarshal(input, &s); err != nil {
				return nil, err
			}
			if strings.TrimSpace(s) != "" {
				messages = append(messages, model.Message{
					Role:    model.RoleUser,
					Content: []model.ContentPart{{Type: "text", Text: s}},
				})
			}
		case '{':
			items, err := parseResponsesInputItems(input)
			if err != nil {
				return nil, err
			}
			messages = appendResponsesItems(messages, items)
		case '[':
			items, err := parseResponsesInputItems(input)
			if err != nil {
				return nil, err
			}
			messages = appendResponsesItems(messages, items)
		}
	}
	if instruction := responsesFormatInstruction(body.Text); instruction != "" {
		msg := model.Message{
			Role:    model.RoleSystem,
			Content: []model.ContentPart{{Type: "text", Text: instruction}},
		}
		pos := 0
		if len(messages) > 0 && messages[0].Role == model.RoleSystem {
			pos = 1
		}
		if pos == 0 {
			messages = append([]model.Message{msg}, messages...)
		} else {
			messages = append(messages[:pos], append([]model.Message{msg}, messages[pos:]...)...)
		}
	}
	return messages, nil
}

func parseResponsesInputItems(input []byte) ([]json.RawMessage, error) {
	if input[0] == '{' {
		return []json.RawMessage{append(json.RawMessage(nil), input...)}, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(input, &items); err != nil {
		return nil, err
	}
	return items, nil
}

func appendResponsesItems(messages []model.Message, items []json.RawMessage) []model.Message {
	calls := make([]model.ToolCall, 0)
	var outputs []model.Message
	var after []model.Message
	// 同一批工具调用与结果之间若夹了 user/assistant 文本消息，先保证 assistant(tool_calls) 后紧跟其 tool 结果，
	// 把夹带的文本移到工具组之后输出：既不破坏上游 Chat 配对邻接，也不会让插话凭空消失。
	flushGroup := func() {
		if len(calls) > 0 {
			messages = append(messages, model.Message{Role: model.RoleAssistant, ToolCalls: calls})
		}
		messages = append(messages, outputs...)
		messages = append(messages, after...)
		calls = nil
		outputs = nil
		after = nil
	}
	hasGroup := func() bool { return len(calls) > 0 || len(outputs) > 0 }
	for _, rawItem := range items {
		t := bytes.TrimSpace(rawItem)
		if len(t) == 0 || t[0] != '{' {
			continue
		}
		var item responsesItemWire
		if err := json.Unmarshal(t, &item); err != nil {
			continue
		}
		itemType := strings.ToLower(strings.TrimSpace(item.Type))
		switch itemType {
		case "function_call", "custom_tool_call":
			name := strings.TrimSpace(item.Name)
			if name == "" {
				continue
			}
			arguments := ""
			if itemType == "custom_tool_call" {
				payload, err := marshalJSON(map[string]string{"input": responsesOutputText(item.Input)})
				if err != nil {
					continue
				}
				arguments = string(payload)
			} else {
				arguments = responsesArguments(item.Arguments)
			}
			callID := item.CallID
			if callID == "" {
				callID = item.ID
			}
			if len(outputs) > 0 {
				flushGroup()
			}
			calls = append(calls, model.ToolCall{
				ID:   callID,
				Type: "function",
				Function: model.ToolFunction{
					Name:      name,
					Arguments: arguments,
				},
			})
		case "function_call_output", "custom_tool_call_output", "local_shell_call_output":
			var content []model.ContentPart
			if ot := bytes.TrimSpace(item.Output); len(ot) > 0 && ot[0] == '[' {
				if parts, ok := parseResponsesContent(item.Output, "user"); ok {
					content = parts
				}
			}
			if len(content) == 0 {
				content = []model.ContentPart{{Type: "text", Text: responsesOutputText(item.Output)}}
			}
			outputs = append(outputs, model.Message{
				Role:       model.RoleTool,
				ToolCallID: item.CallID,
				Content:    content,
			})
		case "", "message":
			if item.Role == "" {
				continue
			}
			role := strings.ToLower(strings.TrimSpace(item.Role))
			if role == "developer" {
				role = "system"
			}
			parts, ok := parseResponsesContent(item.Content, role)
			if !ok {
				continue
			}
			msg := model.Message{Role: model.Role(role), Content: parts}
			if hasGroup() {
				after = append(after, msg)
			} else {
				messages = append(messages, msg)
			}
		default:
			// reasoning、item_reference 等条目直接忽略。
		}
	}
	flushGroup()
	return messages
}

func parseResponsesContent(raw json.RawMessage, role string) ([]model.ContentPart, bool) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil, false
	}
	if t[0] == '"' {
		var s string
		if err := json.Unmarshal(t, &s); err != nil {
			return nil, false
		}
		if role == "assistant" && strings.TrimSpace(s) == "" {
			return nil, false
		}
		return []model.ContentPart{{Type: "text", Text: s}}, true
	}
	if t[0] != '[' {
		return nil, false
	}
	var blocks []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		ImageURL json.RawMessage `json:"image_url"`
		URL      string          `json:"url"`
		Detail   string          `json:"detail"`
	}
	if err := json.Unmarshal(t, &blocks); err != nil {
		return nil, false
	}
	parts := make([]model.ContentPart, 0, len(blocks))
	for _, block := range blocks {
		switch strings.ToLower(strings.TrimSpace(block.Type)) {
		case "input_text", "output_text", "text":
			parts = append(parts, model.ContentPart{Type: "text", Text: block.Text})
		case "input_image", "image_url":
			url, detail := parseImageURLField(block.ImageURL)
			if url == "" {
				url = block.URL
			}
			if detail == "" {
				detail = block.Detail
			}
			if url != "" {
				parts = append(parts, model.ContentPart{Type: "image_url", ImageURL: url, Detail: detail})
			}
		}
	}
	if len(parts) == 0 {
		return nil, false
	}
	allText := true
	for _, part := range parts {
		if part.Type != "text" {
			allText = false
			break
		}
	}
	if allText {
		texts := make([]string, len(parts))
		for i, part := range parts {
			texts[i] = part.Text
		}
		return []model.ContentPart{{Type: "text", Text: strings.Join(texts, "\n")}}, true
	}
	return parts, true
}

func responsesFormatInstruction(raw json.RawMessage) string {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || t[0] != '{' {
		return ""
	}
	var wire struct {
		Format *struct {
			Type   string          `json:"type"`
			Schema json.RawMessage `json:"schema"`
		} `json:"format"`
	}
	if err := json.Unmarshal(t, &wire); err != nil || wire.Format == nil {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(wire.Format.Type)) {
	case "json_schema":
		schema := bytes.TrimSpace(wire.Format.Schema)
		if len(schema) == 0 || schema[0] != '{' {
			return ""
		}
		var buf bytes.Buffer
		if err := json.Compact(&buf, schema); err != nil {
			return ""
		}
		return "Reply with a single JSON object that matches this JSON Schema. Do not wrap it in Markdown fences and do not add commentary.\n" + buf.String()
	case "json_object":
		return "Reply with a single JSON object only. Do not wrap it in Markdown fences and do not add commentary."
	}
	return ""
}

func responsesArguments(raw json.RawMessage) string {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return "{}"
	}
	if t[0] == '"' {
		var s string
		if err := json.Unmarshal(t, &s); err == nil {
			return s
		}
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, t); err == nil {
		return buf.String()
	}
	return string(t)
}

func responsesOutputText(raw json.RawMessage) string {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return ""
	}
	if t[0] == '"' {
		var s string
		if err := json.Unmarshal(t, &s); err == nil {
			return s
		}
	}
	if t[0] == '[' {
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(t, &blocks); err == nil {
			texts := make([]string, 0, len(blocks))
			for _, block := range blocks {
				if block.Type == "input_text" || block.Type == "output_text" || block.Type == "text" {
					texts = append(texts, block.Text)
				}
			}
			if len(texts) > 0 {
				return strings.Join(texts, "\n")
			}
		}
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, t); err == nil {
		return buf.String()
	}
	return string(t)
}

func parseResponsesTool(raw json.RawMessage) (model.Tool, bool) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || t[0] != '{' {
		return model.Tool{}, false
	}
	var wire struct {
		Type        string          `json:"type"`
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
		Format      *struct {
			Definition string `json:"definition"`
		} `json:"format"`
		Strict *bool `json:"strict"`
	}
	if err := json.Unmarshal(t, &wire); err != nil {
		return model.Tool{}, false
	}
	name := strings.TrimSpace(wire.Name)
	if name == "" {
		return model.Tool{}, false
	}
	typ := strings.ToLower(strings.TrimSpace(wire.Type))
	if typ == "" {
		typ = "function"
	}
	switch typ {
	case "custom":
		description := wire.Description
		if wire.Format != nil && wire.Format.Definition != "" {
			description += "\n\nThe input must follow this format:\n" + wire.Format.Definition
		}
		return model.Tool{
			Type: "function",
			Function: model.ToolFunctionDefinition{
				Name:        name,
				Description: description,
				Parameters:  append(json.RawMessage(nil), customToolParameters...),
			},
		}, true
	case "function":
		params := bytes.TrimSpace(wire.Parameters)
		if len(params) == 0 || params[0] != '{' {
			params = defaultToolParameters
		}
		return model.Tool{
			Type: "function",
			Function: model.ToolFunctionDefinition{
				Name:        name,
				Description: wire.Description,
				Parameters:  append(json.RawMessage(nil), params...),
				Strict:      wire.Strict,
			},
		}, true
	default:
		// web_search 等内置工具网关没有执行通道，跳过。
		return model.Tool{}, false
	}
}

func parseResponsesToolChoice(raw json.RawMessage) *model.ToolChoice {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil
	}
	if t[0] == '"' {
		var s string
		if err := json.Unmarshal(t, &s); err != nil {
			return nil
		}
		s = strings.ToLower(strings.TrimSpace(s))
		switch s {
		case "auto", "none", "required":
			return &model.ToolChoice{Mode: s}
		}
		return nil
	}
	if t[0] == '{' {
		var obj struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(t, &obj); err != nil {
			return nil
		}
		typ := strings.ToLower(strings.TrimSpace(obj.Type))
		switch typ {
		case "function", "custom":
			name := strings.TrimSpace(obj.Name)
			if name == "" {
				return nil
			}
			return &model.ToolChoice{Mode: "function", Name: name}
		case "auto", "none", "required":
			return &model.ToolChoice{Mode: typ}
		}
	}
	return nil
}
