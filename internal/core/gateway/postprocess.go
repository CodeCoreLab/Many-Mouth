package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

const queueNoticeText = "上游模型繁忙，等待返回…"

type pendingTool struct {
	id       string
	name     string
	args     strings.Builder
	emitted  int
	opened   bool // 调用头（id/name）已下发给客户端
	streamed bool // 已有参数增量下发给客户端
	done     bool
}

// postProcessStream 包装 provider 事件流：
// 1) 工具调用头与参数增量即时转发，仅对未增量流式下发的 final 参数做 schema 校验与修复；
// 2) 纯思考无正文时按 reasoning_as_content 把 reasoning 镜像为正文；
// 3) 处理排队事件（request_wait_in_queue / queue_continue）。
type postProcessStream struct {
	inner          model.ChatStream
	reasoningAs    bool
	strictToolArgs bool
	toolsExpected  bool
	toolsRequired  bool
	schemas        map[string]any
	pending        map[int]*pendingTool
	finished       map[int]bool
	lowerNames     map[string]string
	dropped        map[int]bool
	order          []int
	queue          []model.ChatEvent
	reasoning      strings.Builder
	finishReason   string
	emittedText    bool
	emittedTool    bool
	invalidArgs    bool
	failed         bool
	done           bool
	queueNotice    bool
	queueAnnounced bool
	truncated      bool
	usageSessionID string
}

func newPostProcessStream(req *model.ChatRequest, inner model.ChatStream, cfg *config.Config, web bool) *postProcessStream {
	reasoningAs := true
	strict := true
	if cfg != nil {
		reasoningAs = cfg.ReasoningAsContent
	}
	s := &postProcessStream{
		inner: inner, reasoningAs: reasoningAs, strictToolArgs: strict,
		pending: map[int]*pendingTool{}, finished: map[int]bool{}, dropped: map[int]bool{},
		schemas: map[string]any{}, lowerNames: map[string]string{},
		queueNotice: req != nil && req.Stream,
	}
	if req == nil {
		return s
	}
	if !web {
		lowerCount := map[string]int{}
		for _, tool := range req.Tools {
			name := strings.TrimSpace(tool.Function.Name)
			if name != "" {
				lowerCount[strings.ToLower(name)]++
				s.lowerNames[strings.ToLower(name)] = name
			}
		}
		for k, n := range lowerCount {
			if n > 1 {
				delete(s.lowerNames, k)
			}
		}
		for _, tool := range req.Tools {
			name := strings.TrimSpace(tool.Function.Name)
			if name == "" {
				continue
			}
			var schema any
			if len(tool.Function.Parameters) > 0 {
				if json.Unmarshal(tool.Function.Parameters, &schema) != nil {
					schema = nil
				}
			}
			s.schemas[name] = schema
		}
		s.toolsExpected = len(req.Tools) > 0 && (req.ToolChoice == nil || req.ToolChoice.Mode != "none")
		s.toolsRequired = s.toolsExpected && req.ToolChoice != nil && req.ToolChoice.Mode == "required"
	}
	return s
}

func (s *postProcessStream) Next(ctx context.Context) (model.ChatEvent, error) {
	for {
		if len(s.queue) > 0 {
			ev := s.queue[0]
			s.queue = s.queue[1:]
			return ev, nil
		}
		if s.done {
			return model.ChatEvent{}, io.EOF
		}
		ev, err := s.inner.Next(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.finalize()
				continue
			}
			return model.ChatEvent{}, err
		}
		s.handle(ev)
	}
}

func (s *postProcessStream) handle(ev model.ChatEvent) {
	if ev.Truncated {
		s.truncated = true
	}
	switch ev.Type {
	case model.EventTextDelta:
		if ev.Text != "" {
			s.emittedText = true
			s.queue = append(s.queue, ev)
		}
	case model.EventReasoningDelta:
		if ev.Reasoning != "" {
			s.reasoning.WriteString(ev.Reasoning)
			s.queue = append(s.queue, ev)
		}
	case model.EventToolCallDelta, model.EventToolCallDone:
		s.handleTool(ev)
	case model.EventQueueWait:
		if s.queueNotice && !s.queueAnnounced {
			s.queueAnnounced = true
			s.queue = append(s.queue, model.ChatEvent{Type: model.EventReasoningDelta, Reasoning: queueNoticeText, Synthetic: true})
		}
		s.queue = append(s.queue, ev)
	case model.EventQueueContinue:
		s.failed = true
		fault := false
		s.queue = append(s.queue, model.ChatEvent{
			Type: model.EventError,
			Err: &model.APIError{
				Status: http.StatusServiceUnavailable, Type: "api_error", Code: "queued",
				Message:      "upstream requested a queued retry before completing the turn",
				AccountFault: &fault,
			},
		})
	case model.EventUsage:
		s.queue = append(s.queue, ev)
	case model.EventFinish:
		if ev.FinishReason != "" {
			s.finishReason = ev.FinishReason
		}
		s.finalize()
	case model.EventError:
		s.failed = true
		s.queue = append(s.queue, ev)
	}
}

