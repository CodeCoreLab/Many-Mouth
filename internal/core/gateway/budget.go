package gateway

import (
	"encoding/json"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/protocol"
	"github.com/many-mouth/many-mouth/internal/core/provider"
)

const (
	historyRatioDefault  = 1.6
	historyRatioMin      = 1.2
	historyRatioMax      = 4.0
	historyRatioFallback = 3.0
	historyCharsCeiling  = 4_000_000
	historyDefaultCtx    = 1_000_000
	historyRatioTTL      = 6 * time.Hour
	historyImageTokens   = 1600
	historyImageChars    = 4000
)

type historyRatioEntry struct {
	ratio   float64
	updated time.Time
}

const maxHistoryRatios = 1024

var historyRatios = struct {
	sync.Mutex
	items map[string]historyRatioEntry
}{items: map[string]historyRatioEntry{}}

func historyRatioFor(key string) (float64, string) {
	if key == "" {
		return historyRatioDefault, "default"
	}
	historyRatios.Lock()
	defer historyRatios.Unlock()
	entry, ok := historyRatios.items[key]
	if ok {
		if time.Since(entry.updated) <= historyRatioTTL {
			return entry.ratio, "measured"
		}
		delete(historyRatios.items, key)
	}
	return historyRatioDefault, "default"
}

func rememberHistoryRatio(key string, chars, tokens int) {
	if key == "" || chars <= 0 || tokens <= 0 {
		return
	}
	ratio := float64(chars) / float64(tokens)
	if ratio < historyRatioMin {
		ratio = historyRatioMin
	}
	if ratio > historyRatioMax {
		ratio = historyRatioMax
	}
	now := time.Now()
	historyRatios.Lock()
	defer historyRatios.Unlock()
	for k, entry := range historyRatios.items {
		if now.Sub(entry.updated) > historyRatioTTL {
			delete(historyRatios.items, k)
		}
	}
	if _, exists := historyRatios.items[key]; !exists && len(historyRatios.items) >= maxHistoryRatios {
		var oldestKey string
		var oldest time.Time
		for k, entry := range historyRatios.items {
			if oldestKey == "" || entry.updated.Before(oldest) {
				oldestKey = k
				oldest = entry.updated
			}
		}
		if oldestKey != "" {
			delete(historyRatios.items, oldestKey)
		}
	}
	historyRatios.items[key] = historyRatioEntry{ratio: ratio, updated: now}
}

type renderEntry struct {
	chars  int
	mode   string
	family string
}

var lastRenders = struct {
	sync.Mutex
	items map[string]renderEntry
}{items: map[string]renderEntry{}}

func rememberRequestRender(requestID string, entry renderEntry) {
	if requestID == "" {
		return
	}
	lastRenders.Lock()
	if len(lastRenders.items) >= 512 {
		lastRenders.items = map[string]renderEntry{}
	}
	lastRenders.items[requestID] = entry
	lastRenders.Unlock()
}

func popRequestRender(requestID string) (renderEntry, bool) {
	if requestID == "" {
		return renderEntry{}, false
	}
	lastRenders.Lock()
	entry, ok := lastRenders.items[requestID]
	if ok {
		delete(lastRenders.items, requestID)
	}
	lastRenders.Unlock()
	return entry, ok
}

// pythonEstimateTokens 对齐 ide_chat._estimate_tokens：CJK 约 1.8 字/token，其余约 4.3 字符/token。
func pythonEstimateTokens(text string) int {
	if text == "" {
		return 0
	}
	runes := utf8.RuneCountInString(text)
	bytesLen := len(text)
	cjk := (bytesLen - runes) / 2
	if cjk > runes {
		cjk = runes
	}
	if cjk < 0 {
		cjk = 0
	}
	other := runes - cjk
	return int(float64(cjk)/1.8+float64(other)/4.3) + 1
}

func historyContentText(m model.Message) string {
	var b strings.Builder
	for _, part := range m.Content {
		typ := strings.ToLower(strings.TrimSpace(part.Type))
		if typ == "tool_result" || typ == "tool_use" {
			continue
		}
		if part.Text != "" {
			b.WriteString(part.Text)
		}
	}
	return b.String()
}

func historyImageBlocks(m model.Message) int {
	count := 0
	for _, part := range m.Content {
		if strings.ToLower(strings.TrimSpace(part.Type)) == "image_url" {
			count++
		}
	}
	return count
}

