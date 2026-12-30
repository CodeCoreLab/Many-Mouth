package xhx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/egress"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// OpenChat 将统一 IR 请求转换为小浣熊 LLM v2 对话请求。
func (p *Provider) OpenChat(ctx context.Context, req *model.ChatRequest, acct *model.AccountRef) (model.ChatStream, error) {
	if req == nil {
		return nil, model.NewAPIError(http.StatusBadRequest, "invalid_request", "request is nil")
	}
	if acct == nil || acct.ID == "" {
		return nil, model.NewAPIError(http.StatusServiceUnavailable, "no_account", "no active account")
	}
	ctx = egress.WithAccount(ctx, providerID, acct.ID)
	acc, err := p.store.getAccount(ctx, acct.ID)
	if err != nil || acc == nil {
		return nil, model.NewAPIError(http.StatusServiceUnavailable, "no_account", "account not found")
	}
	if acc.Disabled || acc.ModelDisabled {
		return nil, model.NewAPIError(http.StatusServiceUnavailable, "no_account", "account disabled")
	}
	acc = p.ensureTokenBeforeUse(ctx, acc)
	if acc.Disabled || acc.ModelDisabled {
		return nil, model.NewAPIError(http.StatusServiceUnavailable, "no_account", "account disabled")
	}
	requestedModel := strings.TrimSpace(req.Model)
	if requestedModel == "" {
		return nil, model.NewAPIError(http.StatusBadRequest, "invalid_request", "model is required")
	}
	modelName := requestedModel
	var matchedCatalog *catalogModel
	if accountModels := p.accountCatalogForChat(ctx, acc); len(accountModels) > 0 {
		item, ok := modelForAccountCatalog(requestedModel, accountModels)
		if !ok {
			// 当前账号目录两种拼写都没有该模型：本地直接返回，不发上游避免被默认模型顶替扣费；
			// 不记账号故障，由网关换号尝试。
			fault := false
			apiErr := model.NewAPIError(http.StatusNotFound, "xhx_model_unserved", fmt.Sprintf("this account does not serve model %s (model_not_found)", requestedModel))
			apiErr.AccountFault = &fault
			return nil, apiErr
		}
		modelName = item.Name
		matchedCatalog = &item
	}
	// 单账号滚动 1 小时请求上限（默认保守 45，避免触发 200109≈51 次/小时风控）。
	if !p.allowAccountRequest(acc.AccountID) {
		return nil, model.NewAPIError(http.StatusTooManyRequests, "xhx_local_rate_limit", "账号请求频率已达本地限速上限，请稍后重试")
	}
	messages := p.buildXhxMessages(modelName, req.Messages)
	if len(messages) == 0 {
		return nil, model.NewAPIError(http.StatusBadRequest, "invalid_request", "messages 不能为空")
	}
	body := p.buildChatBody(req, modelName, messages)
	if matchedCatalog != nil {
		body["model"] = modelName
		if matchedCatalog.MaxTokens > 0 {
			if mt := intFromAny(body["max_tokens"]); mt > int64(matchedCatalog.MaxTokens) {
				body["max_tokens"] = matchedCatalog.MaxTokens
			}
		}
		if level := xhxNativeThinking(req.ReasoningEffort); level != "" {
			if effective := effectiveThinkingInCatalog([]catalogModel{*matchedCatalog}, modelName, level); effective != "" {
				body["raccoon_thinking_level"] = effective
			} else {
				delete(body, "raccoon_thinking_level")
			}
		}
	}
	userCount := 0
	firstUserText := ""
	for _, m := range req.Messages {
		if m.Role != model.RoleUser {
			continue
		}
		userCount++
		if firstUserText == "" {
			parts := make([]string, 0, len(m.Content))
			for _, part := range m.Content {
				if part.Text != "" {
					parts = append(parts, part.Text)
				}
			}
			firstUserText = strings.TrimSpace(strings.Join(parts, " "))
		}
	}
	convKey := strings.TrimSpace(req.ConversationID)
	if convKey == "" {
		convKey = strings.TrimSpace(req.ConversationFamily)
	}
	var sessionID string
	if convKey != "" {
		sessionID = xhxSessionIDFor(acc.AccountID, convKey)
	} else if derived := xhxFallbackSessionIDFor(acc.AccountID, firstUserText); derived != "" {
		sessionID = derived
	} else {
		sessionID = newUUIDv7()
	}
	// 与桌面端内置 agent 一致：<session>-turn-<用户消息数>，同一轮工具调用多步复用同一 Turn-ID。
	turnID := xhxTurnIDForUserCount(sessionID, userCount)
	title := ""
	cfg := p.configSnapshot()
	// 200114 默认原样返回，不自动打 v1 旁路；仅当显式开启 v1_fallback_on_200114 时启用。
	v1FallbackEnabled := cfg.V1FallbackOn200114
	v1Only := v1FallbackEnabled && p.v2Unavailable(acc.AccountID)
	callV1 := func(fctx context.Context) (map[string]any, error) {
		org := orgCodeForAccount(acc)
		osVersion := firstNonEmptyString(systemOSVersion(), virtualDeviceOSVersion(acc.AccountID))
		payload, verr := p.api.chatV1(fctx, acc.AccessToken, cloneMap(body), sessionID, turnID, title, org, osVersion)
		if verr != nil {
			return nil, verr
		}
		if hasErrorField(payload) {
			code, message, details, typ, param := extractErrorFields(payload)
			status := businessCodeHTTPStatus(code)
			if status == 0 {
				status = http.StatusBadGateway
			}
			return nil, &apiError{Status: status, Code: code, Message: firstNonEmptyString(message, "upstream error"), Details: details, Type: typ, Param: param}
		}
		return payload, nil
	}
	deniedFallback := func(fctx context.Context, v2Err error) (map[string]any, error) {
		p.markV2Unavailable(acc.AccountID, v2UnavailableTTL)
		if p.store != nil {
			p.store.addEvent(fctx, "upstream_model_service_denied", acc.AccountID, "200114",
				fmt.Sprintf("model=%s; v2 返回 200114（%s），改走 v1 非流式", modelName, errorRawMessage(v2Err)))
		}
		payload, verr := callV1(fctx)
		if verr != nil {
			if egress.IsUnavailable(verr) {
				return nil, verr
			}
			return nil, v1FallbackModelError(v2Err, verr)
		}
		return payload, nil
	}

	call := func(token string) (any, error) {
		org := orgCodeForAccount(acc)
		// 官方 x-client-os-version 取真实系统版本；取不到时回退账号虚拟设备版本。
		osVersion := firstNonEmptyString(systemOSVersion(), virtualDeviceOSVersion(acc.AccountID))
		if req.Stream {
			stream, err := p.api.chatStream(ctx, token, cloneMap(body), sessionID, turnID, title, org, osVersion)
			if err != nil {
				return nil, err
			}
			return stream, nil
		}
		payload, err := p.api.chat(ctx, token, cloneMap(body), sessionID, turnID, title, org, osVersion)
		if err != nil {
			return nil, err
		}
		if hasErrorField(payload) {
			code, message, details, typ, param := extractErrorFields(payload)
			status := businessCodeHTTPStatus(code)
			if status == 0 {
				status = http.StatusBadGateway
			}
			return nil, &apiError{Status: status, Code: code, Message: firstNonEmptyString(message, "upstream error"), Details: details, Type: typ, Param: param}
		}
		return payload, nil
	}

	requestRetries := cfg.RequestRetries
	if requestRetries < 0 {
		requestRetries = 0
	}
	callWithRetry := func(token string) (any, error) {
		var lastErr error
		for attempt := 0; attempt <= requestRetries; attempt++ {
			if attempt > 0 {
				delay := time.Duration(300*attempt) * time.Millisecond
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(delay):
				}
			}
			value, cerr := call(token)
			if cerr == nil {
				return value, nil
			}
			lastErr = cerr
			if !isRetryableError(cerr) {
				return nil, cerr
			}
		}
		return nil, lastErr
	}

	if v1Only {
		payload, verr := callV1(ctx)
		if verr != nil {
			if egress.IsUnavailable(verr) {
				return nil, verr
			}
			return nil, p.toModelError(verr)
		}
		return p.completionStreamResult(ctx, req, acc, modelName, payload, true, turnID), nil
	}
	result, err := callWithRetry(acc.AccessToken)
	if err != nil && isAuthError(err) {
		// 401/认证失败只尝试续期/复检并重试一次；仍失败则把错误交回网关做短时冷却与换号，
		// 不再因单次 401 或一次续期被拒就永久停用账号。
		if acc.CanRefresh() {
			if cfg.AutoRenew {
				if fresh, rerr := p.renewAccount(ctx, acc.AccountID, false); rerr == nil && fresh != nil {
					acc = fresh
					result, err = callWithRetry(acc.AccessToken)
				}
			}
		} else if acc.IsIAM() {
			if p.recheckIAMAccount(ctx, acc) {
				result, err = callWithRetry(acc.AccessToken)
			}
		}
	}
	// 200811 device_bind_required：会话缺少可信设备绑定，用现有虚拟设备自动重绑并重试一次。
	if err != nil && isDeviceBindRequired(err) {
		if _, berr := p.bindAccount(ctx, acc.AccountID, ""); berr == nil {
			if fresh, ferr := p.store.getAccount(ctx, acc.AccountID); ferr == nil && fresh != nil {
				acc = fresh
				result, err = callWithRetry(acc.AccessToken)
			}
		}
		if err != nil && isDeviceBindRequired(err) {
			p.store.addEvent(ctx, "device", acc.AccountID, "failed", "会话需要可信设备绑定，自动重绑未能恢复，请手动重新绑定设备")
		}
	}
	// 20403 token device not match：令牌与设备不匹配，先尝试自动重绑设备并重试一次；仍失败按设备不匹配冷却。
	if err != nil && isDeviceMismatch(err) {
		if _, berr := p.bindAccount(ctx, acc.AccountID, ""); berr == nil {
			if fresh, ferr := p.store.getAccount(ctx, acc.AccountID); ferr == nil && fresh != nil {
				acc = fresh
				result, err = callWithRetry(acc.AccessToken)
			}
		}
		if err != nil && isDeviceMismatch(err) {
			p.store.addEvent(ctx, "device", acc.AccountID, "failed", "令牌与设备不匹配，自动重绑未能恢复，请重新登录或重新绑定设备")
		}
	}
	if err != nil && v1FallbackEnabled && isModelServiceDenied(err) {
		payload, ferr := deniedFallback(ctx, err)
		if ferr != nil {
			return nil, ferr
		}
		return p.completionStreamResult(ctx, req, acc, modelName, payload, true, turnID), nil
	}
	if err != nil {
		// 绑定的网络出口不可用必须原样返回，不得包装成普通上游错误后继续换号/重试。
		if egress.IsUnavailable(err) {
			return nil, err
		}
		return nil, p.toModelError(err)
	}

	if req.Stream {
		stream := result.(*chatSSEStream)
		p.markSuccess(acc.AccountID, nil)
		accountID := acc.AccountID
		wrapped := newXhxStream(p, accountID, modelName, req.RequestID, stream)
		wrapped.turnID = turnID
		var out model.ChatStream = wrapped
		if v1FallbackEnabled {
			out = &v1FallbackStream{
				inner: wrapped,
				fallback: func(fctx context.Context, v2Err error) (model.ChatStream, error) {
					payload, ferr := deniedFallback(fctx, v2Err)
					if ferr != nil {
						return nil, ferr
					}
					return p.completionStreamResult(fctx, req, acc, modelName, payload, false, turnID), nil
				},
			}
		}
		if strings.TrimSpace(req.ConversationID) == "" {
			return out, nil
		}
		return &bindOnFirstEventStream{inner: out, bind: func() {
			p.bindConversationAccount(context.Background(), req.ConversationID, accountID)
		}}, nil
	}
	payload := result.(map[string]any)
	usage := parseUsageMap(payload["usage"])
	p.markSuccess(acc.AccountID, usage)
	p.scheduleRequestSettlement(req.RequestID, acc.AccountID, modelName, turnID)
	p.bindConversationAccount(ctx, req.ConversationID, acc.AccountID)
	return &eventSliceStream{events: completionToEvents(payload)}, nil
}

