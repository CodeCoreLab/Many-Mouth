package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

type openAIChatBody struct {
	Model               string            `json:"model"`
	Messages            []json.RawMessage `json:"messages"`
	Stream              bool              `json:"stream"`
	Tools               []json.RawMessage `json:"tools"`
	ToolChoice          json.RawMessage   `json:"tool_choice"`
	ParallelToolCalls   *bool             `json:"parallel_tool_calls"`
	MaxTokens           *int              `json:"max_tokens"`
	MaxCompletionTokens *int              `json:"max_completion_tokens"`
	Temperature         *float64          `json:"temperature"`
	TopP                *float64          `json:"top_p"`
	Stop                json.RawMessage   `json:"stop"`
	ReasoningEffort     string            `json:"reasoning_effort"`
	Reasoning           *struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
	Metadata map[string]any `json:"metadata"`
}

func parseOpenAIChatRequest(r *http.Request, maxBytes int64) (*model.ChatRequest, error) {
	raw, err := readBody(r, maxBytes)
	if err != nil {
		return nil, err
	}
	var body openAIChatBody
	if err := decodeJSONObject(raw, &body); err != nil {
		return nil, badRequest("invalid_json", "invalid JSON body")
	}
	if strings.TrimSpace(body.Model) == "" {
		return nil, badRequest("invalid_request_error", "model is required")
	}
	req := &model.ChatRequest{
		Model:             body.Model,
		Stream:            body.Stream,
		Temperature:       body.Temperature,
		TopP:              body.TopP,
		Stop:              parseStop(body.Stop),
		Metadata:          body.Metadata,
		ParallelToolCalls: body.ParallelToolCalls,
	}
	fillRequestMeta(req, r, raw)
	// 与参考实现一致：max_tokens 优先，其次 max_completion_tokens。
	if body.MaxTokens != nil && *body.MaxTokens > 0 {
		req.MaxTokens = *body.MaxTokens
	} else if body.MaxCompletionTokens != nil && *body.MaxCompletionTokens > 0 {
		req.MaxTokens = *body.MaxCompletionTokens
	}
	req.ReasoningEffort = strings.TrimSpace(body.ReasoningEffort)
	if req.ReasoningEffort == "" && body.Reasoning != nil {
		req.ReasoningEffort = strings.TrimSpace(body.Reasoning.Effort)
	}
	for _, rawMsg := range body.Messages {
		msg, err := parseOpenAIMessage(rawMsg)
		if err != nil {
			return nil, badRequest("invalid_json", "invalid JSON body")
		}
		req.Messages = append(req.Messages, msg)
	}
	if len(req.Messages) == 0 {
		return nil, badRequest("invalid_request_error", "messages is required")
	}
	for _, rawTool := range body.Tools {
		if tool, ok := parseOpenAITool(rawTool); ok {
			req.Tools = append(req.Tools, tool)
		}
	}
	req.ToolChoice = parseOpenAIToolChoice(body.ToolChoice)
	return req, nil
}

type openAIMessageWire struct {
	Role             string               `json:"role"`
	Content          json.RawMessage      `json:"content"`
	Name             string               `json:"name"`
	ToolCallID       string               `json:"tool_call_id"`
	ToolCalls        []openAIToolCallWire `json:"tool_calls"`
	ReasoningContent string               `json:"reasoning_content"`
	Reasoning        string               `json:"reasoning"`
}

type openAIToolCallWire struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

func parseOpenAIMessage(raw json.RawMessage) (model.Message, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || t[0] != '{' {
		return model.Message{}, errors.New("message must be an object")
	}
	var wire openAIMessageWire
	if err := json.Unmarshal(t, &wire); err != nil {
		return model.Message{}, err
	}
	role := strings.ToLower(strings.TrimSpace(wire.Role))
	if role == "" {
		role = "user"
	}
	msg := model.Message{
		Role:       model.Role(role),
		Name:       wire.Name,
		ToolCallID: wire.ToolCallID,
		Raw:        append(json.RawMessage(nil), t...),
	}
	parts, err := parseOpenAIContent(wire.Content)
	if err != nil {
		return model.Message{}, err
	}
	msg.Content = parts
	for _, call := range wire.ToolCalls {
		tc := model.ToolCall{
			ID:   call.ID,
			Type: call.Type,
			Function: model.ToolFunction{
				Name:      call.Function.Name,
				Arguments: rawToArguments(call.Function.Arguments),
			},
		}
		if tc.Type == "" {
			tc.Type = "function"
		}
		msg.ToolCalls = append(msg.ToolCalls, tc)
	}
	if wire.ReasoningContent != "" {
		msg.Reasoning = wire.ReasoningContent
	} else {
		msg.Reasoning = wire.Reasoning
	}
	return msg, nil
}

