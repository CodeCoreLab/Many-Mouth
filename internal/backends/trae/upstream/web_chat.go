package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// WebChannels 是 web 通道集合。
var WebChannels = map[string]bool{"remote": true, "work": true}

// BuildSessionBody 构造 web 通道 chat_sessions 请求体（参考 web_chat.py build_session_body）。
func BuildSessionBody(resolved *ResolvedModel, messages []model.Message, userID string) map[string]any {
	channel := resolved.Channel
	if channel == "" {
		channel = resolved.Endpoint
	}
	mode := "code"
	if channel == "work" {
		mode = "work"
	}
	content := flattenWebMessages(messages)
	queryRaw, _ := json.Marshal(content)
	initial := map[string]any{
		"chat_session_id":          "",
		"content":                  content,
		"query":                    string(queryRaw),
		"model_name":               resolved.ConfigName,
		"agent_type":               resolved.AgentType,
		"model_selection_strategy": "manual",
		"common_params":            webCommonParams(userID, mode),
	}
	if raw, ok := resolved.Entry["raw"].(map[string]any); ok && len(raw) > 0 {
		initial["custom_model"] = raw
	}
	return map[string]any{
		"mode":                mode,
		"environment_id":      "default",
		"initial_message":     initial,
		"env":                 "remote",
		"auto_create_project": false,
		"origin":              "web",
	}
}

func webCommonParams(userID, mode string) string {
	raw, _ := json.Marshal(map[string]any{
		"language":        "zh-cn",
		"app_language":    "zh-CN",
		"quality":         "stable",
		"app_version":     "1.0.0.1229",
		"web_id":          "",
		"user_identity":   "Free",
		"is_freshman":     "0",
		"biz_user_id":     userID,
		"user_unique_id":  userID,
		"scope":           "marscode-cn",
		"tenant":          "marscode",
		"region":          "cn",
		"aiRegion":        "cn",
		"is_privacy_mode": 0,
		"privacy_mode":    "off",
		"solo_chat_mode":  mode,
	})
	return string(raw)
}

func flattenWebMessages(messages []model.Message) []map[string]any {
	items := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		role := string(m.Role)
		text := nativeTextOfMessage(m)
		if role == "system" && text != "" {
			text = "[System]\n" + text
		} else if role == "assistant" && text != "" {
			text = "[Assistant]\n" + text
		}
		for _, call := range m.ToolCalls {
			args := call.Function.Arguments
			if args == "" {
				args = "{}"
			}
			text += "\n[Client Tool Call: " + call.ID + " " + call.Function.Name + "]\nArguments: " + args
		}
		if role == "tool" {
			name := m.Name
			if name == "" {
				name = "tool"
			}
			text = "[Client Tool Result: " + m.ToolCallID + " " + name + "]\n" + text
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		items = append(items, map[string]any{
			"type": "text",
			"data": map[string]any{"content": text},
		})
	}
	return items
}

// StreamWebChat 是 web 通道（remote/work）入口：POST /chat_sessions 建会话，
// 再 GET /chat_sessions/{id}/events 消费 SSE，参考 web_chat.py。
func StreamWebChat(ctx context.Context, client *http.Client, cfg *config.Config, ep Endpoints, token, userID string, resolved *ResolvedModel, messages []model.Message) (model.ChatStream, error) {
	if client == nil {
		client = newHTTPClientForConfig(cfg)
	}
	headers := WebHeaders(cfg, ep, token, userID, firstNonEmpty(resolved.AgentType, resolved.Channel))
	body := BuildSessionBody(resolved, messages, userID)
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, &UpstreamError{Message: "encode web session body: " + err.Error(), Status: http.StatusInternalServerError}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.WebAPIBase+"/chat_sessions", bytes.NewReader(raw))
	if err != nil {
		return nil, &UpstreamError{Message: "build web session request: " + err.Error(), Status: http.StatusInternalServerError}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, &UpstreamError{Message: "web session request failed: " + err.Error(), Status: http.StatusBadGateway}
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, &UpstreamError{Message: fmt.Sprintf("web session HTTP %d: %s", resp.StatusCode, truncateBytes(data, 500)), Status: resp.StatusCode}
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, &UpstreamError{Message: "web session returned invalid JSON", Status: http.StatusBadGateway}
	}
	inner, _ := payload["data"].(map[string]any)
	if inner == nil {
		inner = payload
	}
	sessionID := stringField(inner, "chat_session_id")
	messageID := stringField(inner, "message_id")
	if sessionID == "" || messageID == "" {
		return nil, &UpstreamError{Message: "web session missing ids", Status: http.StatusBadGateway}
	}
	url := ep.WebAPIBase + "/chat_sessions/" + sessionID + "/events?reply_to_message_id=" + messageID
	eventReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, &UpstreamError{Message: err.Error(), Status: http.StatusInternalServerError}
	}
	for k, v := range headers {
		eventReq.Header.Set(k, v)
	}
	streamResp, err := client.Do(eventReq)
	if err != nil {
		return nil, &UpstreamError{Message: "web events request failed: " + err.Error(), Status: http.StatusBadGateway}
	}
	if streamResp.StatusCode >= http.StatusBadRequest {
		detail, _ := io.ReadAll(io.LimitReader(streamResp.Body, 500))
		streamResp.Body.Close()
		return nil, &UpstreamError{Message: fmt.Sprintf("web events HTTP %d: %s", streamResp.StatusCode, string(detail)), Status: streamResp.StatusCode}
	}
	return &WebChatStream{
		resp: streamResp, reader: NewSSEReader(streamResp.Body),
		states: map[string]*webPlanState{}, answer: &TextAccumulator{}, message: &webPlanState{},
	}, nil
}