func cloneMap(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

type bindOnFirstEventStream struct {
	inner model.ChatStream
	bind  func()
	bound bool
}

func isBindPayloadEvent(ev model.ChatEvent) bool {
	switch ev.Type {
	case model.EventTextDelta:
		return ev.Text != ""
	case model.EventReasoningDelta:
		return ev.Reasoning != ""
	case model.EventToolCallDelta, model.EventToolCallDone:
		return ev.ToolCall != nil && (ev.ToolCall.ID != "" || ev.ToolCall.Name != "" || ev.ToolCall.Arguments != "")
	default:
		return false
	}
}

func (s *bindOnFirstEventStream) Next(ctx context.Context) (model.ChatEvent, error) {
	ev, err := s.inner.Next(ctx)
	if !s.bound && err == nil && isBindPayloadEvent(ev) {
		s.bound = true
		if s.bind != nil {
			s.bind()
		}
	}
	return ev, err
}

func (s *bindOnFirstEventStream) Close() error { return s.inner.Close() }

func (s *bindOnFirstEventStream) ChannelHint() string {
	if inner, ok := s.inner.(interface{ ChannelHint() string }); ok {
		return inner.ChannelHint()
	}
	return ""
}

func isAuthError(err error) bool {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Status == http.StatusUnauthorized || ae.Code == "200003" || ae.Code == "200009"
	}
	return false
}

