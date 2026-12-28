package upstream

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// WebAgentTypes 是 web 通道对应的 agent_type。
var WebAgentTypes = map[string]string{
	"remote": "solo_agent_remote",
	"work":   "solo_work_remote",
}

// ModelChannels 是支持带前缀的模型通道。
var ModelChannels = []string{"ide", "solo", "work", "remote"}

// UpstreamError 表示上游 HTTP / 流式错误，实现 account 包需要的状态码/业务码接口。
type UpstreamError struct {
	Message      string
	Status       int
	AccountFault bool
	Code         string
}

func (e *UpstreamError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func (e *UpstreamError) StatusCode() int {
	if e == nil {
		return 0
	}
	return e.Status
}

func (e *UpstreamError) ErrorCode() string {
	if e == nil {
		return ""
	}
	return e.Code
}

// ResolvedModel 是目录解析后的模型路由结果，别名指向 core/model.ResolvedModel，
// 避免 core 反向依赖具体后端。
type ResolvedModel = model.ResolvedModel

// SplitModelPrefix 把 ide-model / solo-model 拆成 (通道, 模型名)。
func SplitModelPrefix(name string) (string, string) {
	requested := strings.TrimSpace(name)
	lowered := strings.ToLower(requested)
	for _, ch := range ModelChannels {
		prefix := ch + "-"
		if strings.HasPrefix(lowered, prefix) && len(requested) > len(prefix) {
			return ch, strings.TrimSpace(requested[len(prefix):])
		}
	}
	return "", requested
}

// ResolveModel 在目录快照中解析模型 ID，规则参考 ide_chat.py resolve_model。
func ResolveModel(catalog map[string]any, requested string, preferMax bool, channel string) *ResolvedModel {
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return nil
	}
	if prefixed, stripped := SplitModelPrefix(requested); prefixed != "" {
		channel = prefixed
		requested = stripped
	} else if channel == "" {
		return nil
	}
	channel = strings.ToLower(strings.TrimSpace(channel))
	validChannel := false
	for _, ch := range ModelChannels {
		if ch == channel {
			validChannel = true
			break
		}
	}
	if !validChannel || requested == "" {
		return nil
	}
	lower := strings.ToLower(requested)
	if strings.HasSuffix(lower, "__max") {
		preferMax = true
		requested = requested[:len(requested)-len("__max")]
		lower = strings.ToLower(requested)
	} else if strings.HasSuffix(lower, ":1m") || strings.HasSuffix(lower, "-1m") {
		preferMax = true
		requested = requested[:len(requested)-3]
		lower = strings.ToLower(requested)
	}
	if catalog == nil {
		return nil
	}
	groups, _ := catalog["groups"].(map[string]any)
	group, _ := groups[channel].(map[string]any)
	if group == nil {
		return nil
	}
	entries, _ := group["models"].([]any)
	var matches []map[string]any
	for _, raw := range entries {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if strings.ToLower(stringField(entry, "config_name")) == lower {
			matches = append(matches, entry)
		}
	}
	if len(matches) == 0 {
		for _, raw := range entries {
			entry, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if strings.ToLower(stringField(entry, "display_name")) == lower {
				matches = append(matches, entry)
			}
		}
	}
	type candidate struct {
		entry     map[string]any
		providers []string
	}
	var candidates []candidate
	for _, entry := range matches {
		providers := stringSlice(entry["provider_models"])
		if len(providers) == 0 {
			if _, isWeb := WebAgentTypes[channel]; isWeb {
				providers = []string{stringField(entry, "config_name")}
				if providers[0] == "" {
					providers = []string{requested}
				}
			} else {
				continue
			}
		}
		candidates = append(candidates, candidate{entry: entry, providers: providers})
	}
	if preferMax {
		for _, item := range candidates {
			selected := ""
			for _, p := range item.providers {
				if strings.HasSuffix(strings.ToLower(p), "__max") {
					selected = p
					break
				}
			}
			if selected != "" {
				return buildResolved(channel, item.entry, selected, requested, preferMax)
			}
		}
	}
	for _, item := range candidates {
		selected := ""
		for _, p := range item.providers {
			if strings.HasSuffix(strings.ToLower(p), "__dev") {
				selected = p
				break
			}
		}
		if selected == "" {
			selected = item.providers[0]
		}
		return buildResolved(channel, item.entry, selected, requested, preferMax)
	}
	return nil
}

func buildResolved(channel string, entry map[string]any, selected, requested string, preferMax bool) *ResolvedModel {
	functions := stringSlice(entry["functions"])
	function := ""
	if len(functions) > 0 {
		function = functions[0]
	} else if channel == "ide" {
		function = "chat_v3"
	} else {
		function = "solo_agent"
	}
	if channel == "solo" && slices.Contains(functions, "solo_agent") {
		function = "solo_agent"
	}
	agentType := WebAgentTypes[channel]
	configName := stringField(entry, "config_name")
	if configName == "" {
		configName = requested
	}
	configSource := intField(entry, "config_source")
	if configSource == 0 {
		configSource = 1
	}
	return &ResolvedModel{
		ConfigName:      configName,
		ModelName:       selected,
		RawChatFunction: function,
		ConfigSource:    configSource,
		Endpoint:        channel,
		Channel:         channel,
		AgentType:       agentType,
		Web:             agentType != "",
		MaxModeApplied:  preferMax && strings.HasSuffix(strings.ToLower(selected), "__max") && agentType == "",
		Entry:           entry,
	}
}

// wireEffort 把目录里的展示档位换成线上认的 low / high / max。
func wireEffort(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "light", "lite", "minimal":
		return "low"
	case "extra_high", "xhigh", "ultra":
		return "max"
	default:
		return strings.TrimSpace(level)
	}
}

// BuildBody 构造 llm_raw_chat 请求体（参考 ide_chat.py build_body）。
func BuildBody(resolved *ResolvedModel, messages []model.Message, sessionID, reasoningEffort string) map[string]any {
	return BuildBodyWithOptions(resolved, messages, sessionID, reasoningEffort, ConvertOptions{IncludeCompletedCalls: true})
}

// BuildBodyWithOptions 带工具与历史预算参数构造请求体。
func BuildBodyWithOptions(resolved *ResolvedModel, messages []model.Message, sessionID, reasoningEffort string, opts ConvertOptions) map[string]any {
	if sessionID == "" {
		sessionID = randomUUID()
	}
	body := map[string]any{
		"config_name":       resolved.ConfigName,
		"model_name":        resolved.ModelName,
		"conversation_id":   sessionID,
		"session_id":        sessionID,
		"stream":            true,
		"raw_chat_function": resolved.RawChatFunction,
		"config_source":     resolved.ConfigSource,
		"messages":          ConvertMessagesEx(messages, opts),
	}
	if effort := wireEffort(reasoningEffort); effort != "" {
		body["reasoning_effort"] = effort
	}
	return body
}

// ConvertOptions 控制消息转换与历史裁剪。
type ConvertOptions struct {
	Tools                 []model.Tool
	ToolChoice            string
	ToolChoiceName        string
	ParallelToolCalls     *bool
	MaxToolResultChars    int
	MaxHistoryChars       int
	MaxHistoryMessages    int
	MaxPromptTokens       int
	IncludeCompletedCalls bool
}

// ConvertMessages 把统一 IR 消息转换成上游文本桥消息格式（无工具）。
func ConvertMessages(messages []model.Message) []map[string]any {
	return ConvertMessagesEx(messages, ConvertOptions{IncludeCompletedCalls: true})
}

