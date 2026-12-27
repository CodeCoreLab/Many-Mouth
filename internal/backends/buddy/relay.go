package buddy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// OpenChat 按账号选择转发方式：中转模式的虚拟账号请求中转地址，
// 原生账号则用该账号的令牌直接请求官方对话接口。
func (p *Provider) OpenChat(ctx context.Context, req *model.ChatRequest, acct *model.AccountRef) (model.ChatStream, error) {
	if acct != nil && acct.ID != "" && acct.ID != relayAccountID {
		return p.openNativeChat(ctx, req, acct)
	}
	return p.openRelayChat(ctx, req)
}

// openRelayChat 将统一请求转换为 OpenAI Chat Completions 请求并转发到中转上游。
func (p *Provider) openRelayChat(ctx context.Context, req *model.ChatRequest) (model.ChatStream, error) {
	p.mu.RLock()
	baseURL, apiKey := p.baseURL, p.apiKey
	p.mu.RUnlock()
	if baseURL == "" {
		return nil, model.NewAPIError(http.StatusServiceUnavailable, p.id+"_unconfigured",
			fmt.Sprintf("%s provider is not configured: set %sBASE_URL", p.id, strings.ToUpper(p.id)+"_"))
	}
	if req == nil {
		return nil, model.NewAPIError(http.StatusBadRequest, "invalid_request", "request is nil")
	}

	body, err := p.buildRequest(req)
	if err != nil {
		return nil, model.NewAPIError(http.StatusBadRequest, "invalid_request", err.Error())
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, model.NewAPIError(http.StatusInternalServerError, p.id+"_encode_error", err.Error())
	}

	url := relayChatURL(baseURL, p.platformKind())
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, model.NewAPIError(http.StatusBadGateway, p.id+"_request_error", err.Error())
	}
	httpReq.Header.Set("Content-Type", "application/json")
	// 动态实测：对话请求（含流式）均使用 Accept: application/json。
	httpReq.Header.Set("Accept", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if p.dialogEgressSanitizeEnabled() {
		httpReq.Header.Set("X-Request-Id", account.DialogEgressRandomHex32())
	} else if req.RequestID != "" {
		httpReq.Header.Set("X-Request-Id", req.RequestID)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, model.NewAPIError(http.StatusGatewayTimeout, p.id+"_timeout", err.Error())
		}
		return nil, model.NewAPIError(http.StatusBadGateway, p.id+"_upstream_unreachable", err.Error())
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		defer resp.Body.Close()
		return nil, p.decodeHTTPError(resp)
	}

	if req.Stream {
		p.inflight.Add(1)
		return &inflightStream{ChatStream: newSSEStream(p.id, resp.Body), provider: p}, nil
	}
	defer resp.Body.Close()
	return p.decodeNonStream(resp.Body)
}

type inflightStream struct {
	model.ChatStream
	provider *Provider
	once     sync.Once
}

func (s *inflightStream) finish() {
	s.once.Do(func() { s.provider.inflight.Add(-1) })
}

func (s *inflightStream) Next(ctx context.Context) (model.ChatEvent, error) {
	ev, err := s.ChatStream.Next(ctx)
	if err != nil {
		s.finish()
	}
	return ev, err
}

func (s *inflightStream) Close() error {
	s.finish()
	return s.ChatStream.Close()
}

// buildRequest 将统一 IR 请求转换为中转模式的 OpenAI Chat Completions 请求体。
func (p *Provider) buildRequest(req *model.ChatRequest) (*openAIChatRequest, error) {
	p.mu.RLock()
	modelPrefix := p.modelPrefix
	p.mu.RUnlock()
	return p.buildRequestBodyWithDialogEgress(req, req.Stream, modelPrefix, p.dialogEgressSanitizeEnabled(), relayAccountID)
}

// buildRequestBody 将统一 IR 请求转换为 OpenAI Chat Completions 请求体（默认行为，对话出站脱敏关闭）。
func (p *Provider) buildRequestBody(req *model.ChatRequest, stream bool, modelPrefix string) (*openAIChatRequest, error) {
	return p.buildRequestBodyWithDialogEgress(req, stream, modelPrefix, false, "")
}