// isDeviceBindRequired 判断上游是否要求重新绑定可信设备（200811）。
func isDeviceBindRequired(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) {
		return false
	}
	if strings.TrimSpace(ae.Code) == "200811" {
		return true
	}
	text := strings.ToLower(ae.Message + " " + ae.Details)
	return strings.Contains(text, "device_bind_required")
}

// isDeviceMismatch 判断上游是否返回令牌与设备不匹配（20403 / token device not match）。
func isDeviceMismatch(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) {
		return false
	}
	if strings.TrimSpace(ae.Code) == "20403" {
		return true
	}
	text := strings.ToLower(ae.Message + " " + ae.Details)
	return strings.Contains(text, "token device not match") || strings.Contains(text, "device not match")
}

func isRetryableError(err error) bool {
	if err == nil || isAuthError(err) || egress.IsUnavailable(err) {
		return false
	}
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Status == 0 || ae.Status >= http.StatusInternalServerError
	}
	return true
}

func (p *Provider) toModelError(err error) *model.APIError {
	if err == nil {
		return nil
	}
	rule := classifyError(err)
	code := errorCodeOf(err)
	status := cooldownHTTPStatus(rule, err)
	// 业务码经 HTTP 200/4xx/5xx 回传时避免被误当 502/400：按码表给出对外状态。
	if mapped := businessCodeHTTPStatus(code); mapped > 0 {
		status = mapped
	}
	if status <= 0 {
		status = http.StatusBadGateway
	}
	if code == "" || code == "-" {
		code = "xhx_upstream_error"
	}
	fault := rule.Penalize
	apiErr := model.NewAPIError(status, code, err.Error())
	apiErr.AccountFault = &fault
	// 保留底层错误链，使 egress.IsUnavailable 等判断可以命中。
	apiErr.Cause = err
	return apiErr
}