func historyMessageTokens(m model.Message, countReasoning bool) int {
	tokens := pythonEstimateTokens(historyContentText(m)) + 4
	role := strings.ToLower(string(m.Role))
	if role == "tool" || role == "function" {
		tokens += 32
	}
	if countReasoning && m.Reasoning != "" {
		tokens += pythonEstimateTokens(m.Reasoning)
	}
	tokens += historyImageBlocks(m) * historyImageTokens
	return tokens
}

func historyMessageSize(m model.Message, countReasoning bool) int {
	size := utf8.RuneCountInString(historyContentText(m))
	role := strings.ToLower(string(m.Role))
	if role == "tool" || role == "function" {
		size += 40
	}
	if countReasoning {
		size += utf8.RuneCountInString(m.Reasoning)
	}
	size += historyImageBlocks(m) * historyImageChars
	return size
}

// requestInputFloor 对齐 openai_routes._request_input_floor：本次请求规模估算，
// 用作返回客户端与用量记录的 prompt_tokens 下限。
func requestInputFloor(req *model.ChatRequest) int {
	if req == nil {
		return 0
	}
	total := 0
	for _, msg := range req.Messages {
		total += historyMessageTokens(msg, false)
		for _, call := range msg.ToolCalls {
			total += pythonEstimateTokens(call.Function.Arguments) + 8
		}
	}
	for _, tool := range req.Tools {
		source := map[string]any{"name": tool.Function.Name}
		if tool.Function.Description != "" {
			source["description"] = tool.Function.Description
		}
		if len(tool.Function.Parameters) > 0 {
			var params any
			if json.Unmarshal(tool.Function.Parameters, &params) == nil {
				source["parameters"] = params
			}
		}
		total += pythonEstimateTokens(protocol.PythonJSONDumps(source))
	}
	return total
}

// applyInputFloor 在 skipFloor=true（上游已压缩上下文）时豁免下限，向客户端透传真实 token 用量。
func applyInputFloor(u *model.Usage, floor int, skipFloor bool) *model.Usage {
	if u == nil {
		return nil
	}
	out := *u
	if skipFloor || floor <= 0 || out.PromptTokens >= floor {
		return &out
	}
	out.PromptTokens = floor
	out.TotalTokens = floor + out.CompletionTokens
	if out.CachedTokens > floor {
		out.CachedTokens = floor
	}
	return &out
}

func modelContextWindow(entry map[string]any) int {
	if entry == nil {
		return 0
	}
	if v := anyInt(entry["max_context"]); v > 0 {
		return v
	}
	return anyInt(entry["context_window"])
}

func promptTokenLimit(entry map[string]any) int {
	if entry == nil {
		return historyDefaultCtx
	}
	if v := anyInt(entry["prompt_max_tokens"]); v > 0 {
		return v
	}
	context := anyInt(entry["max_context"])
	if context <= 0 {
		context = anyInt(entry["context_window"])
	}
	if context <= 0 {
		context = historyDefaultCtx
	}
	output := anyInt(entry["max_output"])
	if output > 0 && output < context {
		return context - output
	}
	return context
}

// applyTextHistoryBudget 为文本通道按会话族实测比例（或 context_window 兜底）
// 裁剪历史消息，并记录本轮渲染字符数供后续比例学习。
func (g *Gateway) applyTextHistoryBudget(req *model.ChatRequest, prov provider.Provider, opts *chatOptions) {
	if req == nil || opts == nil || opts.resolved == nil || g.cfg == nil || g.cfg.TextHistoryRatio <= 0 {
		return
	}
	family := opts.conversationFamily
	if family == "" {
		family = opts.conversationKey
	}
	ratio, source := historyRatioFor(family)
	entry := opts.resolved.Entry
	contextWindow := modelContextWindow(entry)
	inputLimit := promptTokenLimit(entry)
	var charsBudget, maxPromptTokens int
	if source == "measured" {
		charsBudget = int(float64(inputLimit) * g.cfg.TextHistoryRatio * ratio)
		if configured := g.cfg.HistoryMaxChars; configured > 0 && configured < charsBudget {
			charsBudget = configured
		}
		if charsBudget > historyCharsCeiling {
			charsBudget = historyCharsCeiling
		}
		if charsBudget < 4096 {
			charsBudget = 4096
		}
	} else {
		if contextWindow > 0 {
			maxPromptTokens = int(float64(contextWindow)*0.8) - 2048
			if maxPromptTokens < 4096 {
				maxPromptTokens = 4096
			}
		}
		// 未实测时仍应用手动字符硬顶（对齐 _merge_char_budget）。
		if configured := g.cfg.HistoryMaxChars; configured > 0 {
			charsBudget = configured
		}
	}
	if charsBudget > 0 || maxPromptTokens > 0 {
		reserved := 256
		if len(req.Tools) > 0 && (req.ToolChoice == nil || req.ToolChoice.Mode != "none") {
			reserved += 2048
		}
		req.Messages = trimHistoryMessages(req.Messages, charsBudget, maxPromptTokens, reserved)
	}
	if chars := renderedHistoryChars(req, g.cfg, prov); chars > 0 && req.RequestID != "" {
		rememberRequestRender(req.RequestID, renderEntry{chars: chars, mode: "replay", family: family})
	}
}