// ConvertMessagesEx 完整迁移 ide_chat.py convert_messages：工具提示、历史裁剪、
// 工具结果桥接、历史图片剔除与附件文本提取。
func ConvertMessagesEx(messages []model.Message, opts ConvertOptions) []map[string]any {
	msgs := prepareHistory(messages, opts.MaxToolResultChars)
	msgs = stripHistoryImages(msgs)
	toolPrompt := BuildToolPromptWithName(opts.Tools, opts.ToolChoice, opts.ToolChoiceName, opts.ParallelToolCalls)
	if opts.MaxHistoryChars > 0 || opts.MaxHistoryMessages > 0 || opts.MaxPromptTokens > 0 {
		reserved := estimateTokens(toolPrompt) + 256
		if len(opts.Tools) > 0 && opts.ToolChoice != "none" {
			reserved += 2048
		}
		msgs = compactHistory(msgs, opts.MaxHistoryChars, opts.MaxHistoryMessages, opts.MaxPromptTokens, reserved)
	}
	lastAssistant := -1
	lastImageUser := lastImageUserIndex(msgs)
	for i, m := range msgs {
		if m.Role == model.RoleAssistant {
			lastAssistant = i
		}
	}
	callRecords := map[string]model.ToolCall{}
	var systemParts []string
	converted := make([]map[string]any, 0, len(msgs))
	reminder := ""
	if opts.IncludeCompletedCalls && len(opts.Tools) > 0 && opts.ToolChoice != "none" {
		reminder = completedToolCallReminder(msgs)
	}
	formatNote := ""
	if toolPrompt != "" {
		formatNote = "Tool call format reminder: to call a tool output exactly " +
			"<tool_call><function=tool_name><parameter=arg_name>value</parameter></function></tool_call> with no prose around it. Never write the arguments as a ```json block."
	}
	for i, m := range msgs {
		switch m.Role {
		case model.RoleSystem, model.RoleDeveloper:
			if text := m.Text(); text != "" {
				systemParts = append(systemParts, text, "")
			}
		case model.RoleAssistant:
			for _, call := range m.ToolCalls {
				if call.ID != "" {
					callRecords[call.ID] = call
				}
			}
			text := m.Text()
			blocks := contentBlocks(m.Content)
			hasCalls := len(m.ToolCalls) > 0
			reasoning := ""
			if i == lastAssistant && !hasCalls {
				reasoning = m.Reasoning
			}
			if len(blocks) > 0 {
				item := map[string]any{"role": "assistant", "content": blocks}
				if reasoning != "" {
					item["reasoning"] = reasoning
					item["reasoning_content"] = reasoning
				}
				converted = append(converted, item)
			}
			_ = text
		case model.RoleTool, model.Role("function"):
			text := TruncateToolResult(m.Text(), opts.MaxToolResultChars)
			callID := m.ToolCallID
			if callID == "" {
				if m.Role == model.Role("function") {
					callID = "legacy"
				} else {
					callID = "unknown"
				}
			}
			record, ok := callRecords[callID]
			name := m.Name
			if name == "" && ok {
				name = record.Function.Name
			}
			if name == "" {
				name = "tool"
			}
			status := "succeeded"
			if toolResultFailed(m, text) {
				status = "failed"
			}
			header := fmt.Sprintf("Client tool result (already returned; use this value) id=%s name=%s status=%s:\n", callID, name, status)
			if ok && record.Function.Arguments != "" {
				if rendered := RenderArgumentsXML(record.Function.Arguments, 2000); rendered != "" {
					header += "arguments: " + rendered + "\n"
				}
			}
			blocks := []map[string]any{{"type": "text", "text": header + text}}
			if isCurrentToolIndex(msgs, i) {
				for _, part := range m.Content {
					if isImagePartType(part.Type) {
						if block := normalizeImagePart(part); block != nil {
							blocks = append(blocks, block)
						}
					}
				}
			}
			converted = append(converted, map[string]any{"role": "user", "content": blocks})
		case model.RoleUser:
			blocks := contentBlocks(m.Content)
			if i != lastImageUser {
				filtered := make([]map[string]any, 0, len(blocks))
				for _, block := range blocks {
					if block["type"] != "image_url" {
						filtered = append(filtered, block)
					}
				}
				blocks = filtered
			}
			if len(blocks) > 0 {
				converted = append(converted, map[string]any{"role": "user", "content": blocks})
			}
		default:
			blocks := contentBlocks(m.Content)
			if len(blocks) > 0 {
				converted = append(converted, map[string]any{"role": string(m.Role), "content": blocks})
			}
		}
	}
	if toolPrompt != "" {
		systemParts = append(systemParts, toolPrompt)
	}
	if len(systemParts) > 0 {
		system := strings.TrimSpace(strings.Join(systemParts, "\n"))
		if system != "" {
			converted = append([]map[string]any{{
				"role": "system", "content": []map[string]any{{"type": "text", "text": system}},
			}}, converted...)
		}
	}
	tailNote := strings.TrimSpace(strings.Join([]string{formatNote, reminder}, "\n"))
	if tailNote != "" && len(converted) > 0 {
		last := converted[len(converted)-1]
		if last["role"] == "user" {
			if content, ok := last["content"].([]map[string]any); ok {
				last["content"] = append(content, map[string]any{"type": "text", "text": tailNote})
			}
		} else {
			converted = append(converted, map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": tailNote}}})
		}
	}
	return converted
}

func isImagePartType(t string) bool {
	switch strings.ToLower(t) {
	case "image_url", "image", "input_image":
		return true
	}
	return false
}

func normalizeImagePart(part model.ContentPart) map[string]any {
	url := part.ImageURL
	if url == "" && part.Data != "" {
		mime := part.MimeType
		if mime == "" {
			mime = "image/png"
		}
		url = "data:" + mime + ";base64," + part.Data
	}
	if url == "" {
		return nil
	}
	img := map[string]any{"url": url}
	if part.Detail != "" {
		img["detail"] = part.Detail
	}
	return map[string]any{"type": "image_url", "image_url": img}
}

func jsonTruthy(v any) bool {
	switch val := v.(type) {
	case nil:
		return false
	case bool:
		return val
	case string:
		return val != ""
	case float64:
		return val != 0
	case int:
		return val != 0
	case int64:
		return val != 0
	case []any:
		return len(val) > 0
	case map[string]any:
		return len(val) > 0
	}
	return true
}

func toolResultStatusFailed(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "error", "failed", "failure":
		return true
	}
	return false
}

func toolResultFailed(m model.Message, text string) bool {
	if len(m.Raw) > 0 {
		var msg map[string]any
		if json.Unmarshal(m.Raw, &msg) == nil && msg != nil {
			if v, ok := msg["is_error"].(bool); ok && v {
				return true
			}
			if v, ok := msg["success"].(bool); ok && !v {
				return true
			}
			if toolResultStatusFailed(msg["status"]) {
				return true
			}
		}
	}
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "{") {
		var payload map[string]any
		if json.Unmarshal([]byte(trimmed), &payload) == nil {
			if jsonTruthy(payload["error"]) {
				return true
			}
			if v, ok := payload["is_error"].(bool); ok && v {
				return true
			}
			if v, ok := payload["success"].(bool); ok && !v {
				return true
			}
			if v, ok := payload["ok"].(bool); ok && !v {
				return true
			}
			if toolResultStatusFailed(payload["status"]) {
				return true
			}
		}
	}
	lowered := strings.ToLower(trimmed)
	return strings.HasPrefix(lowered, "error") || strings.HasPrefix(lowered, "failed")
}

func prepareHistory(messages []model.Message, maxToolResultChars int) []model.Message {
	if maxToolResultChars <= 0 {
		return messages
	}
	out := make([]model.Message, len(messages))
	copy(out, messages)
	for i := range out {
		if out[i].Role == model.RoleTool || out[i].Role == model.Role("function") {
			text := out[i].Text()
			truncated := TruncateToolResult(text, maxToolResultChars)
			if truncated != text {
				out[i].Content = []model.ContentPart{{Type: "text", Text: truncated}}
			}
		}
	}
	return out
}

// stripHistoryImages 丢弃历史轮次的图片（预算测量前）。
func stripHistoryImages(messages []model.Message) []model.Message {
	keepUser := lastImageUserIndex(messages)
	currentTools := map[int]bool{}
	for i := range messages {
		if isCurrentToolIndex(messages, i) && (messages[i].Role == model.RoleTool || messages[i].Role == model.Role("function")) {
			currentTools[i] = true
		}
	}
	out := make([]model.Message, len(messages))
	for i, msg := range messages {
		role := strings.ToLower(string(msg.Role))
		if role == "user" && i == keepUser {
			out[i] = msg
			continue
		}
		if (role == "tool" || role == "function") && currentTools[i] {
			out[i] = msg
			continue
		}
		if role != "user" && role != "tool" && role != "function" {
			out[i] = msg
			continue
		}
		changed := false
		parts := make([]model.ContentPart, 0, len(msg.Content))
		for _, part := range msg.Content {
			if isImagePartType(part.Type) {
				changed = true
				continue
			}
			parts = append(parts, part)
		}
		if !changed {
			out[i] = msg
			continue
		}
		copyMsg := msg
		copyMsg.Content = parts
		out[i] = copyMsg
	}
	return out
}

type textHistoryRatioEntry struct {
	ratio   float64
	updated time.Time
}

var textHistoryRatios = struct {
	sync.Mutex
	items map[string]textHistoryRatioEntry
}{items: map[string]textHistoryRatioEntry{}}

const maxTextHistoryRatios = 1024