const (
	defaultDesktopMaxTokens    = 80000
	defaultNonManagedMaxTokens = 63999
	defaultOpenAIMaxTokens     = 64000
)

// defaultMaxTokens 返回模型未显式指定 max_tokens 时的默认值：
// 已加载目录的托管模型优先用目录 max_tokens（缺失按桌面主模型 80000），
// 非托管/轻量模型用 63999，最终兜底 64000。
func (p *Provider) defaultMaxTokens(modelName string) int {
	if p == nil {
		return defaultOpenAIMaxTokens
	}
	p.catalogMu.RLock()
	defer p.catalogMu.RUnlock()
	for _, item := range p.catalog {
		if item.Name == modelName {
			if item.MaxTokens > 0 {
				return item.MaxTokens
			}
			return defaultDesktopMaxTokens
		}
	}
	return defaultNonManagedMaxTokens
}

func (p *Provider) buildChatBody(req *model.ChatRequest, modelName string, messages []map[string]any) map[string]any {
	body := map[string]any{
		"model":    modelName,
		"messages": messages,
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = p.defaultMaxTokens(modelName)
	}
	if maxTokens <= 0 {
		maxTokens = defaultOpenAIMaxTokens
	}
	body["max_tokens"] = maxTokens
	// 官方模型请求不转发采样/停止/工具选择参数；保留旧网关兼容开关，默认关闭。
	if p.configSnapshot().ForwardSamplingParams {
		if req.Temperature != nil {
			body["temperature"] = *req.Temperature
		}
		if req.TopP != nil {
			body["top_p"] = *req.TopP
		}
		if len(req.Stop) > 0 {
			body["stop"] = req.Stop
		}
		if req.ParallelToolCalls != nil {
			body["parallel_tool_calls"] = *req.ParallelToolCalls
		}
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			typ := t.Type
			if typ == "" {
				typ = "function"
			}
			fn := map[string]any{"name": t.Function.Name, "description": t.Function.Description}
			// 官方 _convert_tools 原样透传保留 strict/扩展字段。
			for k, raw := range t.Function.Extra {
				var extra any
				if json.Unmarshal(raw, &extra) == nil {
					fn[k] = extra
				}
			}
			if t.Function.Strict != nil {
				fn["strict"] = *t.Function.Strict
			}
			fn["parameters"] = normalizeToolParameters(t.Function.Parameters)
			tools = append(tools, map[string]any{"type": typ, "function": fn})
		}
		body["tools"] = tools
	}
	if p.configSnapshot().ForwardSamplingParams && req.ToolChoice != nil {
		switch req.ToolChoice.Mode {
		case "none":
			body["tool_choice"] = "none"
		case "required":
			body["tool_choice"] = "required"
		case "function":
			body["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": req.ToolChoice.Name}}
		default:
			if req.ToolChoice.Name != "" {
				body["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": req.ToolChoice.Name}}
			} else {
				body["tool_choice"] = "auto"
			}
		}
	}
	if level := xhxNativeThinking(req.ReasoningEffort); level != "" {
		if effective := p.effectiveThinking(modelName, level); effective != "" {
			body["raccoon_thinking_level"] = effective
		}
	}
	return body
}

const emptyAssistantPlaceholder = "（该轮模型未返回可见回复。）"

