package buddy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// playgroundTimeout 是单次测试的时长上限。
const playgroundTimeout = 2 * time.Minute

// longContextTokens 是「1M 上下文」测试要求的上下文长度。
const longContextTokens = 1000000

// playgroundAccountLocks 按账号串行化测试台请求，避免同一令牌并发触发上游 401。
var playgroundAccountLocks sync.Map

func lockPlaygroundAccount(accountID string) func() {
	v, _ := playgroundAccountLocks.LoadOrStore(accountID, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// playgroundHandler 暴露测试台使用的 /playground/chat（相对路径）：
// 用指定账号直接请求官方对话接口，不经过网关的密钥与选号；流式事件的格式与 trae 测试台一致。
func (p *Provider) playgroundHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSuffix(r.URL.Path, "/") != "/playground/chat" {
			adminapi.WriteError(w, http.StatusNotFound, "not found")
			return
		}
		if r.Method != http.MethodPost {
			adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if !p.nativeReady() {
			adminapi.WriteError(w, http.StatusServiceUnavailable, "buddy account pool unavailable")
			return
		}
		p.handlePlaygroundChat(w, r)
	})
}

// handlePlaygroundChat 用指定账号发一条测试消息。probe 为 true 时附带一个无参测试工具，
// 用来检查账号能否产生工具调用；oneM 为 true 时先确认模型支持 100 万上下文。
func (p *Provider) handlePlaygroundChat(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model           string `json:"model"`
		Message         string `json:"message"`
		AccountID       string `json:"account_id"`
		OneM            *bool  `json:"one_m"`
		ReasoningEffort string `json:"reasoning_effort"`
		Probe           bool   `json:"probe"`
	}
	if err := adminapi.DecodeJSON(r, &body); err != nil {
		adminapi.WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	modelName := trimModelPrefix(body.Model)
	message := strings.TrimSpace(body.Message)
	accountID := strings.TrimSpace(body.AccountID)
	if strings.TrimSpace(body.Model) == "" {
		adminapi.WriteError(w, http.StatusBadRequest, "invalid_model")
		return
	}
	if message == "" {
		adminapi.WriteError(w, http.StatusBadRequest, "empty_message")
		return
	}
	if accountID == "" {
		adminapi.WriteError(w, http.StatusBadRequest, "account_id required")
		return
	}
	rec, err := p.accounts.Get(r.Context(), accountID)
	if err != nil {
		adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if rec == nil {
		adminapi.WriteError(w, http.StatusNotFound, "account not found")
		return
	}
	if reason := playgroundBlockReason(rec); reason != "" {
		adminapi.WriteError(w, http.StatusBadRequest, reason)
		return
	}
	// 同一账号的测试请求串行执行：上游对同一令牌的并发流会返回网关 401 页面，
	// 测试台一次只跑一个请求才能反映真实可用性。
	unlock := lockPlaygroundAccount(accountID)
	defer unlock()
	oneM := body.OneM != nil && *body.OneM
	if oneM {
		if reason, ok := p.checkLongContext(r.Context(), modelName); !ok {
			adminapi.WriteError(w, http.StatusBadRequest, reason)
			return
		}
	}
	// 令牌到了续期窗口先换票；换票失败时继续发起对话，由对话结果反映真实错误。
	if p.refresher != nil && p.refresher.Available() && rec.HasRefreshToken {
		_, _ = p.refresher.Refresh(r.Context(), accountID, false)
	}

	startedAt := time.Now()
	req := &model.ChatRequest{
		RequestID: fmt.Sprintf("playground-%s-%d", accountID, startedAt.UnixNano()), Model: modelName, Stream: true,
		Messages:        []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: message}}}},
		ReasoningEffort: strings.TrimSpace(body.ReasoningEffort),
	}
	if body.Probe {
		req.Tools = []model.Tool{{
			Type: "function",
			Function: model.ToolFunctionDefinition{
				Name: "get_current_time", Description: "返回当前时间（测试用，无参数）",
				Parameters: json.RawMessage(`{"type":"object","properties":{},"required":[]}`),
			},
		}}
	}
	ctx, cancel := context.WithTimeout(r.Context(), playgroundTimeout)
	defer cancel()
	stream, err := p.openNativeChat(ctx, req, &model.AccountRef{ID: accountID, Provider: providerID})
	if err != nil {
		status := http.StatusBadGateway
		var apiErr *model.APIError
		if errors.As(err, &apiErr) && apiErr.Status > 0 {
			status = apiErr.Status
		}
		adminapi.WriteError(w, status, err.Error())
		return
	}
	defer stream.Close()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	type callEntry struct {
		ID   string
		Name string
		Args string
	}
	calls := map[string]*callEntry{}
	callIndex := map[string]int{}
	callOrder := []string{}
	var content, reasoning strings.Builder
	var usage *model.Usage
	streamErr := ""
	for {
		ev, err := stream.Next(ctx)
		if err != nil {
			if !errors.Is(err, io.EOF) && !strings.Contains(err.Error(), "EOF") {
				streamErr = err.Error()
			}
			break
		}
		switch ev.Type {
		case model.EventTextDelta:
			if ev.Text != "" {
				content.WriteString(ev.Text)
				writePlaygroundEvent(w, map[string]any{"type": "text", "text": ev.Text})
			}
		case model.EventReasoningDelta:
			reasoning.WriteString(ev.Reasoning)
		case model.EventToolCallDelta:
			if !body.Probe || ev.ToolCall == nil {
				continue
			}
			// 上游的参数分片里不一定带调用 ID，按调用序号归并同一次工具调用。
			key := fmt.Sprintf("idx:%d", ev.ToolCall.Index)
			entry := calls[key]
			if entry == nil {
				entry = &callEntry{ID: ev.ToolCall.ID}
				calls[key] = entry
				callIndex[key] = len(callOrder)
				callOrder = append(callOrder, key)
			}
			if ev.ToolCall.ID != "" {
				entry.ID = ev.ToolCall.ID
			}
			if ev.ToolCall.Name != "" {
				entry.Name = ev.ToolCall.Name
			}
			if ev.ToolCall.Done {
				entry.Args = ev.ToolCall.Arguments
			} else if ev.ToolCall.Arguments != "" {
				entry.Args += ev.ToolCall.Arguments
			}
			writePlaygroundEvent(w, map[string]any{
				"type": "tool_call", "index": callIndex[key], "name": entry.Name, "arguments": entry.Args,
			})
		case model.EventUsage:
			if ev.Usage != nil {
				usage = ev.Usage
			}
		case model.EventError:
			streamErr = "upstream error"
			if ev.Err != nil {
				streamErr = ev.Err.Message
				if streamErr == "" {
					streamErr = "upstream error"
				}
				if ev.Err.Code != "" && ev.Err.Code != "0" {
					streamErr = fmt.Sprintf("%s (code %s)", streamErr, ev.Err.Code)
				}
			}
			if body.Probe {
				streamErr = "tool call test failed: " + streamErr
			}
		}
		if streamErr != "" {
			break
		}
	}
	if streamErr != "" {
		writePlaygroundEvent(w, map[string]any{"type": "error", "message": streamErr})
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		return
	}
	// 三端一致：测试台只做连通性探测，不写入用量/积分统计。
	toolCalls := make([]map[string]any, 0, len(callOrder))
	for _, key := range callOrder {
		entry := calls[key]
		toolCalls = append(toolCalls, map[string]any{"id": entry.ID, "name": entry.Name, "arguments": entry.Args})
	}
	result := map[string]any{
		"content": content.String(), "reasoning": reasoning.String(),
		"tool_calls": toolCalls, "usage": usageToMap(usage),
	}
	writePlaygroundEvent(w, map[string]any{"type": "result", "result": result})
	if result["usage"] != nil {
		payload := map[string]any{"type": "usage"}
		for key, value := range result["usage"].(map[string]any) {
			payload[key] = value
		}
		writePlaygroundEvent(w, payload)
	}
	finish := "stop"
	if body.Probe && len(callOrder) > 0 {
		finish = "tool_calls"
	}
	writePlaygroundEvent(w, map[string]any{"type": "finish", "reason": finish})
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
}