// buildRequestBodyWithDialogEgress 将统一 IR 请求转换为 OpenAI Chat Completions 请求体；
// stream 决定是否向上游请求流式响应，modelPrefix 非空时补在模型名前。
// dialogEgress 开启时按动态抓包结论调整 cache_retention、extra_vars 与 extra_fields._meta 形状。
func (p *Provider) buildRequestBodyWithDialogEgress(req *model.ChatRequest, stream bool, modelPrefix string, dialogEgress bool, accountID string) (*openAIChatRequest, error) {
	modelName := req.Model
	if modelPrefix != "" && modelName != "" && !strings.HasPrefix(modelName, modelPrefix) {
		modelName = modelPrefix + modelName
	}

	reasoningEffort := reasoningEffortFor(modelName, req.ReasoningEffort)
	switch strings.ToLower(strings.TrimSpace(req.ReasoningEffort)) {
	case "none", "off", "disabled":
		reasoningEffort = "none"
	}
	auxiliary := requestAuxiliary(req)
	kind := p.platformKind()
	out := &openAIChatRequest{
		Model:            modelName,
		Stream:           stream,
		MaxTokens:        req.MaxTokens,
		Temperature:      req.Temperature,
		TopP:             req.TopP,
		ReasoningEffort:  reasoningEffort,
		ReasoningSummary: "auto",
		CacheRetention:   cacheRetentionForDialogEgress(req, dialogEgress),
	}
	if !auxiliary {
		// 动态实测主对话请求默认值：temperature 0.9、max_tokens 64000、verbosity high；辅助请求不带这些字段。
		if out.Temperature == nil {
			temperature := 0.9
			out.Temperature = &temperature
		}
		if out.MaxTokens <= 0 {
			out.MaxTokens = 64000
		}
		out.Verbosity = "high"
	}
	// 上游把 extra_vars 定义为 map[string]string：值必须全是字符串，嵌套内容 JSON 序列化。
	conversationKey := strings.TrimSpace(req.ConversationID)
	if conversationKey == "" {
		conversationKey = strings.TrimSpace(req.ConversationFamily)
	}
	if conversationKey == "" {
		conversationKey = strings.TrimSpace(req.RequestID)
	}
	out.ExtraVars = dialogEgressExtraVarsFor(accountID, conversationKey, kind, auxiliary, req)
	if stream {
		out.StreamOptions = &openAIStreamOptions{IncludeUsage: true}
	}
	if len(req.Stop) > 0 {
		out.Stop = req.Stop
	}
	for _, m := range req.Messages {
		out.Messages = append(out.Messages, convertMessage(m))
	}
	// 动态实测 messages 不带 extra_fields/_meta，调用方未显式提供时不再注入。
	for _, t := range req.Tools {
		typ := t.Type
		if typ == "" {
			typ = "function"
		}
		out.Tools = append(out.Tools, openAITool{
			Type: typ,
			Function: openAIFunctionDef{
				Name:        t.Function.Name,
				Description: t.Function.Description,
				Parameters:  t.Function.Parameters,
			},
		})
	}
	if req.ToolChoice != nil {
		out.ToolChoice = convertToolChoice(req.ToolChoice)
	}
	return out, nil
}

// relayChatURL 按平台拼接中转对话路径：官方根地址统一用 /v2/chat/completions；
// 已带 /v1 或 /v2 的地址（常见第三方镜像）保留前缀只补 /chat/completions。
func relayChatURL(baseURL string, kind account.PlatformKind) string {
	_ = kind
	base := strings.TrimRight(baseURL, "/")
	if strings.HasSuffix(base, "/v1") || strings.HasSuffix(base, "/v2") {
		return base + "/chat/completions"
	}
	return base + "/v2/chat/completions"
}

// cacheRetentionFor 返回请求的缓存保留策略（short/long），可由 BUDDY_CACHE_RETENTION 覆盖。
func cacheRetentionFor(req *model.ChatRequest) string {
	return cacheRetentionForDialogEgress(req, false)
}