// TextHistoryRatioFor 返回会话上次实测的字符/token 比例。
func TextHistoryRatioFor(key string) (float64, string) {
	if key == "" {
		return textHistoryRatioDefault, "default"
	}
	textHistoryRatios.Lock()
	defer textHistoryRatios.Unlock()
	entry, ok := textHistoryRatios.items[key]
	if ok {
		if time.Since(entry.updated) <= textHistoryRatioTTL {
			return entry.ratio, "measured"
		}
		delete(textHistoryRatios.items, key)
	}
	return textHistoryRatioDefault, "default"
}

// RememberTextHistoryRatio 记录一轮整段重放的字符/token 实测比例。
func RememberTextHistoryRatio(key string, promptChars, promptTokens int) {
	if key == "" || promptChars <= 0 || promptTokens <= 0 {
		return
	}
	ratio := float64(promptChars) / float64(promptTokens)
	if ratio < textHistoryRatioMin {
		ratio = textHistoryRatioMin
	}
	if ratio > textHistoryRatioMax {
		ratio = textHistoryRatioMax
	}
	now := time.Now()
	textHistoryRatios.Lock()
	defer textHistoryRatios.Unlock()
	for k, entry := range textHistoryRatios.items {
		if now.Sub(entry.updated) > textHistoryRatioTTL {
			delete(textHistoryRatios.items, k)
		}
	}
	if _, exists := textHistoryRatios.items[key]; !exists && len(textHistoryRatios.items) >= maxTextHistoryRatios {
		var oldestKey string
		var oldest time.Time
		for k, entry := range textHistoryRatios.items {
			if oldestKey == "" || entry.updated.Before(oldest) {
				oldestKey = k
				oldest = entry.updated
			}
		}
		if oldestKey != "" {
			delete(textHistoryRatios.items, oldestKey)
		}
	}
	textHistoryRatios.items[key] = textHistoryRatioEntry{ratio: ratio, updated: now}
}

func estimateTokens(text string) int {
	if text == "" {
		return 0
	}
	runes := utf8.RuneCountInString(text)
	cjk := (len(text) - runes) / 2
	if cjk > runes {
		cjk = runes
	}
	if cjk < 0 {
		cjk = 0
	}
	other := runes - cjk
	return int(float64(cjk)/1.8+float64(other)/4.3) + 1
}

// lastImageUserIndex 只认尾部连续用户消息里最近一条带图消息。
func lastImageUserIndex(messages []model.Message) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if strings.ToLower(string(messages[i].Role)) != "user" {
			break
		}
		for _, part := range messages[i].Content {
			if isImagePartType(part.Type) {
				return i
			}
		}
	}
	return -1
}

func isCurrentToolIndex(messages []model.Message, index int) bool {
	lastAssistant := -1
	for i, m := range messages {
		if m.Role == model.RoleAssistant {
			lastAssistant = i
		}
	}
	return index > lastAssistant
}

const (
	textHistoryRatioDefault = 1.6
	textHistoryRatioMin     = 1.2
	textHistoryRatioMax     = 4.0
	textHistoryRatioTTL     = 6 * time.Hour
	textHistoryCharsCeiling = 4_000_000
	historyHeadBudgetRatio  = 0.25
	historyHeadMinChars     = 8192
	historyHeadMinTokens    = 4096
	historyCompactStepRatio = 0.15
	historyImageTokens      = 1600
	historyImageChars       = 4000
)

func historyContentText(m model.Message) string {
	var b strings.Builder
	for _, part := range m.Content {
		t := strings.ToLower(strings.TrimSpace(part.Type))
		if t == "tool_result" || t == "tool_use" {
			continue
		}
		b.WriteString(part.Text)
	}
	return b.String()
}

func historyImageBlocks(m model.Message) int {
	count := 0
	for _, part := range m.Content {
		if isImagePartType(part.Type) {
			count++
		}
	}
	return count
}