// allowedTool 判断工具是否在本次请求声明范围内。
func (s *postProcessStream) allowedTool(name string) bool {
	if len(s.schemas) > 0 {
		_, ok := s.schemas[name]
		return ok
	}
	return s.toolsExpected
}

func (s *postProcessStream) handleTool(ev model.ChatEvent) {
	tc := ev.ToolCall
	if tc == nil || s.dropped[tc.Index] || s.finished[tc.Index] {
		return
	}
	item := s.pending[tc.Index]
	if item == nil {
		item = &pendingTool{}
		s.pending[tc.Index] = item
		s.order = append(s.order, tc.Index)
	}
	if tc.ID != "" {
		item.id = tc.ID
	}
	if tc.Name != "" {
		name := tc.Name
		if canon, ok := s.lowerNames[strings.ToLower(name)]; ok {
			name = canon
		}
		item.name = name
	}
	if item.name != "" && !s.allowedTool(item.name) {
		s.dropped[tc.Index] = true
		delete(s.pending, tc.Index)
		return
	}
	isDone := tc.Done || ev.Type == model.EventToolCallDone
	if isDone {
		s.finishTool(tc.Index, item, tc.Arguments)
		return
	}
	if tc.Arguments != "" {
		item.args.WriteString(tc.Arguments)
	}
	s.flushTool(item, tc.Index)
}

// flushTool 在 id 与 name 都齐备后再下发调用头，随后按顺序补发缓存的参数增量，
// 避免参数早于 name 到达被丢弃，或空 ID 头让下游编码器永远等不到 id。
func (s *postProcessStream) flushTool(item *pendingTool, index int) {
	if item == nil || item.name == "" || item.id == "" {
		return
	}
	if !item.opened {
		item.opened = true
		s.queue = append(s.queue, model.ChatEvent{
			Type:     model.EventToolCallDelta,
			ToolCall: &model.ToolCallDelta{Index: index, ID: item.id, Name: item.name},
		})
	}
	raw := item.args.String()
	if len(raw) > item.emitted {
		delta := raw[item.emitted:]
		item.emitted = len(raw)
		item.streamed = true
		s.queue = append(s.queue, model.ChatEvent{
			Type:     model.EventToolCallDelta,
			ToolCall: &model.ToolCallDelta{Index: index, Arguments: delta},
		})
	}
}

func (s *postProcessStream) finishTool(index int, item *pendingTool, finalArgs string) {
	if item == nil || item.done || s.finished[index] {
		return
	}
	item.done = true
	s.finished[index] = true
	if item.name == "" || !s.allowedTool(item.name) {
		delete(s.pending, index)
		return
	}
	// Done 事件可能携带未下发的尾部分片（增量）或全量快照，先并入 item.args 再统一算未下发后缀。
	if finalArgs != "" {
		cur := item.args.String()
		switch {
		case strings.HasPrefix(finalArgs, cur):
			item.args.Reset()
			item.args.WriteString(finalArgs)
		case finalArgs != cur:
			item.args.WriteString(finalArgs)
		}
	}
	if item.streamed {
		raw := item.args.String()
		if len(raw) > item.emitted {
			s.queue = append(s.queue, model.ChatEvent{
				Type:     model.EventToolCallDelta,
				ToolCall: &model.ToolCallDelta{Index: index, Arguments: raw[item.emitted:]},
			})
			item.emitted = len(raw)
		}
		s.emittedTool = true
		delete(s.pending, index)
		s.queue = append(s.queue, model.ChatEvent{
			Type:     model.EventToolCallDone,
			ToolCall: &model.ToolCallDelta{Index: index, Done: true},
		})
		return
	}
	if item.id == "" {
		sum := sha256.Sum256([]byte(item.name + "\x00" + strconv.Itoa(index) + "\x00" + item.args.String()))
		item.id = "call_" + hex.EncodeToString(sum[:])[:24]
	}
	rawArgs := item.args.String()
	if rawArgs == "" {
		rawArgs = "{}"
	}
	schema := s.schemas[item.name]
	var argsInput any = rawArgs
	if schema == nil && len(s.schemas) == 0 {
		var parsed any
		if json.Unmarshal([]byte(rawArgs), &parsed) == nil {
			if _, ok := parsed.(map[string]any); ok {
				argsInput = parsed
			} else if !s.strictToolArgs {
				argsInput = parsed
			}
		}
	}
	normalized, err := normalizeToolArguments(item.name, argsInput, schema, s.strictToolArgs)
	if err != nil {
		s.invalidArgs = true
		delete(s.pending, index)
		return
	}
	argsText, err := marshalCompact(normalized)
	if err != nil {
		argsText = rawArgs
	}
	s.emittedTool = true
	tc := &model.ToolCallDelta{Index: index, Arguments: argsText, Done: true}
	// 调用头已在 flushTool 下发过时只补参数，避免客户端把 id/name 重复拼接两遍。
	if !item.opened {
		tc.ID = item.id
		tc.Name = item.name
		item.opened = true
	}
	delete(s.pending, index)
	s.queue = append(s.queue, model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: tc})
}