// cacheRetentionForDialogEgress 按动态实测默认使用 long，可由 BUDDY_CACHE_RETENTION 覆盖为 short/long。
func cacheRetentionForDialogEgress(req *model.ChatRequest, dialogEgress bool) string {
	_ = req
	_ = dialogEgress
	if raw := strings.ToLower(strings.TrimSpace(os.Getenv("BUDDY_CACHE_RETENTION"))); raw == "short" || raw == "long" {
		return raw
	}
	return "long"
}

// requestAuxiliary 判断该请求是否标记为辅助请求（如会话标题生成）。
// 约定：req.Metadata["buddy_auxiliary"] 为 true 或 "true"；不靠 reasoning_effort 猜测。
func requestAuxiliary(req *model.ChatRequest) bool {
	if req == nil || req.Metadata == nil {
		return false
	}
	switch v := req.Metadata["buddy_auxiliary"].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(strings.TrimSpace(v), "true")
	}
	return false
}

// dialogEgressExtraVarsFor 按动态抓包结论构造 extra_vars：harnessMetadata JSON 字符串 + initiator/interactionType。
// 主请求：stepIndex:0、initiator=user、interactionType=prompt；辅助请求：无 stepIndex、initiator=agent、interactionType=title。
// harnessVersion 按平台取值；growthEvent 只在调用方显式提供 buddy_growth_event 时透传，不凭空构造。
func dialogEgressExtraVarsFor(accountID, conversationKey string, kind account.PlatformKind, auxiliary bool, req *model.ChatRequest) map[string]string {
	if raw := strings.TrimSpace(os.Getenv("BUDDY_EXTRA_VARS")); raw != "" {
		var custom map[string]any
		if json.Unmarshal([]byte(raw), &custom) == nil && len(custom) > 0 {
			out := make(map[string]string, len(custom))
			for k, v := range custom {
				out[k] = extraVarString(v)
			}
			return out
		}
	}
	metadata := map[string]any{
		"schemaVersion":   1,
		"harnessVersion":  account.HarnessVersionFor(kind),
		"contextWindowId": account.DialogEgressContextWindowID(accountID, conversationKey),
		"agent":           map[string]any{"depth": 0},
	}
	initiator, interaction := "user", "prompt"
	if auxiliary {
		initiator, interaction = "agent", "title"
	} else {
		metadata["stepIndex"] = 0
	}
	harness, _ := json.Marshal(metadata)
	out := map[string]string{
		"harnessMetadata": string(harness),
		"initiator":       initiator,
		"interactionType": interaction,
	}
	if req != nil && req.Metadata != nil {
		if growth, ok := req.Metadata["buddy_growth_event"].(string); ok && strings.TrimSpace(growth) != "" {
			out["growthEvent"] = growth
		}
	}
	return out
}

// extraVarString 把 extra_vars 的值转成上游要求的字符串。
func extraVarString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if raw, err := json.Marshal(v); err == nil {
		return string(raw)
	}
	return fmt.Sprint(v)
}

func convertMessage(m model.Message) openAIMessage {
	role := string(m.Role)
	if m.Role == model.RoleDeveloper {
		role = string(model.RoleSystem)
	}
	msg := openAIMessage{
		Role:             role,
		Content:          convertContent(m),
		Name:             m.Name,
		ToolCallID:       m.ToolCallID,
		ReasoningContent: m.Reasoning,
	}
	for _, tc := range m.ToolCalls {
		typ := tc.Type
		if typ == "" {
			typ = "function"
		}
		msg.ToolCalls = append(msg.ToolCalls, openAIToolCall{
			ID:   tc.ID,
			Type: typ,
			Function: openAIFunctionCall{
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			},
		})
	}
	return msg
}