// normalizeToolParameters 保证发给上游的 parameters 是 JSON Schema object；
// 空参数工具补 {"type":"object","properties":{}}，避免上游 400/2013。
func normalizeToolParameters(raw json.RawMessage) any {
	fallback := map[string]any{"type": "object", "properties": map[string]any{}}
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return fallback
	}
	var parsed any
	if json.Unmarshal(t, &parsed) != nil {
		return fallback
	}
	m, ok := parsed.(map[string]any)
	if !ok {
		return parsed
	}
	if _, ok := m["type"]; !ok {
		m["type"] = "object"
	}
	if strValue(m["type"]) == "object" {
		if _, ok := m["properties"]; !ok {
			m["properties"] = map[string]any{}
		}
	}
	return m
}

func xhxContentIsEmpty(content any) bool {
	switch v := content.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(v) == ""
	case []map[string]any:
		for _, block := range v {
			if strValue(block["type"]) != "text" {
				return false
			}
			if strings.TrimSpace(strValue(block["text"])) != "" {
				return false
			}
		}
		return true
	}
	return false
}

func (p *Provider) buildXhxMessages(modelName string, items []model.Message) []map[string]any {
	apiBase := ""
	if p != nil && p.api != nil {
		apiBase = p.api.origin + llmPrefix
	}
	replayReasoning := shouldReplayReasoningContent(apiBase, modelName)
	out := make([]map[string]any, 0, len(items))
	for _, m := range items {
		role := string(m.Role)
		if m.Role == model.RoleDeveloper {
			// 官方 _convert_messages 不含 developer；网关为 OpenAI 兼容将其折叠为 system。
			role = string(model.RoleSystem)
		}
		switch model.Role(role) {
		case model.RoleSystem, model.RoleUser, model.RoleAssistant, model.RoleTool:
		default:
			// 与官方一致：只输出 system/user/assistant/tool，其他 role 跳过。
			continue
		}
		msg := map[string]any{"role": role}
		// 官方 _convert_messages 不写 name；仅 tool 消息写 tool_call_id。
		if role == string(model.RoleTool) && m.ToolCallID != "" {
			msg["tool_call_id"] = m.ToolCallID
		}
		content := convertXhxContent(m.Content, len(m.ToolCalls) > 0)
		if role == string(model.RoleAssistant) && len(m.ToolCalls) == 0 && strings.TrimSpace(m.Reasoning) == "" && xhxContentIsEmpty(content) {
			content = emptyAssistantPlaceholder
		}
		msg["content"] = content
		if m.Reasoning != "" {
			if replayReasoning {
				msg["reasoning_content"] = m.Reasoning
			} else {
				// 非回放模型写 reasoning_details，避免历史轮次丢思考。
				msg["reasoning_details"] = []map[string]any{{"type": "text", "text": m.Reasoning}}
			}
		}
		if len(m.ToolCalls) > 0 {
			calls := make([]map[string]any, 0, len(m.ToolCalls))
			for i, tc := range m.ToolCalls {
				id := tc.ID
				if id == "" {
					id = fmt.Sprintf("call_%d", i)
				}
				typ := tc.Type
				if typ == "" {
					typ = "function"
				}
				calls = append(calls, map[string]any{
					"id": id, "type": typ,
					"function": map[string]any{"name": tc.Function.Name, "arguments": tc.Function.Arguments},
				})
			}
			msg["tool_calls"] = calls
		}
		out = append(out, msg)
	}
	return out
}

func convertXhxContent(parts []model.ContentPart, hasToolCalls bool) any {
	if len(parts) == 0 {
		if hasToolCalls {
			return ""
		}
		return ""
	}
	hasNonText := false
	for _, part := range parts {
		if part.Type != "text" && part.Type != "input_text" {
			hasNonText = true
			break
		}
	}
	if !hasNonText {
		var b strings.Builder
		for _, part := range parts {
			b.WriteString(part.Text)
		}
		return b.String()
	}
	out := make([]map[string]any, 0, len(parts))
	for _, part := range parts {
		switch part.Type {
		case "text", "input_text":
			if part.Text != "" {
				out = append(out, map[string]any{"type": "text", "text": part.Text})
			}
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
			if url != "" {
				out = append(out, map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}})
			}
		default:
			if part.Text != "" {
				out = append(out, map[string]any{"type": "text", "text": part.Text})
			}
		}
	}
	return out
}