func messageSize(m model.Message, countReasoning bool) int {
	text := historyContentText(m)
	size := utf8.RuneCountInString(text)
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

func messageTokens(m model.Message, countReasoning bool) int {
	tokens := estimateTokens(historyContentText(m)) + 4
	role := strings.ToLower(string(m.Role))
	if role == "tool" || role == "function" {
		tokens += 32
	}
	if countReasoning {
		tokens += estimateTokens(m.Reasoning)
	}
	tokens += historyImageBlocks(m) * historyImageTokens
	return tokens
}

func compactHistory(messages []model.Message, maxChars, maxMessages, maxPromptTokens, reservedTokens int) []model.Message {
	if maxChars <= 0 && maxMessages <= 0 && maxPromptTokens <= 0 {
		return messages
	}
	type indexedMsg struct {
		index int
		msg   model.Message
	}
	entries := make([]indexedMsg, 0, len(messages))
	for i, m := range messages {
		entries = append(entries, indexedMsg{index: i, msg: m})
	}
	var systems, nonSystem []indexedMsg
	seen := map[string]bool{}
	reasoningIndex := -1
	for _, item := range entries {
		role := string(item.msg.Role)
		if role == "system" || role == "developer" {
			key := role + "\x00" + historyContentText(item.msg)
			if seen[key] {
				continue
			}
			seen[key] = true
			systems = append(systems, item)
		} else {
			nonSystem = append(nonSystem, item)
		}
		if role == "assistant" {
			reasoningIndex = item.index
		}
	}
	if reasoningIndex >= 0 && reasoningIndex < len(messages) && len(messages[reasoningIndex].ToolCalls) > 0 {
		reasoningIndex = -1
	}
	candidates := nonSystem
	if maxMessages > 0 && len(nonSystem) > maxMessages {
		candidates = nonSystem[len(nonSystem)-maxMessages:]
	}
	systemChars, systemTokens := 0, 0
	for _, item := range systems {
		count := item.index == reasoningIndex
		systemChars += messageSize(item.msg, count)
		systemTokens += messageTokens(item.msg, count)
	}
	remainingChars := -1
	if maxChars > 0 {
		remainingChars = maxChars - systemChars
	}
	remainingTokens := -1
	if maxPromptTokens > 0 {
		remainingTokens = maxPromptTokens - reservedTokens - systemTokens
	}
	headCharLimit := 0
	if remainingChars >= historyHeadMinChars {
		headCharLimit = int(float64(remainingChars) * historyHeadBudgetRatio)
	}
	headTokenLimit := 0
	if remainingTokens >= historyHeadMinTokens {
		headTokenLimit = int(float64(remainingTokens) * historyHeadBudgetRatio)
	}
	var keptHead []indexedMsg
	headChars, headTokens := 0, 0
	if len(candidates) > 0 && (headCharLimit > 0 || headTokenLimit > 0) {
		for _, item := range candidates {
			count := item.index == reasoningIndex
			size := messageSize(item.msg, count)
			tokens := messageTokens(item.msg, count)
			if len(keptHead) > 0 && ((headCharLimit > 0 && headChars+size > headCharLimit) || (headTokenLimit > 0 && headTokens+tokens > headTokenLimit)) {
				break
			}
			keptHead = append(keptHead, item)
			headChars += size
			headTokens += tokens
		}
	}
	usedChars, usedTokens := headChars, headTokens
	tail := candidates[len(keptHead):]
	start := 0
	for offset := len(tail) - 1; offset >= 0; offset-- {
		item := tail[offset]
		count := item.index == reasoningIndex
		size := messageSize(item.msg, count)
		tokens := messageTokens(item.msg, count)
		if (maxChars > 0 && usedChars+size > remainingChars) || (maxPromptTokens > 0 && usedTokens+tokens > remainingTokens) {
			start = offset + 1
			break
		}
		usedChars += size
		usedTokens += tokens
	}
	if start > 0 && start < len(tail) {
		stepChars := 0
		if maxChars > 0 {
			stepChars = int(float64(remainingChars) * historyCompactStepRatio)
		}
		stepTokens := 0
		if maxPromptTokens > 0 {
			stepTokens = int(float64(remainingTokens) * historyCompactStepRatio)
		}
		if stepChars > 0 || stepTokens > 0 {
			cumChars, cumTokens := 0, 0
			for offset := 0; offset < start; offset++ {
				item := tail[offset]
				count := item.index == reasoningIndex
				cumChars += messageSize(item.msg, count)
				cumTokens += messageTokens(item.msg, count)
			}
			charLine := -1
			if stepChars > 0 {
				charLine = ((cumChars + stepChars - 1) / stepChars) * stepChars
			}
			tokenLine := -1
			if stepTokens > 0 {
				tokenLine = ((cumTokens + stepTokens - 1) / stepTokens) * stepTokens
			}
			for start < len(tail)-1 {
				if (charLine < 0 || cumChars >= charLine) && (tokenLine < 0 || cumTokens >= tokenLine) {
					break
				}
				item := tail[start]
				count := item.index == reasoningIndex
				cumChars += messageSize(item.msg, count)
				cumTokens += messageTokens(item.msg, count)
				start++
			}
		}
	}
	kept := append([]indexedMsg{}, keptHead...)
	kept = append(kept, tail[start:]...)
	if len(kept) == 0 && len(candidates) > 0 {
		kept = []indexedMsg{candidates[len(candidates)-1]}
	}
	tailStart := len(keptHead)
	for len(kept) > tailStart && strings.ToLower(string(kept[tailStart].msg.Role)) == "tool" {
		index := kept[tailStart].index
		position := -1
		for pos, candidate := range nonSystem {
			if candidate.index == index {
				position = pos
				break
			}
		}
		if position > 0 {
			previous := nonSystem[position-1]
			if strings.ToLower(string(previous.msg.Role)) == "assistant" && len(previous.msg.ToolCalls) > 0 {
				inKept := false
				for _, item := range kept {
					if item.index == previous.index {
						inKept = true
						break
					}
				}
				if !inKept {
					kept = append(kept[:tailStart], append([]indexedMsg{previous}, kept[tailStart:]...)...)
					break
				}
			}
		}
		kept = append(kept[:tailStart], kept[tailStart+1:]...)
	}
	if len(kept) == 0 && len(nonSystem) > 0 {
		kept = []indexedMsg{nonSystem[len(nonSystem)-1]}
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

func completedToolCallReminder(messages []model.Message) string {
	type record struct {
		name string
		args string
	}
	calls := map[string]record{}
	var order []string
	results := map[string]bool{}
	for _, m := range messages {
		if m.Role == model.RoleAssistant {
			for _, call := range m.ToolCalls {
				if call.ID == "" {
					continue
				}
				calls[call.ID] = record{name: call.Function.Name, args: call.Function.Arguments}
				order = append(order, call.ID)
			}
		} else if m.Role == model.RoleTool && m.ToolCallID != "" {
			results[m.ToolCallID] = toolResultFailed(m, m.Text())
		}
	}
	var completed []record
	seen := map[string]bool{}
	for _, id := range order {
		rec, ok := calls[id]
		if !ok {
			continue
		}
		if failed, ok := results[id]; !ok || failed {
			continue
		}
		key := rec.name + "\x00" + canonicalArgumentsForDedupe(rec.args)
		if seen[key] {
			continue
		}
		seen[key] = true
		completed = append(completed, rec)
	}
	if len(completed) == 0 {
		return ""
	}
	var selected []string
	total := 0
	for _, rec := range completed {
		rendered := "<tool_call><function=" + rec.name + ">" + RenderArgumentsXML(rec.args, 800) + "</function></tool_call>"
		if len(selected) > 0 && total+len(rendered) > 4000 {
			break
		}
		selected = append(selected, rendered)
		total += len(rendered)
		if len(selected) >= 20 {
			break
		}
	}
	if len(selected) == 0 {
		return ""
	}
	text := "Completed client tool calls (already returned; do not repeat unless you need a fresh value):\n" + strings.Join(selected, "\n")
	if omitted := len(completed) - len(selected); omitted > 0 {
		text += fmt.Sprintf("\n(%d more completed call(s) omitted)", omitted)
	}
	return text
}

func canonicalArgumentsForDedupe(arguments string) string {
	if strings.TrimSpace(arguments) == "" {
		return ""
	}
	var parsed any
	if decodeJSONUseNumber([]byte(arguments), &parsed) != nil {
		return arguments
	}
	raw, err := json.Marshal(parsed)
	if err != nil {
		return arguments
	}
	return string(raw)
}

func contentBlocks(parts []model.ContentPart) []map[string]any {
	blocks := make([]map[string]any, 0, len(parts))
	for _, part := range parts {
		typ := strings.ToLower(part.Type)
		switch typ {
		case "text", "input_text", "":
			if part.Text != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": part.Text})
			}
		case "image_url", "input_image", "image":
			url := part.ImageURL
			if url == "" && part.Data != "" {
				mime := part.MimeType
				if mime == "" {
					mime = "image/png"
				}
				url = "data:" + mime + ";base64," + part.Data
			}
			if url != "" {
				img := map[string]any{"url": url}
				if part.Detail != "" {
					img["detail"] = part.Detail
				}
				blocks = append(blocks, map[string]any{"type": "image_url", "image_url": img})
			}
		case "file", "input_file", "document", "attachment", "video_url", "video", "input_video":
			blocks = append(blocks, map[string]any{"type": "text", "text": AttachmentText(part, AttachmentTextLimit)})
		default:
			// 未知内容块按原 JSON 透传；没有 Raw 时用已有字段重建。
			if len(part.Raw) > 0 {
				var rawBlock map[string]any
				if json.Unmarshal(part.Raw, &rawBlock) == nil && rawBlock != nil {
					blocks = append(blocks, rawBlock)
					continue
				}
			}
			if part.Text != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": part.Text})
				continue
			}
			if part.Type != "" {
				block := map[string]any{"type": part.Type}
				if part.ImageURL != "" {
					block["url"] = part.ImageURL
				}
				if part.FileName != "" {
					block["filename"] = part.FileName
				}
				if part.MimeType != "" {
					block["mime_type"] = part.MimeType
				}
				if part.Data != "" {
					block["data"] = part.Data
				}
				blocks = append(blocks, block)
			}
		}
	}
	return blocks
}

// StreamRaw 调用 IDE 文本通道 llm_raw_chat，返回统一的 ChatStream。
func StreamRaw(ctx context.Context, client *http.Client, ep Endpoints, token, userID string, device account.DeviceProfile, resolved *ResolvedModel, body map[string]any) (model.ChatStream, error) {
	return StreamRawWithTools(ctx, client, ep, token, userID, device, resolved, body, nil, "", nil)
}

// TranslatorOptions 是文本桥翻译器的配置项。
type TranslatorOptions struct {
	ReasoningAsContent bool
	StrictToolArgs     bool
	StreamToolArgs     bool
	ToolsRequired      bool
	// RatioKey 是实测字符/token 比例的会话键；为空时退回 body 里的 session_id。
	RatioKey string
}

// StreamRawWithTools 同 StreamRaw，但启用文本桥工具解析。
func StreamRawWithTools(ctx context.Context, client *http.Client, ep Endpoints, token, userID string, device account.DeviceProfile, resolved *ResolvedModel, body map[string]any, tools []model.Tool, toolChoice string, parallel *bool) (model.ChatStream, error) {
	return StreamRawWithTranslatorOptions(ctx, client, ep, token, userID, device, resolved, body, tools, toolChoice, parallel, TranslatorOptions{
		ReasoningAsContent: true, StrictToolArgs: true, StreamToolArgs: true,
	})
}

// StreamRawWithTranslatorOptions 带翻译器配置的文本桥入口。
func StreamRawWithTranslatorOptions(ctx context.Context, client *http.Client, ep Endpoints, token, userID string, device account.DeviceProfile, resolved *ResolvedModel, body map[string]any, tools []model.Tool, toolChoice string, parallel *bool, trOpts TranslatorOptions) (model.ChatStream, error) {
	if client == nil {
		client = newHTTPClient()
	}
	function := resolved.RawChatFunction
	headers := IDEHeaders(ep, token, userID, device, function, "", "")
	headers["Accept"] = "text/event-stream"
	headers["Connection"] = "keep-alive"
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, &UpstreamError{Message: "encode upstream body: " + err.Error(), Status: http.StatusInternalServerError, AccountFault: false}
	}
	urls := []string{
		ep.ModelGateway + "/api/ide/v2/llm_raw_chat",
		ep.ModelGateway + "/api/ide/v1/llm_raw_chat",
	}
	fallbackStatuses := map[int]bool{404: true, 405: true, 410: true, 501: true}
	var resp *http.Response
	for index, url := range urls {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
		if err != nil {
			return nil, &UpstreamError{Message: "build upstream request: " + err.Error(), Status: http.StatusInternalServerError, AccountFault: false}
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err = client.Do(req)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				if errors.Is(ctxErr, context.DeadlineExceeded) {
					return nil, &UpstreamError{Message: "upstream request timeout: " + err.Error(), Status: http.StatusGatewayTimeout, AccountFault: false}
				}
				return nil, &UpstreamError{Message: "upstream request cancelled: " + err.Error(), Status: model.StatusClientClosedRequest, Code: "client_disconnected", AccountFault: false}
			}
			return nil, &UpstreamError{Message: "upstream request failed: " + err.Error(), Status: http.StatusBadGateway}
		}
		if resp.StatusCode < http.StatusBadRequest {
			break
		}
		status := resp.StatusCode
		detail := readLimit(resp.Body, 500)
		_ = resp.Body.Close()
		resp = nil
		// v2 不存在时回退 v1；其余错误直接向上返回。
		if index == 0 && fallbackStatuses[status] {
			continue
		}
		return nil, &UpstreamError{
			Message: fmt.Sprintf("upstream HTTP %d: %s", status, detail),
			Status:  status,
		}
	}
	if resp == nil {
		return nil, &UpstreamError{Message: "upstream request failed", Status: http.StatusBadGateway}
	}
	tr := &Translator{
		Tools: tools, ToolChoice: toolChoice, ParallelToolCalls: parallel,
		ToolsExpected:      len(tools) > 0 && toolChoice != "none",
		ToolSchemas:        ToolSchemaMap(tools),
		ReasoningAsContent: trOpts.ReasoningAsContent,
		StrictToolArgs:     trOpts.StrictToolArgs,
		StreamToolArgs:     trOpts.StreamToolArgs,
		ToolsRequired:      trOpts.ToolsRequired,
	}
	tr.initState()
	sessionKey, _ := body["session_id"].(string)
	if sessionKey == "" {
		sessionKey, _ = body["conversation_id"].(string)
	}
	ratioKey := strings.TrimSpace(trOpts.RatioKey)
	if ratioKey == "" {
		ratioKey = sessionKey
	}
	return &RawChatStream{
		resp:        resp,
		reader:      NewSSEReader(resp.Body),
		translator:  tr,
		sessionKey:  sessionKey,
		ratioKey:    ratioKey,
		promptChars: bridgeMessagesChars(body["messages"]),
	}, nil
}