type webPlanState struct {
	reasoning TextAccumulator
	answer    TextAccumulator
}

type WebChatStream struct {
	resp    *http.Response
	reader  *SSEReader
	states  map[string]*webPlanState
	answer  *TextAccumulator
	message *webPlanState
	pending []model.ChatEvent
	done    bool
	closed  bool
}

func webText(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case []any:
		var b strings.Builder
		for _, item := range v {
			block, ok := item.(map[string]any)
			if !ok {
				if s, ok := item.(string); ok {
					b.WriteString(s)
				}
				continue
			}
			typ := strings.ToLower(stringField(block, "type"))
			if typ == "reasoning" || typ == "thinking" || typ == "reasoning_text" {
				continue
			}
			if text := firstString(block, "text", "content"); text != "" {
				b.WriteString(text)
			}
		}
		return b.String()
	case map[string]any:
		return firstString(v, "text", "content")
	}
	return ""
}

func webPlanSnapshots(data map[string]any) (string, string) {
	content := webText(data["content"])
	reasoning := firstString(data, "reasoning_content", "reasoningContent", "reasoning")
	thought := stringField(data, "thought")
	if content != "" {
		if reasoning != "" {
			return reasoning, content
		}
		return thought, content
	}
	if reasoning != "" {
		return reasoning, thought
	}
	if thought != "" {
		return "", thought
	}
	return "", ""
}

func (w *WebChatStream) emitPlan(state *webPlanState, reasoning, answer string) []model.ChatEvent {
	var out []model.ChatEvent
	if delta := state.reasoning.Add(reasoning); delta != "" {
		out = append(out, model.ChatEvent{Type: model.EventReasoningDelta, Reasoning: delta})
	}
	if delta := w.answer.Add(answer); delta != "" {
		out = append(out, model.ChatEvent{Type: model.EventTextDelta, Text: delta})
	}
	return out
}

func (w *WebChatStream) Next(ctx context.Context) (model.ChatEvent, error) {
	if len(w.pending) > 0 {
		ev := w.pending[0]
		w.pending = w.pending[1:]
		return ev, nil
	}
	for {
		if w.done {
			return model.ChatEvent{}, io.EOF
		}
		if err := ctx.Err(); err != nil {
			w.done = true
			return model.ChatEvent{}, &UpstreamError{Message: "web stream cancelled: " + err.Error(), Status: model.StatusClientClosedRequest}
		}
		ev, err := w.reader.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				w.done = true
				return model.ChatEvent{Type: model.EventFinish, FinishReason: "stop"}, nil
			}
			w.done = true
			if ctx.Err() != nil {
				return model.ChatEvent{}, &UpstreamError{Message: "web stream cancelled: " + ctx.Err().Error(), Status: model.StatusClientClosedRequest}
			}
			return model.ChatEvent{}, &UpstreamError{Message: "web stream interrupted: " + err.Error(), Status: http.StatusBadGateway}
		}
		payload := strings.TrimSpace(ev.Data)
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			w.done = true
			return model.ChatEvent{Type: model.EventFinish, FinishReason: "stop"}, nil
		}
		var data map[string]any
		if json.Unmarshal([]byte(payload), &data) != nil || data == nil {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(firstNonEmpty(stringField(data, "event"), stringField(data, "type"), ev.Name)))
		name = strings.ReplaceAll(name, "-", "_")
		switch name {
		case "heartbeat", "keepalive", "ping", "status_changed", "platform_timing", "timing_events", "model_config":
			continue
		case "error":
			return model.ChatEvent{Type: model.EventError, Err: ErrorFromPayload(data)}, nil
		case "token_usage":
			raw := data["usage"]
			if raw == nil {
				raw = data
			}
			if usage := MapUsage(raw); usage != nil {
				return model.ChatEvent{Type: model.EventUsage, Usage: usage}, nil
			}
			continue
		case "done":
			w.done = true
			reason := normalizeFinishReason(stringField(data, "finish_reason"))
			return model.ChatEvent{Type: model.EventFinish, FinishReason: reason}, nil
		}
		if toolInfo, ok := data["tool_call_info"].(map[string]any); ok {
			if stringField(toolInfo, "name") == "finish" {
				if params, ok := toolInfo["params"].(map[string]any); ok {
					if summary := stringField(params, "summary"); summary != "" {
						if delta := w.answer.Add(summary); delta != "" {
							return model.ChatEvent{Type: model.EventTextDelta, Text: delta}, nil
						}
					}
				}
			}
		}
		if name == "plan_item" {
			planID := firstNonEmpty(stringField(data, "id"), "plan-0")
			state := w.states[planID]
			if state == nil {
				state = &webPlanState{}
				w.states[planID] = state
			}
			reasoning, answer := webPlanSnapshots(data)
			if events := w.emitPlan(state, reasoning, answer); len(events) > 0 {
				w.pending = append(w.pending, events...)
				return w.pop(), nil
			}
			continue
		}
		switch name {
		case "message", "assistant_message", "agent_message", "response", "text", "output":
			reasoning, answer := webPlanSnapshots(data)
			if events := w.emitPlan(w.message, reasoning, answer); len(events) > 0 {
				w.pending = append(w.pending, events...)
				return w.pop(), nil
			}
		}
	}
}

func (w *WebChatStream) pop() model.ChatEvent {
	ev := w.pending[0]
	w.pending = w.pending[1:]
	return ev
}

func (w *WebChatStream) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	if w.resp != nil && w.resp.Body != nil {
		return w.resp.Body.Close()
	}
	return nil
}