func parseOpenAIContent(raw json.RawMessage) ([]model.ContentPart, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil, nil
	}
	switch t[0] {
	case '"':
		var s string
		if err := json.Unmarshal(t, &s); err != nil {
			return nil, err
		}
		return []model.ContentPart{{Type: "text", Text: s}}, nil
	case '{':
		if part, ok := convertOpenAIBlock(t); ok {
			return []model.ContentPart{part}, nil
		}
		return nil, nil
	case '[':
		var blocks []json.RawMessage
		if err := json.Unmarshal(t, &blocks); err != nil {
			return nil, err
		}
		parts := make([]model.ContentPart, 0, len(blocks))
		for _, block := range blocks {
			if part, ok := convertOpenAIBlock(block); ok {
				parts = append(parts, part)
			}
		}
		return parts, nil
	default:
		return nil, nil
	}
}

func openAIStringValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func firstOpenAIString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if s := strings.TrimSpace(openAIStringValue(m[key])); s != "" {
			return s
		}
	}
	return ""
}

func convertOpenAIBlock(raw json.RawMessage) (model.ContentPart, bool) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 {
		return model.ContentPart{}, false
	}
	if t[0] == '"' {
		var s string
		if json.Unmarshal(t, &s) != nil || s == "" {
			return model.ContentPart{}, false
		}
		return model.ContentPart{Type: "text", Text: s}, true
	}
	if t[0] != '{' {
		return model.ContentPart{}, false
	}
	var block map[string]any
	if err := json.Unmarshal(t, &block); err != nil || block == nil {
		return model.ContentPart{}, false
	}
	blockType := strings.ToLower(strings.TrimSpace(openAIStringValue(block["type"])))
	switch blockType {
	case "text", "input_text", "output_text":
		text := openAIStringValue(block["text"])
		if text == "" {
			text = openAIStringValue(block["content"])
		}
		return model.ContentPart{Type: "text", Text: text}, true
	case "image_url", "input_image", "image":
		url, detail := "", openAIStringValue(block["detail"])
		if blockType == "image" {
			if source, ok := block["source"].(map[string]any); ok {
				switch strings.ToLower(openAIStringValue(source["type"])) {
				case "base64":
					media := firstOpenAIString(source, "media_type")
					if media == "" {
						media = "image/png"
					}
					if data := openAIStringValue(source["data"]); data != "" {
						url = "data:" + media + ";base64," + data
					}
				case "url":
					url = openAIStringValue(source["url"])
				}
			}
			if url == "" {
				url, detail = parseOpenAIImageField(block["image_url"])
				if url == "" {
					url, detail = parseOpenAIImageField(block["url"])
				}
			}
		} else {
			field := block["image_url"]
			if field == nil {
				field = block["image"]
			}
			url, detail = parseOpenAIImageField(field)
			if url == "" {
				url = openAIStringValue(block["url"])
			}
		}
		if detail == "" {
			detail = openAIStringValue(block["detail"])
		}
		if url == "" {
			return model.ContentPart{}, false
		}
		return model.ContentPart{Type: "image_url", ImageURL: url, Detail: detail}, true
	case "file", "input_file", "document", "attachment":
		part := model.ContentPart{Type: blockType}
		fileObj, _ := block["file"].(map[string]any)
		if fileObj == nil {
			fileObj = map[string]any{}
		}
		part.FileName = firstOpenAIString(fileObj, "filename")
		if part.FileName == "" {
			part.FileName = firstOpenAIString(block, "filename", "name")
		}
		part.MimeType = firstOpenAIString(fileObj, "mime_type")
		if part.MimeType == "" {
			part.MimeType = firstOpenAIString(block, "mime_type", "mime")
		}
		dataURL := firstOpenAIString(fileObj, "file_data")
		if dataURL == "" {
			dataURL = firstOpenAIString(block, "file_data", "uri", "url")
		}
		if dataURL == "" {
			if source, ok := block["source"].(map[string]any); ok && strings.EqualFold(openAIStringValue(source["type"]), "base64") {
				media := firstOpenAIString(source, "media_type")
				if media == "" {
					media = part.MimeType
				}
				if media == "" {
					media = "application/octet-stream"
				}
				if payload := openAIStringValue(source["data"]); payload != "" {
					dataURL = "data:" + media + ";base64," + payload
				}
			}
		}
		if dataURL != "" {
			if strings.HasPrefix(dataURL, "data:") {
				mime, data := splitDataURL(dataURL)
				if mime != "" {
					part.MimeType = mime
				}
				part.Data = data
			} else {
				part.ImageURL = dataURL
			}
		}
		return part, true
	case "video_url", "video", "input_video":
		part := model.ContentPart{Type: blockType}
		part.FileName = firstOpenAIString(block, "filename", "name")
		part.MimeType = firstOpenAIString(block, "mime_type", "mime")
		dataURL := ""
		for _, key := range []string{"video_url", "video", "url"} {
			if field, ok := block[key]; ok && field != nil {
				if s, ok := field.(string); ok {
					dataURL = s
				} else if m, ok := field.(map[string]any); ok {
					dataURL = openAIStringValue(m["url"])
				}
				if dataURL != "" {
					break
				}
			}
		}
		if dataURL != "" {
			if strings.HasPrefix(dataURL, "data:") {
				mime, data := splitDataURL(dataURL)
				if mime != "" {
					part.MimeType = mime
				}
				part.Data = data
			} else {
				part.ImageURL = dataURL
			}
		}
		return part, true
	default:
		// 未知内容块原样透传，交给后端按 Raw 输出。
		part := model.ContentPart{Type: blockType, Raw: append(json.RawMessage(nil), t...)}
		if text := openAIStringValue(block["text"]); text != "" {
			part.Text = text
		}
		return part, true
	}
}