func bridgeMessagesChars(raw any) int {
	var items []any
	switch list := raw.(type) {
	case []map[string]any:
		for _, item := range list {
			items = append(items, item)
		}
	case []any:
		items = list
	default:
		return 0
	}
	total := 0
	for _, rawItem := range items {
		item, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		var texts []string
		switch content := item["content"].(type) {
		case string:
			texts = append(texts, content)
		case []map[string]any:
			for _, block := range content {
				if typ, _ := block["type"].(string); strings.EqualFold(typ, "image_url") {
					total += 4000
					continue
				}
				if text, ok := block["text"].(string); ok {
					texts = append(texts, text)
				}
			}
		case []any:
			for _, rawBlock := range content {
				block, ok := rawBlock.(map[string]any)
				if !ok {
					continue
				}
				if typ, _ := block["type"].(string); strings.EqualFold(typ, "image_url") {
					total += 4000
					continue
				}
				if text, ok := block["text"].(string); ok {
					texts = append(texts, text)
				}
			}
		}
		for _, text := range texts {
			total += utf8.RuneCountInString(text)
		}
		if role, _ := item["role"].(string); role == "tool" || role == "function" {
			total += 40
		}
	}
	return total
}

func readLimit(r io.Reader, limit int) string {
	data, _ := io.ReadAll(io.LimitReader(r, int64(limit)))
	return string(data)
}

// RawChatStream 把上游 SSE 转换为 model.ChatEvent 流。
type RawChatStream struct {
	resp          *http.Response
	reader        *SSEReader
	translator    *Translator
	pending       []model.ChatEvent
	done          bool
	closed        bool
	sessionKey    string
	ratioKey      string
	promptChars   int
	ratioRecorded bool
}

func (s *RawChatStream) Next(ctx context.Context) (model.ChatEvent, error) {
	if len(s.pending) > 0 {
		return s.popPending(), nil
	}
	for {
		if s.done {
			return model.ChatEvent{}, io.EOF
		}
		if err := ctx.Err(); err != nil {
			s.done = true
			return model.ChatEvent{}, &UpstreamError{Message: "upstream stream cancelled: " + err.Error(), Status: model.StatusClientClosedRequest}
		}
		ev, err := s.reader.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.done = true
				if !s.translator.finalized {
					events := s.translator.finalizeEvents()
					if len(events) > 0 {
						s.pending = append(s.pending, events...)
						return s.popPending(), nil
					}
				}
				return model.ChatEvent{}, io.EOF
			}
			s.done = true
			if ctx.Err() != nil {
				return model.ChatEvent{}, &UpstreamError{Message: "upstream stream cancelled: " + ctx.Err().Error(), Status: model.StatusClientClosedRequest}
			}
			return model.ChatEvent{}, &UpstreamError{Message: "upstream stream interrupted: " + err.Error(), Status: http.StatusBadGateway}
		}
		events := s.translator.Feed(ev)
		if !s.ratioRecorded && s.promptChars > 0 {
			key := s.ratioKey
			if key == "" {
				key = s.sessionKey
			}
			for _, item := range events {
				if item.Type == model.EventUsage && item.Usage != nil && item.Usage.PromptTokens > 0 {
					RememberTextHistoryRatio(key, s.promptChars, item.Usage.PromptTokens)
					s.ratioRecorded = true
					break
				}
			}
		}
		if len(events) == 0 {
			continue
		}
		s.pending = append(s.pending, events...)
		return s.popPending(), nil
	}
}

func (s *RawChatStream) popPending() model.ChatEvent {
	ev := s.pending[0]
	s.pending = s.pending[1:]
	if ev.Type == model.EventFinish {
		s.done = true
	}
	return ev
}

func (s *RawChatStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	if s.resp != nil && s.resp.Body != nil {
		return s.resp.Body.Close()
	}
	return nil
}

// Translator 把上游 SSE 事件翻译成统一 ChatEvent。
type Translator struct {
	finishReason      string
	sawDone           bool
	reasoningEmitted  bool
	Tools             []model.Tool
	ToolChoice        string
	ParallelToolCalls *bool
	ToolFilter        *ToolBlockFilter

	// 以下对齐 OpenAIStreamTranslator 的工具/思考处理配置。
	ReasoningAsContent   bool
	StrictToolArgs       bool
	ToolsExpected        bool
	ToolsRequired        bool
	StreamToolArgs       bool
	ToolSchemas          map[string]map[string]any
	reasoning            TextAccumulator
	response             TextAccumulator
	visible              string
	emittedText          string
	calls                []map[string]any
	callKeys             map[string]bool
	signatureIDs         map[string]map[string]bool
	nativeCallIDs        map[string]bool
	callIndex            map[string]int
	nextCallIndex        int
	openedCalls          map[string]bool
	emittedCallIndexes   map[int]bool
	streamCalls          map[string]*streamCallRecord
	emittedContent       bool
	droppedTruncatedCall bool
	invalidToolArguments bool
	bareCallAttempt      bool
	contentFiltered      bool
	queueContinue        bool
	queueSeen            bool
	stateInited          bool
	finalized            bool
}

func (t *Translator) initState() {
	if t.stateInited {
		return
	}
	t.stateInited = true
	if t.ToolSchemas == nil {
		t.ToolSchemas = map[string]map[string]any{}
	}
	if t.ToolsExpected && t.ToolFilter == nil {
		t.ToolFilter = NewToolBlockFilter(true)
	}
	if t.callKeys == nil {
		t.callKeys = map[string]bool{}
	}
	if t.signatureIDs == nil {
		t.signatureIDs = map[string]map[string]bool{}
	}
	if t.nativeCallIDs == nil {
		t.nativeCallIDs = map[string]bool{}
	}
	if t.callIndex == nil {
		t.callIndex = map[string]int{}
	}
	if t.openedCalls == nil {
		t.openedCalls = map[string]bool{}
	}
	if t.emittedCallIndexes == nil {
		t.emittedCallIndexes = map[int]bool{}
	}
	if t.streamCalls == nil {
		t.streamCalls = map[string]*streamCallRecord{}
	}
}

func (t *Translator) emitVisible(fragment string) []model.ChatEvent {
	t.initState()
	if t.ToolFilter == nil {
		if fragment == "" {
			return nil
		}
		t.emittedContent = true
		return []model.ChatEvent{{Type: model.EventTextDelta, Text: fragment}}
	}
	if fragment != "" {
		t.response.AddDelta(fragment)
	}
	visible, newCalls := t.ToolFilter.Feed(t.response.Text, false)
	var out []model.ChatEvent
	if delta := textDelta(t.visible, visible); delta != "" {
		out = append(out, model.ChatEvent{Type: model.EventTextDelta, Text: delta})
		t.emittedContent = true
	}
	t.visible = visible
	for _, call := range newCalls {
		out = append(out, t.addExpanded(call.Name, call.Arguments, "")...)
	}
	return out
}