func parseUsageMap(raw any) *model.Usage {
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return nil
	}
	u := &model.Usage{
		PromptTokens:     int(intFromAny(m["prompt_tokens"])),
		CompletionTokens: int(intFromAny(m["completion_tokens"])),
		TotalTokens:      int(intFromAny(m["total_tokens"])),
		CachedTokens:     int(intFromAny(m["cached_tokens"])),
	}
	if u.PromptTokens == 0 {
		u.PromptTokens = int(intFromAny(m["input_tokens"]))
	}
	if u.CompletionTokens == 0 {
		u.CompletionTokens = int(intFromAny(m["output_tokens"]))
	}
	if details, ok := m["prompt_tokens_details"].(map[string]any); ok {
		if v := intFromAny(details["cached_tokens"]); v > 0 {
			u.CachedTokens = int(v)
		}
	}
	if u.CachedTokens == 0 {
		if v := intFromAny(m["prompt_cache_hit_tokens"]); v > 0 {
			u.CachedTokens = int(v)
		}
	}
	if u.CachedTokens == 0 {
		if details, ok := m["input_tokens_details"].(map[string]any); ok {
			if v := intFromAny(details["cached_tokens"]); v > 0 {
				u.CachedTokens = int(v)
			}
		}
	}
	if details, ok := m["completion_tokens_details"].(map[string]any); ok {
		if v := intFromAny(details["reasoning_tokens"]); v > 0 {
			u.ReasoningTokens = int(v)
		}
	}
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	return u
}

func completionToEvents(payload map[string]any) []model.ChatEvent {
	events := make([]model.ChatEvent, 0, 8)
	choices, _ := payload["choices"].([]any)
	if len(choices) > 0 {
		if choice, ok := choices[0].(map[string]any); ok {
			if message, ok := choice["message"].(map[string]any); ok {
				reasoning := firstNonEmptyString(strValue(message["reasoning_content"]), strValue(message["reasoning"]))
				if reasoning != "" {
					events = append(events, model.ChatEvent{Type: model.EventReasoningDelta, Reasoning: reasoning})
				}
				if content := strValue(message["content"]); content != "" {
					events = append(events, model.ChatEvent{Type: model.EventTextDelta, Text: content})
				}
				if calls, ok := message["tool_calls"].([]any); ok {
					for i, raw := range calls {
						call, _ := raw.(map[string]any)
						fn, _ := call["function"].(map[string]any)
						delta := &model.ToolCallDelta{
							Index: i, ID: strValue(call["id"]), Name: strValue(fn["name"]),
							Arguments: strValue(fn["arguments"]),
						}
						events = append(events, model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: delta})
						done := *delta
						done.Done = true
						events = append(events, model.ChatEvent{Type: model.EventToolCallDone, ToolCall: &done})
					}
				}
			}
			if usage := parseUsageMap(payload["usage"]); usage != nil {
				events = append(events, model.ChatEvent{Type: model.EventUsage, Usage: usage})
			}
			finish := firstNonEmptyString(strValue(choice["finish_reason"]), "stop")
			events = append(events, model.ChatEvent{Type: model.EventFinish, FinishReason: finish})
			return events
		}
	}
	if usage := parseUsageMap(payload["usage"]); usage != nil {
		events = append(events, model.ChatEvent{Type: model.EventUsage, Usage: usage})
	}
	events = append(events, model.ChatEvent{Type: model.EventFinish, FinishReason: "stop"})
	return events
}

type eventSliceStream struct {
	events []model.ChatEvent
	idx    int
}

func (s *eventSliceStream) Next(ctx context.Context) (model.ChatEvent, error) {
	if ctx != nil {
		select {
		case <-ctx.Done():
			return model.ChatEvent{}, ctx.Err()
		default:
		}
	}
	if s.idx >= len(s.events) {
		return model.ChatEvent{}, io.EOF
	}
	ev := s.events[s.idx]
	s.idx++
	return ev, nil
}

func (s *eventSliceStream) Close() error { return nil }

type xhxStream struct {
	provider     *Provider
	accountID    string
	model        string
	requestID    string
	turnID       string
	stream       *chatSSEStream
	pending      []model.ChatEvent
	done         bool
	closed       bool
	toolCalls    map[int]*model.ToolCallDelta
	toolOrder    []int
	usage        *model.Usage
	finishReason string
	usageAdded   bool
	output       bool
}

func newXhxStream(p *Provider, accountID, modelName, requestID string, stream *chatSSEStream) *xhxStream {
	return &xhxStream{provider: p, accountID: accountID, model: modelName, requestID: requestID, stream: stream, toolCalls: map[int]*model.ToolCallDelta{}}
}

func (s *xhxStream) Next(ctx context.Context) (model.ChatEvent, error) {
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
		frame, err := s.stream.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.flushFinal()
				continue
			}
			if errors.Is(err, errStreamInterrupted) {
				// 已收到 finish_reason 则视为完整结束；否则视为上游提前断流。
				if s.finishReason != "" {
					s.flushFinal()
					continue
				}
				s.done = true
				if !s.output {
					return model.ChatEvent{}, &apiError{Status: http.StatusBadGateway, Code: "stream_interrupted", Message: "上游流在返回内容前中断"}
				}
				fault := false
				apiErr := &model.APIError{Status: http.StatusBadGateway, Type: "api_error", Code: "stream_interrupted", Message: "上游流在完成前中断", AccountFault: &fault}
				s.pending = append(s.pending, model.ChatEvent{Type: model.EventError, Err: apiErr})
				continue
			}
			s.done = true
			return model.ChatEvent{}, err
		}
		s.handleFrame(frame)
	}
}

