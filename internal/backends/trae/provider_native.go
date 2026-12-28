package trae

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

func strValue(v any) string { return stringValue(v) }

func nativeAccountFault(err *model.APIError, fault bool) *model.APIError {
	err.AccountFault = boolPtr(fault)
	return err
}

func nativeErrorFault(data map[string]any, code, message string) bool {
	if v, ok := data["account_fault"].(bool); ok {
		return v
	}
	switch strings.TrimSpace(code) {
	case "tool_required", "reasoning_only", "tool_call_failed", "unrecognized_tool_call", "empty_response":
		return false
	}
	return upstream.ErrorIsAccountFault(code, message)
}

func modelKey(modelName string) string {
	key := strings.ToLower(strings.TrimSpace(modelName))
	for _, suffix := range []string{":1m", "-1m", "__max"} {
		if strings.HasSuffix(key, suffix) {
			return key[:len(key)-len(suffix)]
		}
	}
	return key
}

func promptRules(choice *model.ToolChoice, parallel *bool, entries []map[string]any) string {
	var rules []string
	if choice != nil && choice.Mode == "required" && len(entries) > 0 {
		rules = append(rules, "本轮必须调用至少一个可用工具，不要直接给出最终答案。")
	}
	if parallel != nil && !*parallel {
		rules = append(rules, "每轮只调用一个工具。")
	}
	if len(rules) == 0 {
		return ""
	}
	return "\n\n" + strings.Join(rules, "\n")
}

func imageMediaType(url string) string {
	if mime, _, ok := upstream.ParseDataURL(url); ok {
		return mime
	}
	if strings.HasPrefix(url, "data:") {
		if header, _, ok := strings.Cut(url[5:], ","); ok {
			if mime := strings.ToLower(strings.TrimSpace(strings.Split(header, ";")[0])); mime != "" {
				return mime
			}
		}
	}
	return "image/png"
}

func uploadWithCtx(ctx context.Context, p *Provider, accountID, token, userID string, device account.DeviceProfile, dataURL string) string {
	attempts := 1
	if p.cfg != nil && p.cfg.NativeRetries > 0 {
		attempts += p.cfg.NativeRetries
	}
	for attempt := 0; attempt < attempts; attempt++ {
		id := upstream.UploadImage(ctx, p.endpoints, token, userID, device, dataURL, upstream.UploadOptions{AccountID: accountID, Client: p.client})
		if id != "" {
			return id
		}
		if attempt+1 < attempts {
			delay := time.Duration(500*(attempt+1)) * time.Millisecond
			if delay > 2*time.Second {
				delay = 2 * time.Second
			}
			select {
			case <-ctx.Done():
				return ""
			case <-time.After(delay):
			}
		}
	}
	return ""
}

// imageHistoryKey 对齐 Python _image_scope：隐式会话按客户端 IP 隔离历史图片，
// 显式会话 id 不掺 IP，避免 IP 变化导致图片引用丢失。
func imageHistoryKey(req *model.ChatRequest, convKey string) string {
	if req == nil || convKey == "" {
		return convKey
	}
	if req.ConversationFamily == "explicit:"+convKey || req.ClientIP == "" {
		return convKey
	}
	sum := sha256.Sum256([]byte("trae-mouth-image-v1\x1f" + convKey + "\x1f" + req.ClientIP))
	return hex.EncodeToString(sum[:])
}

func (p *Provider) historyImageRefs(ctx context.Context, key string) []upstream.ImageRef {
	if p == nil || p.imageHistory == nil {
		return nil
	}
	ttl := int64(0)
	if p.cfg != nil {
		ttl = int64(p.cfg.ImageHistoryTTL)
	}
	refs, _ := p.imageHistory.List(ctx, key, ttl)
	return refs
}

func computeNativeHistoryLimit(prompt string, resolved *upstream.ResolvedModel, cfgRatio float64, cfgChars int, conversationKey string) int {
	return computeNativeHistoryLimitForSize(utf8.RuneCountInString(prompt), len(prompt), resolved, cfgRatio, cfgChars, conversationKey)
}

func computeNativeHistoryLimitForSize(chars, bytesLen int, resolved *upstream.ResolvedModel, cfgRatio float64, cfgChars int, conversationKey string) int {
	if cfgRatio <= 0 && cfgChars <= 0 {
		return 0
	}
	budget := chars
	if cfgRatio > 0 && resolved != nil && resolved.Entry != nil {
		inputLimit := promptTokenLimit(resolved.Entry)
		tokenBudget := int(float64(inputLimit) * cfgRatio)
		ratioValue, source := upstream.TextHistoryRatioFor(conversationKey)
		charsPerToken := ratioValue
		if source != "measured" {
			estimated := estimateTokensForSize(bytesLen, chars)
			if estimated > 0 {
				charsPerToken = float64(chars) / float64(estimated)
			} else {
				charsPerToken = 4.0
			}
			if charsPerToken > 3.0 {
				charsPerToken = 3.0
			}
		}
		budget = int(float64(tokenBudget) * charsPerToken)
	}
	if cfgChars > 0 && (budget <= 0 || cfgChars < budget) {
		budget = cfgChars
	}
	if budget <= 0 || budget >= chars {
		return 0
	}
	if budget < 4096 {
		budget = 4096
	}
	return budget
}

func uploadNativeImages(ctx context.Context, p *Provider, accountID, token, userID string, device account.DeviceProfile, urls []string) []string {
	// 保持与 urls 一一对应的位置：上传失败的位置保留空串占位。
	ids := make([]string, 0, len(urls))
	for _, url := range urls {
		id := uploadWithCtx(ctx, p, accountID, token, userID, device, url)
		ids = append(ids, id)
	}
	return ids
}