func textDelta(previous, current string) string {
	if current == previous {
		return ""
	}
	if strings.HasPrefix(current, previous) {
		return current[len(previous):]
	}
	if strings.HasPrefix(previous, current) {
		return ""
	}
	limit := len(previous)
	if len(current) < limit {
		limit = len(current)
	}
	common := 0
	for common < limit && previous[common] == current[common] {
		common++
	}
	return current[common:]
}

func (t *Translator) toolCallID(index int, name string, arguments any) string {
	payload, _ := json.Marshal(arguments)
	sum := sha1.Sum([]byte(fmt.Sprintf("chatcmpl-trae:%d:%s:%s", index, name, string(payload))))
	return "call_" + hex.EncodeToString(sum[:])[:24]
}

func (t *Translator) assignIndex(callID string) int {
	t.initState()
	if idx, ok := t.callIndex[callID]; ok {
		return idx
	}
	idx := t.nextCallIndex
	t.nextCallIndex++
	if callID != "" {
		t.callIndex[callID] = idx
	}
	return idx
}

func (t *Translator) addCall(name string, arguments any, callID string) []model.ChatEvent {
	t.initState()
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	var out []model.ChatEvent
	for _, item := range t.expandCalls(name, arguments) {
		itemName, itemArgs := item.name, item.arguments
		schema, hasSchema := t.ToolSchemas[itemName]
		if hasSchema {
			normalized, err := NormalizeToolArguments(itemName, itemArgs, schema, t.StrictToolArgs)
			if err != nil {
				t.invalidToolArguments = true
				continue
			}
			itemArgs = normalized
		} else if _, ok := itemArgs.(map[string]any); !ok {
			itemArgs = map[string]any{"value": itemArgs}
		}
		argsMap, _ := itemArgs.(map[string]any)
		payload, _ := json.Marshal(map[string]any{"name": itemName, "arguments": argsMap})
		key := string(payload)
		if callID != "" {
			ids := t.signatureIDs[key]
			if ids == nil {
				ids = map[string]bool{}
				t.signatureIDs[key] = ids
			}
			if ids[callID] || t.callKeys[key] {
				continue
			}
			ids[callID] = true
		} else {
			if t.callKeys[key] || t.signatureIDs[key] != nil {
				continue
			}
			t.callKeys[key] = true
		}
		id := callID
		if id == "" {
			id = t.toolCallID(len(t.calls), itemName, argsMap)
		}
		rawArgs, _ := json.Marshal(argsMap)
		call := map[string]any{
			"id": id, "type": "function",
			"function": map[string]any{"name": itemName, "arguments": string(rawArgs)},
		}
		t.calls = append(t.calls, call)
		idxPos := len(t.calls) - 1
		if t.emittedCallIndexes[idxPos] {
			continue
		}
		t.emittedCallIndexes[idxPos] = true
		idx := t.assignIndex(id)
		if t.openedCalls[id] {
			out = append(out, model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{
				Index: idx, Arguments: string(rawArgs), Done: true,
			}})
		} else {
			out = append(out, model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{
				Index: idx, ID: id, Name: itemName, Arguments: string(rawArgs), Done: true,
			}})
		}
	}
	return out
}

type expandedCall struct {
	name      string
	arguments any
}

func (t *Translator) expandCalls(name string, arguments any) []expandedCall {
	t.initState()
	if len(t.ToolSchemas) == 0 {
		if !t.ToolsExpected {
			return nil
		}
		return []expandedCall{{name: name, arguments: arguments}}
	}
	if _, ok := t.ToolSchemas[name]; ok {
		return []expandedCall{{name: name, arguments: arguments}}
	}
	lowered := strings.ToLower(name)
	if lowered == "multi_tool_use.parallel" || lowered == "multi_tool_use" || lowered == "parallel" {
		src, _ := arguments.(map[string]any)
		uses := src["tool_uses"]
		if s, ok := uses.(string); ok {
			var parsed any
			if decodeJSONUseNumber([]byte(s), &parsed) == nil {
				uses = parsed
			}
		}
		var expanded []expandedCall
		if list, ok := uses.([]any); ok {
			for _, raw := range list {
				item, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				recipient := firstString(item, "recipient_name", "name", "tool_name")
				if idx := strings.LastIndex(recipient, "."); idx >= 0 {
					recipient = recipient[idx+1:]
				}
				if _, ok := t.ToolSchemas[recipient]; !ok {
					continue
				}
				params := item["parameters"]
				if params == nil {
					params = item["arguments"]
				}
				if params == nil {
					params = map[string]any{}
				}
				expanded = append(expanded, expandedCall{name: recipient, arguments: params})
			}
		}
		if len(expanded) > 0 {
			return expanded
		}
	}
	for key := range t.ToolSchemas {
		if strings.ToLower(key) == lowered {
			return []expandedCall{{name: key, arguments: arguments}}
		}
	}
	return nil
}

func (t *Translator) addExpanded(name string, arguments any, callID string) []model.ChatEvent {
	t.initState()
	var out []model.ChatEvent
	for _, item := range t.expandCalls(name, arguments) {
		out = append(out, t.addCall(item.name, item.arguments, callID)...)
	}
	return out
}

func (t *Translator) callsFromReasoning() ([]ParsedToolCall, bool) {
	scanner := NewToolBlockFilter(true)
	_, calls := scanner.Feed(t.reasoning.Text, true)
	_, fenced, suspicious := RecoverFencedJSONCalls(t.reasoning.Text, t.ToolSchemas)
	recovered := append(calls, fenced...)
	if len(t.ToolSchemas) > 0 {
		var filtered []ParsedToolCall
		for _, call := range recovered {
			if _, ok := t.ToolSchemas[call.Name]; ok {
				filtered = append(filtered, call)
			}
		}
		recovered = filtered
	}
	return recovered, suspicious
}

func nonAccountAPIError(status int, code, message string) *model.APIError {
	err := model.NewAPIError(status, code, message)
	fault := false
	err.AccountFault = &fault
	return err
}

func (t *Translator) computeFinishReason() string {
	finish := t.finishReason
	if len(t.calls) > 0 {
		finish = "tool_calls"
	} else if t.contentFiltered {
		finish = "content_filter"
	} else if finish == "" {
		finish = "stop"
	}
	switch finish {
	case "stop", "length", "content_filter", "tool_calls":
	default:
		finish = "stop"
	}
	if finish == "stop" && (t.droppedTruncatedCall || t.bareCallAttempt || t.invalidToolArguments) {
		finish = "length"
	}
	return finish
}

func (t *Translator) finishReasonOrDefault() string { return t.computeFinishReason() }

// IsFinalized 返回收尾事件是否已产出。
func (t *Translator) IsFinalized() bool { return t.finalized }

// Finalize 在流结束时收尾；未收到 done 会按错误产出，不再强制伪造 done。
func (t *Translator) Finalize() []model.ChatEvent { return t.finalizeEvents() }

// Feed 处理一条 SSE 事件，返回零个或多个 ChatEvent。
func (t *Translator) Feed(ev SSEEvent) []model.ChatEvent {
	t.initState()
	dataStr := strings.TrimSpace(ev.Data)
	if dataStr == "" {
		return nil
	}
	if dataStr == "[DONE]" {
		t.sawDone = true
		return t.finalizeEvents()
	}
	data, orders, ok := parseOrderedJSONWithOrders([]byte(dataStr))
	if !ok || data == nil {
		return nil
	}
	if order := orders["params"]; len(order) > 0 {
		data["params_order"] = order
	}
	name := strings.ToLower(strings.TrimSpace(ev.Name))
	if name == "" {
		if v, ok := data["event"].(string); ok {
			name = strings.ToLower(strings.TrimSpace(v))
		}
	}
	if name == "" {
		if v, ok := data["type"].(string); ok {
			name = strings.ToLower(strings.TrimSpace(v))
		}
	}
	return t.FeedEvent(strings.ReplaceAll(name, "-", "_"), data)
}