func (s *xhxStream) handleFrame(frame map[string]any) {
	if frame == nil {
		return
	}
	if frameErr := decodeSSEFrameError(frame); frameErr != nil {
		rule := classifyError(frameErr)
		status := frameErr.Status
		if status <= 0 {
			status = cooldownHTTPStatus(rule, frameErr)
		}
		if status <= 0 {
			status = http.StatusBadGateway
		}
		fault := rule.Penalize
		apiErr := model.NewAPIError(status, frameErr.Code, frameErr.Message)
		apiErr.AccountFault = &fault
		s.pending = append(s.pending, model.ChatEvent{Type: model.EventError, Err: apiErr})
		s.done = true
		return
	}
	if u := parseUsageMap(frame["usage"]); u != nil {
		s.usage = u
	}
	choices, _ := frame["choices"].([]any)
	for _, rawChoice := range choices {
		choice, _ := rawChoice.(map[string]any)
		if choice == nil {
			continue
		}
		delta, _ := choice["delta"].(map[string]any)
		if delta != nil {
			reasoning := firstNonEmptyString(strValue(delta["reasoning_content"]), strValue(delta["reasoning"]))
			if reasoning != "" {
				s.output = true
				s.pending = append(s.pending, model.ChatEvent{Type: model.EventReasoningDelta, Reasoning: reasoning})
			}
			if content := strValue(delta["content"]); content != "" {
				s.output = true
				s.pending = append(s.pending, model.ChatEvent{Type: model.EventTextDelta, Text: content})
			}
			if calls, ok := delta["tool_calls"].([]any); ok {
				for _, rawCall := range calls {
					call, _ := rawCall.(map[string]any)
					if call == nil {
						continue
					}
					idx := int(intFromAny(call["index"]))
					entity := s.toolCalls[idx]
					if entity == nil {
						entity = &model.ToolCallDelta{Index: idx}
						s.toolCalls[idx] = entity
						s.toolOrder = append(s.toolOrder, idx)
					}
					id := strValue(call["id"])
					if id != "" {
						entity.ID = id
					}
					fn, _ := call["function"].(map[string]any)
					name := strValue(fn["name"])
					args := strValue(fn["arguments"])
					if name != "" && entity.Name == "" {
						entity.Name = name
					}
					if args != "" {
						entity.Arguments += args
					}
					s.output = true
					s.pending = append(s.pending, model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{
						Index: idx, ID: id, Name: name, Arguments: args,
					}})
				}
			}
		}
		if finish := strValue(choice["finish_reason"]); finish != "" {
			s.finishReason = finish
		}
	}
}

func (s *xhxStream) flushFinal() {
	if s.done {
		return
	}
	s.done = true
	if len(s.toolOrder) > 0 {
		order := append([]int(nil), s.toolOrder...)
		sort.Ints(order)
		for _, idx := range order {
			entity := s.toolCalls[idx]
			if entity == nil {
				continue
			}
			done := *entity
			done.Done = true
			s.pending = append(s.pending, model.ChatEvent{Type: model.EventToolCallDone, ToolCall: &done})
		}
	}
	if s.usage != nil {
		if !s.usageAdded && s.provider != nil {
			s.usageAdded = true
			s.provider.recordUsage(s.accountID, s.usage)
		}
		s.pending = append(s.pending, model.ChatEvent{Type: model.EventUsage, Usage: s.usage})
	}
	finish := s.finishReason
	if finish == "" {
		finish = "stop"
	}
	s.pending = append(s.pending, model.ChatEvent{Type: model.EventFinish, FinishReason: finish})
}

func (s *xhxStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	if s.provider != nil && s.accountID != "" {
		s.provider.scheduleRequestSettlement(s.requestID, s.accountID, s.model, s.turnID)
	}
	if s.stream != nil {
		return s.stream.Close()
	}
	return nil
}

func (s *xhxStream) ChannelHint() string { return "text" }

// v2UnavailableTTL 是 200114 后账号跳过 v2 直接走 v1 的短时窗口（不冷却账号）。
const v2UnavailableTTL = 5 * time.Minute