// parseOpenAIImageField 解析 image_url/url 字段：字符串或 {url, detail}。
func parseOpenAIImageField(field any) (string, string) {
	switch v := field.(type) {
	case string:
		return v, ""
	case map[string]any:
		return openAIStringValue(v["url"]), openAIStringValue(v["detail"])
	}
	return "", ""
}

type openAIToolWire struct {
	Type        string          `json:"type"`
	Function    json.RawMessage `json:"function"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	InputSchema json.RawMessage `json:"input_schema"`
}

func parseOpenAITool(raw json.RawMessage) (model.Tool, bool) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || t[0] != '{' {
		return model.Tool{}, false
	}
	var wire openAIToolWire
	if err := json.Unmarshal(t, &wire); err != nil {
		return model.Tool{}, false
	}
	fn := bytes.TrimSpace(wire.Function)
	if len(fn) > 0 && !bytes.Equal(fn, []byte("null")) {
		def, ok := parseOpenAIToolFunction(fn)
		if !ok {
			return model.Tool{}, false
		}
		typ := strings.TrimSpace(wire.Type)
		if typ == "" {
			typ = "function"
		}
		if typ != "function" {
			return model.Tool{}, false
		}
		return model.Tool{Type: "function", Function: def}, true
	}
	// 非 {type:function, function:{...}} 形态：按官方 _convert_tools 用 name/description/input_schema 重包为 function 工具。
	name := strings.TrimSpace(wire.Name)
	if name == "" {
		return model.Tool{}, false
	}
	params := wire.InputSchema
	if len(bytes.TrimSpace(params)) == 0 {
		params = wire.Parameters
	}
	return model.Tool{
		Type: "function",
		Function: model.ToolFunctionDefinition{
			Name:        name,
			Description: wire.Description,
			Parameters:  cloneRaw(params),
		},
	}, true
}

func parseOpenAIToolFunction(raw json.RawMessage) (model.ToolFunctionDefinition, bool) {
	t := bytes.TrimSpace(raw)
	var head struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
		Strict      *bool           `json:"strict"`
	}
	if err := json.Unmarshal(t, &head); err != nil {
		return model.ToolFunctionDefinition{}, false
	}
	name := strings.TrimSpace(head.Name)
	if name == "" {
		return model.ToolFunctionDefinition{}, false
	}
	def := model.ToolFunctionDefinition{
		Name:        name,
		Description: head.Description,
		Parameters:  cloneRaw(head.Parameters),
		Strict:      head.Strict,
	}
	var all map[string]json.RawMessage
	if json.Unmarshal(t, &all) == nil {
		for key, value := range all {
			switch key {
			case "name", "description", "parameters", "strict":
				continue
			}
			if def.Extra == nil {
				def.Extra = map[string]json.RawMessage{}
			}
			def.Extra[key] = cloneRaw(value)
		}
	}
	return def, true
}

func parseOpenAIToolChoice(raw json.RawMessage) *model.ToolChoice {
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
			Type     string `json:"type"`
			Name     string `json:"name"`
			Function *struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if err := json.Unmarshal(t, &obj); err != nil {
			return nil
		}
		typ := strings.ToLower(strings.TrimSpace(obj.Type))
		switch typ {
		case "auto", "none", "required":
			return &model.ToolChoice{Mode: typ}
		case "function":
			name := strings.TrimSpace(obj.Name)
			if obj.Function != nil && strings.TrimSpace(obj.Function.Name) != "" {
				name = strings.TrimSpace(obj.Function.Name)
			}
			if name == "" {
				return &model.ToolChoice{Mode: "auto"}
			}
			return &model.ToolChoice{Mode: "function", Name: name}
		case "":
			if obj.Function != nil && strings.TrimSpace(obj.Function.Name) != "" {
				return &model.ToolChoice{Mode: "function", Name: strings.TrimSpace(obj.Function.Name)}
			}
		}
	}
	return nil
}