// FeedEvent 处理事件名和已解析 JSON 数据，供原生适配层复用。
func (t *Translator) FeedEvent(rawName string, data map[string]any) []model.ChatEvent {
	t.initState()
	if data == nil {
		return nil
	}
	name := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(rawName)), "-", "_")
	switch name {
	case "error":
		return []model.ChatEvent{{Type: model.EventError, Err: ErrorFromPayload(data)}}
	case "token_usage":
		raw := data["usage"]
		if raw == nil {
			raw = data
		}
		if usage := MapUsage(raw); usage != nil {
			return []model.ChatEvent{{Type: model.EventUsage, Usage: usage}}
		}
		return nil
	case "done", "workflow_finish", "turn_completion":
		t.sawDone = true
		if reason, ok := data["finish_reason"].(string); ok && reason != "" {
			t.finishReason = normalizeFinishReason(reason)
		}
		return t.finalizeEvents()
	case "text_delta":
		delta := stringField(data, "delta")
		if delta == "" {
			delta = stringField(data, "text")
		}
		if delta != "" {
			return t.emitVisible(delta)
		}
		return nil
	case "reasoning_delta":
		delta := stringField(data, "delta")
		if delta == "" {
			delta = stringField(data, "text")
		}
		if delta != "" {
			t.reasoning.AddDelta(delta)
			t.reasoningEmitted = true
			return []model.ChatEvent{{Type: model.EventReasoningDelta, Reasoning: delta}}
		}
		return nil
	case "thought":
		fragment := firstString(data, "thought", "reasoning_content", "content", "text")
		if fragment != "" {
			var delta string
			if strings.HasPrefix(fragment, t.reasoning.Text) {
				delta = t.reasoning.Add(fragment)
			} else {
				delta = t.reasoning.AddDelta(fragment)
			}
			if delta != "" {
				t.reasoningEmitted = true
				return []model.ChatEvent{{Type: model.EventReasoningDelta, Reasoning: delta}}
			}
		}
		return nil
	case "output":
		return t.feedOutput(data)
	case "extra_info":
		return t.feedExtraInfo(data)
	case "request_wait_in_queue":
		t.queueSeen = true
		ev := model.ChatEvent{Type: model.EventQueueWait}
		if pos, ok := toInt(data["position"]); ok && pos > 0 {
			ev.QueuePosition = pos
		}
		if wait, ok := toInt(data["wait_seconds"]); ok && wait > 0 {
			ev.QueueWaitSeconds = wait
		}
		return []model.ChatEvent{ev}
	case "queue_continue":
		t.queueContinue = true
		t.queueSeen = true
		return []model.ChatEvent{{Type: model.EventQueueContinue}}
	case "content_security":
		t.contentFiltered = true
		return nil
	case "tool_call_start":
		return t.openCall(data)
	case "tool_call_delta":
		t.streamCallDelta(data)
		return nil
	case "tool_call_params":
		return t.streamCallParams(data)
	case "tool_call_done":
		return t.streamCallDone(data)
	case "tool_call":
		return t.nativeCalls(data)
	default:
		return nil
	}
}

func (t *Translator) feedOutput(data map[string]any) []model.ChatEvent {
	var events []model.ChatEvent
	phase := strings.ToLower(stringField(data, "phase"))
	fragment := stringField(data, "response")
	if fragment != "" {
		switch phase {
		case "thinking", "reasoning", "thought", "analysis":
			t.reasoning.AddDelta(fragment)
			t.reasoningEmitted = true
			events = append(events, model.ChatEvent{Type: model.EventReasoningDelta, Reasoning: fragment})
		default:
			events = append(events, t.emitVisible(fragment)...)
		}
	}
	if reasoning := stringField(data, "reasoning_content"); reasoning != "" {
		t.reasoning.AddDelta(reasoning)
		t.reasoningEmitted = true
		events = append(events, model.ChatEvent{Type: model.EventReasoningDelta, Reasoning: reasoning})
	}
	events = append(events, t.nativeCalls(data)...)
	if raw, ok := data["usage"]; ok && raw != nil {
		if usage := MapUsage(raw); usage != nil {
			events = append(events, model.ChatEvent{Type: model.EventUsage, Usage: usage})
		}
	}
	return events
}

func (t *Translator) feedExtraInfo(data map[string]any) []model.ChatEvent {
	if t.reasoning.Text != "" {
		return nil
	}
	content := stringField(data, "content")
	if strings.TrimSpace(content) == "" {
		return nil
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(content), &parsed); err != nil || parsed == nil {
		return nil
	}
	reasoning := stringField(parsed, "reasoning_content")
	if reasoning == "" {
		return nil
	}
	t.reasoning.Text = reasoning
	t.reasoningEmitted = true
	return []model.ChatEvent{{Type: model.EventReasoningDelta, Reasoning: reasoning}}
}

func (t *Translator) nativeCalls(data map[string]any) []model.ChatEvent {
	var rawList []any
	switch list := data["tool_calls"].(type) {
	case []any:
		rawList = list
	case []map[string]any:
		for _, item := range list {
			rawList = append(rawList, item)
		}
	}
	if len(rawList) == 0 {
		if info, ok := data["tool_call_info"].(map[string]any); ok {
			rawList = []any{info}
		}
	}
	if len(rawList) == 0 {
		return nil
	}
	var out []model.ChatEvent
	for _, raw := range rawList {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		function, ok := item["function"].(map[string]any)
		if !ok {
			function = item
		}
		name := callFieldName(item, function)
		if name == "" {
			continue
		}
		arguments := callFieldArguments(item, function)
		if s, ok := arguments.(string); ok {
			dec := json.NewDecoder(strings.NewReader(s))
			dec.UseNumber()
			var parsed any
			if dec.Decode(&parsed) == nil {
				arguments = parsed
			}
		}
		callID := firstString(item, "id", "tool_call_id", "toolCallId")
		if callID != "" {
			if t.nativeCallIDs[callID] {
				continue
			}
			t.nativeCallIDs[callID] = true
		}
		out = append(out, t.addExpanded(name, arguments, callID)...)
	}
	return out
}

func (t *Translator) finalizeEvents() []model.ChatEvent {
	if t.finalized {
		return nil
	}
	t.finalized = true
	t.initState()
	var out []model.ChatEvent
	var newCalls []ParsedToolCall
	if t.ToolFilter != nil {
		visible, calls := t.ToolFilter.Feed(t.response.Text, true)
		newCalls = append(newCalls, calls...)
		if delta := textDelta(t.visible, visible); delta != "" {
			out = append(out, model.ChatEvent{Type: model.EventTextDelta, Text: delta})
			t.emittedContent = true
		}
		t.visible = visible
		if incomplete := t.ToolFilter.Incomplete; incomplete != "" {
			if salvaged := ParseToolBlock(incomplete); len(salvaged) > 0 {
				newCalls = append(newCalls, salvaged...)
			} else if strings.Contains(incomplete, "{") || len(incomplete) >= 8 {
				t.droppedTruncatedCall = true
			}
		}
		if native := t.ToolFilter.NativeIncomplete; native != "" {
			salvaged := ParseJSONToolCalls(native)
			if len(salvaged) == 0 {
				salvaged = SalvageNativeXML(native)
			}
			if len(salvaged) > 0 {
				newCalls = append(newCalls, salvaged...)
			} else if t.ToolFilter.NativeTruncated || strings.Contains(native, "{") || LooksLikeCallAttempt(native) {
				t.droppedTruncatedCall = true
			} else {
				if native != "" {
					out = append(out, model.ChatEvent{Type: model.EventTextDelta, Text: native})
					t.emittedContent = true
					t.visible += native
				}
			}
		}
	}
	cleanVisible, fenced, suspicious := RecoverFencedJSONCalls(t.visible, t.ToolSchemas)
	if fenced != nil {
		newCalls = append(newCalls, fenced...)
	}
	if suspicious {
		t.bareCallAttempt = true
	}
	t.visible = cleanVisible
	if t.ToolsExpected && len(t.calls) == 0 && strings.TrimSpace(t.reasoning.Text) != "" {
		reasoningCalls, reasoningSuspicious := t.callsFromReasoning()
		if len(reasoningCalls) > 0 {
			newCalls = append(newCalls, reasoningCalls...)
		}
		if reasoningSuspicious {
			t.bareCallAttempt = true
		}
	}
	for _, call := range newCalls {
		out = append(out, t.addExpanded(call.Name, call.Arguments, "")...)
	}
	if !t.sawDone {
		if t.contentFiltered {
			// 内容被上游安全过滤：允许按已有事件正常收尾
		} else if t.queueContinue {
			out = append(out, model.ChatEvent{Type: model.EventError, Truncated: t.droppedTruncatedCall, Err: nonAccountAPIError(503, "queued", "upstream requested a queued retry before completing the turn")})
			return out
		} else {
			out = append(out, model.ChatEvent{Type: model.EventError, Truncated: t.droppedTruncatedCall, Err: model.NewAPIError(http.StatusBadGateway, "stream_incomplete", "upstream stream ended before the done event")})
			return out
		}
	}
	if t.ToolsRequired && len(t.calls) == 0 {
		out = append(out, model.ChatEvent{Type: model.EventError, Truncated: t.droppedTruncatedCall, Err: nonAccountAPIError(502, "tool_required", "model did not call a required tool")})
		return out
	}
	if t.ReasoningAsContent && len(t.calls) == 0 && !t.emittedContent && !t.contentFiltered && strings.TrimSpace(t.reasoning.Text) != "" {
		if t.ToolsExpected {
			out = append(out, model.ChatEvent{Type: model.EventError, Truncated: t.droppedTruncatedCall, Err: nonAccountAPIError(502, "reasoning_only", "model returned reasoning but no tool call")})
			return out
		}
		if t.reasoning.Text != "" {
			out = append(out, model.ChatEvent{Type: model.EventTextDelta, Text: t.reasoning.Text})
			t.visible = t.reasoning.Text
			t.emittedContent = true
		}
	}
	if (t.droppedTruncatedCall || t.invalidToolArguments) && len(t.calls) == 0 && !t.emittedContent && !t.contentFiltered {
		msg := "tool call output was truncated before completion"
		if !t.droppedTruncatedCall {
			msg = "model returned a tool call with invalid arguments"
		}
		out = append(out, model.ChatEvent{Type: model.EventError, Truncated: t.droppedTruncatedCall, Err: nonAccountAPIError(502, "tool_call_failed", msg)})
		return out
	}
	if t.bareCallAttempt && len(t.calls) == 0 && !t.emittedContent && !t.contentFiltered {
		out = append(out, model.ChatEvent{Type: model.EventError, Truncated: t.droppedTruncatedCall, Err: nonAccountAPIError(502, "unrecognized_tool_call", "model returned an unrecognized tool call")})
		return out
	}
	if t.ToolsExpected && len(t.calls) == 0 && !t.emittedContent && !t.reasoningEmitted && !t.contentFiltered {
		out = append(out, model.ChatEvent{Type: model.EventError, Truncated: t.droppedTruncatedCall, Err: nonAccountAPIError(502, "empty_response", "model returned neither text nor a tool call")})
		return out
	}
	out = append(out, model.ChatEvent{Type: model.EventFinish, FinishReason: t.computeFinishReason(), Truncated: t.droppedTruncatedCall})
	return out
}