func trimHistoryMessages(messages []model.Message, maxChars, maxTokens, reservedTokens int) []model.Message {
	if maxChars <= 0 && maxTokens <= 0 {
		return messages
	}
	reasoningIndex := -1
	for i, msg := range messages {
		if msg.Role == model.RoleAssistant {
			reasoningIndex = i
		}
	}
	if reasoningIndex >= 0 && len(messages[reasoningIndex].ToolCalls) > 0 {
		reasoningIndex = -1
	}
	type indexed struct {
		index int
		msg   model.Message
	}
	systems := make([]indexed, 0)
	nonSystem := make([]indexed, 0)
	seenSystem := map[string]bool{}
	for i, msg := range messages {
		if msg.Role == model.RoleSystem || msg.Role == model.RoleDeveloper {
			key := string(msg.Role) + "\x00" + historyContentText(msg)
			if seenSystem[key] {
				continue
			}
			seenSystem[key] = true
			systems = append(systems, indexed{index: i, msg: msg})
		} else {
			nonSystem = append(nonSystem, indexed{index: i, msg: msg})
		}
	}
	systemChars, systemTokens := 0, 0
	for _, item := range systems {
		count := item.index == reasoningIndex
		systemChars += historyMessageSize(item.msg, count)
		systemTokens += historyMessageTokens(item.msg, count)
	}
	remainingChars := -1
	if maxChars > 0 {
		remainingChars = maxChars - systemChars
		if remainingChars < 0 {
			remainingChars = 0
		}
	}
	remainingTokens := -1
	if maxTokens > 0 {
		remainingTokens = maxTokens - reservedTokens - systemTokens
		if remainingTokens < 0 {
			remainingTokens = 0
		}
	}
	usedChars, usedTokens := 0, 0
	start := len(nonSystem)
	for i := len(nonSystem) - 1; i >= 0; i-- {
		count := nonSystem[i].index == reasoningIndex
		size := historyMessageSize(nonSystem[i].msg, count)
		tokens := historyMessageTokens(nonSystem[i].msg, count)
		if (maxChars > 0 && usedChars+size > remainingChars) || (maxTokens > 0 && usedTokens+tokens > remainingTokens) {
			start = i + 1
			break
		}
		usedChars += size
		usedTokens += tokens
		start = i
	}
	kept := nonSystem[start:]
	if len(kept) > 0 && kept[0].msg.Role == model.RoleTool {
		if start > 0 && nonSystem[start-1].msg.Role == model.RoleAssistant && len(nonSystem[start-1].msg.ToolCalls) > 0 {
			kept = append([]indexed{nonSystem[start-1]}, kept...)
		} else {
			kept = kept[1:]
		}
	}
	if len(kept) == 0 && len(nonSystem) > 0 {
		kept = []indexed{nonSystem[len(nonSystem)-1]}
	}
	out := make([]model.Message, 0, len(systems)+len(kept))
	for _, item := range systems {
		out = append(out, item.msg)
	}
	for _, item := range kept {
		out = append(out, item.msg)
	}
	return out
}

func renderedHistoryChars(req *model.ChatRequest, cfg *config.Config, prov provider.Provider) int {
	if req == nil || prov == nil {
		return 0
	}
	hr, ok := prov.(provider.HistoryRenderer)
	if !ok {
		return 0
	}
	toolChoice := ""
	if req.ToolChoice != nil {
		toolChoice = req.ToolChoice.Mode
	}
	maxToolResultChars := 0
	if cfg != nil {
		maxToolResultChars = cfg.ToolResultMaxChars
	}
	return hr.RenderHistoryChars(req.Messages, toolChoice, req.ParallelToolCalls, maxToolResultChars)
}