// convertContent 纯文本折叠为字符串，含图片等非文本片段时转为内容数组。
func convertContent(m model.Message) any {
	if len(m.Content) == 0 {
		if len(m.ToolCalls) > 0 {
			return nil
		}
		return ""
	}
	hasNonText := false
	for _, part := range m.Content {
		if part.Type != "text" && part.Type != "input_text" {
			hasNonText = true
			break
		}
	}
	if !hasNonText {
		var b strings.Builder
		for _, part := range m.Content {
			b.WriteString(part.Text)
		}
		return b.String()
	}
	parts := make([]openAIContentPart, 0, len(m.Content))
	for _, part := range m.Content {
		switch part.Type {
		case "text", "input_text":
			parts = append(parts, openAIContentPart{Type: "text", Text: part.Text})
		case "image_url", "image", "input_image":
			url := part.ImageURL
			if url == "" && part.Data != "" {
				if strings.HasPrefix(part.Data, "data:") {
					url = part.Data
				} else {
					mime := part.MimeType
					if mime == "" {
						mime = "image/png"
					}
					url = "data:" + mime + ";base64," + part.Data
				}
			}
			if url == "" {
				continue
			}
			parts = append(parts, openAIContentPart{
				Type:     "image_url",
				ImageURL: &openAIImageURL{URL: url, Detail: part.Detail},
			})
		default:
			if part.Text != "" {
				parts = append(parts, openAIContentPart{Type: "text", Text: part.Text})
			}
		}
	}
	return parts
}

func convertToolChoice(tc *model.ToolChoice) any {
	switch tc.Mode {
	case "none":
		return "none"
	case "required":
		return "required"
	case "function":
		return map[string]any{
			"type":     "function",
			"function": map[string]string{"name": tc.Name},
		}
	default:
		if tc.Name != "" {
			return map[string]any{
				"type":     "function",
				"function": map[string]string{"name": tc.Name},
			}
		}
		return "auto"
	}
}

// decodeHTTPError 将非 2xx 响应解析为统一 APIError。
func (p *Provider) decodeHTTPError(resp *http.Response) *model.APIError {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	msg := strings.TrimSpace(string(raw))
	code := p.id + "_upstream_error"

	var env struct {
		Error   *openAIError `json:"error"`
		Message string       `json:"message"`
	}
	if json.Unmarshal(raw, &env) == nil {
		if env.Error != nil && env.Error.Message != "" {
			msg = env.Error.Message
			if env.Error.Code != nil {
				if s := fmt.Sprint(env.Error.Code); s != "" && s != "<nil>" {
					code = s
				}
			}
		} else if env.Message != "" {
			msg = env.Message
		}
	}
	if msg == "" {
		msg = resp.Status
	}
	status := resp.StatusCode
	if status < http.StatusBadRequest {
		status = http.StatusBadGateway
	}
	return model.NewAPIError(status, code, msg)
}

// decodeNonStream 将非流式 JSON 响应转换为事件流。
func (p *Provider) decodeNonStream(body io.Reader) (model.ChatStream, error) {
	raw, err := io.ReadAll(body)
	if err != nil {
		return nil, model.NewAPIError(http.StatusBadGateway, p.id+"_read_error", err.Error())
	}
	var resp openAIChatResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, model.NewAPIError(http.StatusBadGateway, p.id+"_invalid_response", "invalid upstream response: "+err.Error())
	}
	if resp.Error != nil {
		return nil, p.errorFromUpstream(resp.Error, http.StatusBadGateway)
	}

	events := make([]model.ChatEvent, 0, 8)
	if len(resp.Choices) > 0 {
		choice := resp.Choices[0]
		if r := firstNonEmpty(choice.Message.ReasoningContent, choice.Message.Reasoning); r != "" {
			events = append(events, model.ChatEvent{Type: model.EventReasoningDelta, Reasoning: r})
		}
		if choice.Message.Content != "" {
			events = append(events, model.ChatEvent{Type: model.EventTextDelta, Text: choice.Message.Content})
		}
		for i, tc := range choice.Message.ToolCalls {
			delta := &model.ToolCallDelta{
				Index:     i,
				ID:        tc.ID,
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			}
			events = append(events, model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: delta})
			done := *delta
			done.Done = true
			events = append(events, model.ChatEvent{Type: model.EventToolCallDone, ToolCall: &done})
		}
		if resp.Usage != nil {
			events = append(events, model.ChatEvent{Type: model.EventUsage, Usage: resp.Usage.toModel()})
		}
		finish := choice.FinishReason
		if finish == "" {
			finish = "stop"
		}
		events = append(events, model.ChatEvent{Type: model.EventFinish, FinishReason: finish})
	} else if resp.Usage != nil {
		events = append(events, model.ChatEvent{Type: model.EventUsage, Usage: resp.Usage.toModel()})
	}
	return &sliceStream{events: events}, nil
}