func normalizeFinishReason(reason string) string {
	reason = strings.ToLower(strings.TrimSpace(reason))
	switch reason {
	case "max_tokens", "max_output_tokens", "model_output_truncated":
		return "length"
	case "stop", "length", "content_filter", "tool_calls":
		return reason
	default:
		return "stop"
	}
}

// MapUsage 把上游多种用量结构归一为 model.Usage（参考 ide_chat.py map_usage）。
func MapUsage(raw any) *model.Usage {
	usage, ok := raw.(map[string]any)
	if !ok || usage == nil {
		// V5 适配层会传 map[string]int，先转成 map[string]any 再解析。
		if typed, isInts := raw.(map[string]int); isInts && len(typed) > 0 {
			usage = make(map[string]any, len(typed))
			for key, value := range typed {
				usage[key] = value
			}
			ok = true
		}
	}
	if !ok || usage == nil {
		return nil
	}
	for i := 0; i < 3; i++ {
		var nested map[string]any
		for _, key := range []string{"usage", "token_usage", "tokenUsage", "metrics", "data"} {
			if v, ok := usage[key].(map[string]any); ok {
				nested = v
				break
			}
		}
		if nested == nil {
			break
		}
		usage = nested
	}
	prompt, okPrompt := firstInt(usage, "prompt_tokens", "input_tokens")
	completion, okCompletion := firstInt(usage, "completion_tokens", "output_tokens")
	if !okPrompt && !okCompletion {
		// 至少存在 total_tokens 也认。
		if _, okTotal := toInt(usage["total_tokens"]); !okTotal {
			return nil
		}
	}
	total, okTotal := toInt(usage["total_tokens"])
	if !okTotal || total == 0 {
		total = prompt + completion
	}
	out := &model.Usage{
		PromptTokens:     prompt,
		CompletionTokens: completion,
		TotalTokens:      total,
	}
	if n, ok := toInt(usage["reasoning_tokens"]); ok && n > 0 {
		out.ReasoningTokens = n
	}
	for _, key := range []string{"cache_creation_input_tokens", "cache_creation_tokens"} {
		if n, ok := toInt(usage[key]); ok && n > 0 {
			out.CacheCreationTokens = n
			break
		}
	}
	for _, key := range []string{
		"cache_read_input_tokens", "cache_read_tokens", "cache_read_token",
		"prompt_cache_hit_tokens", "cached_tokens",
	} {
		if n, ok := toInt(usage[key]); ok && n > 0 {
			out.CachedTokens = n
			break
		}
	}
	if out.CachedTokens == 0 {
		for _, holder := range []string{"prompt_tokens_details", "input_tokens_details"} {
			if nested, ok := usage[holder].(map[string]any); ok {
				if n, ok := toInt(nested["cached_tokens"]); ok && n > 0 {
					out.CachedTokens = n
					break
				}
			}
		}
	}
	return out
}

var (
	embeddedStatusRe = regexp.MustCompile(`(?i)error code[:\s]+(\d{3})`)
	requestCodes     = map[string]bool{"400": true, "4001": true, "4023": true, "1005": true, "413": true}
	busyCodes        = map[string]bool{"991210": true, "9090": true, "5200000": true, "5900002": true}
	requestMarkers   = []string{
		"param is invalid", "invalid param", "invalidparameter",
		"invalid_parameter", "invalid_request_error", "model is unknown",
		"config item is empty", "failed to select model", "model service is unavailable",
	}
)

// ErrorFromPayload 把上游 error 事件转成统一 APIError（分类参考 openai_routes.py）。
func ErrorFromPayload(data map[string]any) *model.APIError {
	code := codeString(data["code"])
	message := stringField(data, "message")
	if message == "" {
		switch errVal := data["error"].(type) {
		case string:
			message = errVal
		case map[string]any:
			message = stringField(errVal, "message")
		}
	}
	if message == "" {
		message = "upstream error"
	}
	if code != "" {
		message = fmt.Sprintf("%s (code %s)", message, code)
	}
	status := classifyUpstreamError(code, message)
	err := model.NewAPIError(status, code, message)
	fault := ErrorIsAccountFault(code, message)
	err.AccountFault = &fault
	return err
}

func classifyUpstreamError(code, message string) int {
	code = strings.TrimSpace(code)
	lowerMsg := strings.ToLower(message)
	if IsContextLengthExceeded(code, message) || IsMessageTooLong(code, message) {
		return 400
	}
	if IsModelServiceUnavailable(code, message) {
		return 503
	}
	switch code {
	case "401", "403":
		if n, err := strconv.Atoi(code); err == nil {
			return n
		}
	case "1001", "1002", "20403", "20324", "20101", "20315", "20125", "20126", "20401":
		return 401
	case "429", "4011":
		return 429
	}
	if requestCodes[code] {
		return 400
	}
	for _, marker := range requestMarkers {
		if strings.Contains(lowerMsg, marker) {
			return 400
		}
	}
	if m := embeddedStatusRe.FindStringSubmatch(lowerMsg); len(m) == 2 {
		if status, err := strconv.Atoi(m[1]); err == nil {
			if status >= http.StatusBadRequest && status < http.StatusInternalServerError && status != http.StatusUnauthorized && status != http.StatusForbidden && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests {
				return 400
			}
			if status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusTooManyRequests {
				return status
			}
		}
	}
	if busyCodes[code] {
		return 503
	}
	return 502
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func firstString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if v := stringField(m, key); v != "" {
			return v
		}
	}
	return ""
}

func stringSlice(v any) []string {
	list, ok := v.([]any)
	if !ok {
		if ss, ok := v.([]string); ok {
			return append([]string(nil), ss...)
		}
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func intField(m map[string]any, key string) int {
	if n, ok := toInt(m[key]); ok {
		return n
	}
	return 0
}

func firstInt(m map[string]any, keys ...string) (int, bool) {
	for _, key := range keys {
		if n, ok := toInt(m[key]); ok {
			return n, true
		}
	}
	return 0, false
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) {
			return 0, false
		}
		if n > float64(math.MaxInt) || n < float64(math.MinInt) {
			return 0, false
		}
		return int(n), true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i), true
		}
		f, err := n.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
			return 0, false
		}
		if f > float64(math.MaxInt) || f < float64(math.MinInt) {
			return 0, false
		}
		return int(f), true
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(n))
		return i, err == nil
	default:
		return 0, false
	}
}

func codeString(v any) string {
	switch c := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(c)
	case float64:
		if c == 0 {
			return ""
		}
		return strconv.FormatInt(int64(c), 10)
	case int:
		if c == 0 {
			return ""
		}
		return strconv.Itoa(c)
	case int64:
		if c == 0 {
			return ""
		}
		return strconv.FormatInt(c, 10)
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}