// playgroundBlockReason 返回测试台不能使用该账号的原因，可以测试时返回空串。
// 待确认、已停用或已关闭模型请求的账号不发起测试；冷却、需重登与风控状态的账号不拦截，
// 测试台正是用来确认这些账号当前的真实状态。
func playgroundBlockReason(rec *account.Record) string {
	switch {
	case account.PendingAccount(rec.ID):
		return "账号尚未向上游确认身份，请先点击「刷新令牌」完成确认后再测试"
	case rec.Status == account.StatusDisabled && rec.CooldownUntil <= 0:
		return "账号已停用，请先启用后再测试"
	case !rec.ModelRequestsEnabled:
		return "账号已关闭模型请求，请先恢复模型请求后再测试"
	}
	return ""
}

// trimModelPrefix 去掉管理接口加在模型名前的 buddy- 前缀；早期的 buddy/ 写法同样接受。
func trimModelPrefix(name string) string {
	name = strings.TrimSpace(name)
	name = strings.TrimPrefix(name, providerID+"-")
	return strings.TrimPrefix(name, providerID+"/")
}

// checkLongContext 判断模型的上下文长度是否达到 100 万；不在内置目录里的模型无法确认，按不支持处理。
func (p *Provider) checkLongContext(ctx context.Context, modelName string) (string, bool) {
	models, _ := p.Models(ctx)
	for _, item := range models {
		if item.ID != modelName {
			continue
		}
		if item.ContextWindow >= longContextTokens {
			return "", true
		}
		return fmt.Sprintf("该模型的上下文长度是 %s，不支持 1M", formatTokens(item.ContextWindow)), false
	}
	return "手填模型不支持 1M 检查（不在内置模型目录里）", false
}

func formatTokens(value int) string {
	switch {
	case value >= 1000000 && value%1000000 == 0:
		return fmt.Sprintf("%dM", value/1000000)
	case value >= 1000 && value%1000 == 0:
		return fmt.Sprintf("%dK", value/1000)
	}
	return strconv.Itoa(value)
}

func usageToMap(usage *model.Usage) map[string]any {
	if usage == nil {
		return nil
	}
	out := map[string]any{
		"prompt_tokens": usage.PromptTokens, "completion_tokens": usage.CompletionTokens,
		"total_tokens": usage.TotalTokens,
	}
	if usage.CachedTokens > 0 {
		out["cached_tokens"] = usage.CachedTokens
	}
	if usage.ReasoningTokens > 0 {
		out["reasoning_tokens"] = usage.ReasoningTokens
	}
	return out
}

func writePlaygroundEvent(w http.ResponseWriter, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_, _ = w.Write([]byte("data: " + string(raw) + "\n\n"))
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}
