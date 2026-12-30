package protocol

import (
	"crypto/sha1"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

type openAIStreamEncoder struct {
	model         string
	id            string
	created       int64
	started       bool
	finished      bool
	failed        bool
	finishReason  string
	usage         *model.Usage
	maxTokens     int
	contentTokens float64
	truncated     bool
	toolCalls     int
}

func newOpenAIStreamEncoder(opts Options) StreamEncoder {
	return &openAIStreamEncoder{
		model:     opts.Model,
		id:        "chatcmpl-" + randomHex(16),
		created:   time.Now().Unix(),
		maxTokens: opts.MaxTokens,
	}
}

// systemFingerprint 生成与 Python 一致的稳定后端指纹。
func systemFingerprint(model string) string {
	sum := sha1.Sum([]byte("trae-mouth:" + strings.ToLower(strings.TrimSpace(model))))
	return hex.EncodeToString(sum[:])[:16]
}

func (e *openAIStreamEncoder) startChunk() ([]byte, error) {
	if e.started {
		return nil, nil
	}
	e.started = true
	return e.chunk(map[string]any{"role": "assistant"}, nil, nil)
}

func (e *openAIStreamEncoder) chunk(delta map[string]any, finishReason any, usage map[string]any) ([]byte, error) {
	if delta == nil {
		delta = map[string]any{}
	}
	payload := map[string]any{
		"id":                 e.id,
		"object":             "chat.completion.chunk",
		"created":            e.created,
		"model":              e.model,
		"system_fingerprint": systemFingerprint(e.model),
		"choices": []map[string]any{{
			"index":         0,
			"delta":         delta,
			"finish_reason": finishReason,
			"logprobs":      nil,
		}},
	}
	if usage != nil {
		payload["usage"] = usage
	}
	return sseDataBytes(payload)
}

// clipText 按剩余输出额度裁剪文本增量；返回空串表示额度已用尽。
func (e *openAIStreamEncoder) clipText(delta string) string {
	if e.maxTokens <= 0 || delta == "" {
		return delta
	}
	room := float64(e.maxTokens) - e.contentTokens
	if room <= 0 {
		e.truncated = true
		return ""
	}
	cost := 0.0
	for _, r := range delta {
		if IsWideChar(r) {
			cost += 1.0
		} else {
			cost += 0.25
		}
	}
	if cost <= room {
		e.contentTokens += cost
		return delta
	}
	var b strings.Builder
	used := 0.0
	for _, r := range delta {
		step := 0.25
		if IsWideChar(r) {
			step = 1.0
		}
		if used+step > room {
			break
		}
		b.WriteRune(r)
		used += step
	}
	e.contentTokens += used
	e.truncated = true
	return b.String()
}

func (e *openAIStreamEncoder) Encode(ev model.ChatEvent) ([]byte, error) {
	switch ev.Type {
	case model.EventError:
		e.failed = true
		message := "upstream error"
		if ev.Err != nil && ev.Err.Message != "" {
			message = ev.Err.Message
		}
		return sseDataBytes(map[string]any{"error": map[string]any{"message": message, "type": "upstream_error"}})
	case model.EventUsage:
		if ev.Usage != nil {
			u := *ev.Usage
			e.usage = &u
		}
		return nil, nil
	case model.EventFinish:
		e.finishReason = normalizeFinishReason(ev.FinishReason)
		if ev.Truncated {
			e.truncated = true
		}
		return nil, nil
	}

	var delta map[string]any
	switch ev.Type {
	case model.EventTextDelta:
		text := e.clipText(ev.Text)
		if text == "" {
			return nil, nil
		}
		delta = map[string]any{"content": text}
	case model.EventReasoningDelta:
		if ev.Reasoning == "" {
			return nil, nil
		}
		delta = map[string]any{"reasoning_content": ev.Reasoning}
	case model.EventToolCallDelta, model.EventToolCallDone:
		tc := ev.ToolCall
		if tc == nil {
			return nil, nil
		}
		if tc.ID == "" && tc.Name == "" && tc.Arguments == "" {
			return nil, nil
		}
		call := map[string]any{"index": tc.Index}
		fn := map[string]any{}
		if tc.ID != "" {
			call["id"] = tc.ID
			call["type"] = "function"
		}
		if tc.Name != "" {
			fn["name"] = tc.Name
		}
		if tc.Arguments != "" {
			fn["arguments"] = tc.Arguments
		}
		if len(fn) > 0 {
			call["function"] = fn
		}
		if tc.Name != "" || tc.Done {
			e.toolCalls++
		}
		delta = map[string]any{"tool_calls": []any{call}}
	default:
		return nil, nil
	}

	start, err := e.startChunk()
	if err != nil {
		return nil, err
	}
	chunk, err := e.chunk(delta, nil, nil)
	if err != nil {
		return nil, err
	}
	return append(start, chunk...), nil
}

// Truncated 返回是否因下游 max_tokens 截断了正文。
func (e *openAIStreamEncoder) Truncated() bool { return e.truncated }

func (e *openAIStreamEncoder) Finish() ([]byte, error) {
	if e.finished {
		return nil, nil
	}
	e.finished = true
	if e.failed {
		// 错误事件已经收尾，只补 SSE 结束标记；不能再伪造 finish_reason=stop，
		// 否则客户端和监控会把上游失败当成正常结束。
		return []byte("data: [DONE]\n\n"), nil
	}
	start, err := e.startChunk()
	if err != nil {
		return nil, err
	}
	reason := e.finishReason
	if reason == "" {
		reason = "stop"
	}
	if e.toolCalls > 0 && reason == "stop" {
		reason = "tool_calls"
	}
	if e.truncated && (reason == "stop" || reason == "tool_calls") {
		reason = "length"
	}
	chunk, err := e.chunk(map[string]any{}, reason, openAIUsageMap(e.usage))
	if err != nil {
		return nil, err
	}
	out := append(start, chunk...)
	out = append(out, "data: [DONE]\n\n"...)
	return out, nil
}

// accumulateToolCall 汇总非流式响应里的工具调用。
func accumulateToolCall(calls map[int]*nonStreamToolCall, order *[]int, tc *model.ToolCallDelta, done bool) {
	if tc == nil {
		return
	}
	call, ok := calls[tc.Index]
	if !ok {
		call = &nonStreamToolCall{}
		calls[tc.Index] = call
		*order = append(*order, tc.Index)
	}
	if tc.ID != "" {
		call.id = tc.ID
	}
	if tc.Name != "" {
		call.name = tc.Name
	}
	if done {
		if call.args.Len() == 0 && tc.Arguments != "" {
			call.args.WriteString(tc.Arguments)
		}
		call.done = true
	} else if tc.Arguments != "" {
		call.args.WriteString(tc.Arguments)
	}
}

type nonStreamToolCall struct {
	id   string
	name string
	args strings.Builder
	done bool
}

func encodeOpenAINonStream(req *model.ChatRequest, events []model.ChatEvent) ([]byte, error) {
	return encodeOpenAINonStreamWithMeta(req, events, nil)
}

func encodeOpenAINonStreamWithMeta(req *model.ChatRequest, events []model.ChatEvent, meta map[string]any) ([]byte, error) {
	modelName := ""
	if req != nil {
		modelName = req.Model
	}
	var text strings.Builder
	var reasoning strings.Builder
	calls := make(map[int]*nonStreamToolCall)
	order := make([]int, 0)
	var usage *model.Usage
	finishReason := ""
	sawTruncated := false
	for _, ev := range events {
		switch ev.Type {
		case model.EventTextDelta:
			text.WriteString(ev.Text)
		case model.EventReasoningDelta:
			reasoning.WriteString(ev.Reasoning)
		case model.EventToolCallDelta:
			if ev.ToolCall != nil {
				accumulateToolCall(calls, &order, ev.ToolCall, ev.ToolCall.Done)
			}
		case model.EventToolCallDone:
			accumulateToolCall(calls, &order, ev.ToolCall, true)
		case model.EventUsage:
			if ev.Usage != nil {
				u := *ev.Usage
				usage = &u
			}
		case model.EventFinish:
			if ev.FinishReason != "" {
				finishReason = ev.FinishReason
			}
			if ev.Truncated {
				sawTruncated = true
			}
		case model.EventError:
			if ev.Err != nil {
				return nil, ev.Err
			}
		}
	}

	message := map[string]any{"role": "assistant"}
	content := text.String()
	truncated := false
	if content != "" && req != nil && req.MaxTokens > 0 {
		content, truncated = TruncateToTokens(content, req.MaxTokens)
	}
	if content != "" {
		message["content"] = content
	} else {
		message["content"] = nil
	}
	if reasoning.Len() > 0 {
		message["reasoning_content"] = reasoning.String()
	}
	if len(order) > 0 {
		toolCalls := make([]map[string]any, 0, len(order))
		for _, key := range order {
			call := calls[key]
			arguments := call.args.String()
			if arguments == "" {
				arguments = "{}"
			}
			toolCalls = append(toolCalls, map[string]any{
				"id":   call.id,
				"type": "function",
				"function": map[string]any{
					"name":      call.name,
					"arguments": arguments,
				},
			})
		}
		message["tool_calls"] = toolCalls
	}
	finish := normalizeFinishReason(finishReason)
	if finish == "" {
		finish = "stop"
	}
	if len(order) > 0 && finish == "stop" {
		finish = "tool_calls"
	}
	if sawTruncated {
		truncated = true
	}
	if truncated && (finish == "stop" || finish == "tool_calls") {
		finish = "length"
	}
	result := map[string]any{
		"id":                 "chatcmpl-" + randomHex(16),
		"object":             "chat.completion",
		"created":            time.Now().Unix(),
		"model":              modelName,
		"system_fingerprint": systemFingerprint(modelName),
		"choices": []map[string]any{{
			"index":         0,
			"message":       message,
			"finish_reason": finish,
			"logprobs":      nil,
		}},
		"usage": openAIUsageMap(usage),
	}
	if meta != nil {
		result["trae"] = meta
	}
	return marshalJSON(result)
}

func writeOpenAIError(w http.ResponseWriter, err *model.APIError) {
	if err == nil {
		err = model.NewAPIError(http.StatusInternalServerError, "internal_error", "internal error")
	}
	status := err.Status
	if status <= 0 {
		status = http.StatusInternalServerError
	}
	payload := map[string]any{"error": openAIErrorBody(err)}
	body, marshalErr := marshalJSON(payload)
	if marshalErr != nil {
		http.Error(w, err.Message, status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
