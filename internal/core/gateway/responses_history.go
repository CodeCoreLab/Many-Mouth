package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

const (
	// 编码工具链会话常跨小时/上百轮：按 7 天保留（与定期清理一致），链深超限时保留最近 N 轮而不是整链判不存在。
	responseHistoryTTL   = 7 * 24 * 3600
	responseHistoryDepth = 512
)

type responseHistoryEntry struct {
	ResponseID string
	PreviousID string
	Messages   []model.Message
	Assistant  *model.Message
	Response   map[string]any
	CreatedAt  int64
	APIKeyID   string
}

func (g *Gateway) loadResponseHistoryEntry(ctx context.Context, responseID string) (*responseHistoryEntry, error) {
	if g.db == nil || g.db.Read() == nil || responseID == "" {
		return nil, nil
	}
	row, err := queryRowMap(g.db.Read(),
		"SELECT * FROM response_history WHERE response_id = ?", responseID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	created := asInt64(row["created_at"])
	if time.Now().Unix()-created > responseHistoryTTL {
		return nil, nil
	}
	entry := &responseHistoryEntry{
		ResponseID: responseID,
		PreviousID: asString(row["previous_id"]),
		CreatedAt:  created,
		APIKeyID:   asString(row["api_key_id"]),
	}
	if raw := strings.TrimSpace(asString(row["messages"])); raw != "" && raw != "[]" && raw != "null" {
		var items []json.RawMessage
		if err := json.Unmarshal([]byte(raw), &items); err != nil {
			return nil, fmt.Errorf("decode response history messages: %w", err)
		}
		entry.Messages = make([]model.Message, 0, len(items))
		for _, item := range items {
			msg, err := decodeHistoryMessage(item)
			if err != nil {
				return nil, fmt.Errorf("decode response history message: %w", err)
			}
			entry.Messages = append(entry.Messages, msg)
		}
	}
	if raw := strings.TrimSpace(asString(row["assistant"])); raw != "" && raw != "{}" && raw != "null" {
		assistant, err := decodeHistoryMessage([]byte(raw))
		if err != nil {
			return nil, fmt.Errorf("decode response history assistant: %w", err)
		}
		if len(assistant.Content) > 0 || len(assistant.ToolCalls) > 0 {
			assistant.Role = model.RoleAssistant
			entry.Assistant = &assistant
		}
	}
	if raw := strings.TrimSpace(asString(row["response"])); raw != "" && raw != "{}" && raw != "null" {
		var resp map[string]any
		if err := json.Unmarshal([]byte(raw), &resp); err != nil {
			return nil, fmt.Errorf("decode response history response: %w", err)
		}
		if resp != nil {
			entry.Response = resp
		}
	}
	return entry, nil
}

type historyMessageWire struct {
	Role             string                `json:"role"`
	Content          json.RawMessage       `json:"content"`
	Name             string                `json:"name"`
	ToolCallID       string                `json:"tool_call_id"`
	ToolCalls        []historyToolCallWire `json:"tool_calls"`
	ReasoningContent string                `json:"reasoning_content"`
	Reasoning        string                `json:"reasoning"`
}

type historyToolCallWire struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

// decodeHistoryMessage 兼容旧版 Python 存盘的 OpenAI 风格消息：content 可以是字符串
// 也可以是内容块数组，arguments 可以是字符串或对象。解析错误一律向上返回。
func decodeHistoryMessage(raw []byte) (model.Message, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || t[0] != '{' {
		return model.Message{}, errors.New("history message must be an object")
	}
	var wire historyMessageWire
	if err := json.Unmarshal(t, &wire); err != nil {
		return model.Message{}, err
	}
	role := strings.ToLower(strings.TrimSpace(wire.Role))
	if role == "" {
		role = "user"
	}
	parts, err := parseHistoryContent(wire.Content)
	if err != nil {
		return model.Message{}, err
	}
	msg := model.Message{
		Role:       model.Role(role),
		Content:    parts,
		Name:       wire.Name,
		ToolCallID: wire.ToolCallID,
	}
	for _, call := range wire.ToolCalls {
		tc := model.ToolCall{
			ID:   call.ID,
			Type: call.Type,
			Function: model.ToolFunction{
				Name:      call.Function.Name,
				Arguments: historyArguments(call.Function.Arguments),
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

func parseHistoryContent(raw json.RawMessage) ([]model.ContentPart, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil, nil
	}
	switch t[0] {
	case '"':
		var text string
		if err := json.Unmarshal(t, &text); err != nil {
			return nil, err
		}
		if text == "" {
			return nil, nil
		}
		return []model.ContentPart{{Type: "text", Text: text}}, nil
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(t, &items); err != nil {
			return nil, err
		}
		parts := make([]model.ContentPart, 0, len(items))
		for _, item := range items {
			it := bytes.TrimSpace(item)
			if len(it) == 0 || bytes.Equal(it, []byte("null")) {
				continue
			}
			if it[0] == '"' {
				var text string
				if err := json.Unmarshal(it, &text); err != nil {
					return nil, err
				}
				if text != "" {
					parts = append(parts, model.ContentPart{Type: "text", Text: text})
				}
				continue
			}
			if it[0] != '{' {
				continue
			}
			var block struct {
				Type     string          `json:"type"`
				Text     string          `json:"text"`
				ImageURL json.RawMessage `json:"image_url"`
				URL      string          `json:"url"`
				Detail   string          `json:"detail"`
			}
			if err := json.Unmarshal(it, &block); err != nil {
				return nil, err
			}
			switch strings.ToLower(strings.TrimSpace(block.Type)) {
			case "", "text", "input_text", "output_text":
				if block.Text != "" {
					parts = append(parts, model.ContentPart{Type: "text", Text: block.Text})
				}
			case "image_url", "input_image", "image":
				url, detail := historyImageURL(block.ImageURL, block.URL, block.Detail)
				if url != "" {
					parts = append(parts, model.ContentPart{Type: "image_url", ImageURL: url, Detail: detail})
				}
			}
		}
		return parts, nil
	case '{':
		var obj struct {
			Text    string `json:"text"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(t, &obj); err != nil {
			return nil, err
		}
		text := obj.Text
		if text == "" {
			text = obj.Content
		}
		if text == "" {
			return nil, nil
		}
		return []model.ContentPart{{Type: "text", Text: text}}, nil
	default:
		return nil, fmt.Errorf("unsupported history content %s", string(t[:1]))
	}
}

func historyImageURL(raw json.RawMessage, fallbackURL, fallbackDetail string) (string, string) {
	t := bytes.TrimSpace(raw)
	if len(t) > 0 && !bytes.Equal(t, []byte("null")) {
		if t[0] == '"' {
			var url string
			if json.Unmarshal(t, &url) == nil {
				return url, fallbackDetail
			}
		}
		if t[0] == '{' {
			var obj struct {
				URL    string `json:"url"`
				Detail string `json:"detail"`
			}
			if json.Unmarshal(t, &obj) == nil {
				if obj.URL != "" {
					return obj.URL, firstNonEmptyString(obj.Detail, fallbackDetail)
				}
			}
		}
	}
	return fallbackURL, fallbackDetail
}

func historyArguments(raw json.RawMessage) string {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return ""
	}
	if t[0] == '"' {
		var s string
		if json.Unmarshal(t, &s) == nil {
			return s
		}
	}
	var buf bytes.Buffer
	if json.Compact(&buf, t) == nil {
		return buf.String()
	}
	return string(t)
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func historyOwned(entry *responseHistoryEntry, apiKeyID string) bool {
	if entry == nil {
		return false
	}
	if entry.APIKeyID == "" || apiKeyID == "" {
		return true
	}
	return entry.APIKeyID == apiKeyID
}

// loadResponseHistory 沿 previous_id 还原完整消息链。
func (g *Gateway) loadResponseHistory(ctx context.Context, responseID, apiKeyID string) []model.Message {
	if responseID == "" {
		return nil
	}
	var chain []*responseHistoryEntry
	seen := map[string]bool{}
	current := responseID
	for current != "" {
		if seen[current] {
			return nil
		}
		if len(chain) >= responseHistoryDepth {
			break
		}
		seen[current] = true
		entry, err := g.loadResponseHistoryEntry(ctx, current)
		if err != nil || entry == nil || !historyOwned(entry, apiKeyID) {
			return nil
		}
		chain = append(chain, entry)
		current = entry.PreviousID
	}
	messages := make([]model.Message, 0)
	for i := len(chain) - 1; i >= 0; i-- {
		messages = append(messages, chain[i].Messages...)
		if chain[i].Assistant != nil {
			messages = append(messages, *chain[i].Assistant)
		}
	}
	return messages
}

func (g *Gateway) responseByID(ctx context.Context, responseID, apiKeyID string) map[string]any {
	entry, err := g.loadResponseHistoryEntry(ctx, responseID)
	if err != nil || entry == nil || !historyOwned(entry, apiKeyID) {
		return nil
	}
	return entry.Response
}

// saveResponseHistory 写入一轮增量历史。
func (g *Gateway) saveResponseHistory(ctx context.Context, responseID, previousID string, messages []model.Message, assistant *model.Message, response map[string]any, apiKeyID string) {
	if g.db == nil || g.db.Write() == nil || responseID == "" {
		return
	}
	now := time.Now().Unix()
	msgRaw, _ := json.Marshal(nonNilMessages(messages))
	assistantRaw := []byte("{}")
	if assistant != nil {
		assistantRaw, _ = json.Marshal(assistant)
	}
	respRaw := []byte("{}")
	if response != nil {
		respRaw, _ = json.Marshal(response)
	}
	_, _ = g.db.Write().ExecContext(ctx, `
INSERT INTO response_history(response_id, previous_id, messages, assistant, response, created_at, api_key_id)
VALUES(?,?,?,?,?,?,?)
ON CONFLICT(response_id) DO UPDATE SET previous_id=excluded.previous_id,
 messages=excluded.messages, assistant=excluded.assistant, response=excluded.response,
 created_at=excluded.created_at, api_key_id=excluded.api_key_id`,
		responseID, previousID, string(msgRaw), string(assistantRaw), string(respRaw), now, apiKeyID)
	_, _ = g.db.Write().ExecContext(ctx,
		"DELETE FROM response_history WHERE created_at < ?", now-max(60, responseHistoryTTL))
}

func nonNilMessages(list []model.Message) []model.Message {
	if list == nil {
		return []model.Message{}
	}
	return list
}

// mergeResponseHistory 去掉客户端重复发送的前缀。
func mergeResponseHistory(history, messages []model.Message) []model.Message {
	if len(history) == 0 {
		return append([]model.Message(nil), messages...)
	}
	if len(messages) == 0 {
		return append([]model.Message(nil), history...)
	}
	histKeys := make([]string, len(history))
	for i, m := range history {
		histKeys[i] = messageCompareKey(m)
	}
	msgKeys := make([]string, len(messages))
	for i, m := range messages {
		msgKeys[i] = messageCompareKey(m)
	}
	limit := len(history)
	if len(messages) < limit {
		limit = len(messages)
	}
	for size := limit; size >= 1; size-- {
		match := true
		for i := 0; i < size; i++ {
			if histKeys[len(history)-size+i] != msgKeys[i] {
				match = false
				break
			}
		}
		if match {
			out := append([]model.Message(nil), history...)
			return append(out, messages[size:]...)
		}
	}
	out := append([]model.Message(nil), history...)
	return append(out, messages...)
}

func messageCompareKey(m model.Message) string {
	raw, _ := json.Marshal(m)
	return string(raw)
}

// assistantMapToMessage 把 Responses 协议的 assistant 消息结构转回 IR 消息。
func assistantMapToMessage(m map[string]any) *model.Message {
	if m == nil {
		return nil
	}
	out := &model.Message{Role: model.RoleAssistant}
	switch c := m["content"].(type) {
	case string:
		if c != "" {
			out.Content = []model.ContentPart{{Type: "text", Text: c}}
		}
	case []any:
		for _, raw := range c {
			if part, ok := raw.(map[string]any); ok {
				if text, ok := part["text"].(string); ok && text != "" {
					out.Content = append(out.Content, model.ContentPart{Type: "text", Text: text})
				}
			}
		}
	}
	switch calls := m["tool_calls"].(type) {
	case []map[string]any:
		for _, call := range calls {
			out.ToolCalls = append(out.ToolCalls, historyToolCallFromMap(call))
		}
	case []any:
		for _, raw := range calls {
			if call, ok := raw.(map[string]any); ok {
				out.ToolCalls = append(out.ToolCalls, historyToolCallFromMap(call))
			}
		}
	}
	out.ToolCalls = nonEmptyToolCalls(out.ToolCalls)
	if len(out.Content) == 0 && len(out.ToolCalls) == 0 {
		return nil
	}
	return out
}

func historyToolCallFromMap(call map[string]any) model.ToolCall {
	fn, _ := call["function"].(map[string]any)
	args := ""
	if v, ok := fn["arguments"].(string); ok {
		args = v
	}
	return model.ToolCall{
		ID: anyString(call["id"]), Type: "function",
		Function: model.ToolFunction{Name: anyString(fn["name"]), Arguments: args},
	}
}

func nonEmptyToolCalls(calls []model.ToolCall) []model.ToolCall {
	out := calls[:0]
	for _, call := range calls {
		if call.Function.Name != "" {
			out = append(out, call)
		}
	}
	return out
}

// responsesCustomTools 从原始请求体取 custom 工具名与并行开关。
// 只解析顶层 tools 字段，避免把 messages/input 等大字段完整解码成对象树。
func responsesCustomTools(raw []byte) []string {
	var top struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(raw, &top) != nil {
		return nil
	}
	out := make([]string, 0)
	for _, item := range top.Tools {
		var tool struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		if json.Unmarshal(item, &tool) != nil {
			continue
		}
		if tool.Type != "custom" {
			continue
		}
		if name := strings.TrimSpace(tool.Name); name != "" {
			out = append(out, name)
		}
	}
	return out
}