func hasUploadedImage(ids []string) bool {
	for _, id := range ids {
		if id != "" {
			return true
		}
	}
	return false
}

// prepareNativeImages 上传当前用户图片和工具结果图片，返回 image_ids、上传对、重放消息。
func (p *Provider) prepareNativeImages(ctx context.Context, req *model.ChatRequest, resolved *upstream.ResolvedModel, accountID, token, userID string, device account.DeviceProfile, imageKey string, carryMessages []model.Message) ([]string, [][2]string, []model.Message, error) {
	messages := req.Messages
	if carryMessages != nil {
		messages = carryMessages
	}
	_, imageContent := upstream.LastUserImage(messages)
	var urls []string
	for _, part := range imageContent {
		if part.Type == "image_url" || part.Type == "input_image" || part.Type == "image" {
			url := part.ImageURL
			if url == "" && part.Data != "" {
				mime := part.MimeType
				if mime == "" {
					mime = "image/png"
				}
				url = part.Data
				if !strings.HasPrefix(url, "data:") {
					url = "data:" + mime + ";base64," + url
				}
			}
			if url != "" && !slices.Contains(urls, url) {
				urls = append(urls, url)
			}
		}
	}
	uploaded := uploadNativeImages(ctx, p, accountID, token, userID, device, urls)
	if len(urls) > 0 && !hasUploadedImage(uploaded) {
		return nil, nil, nil, &upstream.NativeUnavailable{Message: "image upload failed"}
	}
	imageIDs := append([]string{}, uploaded...)
	var pairs [][2]string
	for i, url := range urls {
		if i < len(uploaded) && uploaded[i] != "" {
			pairs = append(pairs, [2]string{uploaded[i], imageMediaType(url)})
		}
	}
	toolURLs := upstream.ToolImageURLs(messages)
	if len(toolURLs) > 0 {
		uploadedTools := uploadNativeImages(ctx, p, accountID, token, userID, device, toolURLs)
		toolUploads := map[string]string{}
		for i, url := range toolURLs {
			id := ""
			if i < len(uploadedTools) {
				id = uploadedTools[i]
			}
			toolUploads[url] = id
			if id != "" {
				imageIDs = append(imageIDs, id)
			}
		}
		messages = upstream.MarkToolImages(messages, toolUploads)
	}
	if len(pairs) > 0 && p.imageHistory != nil && imageKey != "" {
		_, _ = p.imageHistory.Append(ctx, imageKey, pairs)
	}
	_ = resolved
	return imageIDs, pairs, messages, nil
}

func estimateTokens(text string) int {
	if text == "" {
		return 0
	}
	return estimateTokensForSize(len(text), utf8.RuneCountInString(text))
}

func estimateTokensForSize(bytesLen, chars int) int {
	if chars <= 0 {
		return 0
	}
	cjk := (bytesLen - chars) / 2
	if cjk > chars {
		cjk = chars
	}
	if cjk < 0 {
		cjk = 0
	}
	other := chars - cjk
	return int(float64(cjk)/1.8+float64(other)/4.3) + 1
}

func (p *Provider) persistNativeSession(ctx context.Context, convKey, convID, taskID, agentRunID, accountID string, requestSeq int, pending []map[string]any, protocol, contextID, userMessageID string, historyIDs []string, histories []map[string]any, autoResults []map[string]any, afterCompaction bool, family, modelKeyStr string) bool {
	if p == nil || p.nativeSessions == nil {
		return false
	}
	keep := (protocol == "v5" && contextID != "" && len(historyIDs) > 0) ||
		(len(pending) > 0 && (taskID != "" || protocol == "v5" || contextID != ""))
	if !keep {
		_ = p.nativeSessions.Clear(ctx, convKey, convID)
		return false
	}
	_ = p.nativeSessions.Save(ctx, &upstream.NativeSession{
		ConversationKey: convKey, ConversationID: convID, TaskID: taskID, AgentRunID: agentRunID,
		AccountID: accountID, RequestSeq: requestSeq, Pending: pending, Protocol: protocol,
		ContextID: contextID, UserMessageID: userMessageID, HistoryIDs: historyIDs,
		Histories: histories, AutoResults: autoResults, AfterCompaction: afterCompaction,
		Family: family, Model: modelKeyStr,
	})
	return true
}

func (p *Provider) clearNativeSessions(ctx context.Context, convKey, accountID, protocol string) {
	if p == nil || p.nativeSessions == nil {
		return
	}
	list, err := p.nativeSessions.ListMeta(ctx, convKey)
	if err != nil {
		return
	}
	for _, item := range list {
		if item == nil || (accountID != "" && item.AccountID != accountID) || (protocol != "" && item.Protocol != protocol) {
			continue
		}
		_ = p.nativeSessions.Clear(ctx, convKey, item.ConversationID)
	}
}

func toolResultFailedMessage(msg model.Message) bool {
	text := strings.TrimSpace(upstreamTextOfMessage(msg))
	if strings.HasPrefix(text, "{") {
		var payload map[string]any
		if json.Unmarshal([]byte(text), &payload) == nil {
			if v, ok := payload["is_error"].(bool); ok && v {
				return true
			}
			if v, ok := payload["success"].(bool); ok && !v {
				return true
			}
		}
	}
	lower := strings.ToLower(text)
	return strings.HasPrefix(lower, "error") || strings.HasPrefix(lower, "failed")
}

func upstreamTextOfMessage(msg model.Message) string {
	var parts []string
	for _, part := range msg.Content {
		if part.Type == "text" || part.Type == "input_text" || part.Type == "" {
			parts = append(parts, part.Text)
		}
	}
	return strings.Join(parts, "")
}