func (s *postProcessStream) finalize() {
	s.done = true
	for _, index := range s.order {
		if item := s.pending[index]; item != nil {
			s.finishTool(index, item, "")
		}
	}
	if s.failed {
		return
	}
	reasoning := s.reasoning.String()
	if s.toolsRequired && !s.emittedTool && !s.failed {
		s.queue = append(s.queue, model.ChatEvent{Type: model.EventError, Err: modelOutputError("tool_required", "model did not call a required tool")})
		s.failed = true
		return
	}
	if s.reasoningAs && !s.emittedTool && !s.emittedText && strings.TrimSpace(reasoning) != "" {
		if s.toolsExpected {
			s.queue = append(s.queue, model.ChatEvent{Type: model.EventError, Err: modelOutputError("reasoning_only", "model returned reasoning but no tool call")})
			s.failed = true
			return
		}
		s.emittedText = true
		s.queue = append(s.queue, model.ChatEvent{Type: model.EventTextDelta, Text: reasoning})
	}
	if s.invalidArgs && !s.emittedTool && !s.emittedText {
		s.queue = append(s.queue, model.ChatEvent{Type: model.EventError, Err: modelOutputError("tool_call_failed", "model returned a tool call with invalid arguments")})
		s.failed = true
		return
	}
	if s.toolsExpected && !s.emittedTool && !s.emittedText && strings.TrimSpace(reasoning) == "" && !s.failed {
		s.queue = append(s.queue, model.ChatEvent{Type: model.EventError, Err: modelOutputError("empty_response", "model returned neither text nor a tool call")})
		s.failed = true
		return
	}
	reason := s.finishReason
	if s.emittedTool && reason != "length" && reason != "content_filter" && !s.truncated {
		reason = "tool_calls"
	}
	if s.truncated && (reason == "" || reason == "stop" || reason == "tool_calls") {
		reason = "length"
	} else if s.invalidArgs && (reason == "" || reason == "stop") {
		reason = "length"
	}
	if reason == "" {
		reason = "stop"
	}
	s.queue = append(s.queue, model.ChatEvent{Type: model.EventFinish, FinishReason: reason, Truncated: s.truncated})
}

// modelOutputError 构造模型输出类错误：账号本身无故障，不应冷却。
func modelOutputError(code, message string) *model.APIError {
	apiErr := model.NewAPIError(http.StatusBadGateway, code, message)
	fault := false
	apiErr.AccountFault = &fault
	return apiErr
}

func (s *postProcessStream) Close() error {
	if s.inner != nil {
		return s.inner.Close()
	}
	return nil
}

// UsageSessionID 透传底层流给出的计费会话 ID（V5 使用 user_message_id）。
func (s *postProcessStream) UsageSessionID() string {
	if s.usageSessionID != "" {
		return s.usageSessionID
	}
	if p, ok := s.inner.(interface{ UsageSessionID() string }); ok {
		return p.UsageSessionID()
	}
	return ""
}

// ChannelHint 透传底层流选择的通道（v5/v3/text）。
func (s *postProcessStream) ChannelHint() string {
	if p, ok := s.inner.(interface{ ChannelHint() string }); ok {
		return p.ChannelHint()
	}
	return ""
}

// AfterCompaction 透传底层流是否带压缩标记。
func (s *postProcessStream) AfterCompaction() bool {
	if p, ok := s.inner.(interface{ AfterCompaction() bool }); ok {
		return p.AfterCompaction()
	}
	return false
}