func (p *Provider) errorFromUpstream(e *openAIError, fallbackStatus int) *model.APIError {
	code := p.id + "_upstream_error"
	if e.Code != nil {
		if s := fmt.Sprint(e.Code); s != "" && s != "<nil>" {
			code = s
		}
	} else if e.Type != "" {
		code = e.Type
	}
	msg := e.Message
	if msg == "" {
		msg = "upstream error"
	}
	return model.NewAPIError(fallbackStatus, code, msg)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// sliceStream 用于非流式响应，一次性预置事件列表。
type sliceStream struct {
	events []model.ChatEvent
	idx    int
}

func (s *sliceStream) Next(ctx context.Context) (model.ChatEvent, error) {
	if s.idx >= len(s.events) {
		return model.ChatEvent{}, io.EOF
	}
	ev := s.events[s.idx]
	s.idx++
	return ev, nil
}

func (s *sliceStream) Close() error { return nil }

// sseStream 逐行解析上游 SSE 并产出统一事件。
type sseStream struct {
	id           string
	body         io.ReadCloser
	reader       *bufio.Reader
	pending      []model.ChatEvent
	done         bool
	closed       bool
	finishReason string
	usage        *model.Usage
	toolCalls    map[int]*model.ToolCallDelta
	toolOrder    []int
}

func newSSEStream(id string, body io.ReadCloser) *sseStream {
	return &sseStream{
		id:        id,
		body:      body,
		reader:    bufio.NewReaderSize(body, 64*1024),
		toolCalls: make(map[int]*model.ToolCallDelta),
	}
}

func (s *sseStream) Next(ctx context.Context) (model.ChatEvent, error) {
	for {
		if len(s.pending) > 0 {
			ev := s.pending[0]
			s.pending = s.pending[1:]
			return ev, nil
		}
		if s.done {
			return model.ChatEvent{}, io.EOF
		}
		if ctx != nil {
			select {
			case <-ctx.Done():
				return model.ChatEvent{}, ctx.Err()
			default:
			}
		}

		line, err := s.reader.ReadString('\n')
		if len(line) > 0 {
			s.handleLine(strings.TrimRight(line, "\r\n"))
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.flushFinal()
			} else if !s.done {
				s.done = true
				s.pending = append(s.pending, model.ChatEvent{
					Type: model.EventError,
					Err:  model.NewAPIError(http.StatusBadGateway, s.id+"_stream_error", err.Error()),
				})
			}
		}
	}
}

func (s *sseStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	if s.body != nil {
		return s.body.Close()
	}
	return nil
}

func (s *sseStream) handleLine(line string) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, ":") {
		return
	}
	if !strings.HasPrefix(line, "data:") {
		return
	}
	data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	if data == "" {
		return
	}
	if data == "[DONE]" {
		s.flushFinal()
		return
	}
	s.handleChunk(data)
}