// isModelServiceDenied 判断上游错误是否为 200114（当前请求无权访问模型服务）。
func isModelServiceDenied(err error) bool {
	if err == nil {
		return false
	}
	var ae *apiError
	if errors.As(err, &ae) && ae != nil {
		if strings.TrimSpace(ae.Code) == "200114" {
			return true
		}
		if strings.TrimSpace(ae.Code) == "" && strings.Contains(ae.Message, "当前请求无权访问模型服务") {
			return true
		}
	}
	var mae *model.APIError
	if errors.As(err, &mae) && mae != nil {
		if strings.TrimSpace(mae.Code) == "200114" {
			return true
		}
		if strings.TrimSpace(mae.Code) == "" && strings.Contains(mae.Message, "当前请求无权访问模型服务") {
			return true
		}
	}
	return false
}

func errorRawMessage(err error) string {
	var ae *apiError
	if errors.As(err, &ae) && ae != nil && strings.TrimSpace(ae.Message) != "" {
		return ae.Message
	}
	var mae *model.APIError
	if errors.As(err, &mae) && mae != nil && strings.TrimSpace(mae.Message) != "" {
		return mae.Message
	}
	if err != nil && strings.TrimSpace(err.Error()) != "" {
		return err.Error()
	}
	return "当前请求无权访问模型服务"
}

// v1FallbackModelError 在 v1 降级也失败时返回上游原文（HTTP 状态与 message 直出不翻译），
// 并保留 200114 的业务码与原文；AccountFault=false，避免把降级失败记成账号故障。
func v1FallbackModelError(v2Err, v1Err error) *model.APIError {
	v2Msg := errorRawMessage(v2Err)
	status := http.StatusForbidden
	v1Msg := ""
	var v1ae *apiError
	if errors.As(v1Err, &v1ae) && v1ae != nil {
		if v1ae.Status >= http.StatusBadRequest && v1ae.Status < 600 {
			status = v1ae.Status
		} else if mapped := businessCodeHTTPStatus(v1ae.Code); mapped > 0 {
			status = mapped
		}
		v1Msg = strings.TrimSpace(v1ae.Message)
	} else if v1Err != nil {
		v1Msg = strings.TrimSpace(v1Err.Error())
	}
	message := v2Msg
	if v1Msg != "" && v1Msg != v2Msg {
		message = v2Msg + "；v1: " + v1Msg
	}
	fault := false
	apiErr := model.NewAPIError(status, "200114", message)
	apiErr.AccountFault = &fault
	apiErr.Cause = v1Err
	return apiErr
}

// completionStreamResult 把 v1 非流式 completion 载荷转为统一事件流；
// 下游 stream=true 时由网关按 OpenAI/Anthropic/Responses 现有输出转换路径合成 SSE。
func (p *Provider) completionStreamResult(ctx context.Context, req *model.ChatRequest, acc *Account, modelName string, payload map[string]any, markSuccess bool, turnID string) model.ChatStream {
	usage := parseUsageMap(payload["usage"])
	if markSuccess {
		p.markSuccess(acc.AccountID, usage)
	} else {
		p.recordUsage(acc.AccountID, usage)
	}
	p.scheduleRequestSettlement(req.RequestID, acc.AccountID, modelName, turnID)
	p.bindConversationAccount(ctx, req.ConversationID, acc.AccountID)
	return &eventSliceStream{events: completionToEvents(payload)}
}

// v1FallbackStream 在 v2 流首帧（尚未输出任何内容）返回 200114 时关闭 v2 流并切到 v1 非流式结果。
type v1FallbackStream struct {
	inner    model.ChatStream
	fallback func(ctx context.Context, v2Err error) (model.ChatStream, error)
	current  model.ChatStream
	emitted  bool
	tried    bool
}

func (s *v1FallbackStream) Next(ctx context.Context) (model.ChatEvent, error) {
	if s.current != nil {
		return s.current.Next(ctx)
	}
	ev, err := s.inner.Next(ctx)
	if err != nil {
		return ev, err
	}
	if ev.Type == model.EventError && ev.Err != nil && !s.emitted && !s.tried && isModelServiceDenied(ev.Err) {
		s.tried = true
		_ = s.inner.Close()
		fb, ferr := s.fallback(ctx, ev.Err)
		if ferr != nil {
			return model.ChatEvent{}, ferr
		}
		s.current = fb
		return s.current.Next(ctx)
	}
	if ev.Type != model.EventError {
		s.emitted = true
	}
	return ev, nil
}

func (s *v1FallbackStream) Close() error {
	if s.current != nil {
		return s.current.Close()
	}
	if s.inner != nil {
		return s.inner.Close()
	}
	return nil
}

func (s *v1FallbackStream) ChannelHint() string {
	if s.current != nil {
		if h, ok := s.current.(interface{ ChannelHint() string }); ok && h.ChannelHint() != "" {
			return h.ChannelHint()
		}
		return "text"
	}
	if h, ok := s.inner.(interface{ ChannelHint() string }); ok {
		return h.ChannelHint()
	}
	return ""
}