func (s *sseStream) handleChunk(data string) {
	var chunk openAIChunk
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return
	}
	if chunk.Error == nil && chunk.Code != nil && *chunk.Code != 0 {
		// 官方接口的错误信封是 {code, msg}，不在 error 字段里。
		chunk.Error = &openAIError{Message: firstNonEmpty(chunk.Msg, "upstream error"), Code: *chunk.Code}
	}
	if chunk.Error != nil {
		s.pending = append(s.pending, model.ChatEvent{
			Type: model.EventError,
			Err:  newUpstreamError(s.id, chunk.Error, http.StatusBadGateway),
		})
		s.done = true
		return
	}
	if chunk.Usage != nil {
		s.usage = chunk.Usage.toModel()
	}
	for _, choice := range chunk.Choices {
		d := choice.Delta
		if r := firstNonEmpty(d.ReasoningContent, d.Reasoning); r != "" {
			s.pending = append(s.pending, model.ChatEvent{Type: model.EventReasoningDelta, Reasoning: r})
		}
		if d.Content != "" {
			s.pending = append(s.pending, model.ChatEvent{Type: model.EventTextDelta, Text: d.Content})
		}
		for _, tc := range d.ToolCalls {
			idx := tc.Index
			acc, ok := s.toolCalls[idx]
			if !ok {
				acc = &model.ToolCallDelta{Index: idx}
				s.toolCalls[idx] = acc
				s.toolOrder = append(s.toolOrder, idx)
			}
			if tc.ID != "" {
				acc.ID = tc.ID
			}
			if acc.Name == "" && tc.Function.Name != "" {
				acc.Name = tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				acc.Arguments += tc.Function.Arguments
			}
			s.pending = append(s.pending, model.ChatEvent{
				Type: model.EventToolCallDelta,
				ToolCall: &model.ToolCallDelta{
					Index:     idx,
					ID:        tc.ID,
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				},
			})
		}
		if choice.FinishReason != "" {
			s.finishReason = choice.FinishReason
		}
	}
}

// flushFinal 在流结束时依次输出工具调用完成、usage 与 finish 事件。
func (s *sseStream) flushFinal() {
	if s.done {
		return
	}
	s.done = true
	if len(s.toolOrder) > 0 {
		order := append([]int(nil), s.toolOrder...)
		sort.Ints(order)
		for _, idx := range order {
			acc := s.toolCalls[idx]
			if acc == nil {
				continue
			}
			done := *acc
			done.Done = true
			s.pending = append(s.pending, model.ChatEvent{Type: model.EventToolCallDone, ToolCall: &done})
		}
	}
	if s.usage != nil {
		s.pending = append(s.pending, model.ChatEvent{Type: model.EventUsage, Usage: s.usage})
	}
	finish := s.finishReason
	if finish == "" {
		finish = "stop"
	}
	s.pending = append(s.pending, model.ChatEvent{Type: model.EventFinish, FinishReason: finish})
}

func newUpstreamError(id string, e *openAIError, fallbackStatus int) *model.APIError {
	code := id + "_upstream_error"
	if e.Code != nil {
		if s := fmt.Sprint(e.Code); s != "" && s != "<nil>" {
			code = s
		}
	} else if e.Type != "" {
		code = e.Type
	}
	msg := e.Message
	if msg == "" {
		msg = "upstream error"
	}
	return model.NewAPIError(fallbackStatus, code, msg)
}

// ---- OpenAI 请求/响应结构 ----

type openAIChatRequest struct {
	Model            string               `json:"model"`
	Messages         []openAIMessage      `json:"messages"`
	Stream           bool                 `json:"stream,omitempty"`
	StreamOptions    *openAIStreamOptions `json:"stream_options,omitempty"`
	Tools            []openAITool         `json:"tools,omitempty"`
	ToolChoice       any                  `json:"tool_choice,omitempty"`
	MaxTokens        int                  `json:"max_tokens,omitempty"`
	Temperature      *float64             `json:"temperature,omitempty"`
	TopP             *float64             `json:"top_p,omitempty"`
	Stop             []string             `json:"stop,omitempty"`
	ReasoningEffort  string               `json:"reasoning_effort,omitempty"`
	ReasoningSummary string               `json:"reasoning_summary,omitempty"`
	Verbosity        string               `json:"verbosity,omitempty"`
	CacheRetention   string               `json:"cache_retention,omitempty"`
	ExtraVars        map[string]string    `json:"extra_vars,omitempty"`
}

type openAIStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type openAIMessage struct {
	Role             string           `json:"role"`
	Content          any              `json:"content"`
	Name             string           `json:"name,omitempty"`
	ToolCallID       string           `json:"tool_call_id,omitempty"`
	ToolCalls        []openAIToolCall `json:"tool_calls,omitempty"`
	ReasoningContent string           `json:"reasoning_content,omitempty"`
	ExtraFields      map[string]any   `json:"extra_fields,omitempty"`
}

type openAIContentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL *openAIImageURL `json:"image_url,omitempty"`
}

type openAIImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

type openAIToolCall struct {
	ID       string             `json:"id"`
	Type     string             `json:"type"`
	Function openAIFunctionCall `json:"function"`
}

type openAIFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type openAITool struct {
	Type     string            `json:"type"`
	Function openAIFunctionDef `json:"function"`
}

type openAIFunctionDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type openAIError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    any    `json:"code"`
}

type openAIUsage struct {
	PromptTokens              int             `json:"prompt_tokens"`
	CompletionTokens          int             `json:"completion_tokens"`
	TotalTokens               int             `json:"total_tokens"`
	CachedTokens              int             `json:"cached_tokens"`
	Credit                    *float64        `json:"credit"`
	PromptCacheHitTokens      int             `json:"prompt_cache_hit_tokens"`
	CacheReadInputTokens      int             `json:"cache_read_input_tokens"`
	CacheReadInputTokensCamel int             `json:"cacheReadInputTokens"`
	InputTokensDetails        json.RawMessage `json:"inputTokensDetails"`
	PromptTokensDetails       *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

// cacheReadTokens 按官方 UsageUtils.getCacheReadTokens 的字段顺序取缓存命中 token 数。
func (u *openAIUsage) cacheReadTokens() int {
	if u == nil {
		return 0
	}
	details := inputTokensDetailsCached(u.InputTokensDetails)
	promptDetails := 0
	if u.PromptTokensDetails != nil {
		promptDetails = u.PromptTokensDetails.CachedTokens
	}
	return firstPositiveTokenCount(
		u.CacheReadInputTokens, u.CacheReadInputTokensCamel, details,
		promptDetails, u.PromptCacheHitTokens, u.CachedTokens,
	)
}

// inputTokensDetailsCached 解析 inputTokensDetails（对象或数组）里的 cached_tokens。
func inputTokensDetailsCached(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	type detail struct {
		CachedTokens int `json:"cached_tokens"`
	}
	var list []detail
	if json.Unmarshal(raw, &list) == nil {
		total := 0
		for _, item := range list {
			if item.CachedTokens > 0 {
				total += item.CachedTokens
			}
		}
		return total
	}
	var single detail
	if json.Unmarshal(raw, &single) == nil {
		return single.CachedTokens
	}
	return 0
}

func firstPositiveTokenCount(values ...int) int {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

func (u *openAIUsage) toModel() *model.Usage {
	if u == nil {
		return nil
	}
	out := &model.Usage{
		PromptTokens:     u.PromptTokens,
		CompletionTokens: u.CompletionTokens,
		TotalTokens:      u.TotalTokens,
		CachedTokens:     u.CachedTokens,
	}
	if out.TotalTokens == 0 {
		out.TotalTokens = out.PromptTokens + out.CompletionTokens
	}
	if cached := u.cacheReadTokens(); cached > 0 {
		out.CachedTokens = cached
	}
	if u.CompletionTokensDetails != nil {
		out.ReasoningTokens = u.CompletionTokensDetails.ReasoningTokens
	}
	if u.Credit != nil && *u.Credit >= 0 {
		credit := *u.Credit
		out.Credits = &credit
	}
	return out
}

type openAIToolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAIChunk struct {
	Choices []struct {
		Delta struct {
			Content          string                `json:"content"`
			ReasoningContent string                `json:"reasoning_content"`
			Reasoning        string                `json:"reasoning"`
			ToolCalls        []openAIToolCallDelta `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *openAIUsage `json:"usage"`
	Error *openAIError `json:"error"`
	// 官方接口的错误信封字段：业务码非 0 表示出错。
	Code *int   `json:"code"`
	Msg  string `json:"msg"`
}

type openAIChatResponse struct {
	Choices []struct {
		Message struct {
			Content          string                `json:"content"`
			ReasoningContent string                `json:"reasoning_content"`
			Reasoning        string                `json:"reasoning"`
			ToolCalls        []openAIToolCallDelta `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *openAIUsage `json:"usage"`
	Error *openAIError `json:"error"`
}
