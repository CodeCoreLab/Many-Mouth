package trae

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// --- V5 ---

func (p *Provider) v5AutoTool(ctx context.Context, convKey string, item map[string]any, arguments string) map[string]any {
	if strValue(item["name"]) != upstream.ViewImageName {
		return nil
	}
	callID := strValue(item["id"])
	v5Name := strValue(item["v5_name"])
	if v5Name == "" {
		v5Name = upstream.V5DeferTool
	}
	index := 0
	var args map[string]any
	if json.Unmarshal([]byte(arguments), &args) == nil && args != nil {
		index = intValue(args["index"])
	}
	ref := p.imageHistory.Get(ctx, convKey, index)
	if ref != nil {
		result := upstream.V5ToolResultEntry(callID, v5Name, fmt.Sprintf("已查看历史图片 #%d", index), false)
		result["images"] = []map[string]any{{"url": ref.ImageID, "media_type": ref.MediaType}}
		return result
	}
	return upstream.V5ToolResultEntry(callID, v5Name, fmt.Sprintf("没有找到历史图片 #%d", index), true)
}

// openNativeV5Chat 打开 V5 原生通道；不可用返回 false 由调用方回退 V3/文本。
func (p *Provider) openNativeV5Chat(ctx context.Context, req *model.ChatRequest, acct *model.AccountRef, token string, device account.DeviceProfile, resolved *upstream.ResolvedModel, fullFallback func() (model.ChatStream, error)) (model.ChatStream, bool) {
	busyDelays := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
	transientDelays := []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}
	rebuilt := false
	rebuild := false
	var latestTurn *upstream.NativeTurn
	var stream model.ChatStream
	var promptChars int
	for {
		var turn *upstream.NativeTurn
		kind := ""
		var ok bool
		stream, ok = p.openNativeV5ChatWith(ctx, req, acct, token, device, resolved, nil, rebuild, "", 0, &turn, &kind, &promptChars)
		if ok {
			latestTurn = turn
			break
		}
		switch kind {
		case "busy":
			if len(busyDelays) > 0 {
				delay := busyDelays[0]
				busyDelays = busyDelays[1:]
				if !sleepCtx(ctx, delay) {
					return nil, false
				}
				continue
			}
		case "transient":
			if len(transientDelays) > 0 {
				delay := transientDelays[0]
				transientDelays = transientDelays[1:]
				if !sleepCtx(ctx, delay) {
					return nil, false
				}
				continue
			}
		case "rebuild":
			if !rebuilt {
				rebuilt = true
				convKey := req.ConversationID
				if convKey == "" {
					convKey = req.RequestID
				}
				if convKey != "" {
					p.clearNativeSessions(ctx, convKey, acct.ID, "v5")
				}
				rebuild = true
				continue
			}
		}
		return nil, false
	}
	if _, isRaw := stream.(*upstream.RawChatStream); isRaw {
		return stream, true
	}
	if _, already := stream.(*nativeRewriteStream); already {
		return stream, true
	}
	clearSessions := func() {
		convKey := req.ConversationID
		if convKey == "" {
			convKey = req.RequestID
		}
		if convKey != "" {
			p.clearNativeSessions(ctx, convKey, acct.ID, "v5")
		}
	}
	openWithCap := func(capRunes int) (model.ChatStream, bool) {
		// 重建前清掉本地旧会话，避免再次 resume 到已超限的上下文。
		clearSessions()
		var nextTurn *upstream.NativeTurn
		var nextChars int
		next, ok := p.openNativeV5ChatWith(ctx, req, acct, token, device, resolved, fullFallback, true, "", capRunes, &nextTurn, nil, &nextChars)
		if ok {
			promptChars = nextChars
			if nextTurn != nil {
				latestTurn = nextTurn
			}
		}
		return next, ok
	}
	rw := &nativeRewriteStream{
		inner: newV5RecoverStream(stream, ctx, p, req, acct, token, device, resolved, fullFallback), max: maxNativeRewriteAttempts,
		beforeReopen: func() {
			if p.billing != nil && latestTurn != nil {
				if sid := latestTurn.UsageID(); sid != "" {
					p.billing.Drop(sid, req.RequestID)
				}
			}
		},
		reopen: func(attempt int) (model.ChatStream, bool) {
			note := ""
			if latestTurn != nil {
				note = upstream.V5RetryRule(latestTurn.RejectedToolNames)
			}
			var nextTurn *upstream.NativeTurn
			next, ok := p.openNativeV5ChatWith(ctx, req, acct, token, device, resolved, fullFallback, true, note, 0, &nextTurn, nil, nil)
			if ok && nextTurn != nil {
				latestTurn = nextTurn
			}
			return next, ok
		},
	}
	return &v5TooLongRetryStream{
		inner: rw, maxAttempts: 3,
		promptChars:  func() int { return promptChars },
		reopen:       openWithCap,
		clearSession: clearSessions,
	}, true
}

// v5TooLongRetryStream 在尚未输出可见内容前遇到 4044（单条消息文字过长）
// 或 4026/context_length_exceeded（上下文超长）时，按缩小后的 prompt 预算
// 重建上下文并重试；无法重试时清掉本地旧会话，避免下次继续 resume 到坏上下文。
type v5TooLongRetryStream struct {
	inner          model.ChatStream
	maxPromptRunes int
	attempts       int
	maxAttempts    int
	emitted        bool
	promptChars    func() int
	reopen         func(capRunes int) (model.ChatStream, bool)
	clearSession   func()
}

func (s *v5TooLongRetryStream) clear() {
	if s.clearSession != nil {
		s.clearSession()
	}
}

func (s *v5TooLongRetryStream) Next(ctx context.Context) (model.ChatEvent, error) {
	for {
		ev, err := s.inner.Next(ctx)
		if err != nil {
			return ev, err
		}
		if ev.Type == model.EventError && ev.Err != nil {
			tooLong := upstream.IsMessageTooLong(ev.Err.Code, ev.Err.Message)
			contextLong := upstream.IsContextLengthExceeded(ev.Err.Code, ev.Err.Message)
			if tooLong || contextLong {
				if !s.emitted && s.attempts < s.maxAttempts {
					_ = s.inner.Close()
					base := s.maxPromptRunes
					if base <= 0 {
						base = s.promptChars()
					}
					nextCap := 0
					if contextLong {
						if base > 0 {
							nextCap = base / 2
							if nextCap < 4096 {
								nextCap = 4096
							}
						}
					} else {
						if base > 0 {
							nextCap = base / 4
						}
						if nextCap < 4096 {
							s.clear()
							return ev, nil
						}
					}
					// 重建前清掉本地旧会话，避免再次 resume 到已超限的上下文。
					s.clear()
					next, ok := s.reopen(nextCap)
					if !ok || next == nil {
						s.clear()
						return ev, nil
					}
					s.inner = next
					s.maxPromptRunes = nextCap
					s.attempts++
					s.emitted = false
					continue
				}
				s.clear()
				return ev, nil
			}
		}
		if v5StreamVisibleEvent(ev) {
			s.emitted = true
		}
		return ev, nil
	}
}

func (s *v5TooLongRetryStream) Close() error { return s.inner.Close() }

func (s *v5TooLongRetryStream) UsageSessionID() string {
	if p, ok := s.inner.(interface{ UsageSessionID() string }); ok {
		return p.UsageSessionID()
	}
	return ""
}

func (s *v5TooLongRetryStream) ChannelHint() string {
	if p, ok := s.inner.(interface{ ChannelHint() string }); ok {
		return p.ChannelHint()
	}
	return ""
}

func (s *v5TooLongRetryStream) AfterCompaction() bool {
	if p, ok := s.inner.(interface{ AfterCompaction() bool }); ok {
		return p.AfterCompaction()
	}
	return false
}

func sleepCtx(ctx context.Context, delay time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(delay):
		return true
	}
}

func (p *Provider) openNativeV5ChatWith(ctx context.Context, req *model.ChatRequest, acct *model.AccountRef, token string, device account.DeviceProfile, resolved *upstream.ResolvedModel, fullFallback func() (model.ChatStream, error), rebuild bool, retryNote string, maxPromptRunes int, outTurn **upstream.NativeTurn, outKind *string, outPromptChars *int) (model.ChatStream, bool) {
	_ = fullFallback
	if p == nil || p.nativeSessions == nil || p.cfg == nil || !p.cfg.NativeV5 {
		return nil, false
	}
	choice := req.ToolChoice
	hasToolResult := false
	for _, msg := range req.Messages {
		if msg.Role == model.RoleTool {
			hasToolResult = true
			break
		}
	}
	if hasToolResult {
		choice = nil
	}
	convKey := req.ConversationID
	if convKey == "" {
		convKey = req.RequestID
	}
	if convKey == "" {
		convKey = "native-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	modelKeyStr := modelKey(req.Model)
	imageKey := imageHistoryKey(req, convKey)
	historyRefs := p.historyImageRefs(ctx, imageKey)
	hasAnyImages := len(historyRefs) > 0 || len(upstream.ToolImageURLs(req.Messages)) > 0 || messagesHaveImages(req.Messages)
	entries, backMap := upstream.NativeToolsForRequest(req.Tools, choice, true, hasAnyImages)
	// 文本通道冻结后纯文本请求也走 V5；没有工具定义时 entries 为空是正常情况，
	// 只有请求带工具却筛不出任何条目时才视为不可用。
	if len(entries) == 0 && len(req.Tools) > 0 {
		return nil, false
	}
	var sessions []*upstream.NativeSession
	if list, err := p.nativeSessions.ListMeta(ctx, convKey); err == nil {
		for _, item := range list {
			if item == nil || item.Protocol != "v5" {
				continue
			}
			if item.Model != "" && item.Model != modelKeyStr {
				continue
			}
			if !upstream.StateIsFresh(item, int64(p.cfg.NativeHistoryTTL)) {
				continue
			}
			sessions = append(sessions, item)
		}
	}
	var session *upstream.NativeSession
	var matched []map[string]any
	var contents map[string]string
	for _, candidate := range sessions {
		hit, hitContents := upstream.PendingForMessages(candidate, req.Messages)
		if len(hit) > len(matched) {
			session, matched, contents = candidate, hit, hitContents
		}
	}
	if session == nil && len(sessions) > 0 {
		session = sessions[0]
	}
	if session != nil {
		_ = p.nativeSessions.EnsureHistories(ctx, session)
		if len(matched) == 0 && !v5HistoryMatchesPayload(session, req.Messages) {
			for _, candidate := range sessions {
				if candidate == session || candidate.AccountID != acct.ID || candidate.ContextID == "" || len(candidate.HistoryIDs) == 0 {
					continue
				}
				_ = p.nativeSessions.EnsureHistories(ctx, candidate)
				if v5HistoryMatchesPayload(candidate, req.Messages) {
					session = candidate
					break
				}
			}
		}
	}
	var followupTail []model.Message
	replayReason := ""
	if session != nil && len(session.Pending) > 0 && upstream.HasFollowupInstruction(session, req.Messages) {
		if !rebuild && len(matched) == len(session.Pending) && session.AccountID == acct.ID && session.ContextID != "" && len(session.HistoryIDs) > 0 && p.cfg.NativeV5FollowupContinue {
			followupTail = upstream.FollowupUserMessages(session, req.Messages)
			if len(upstream.CollectImageURLs(followupTail)) > 0 {
				followupTail = nil
			}
		}
		if len(followupTail) == 0 {
			replayReason = "followup_instruction"
			_ = p.nativeSessions.Clear(ctx, convKey, session.ConversationID)
			session, matched, contents = nil, nil, nil
		}
	}
	if session != nil && len(matched) > 0 && upstream.BuiltinSubagentPending(session.Pending) {
		replayReason = "builtin_subagent"
		_ = p.nativeSessions.Clear(ctx, convKey, session.ConversationID)
		session, matched, contents = nil, nil, nil
	}
	retries := 0
	if p.cfg.NativeRetries > 0 {
		retries = p.cfg.NativeRetries
	}
	skip := upstream.V5SkipCompaction(p.cfg)
	var turn *upstream.NativeTurn
	var body map[string]any
	var carrySource *upstream.NativeSession
	isContinuation := session != nil && len(matched) > 0 && session.AccountID == acct.ID
	resume := false
	historyPromptChars := 0
	if isContinuation {
		v5Turn := &upstream.NativeTurn{
			ConversationID: session.ConversationID, SessionID: session.ConversationID,
			AgentRunID: session.AgentRunID, RequestSeq: 1, Protocol: "v5",
			ContextID: session.ContextID, UserMessageID: session.UserMessageID,
			HistoryIDs: append([]string(nil), session.HistoryIDs...), Histories: append([]map[string]any(nil), session.Histories...),
			AfterCompaction: session.AfterCompaction,
		}
		results := make([]map[string]any, 0, len(matched)+len(session.AutoResults))
		results = append(results, session.AutoResults...)
		for _, item := range matched {
			callID := strValue(item["id"])
			v5Name := strValue(item["v5_name"])
			if v5Name == "" {
				v5Name = upstream.V5DeferTool
			}
			result := upstream.V5ToolResultEntry(callID, v5Name, contents[callID], false)
			var imageParts []model.ContentPart
			for _, msg := range req.Messages {
				if msg.Role == model.RoleTool && msg.ToolCallID == callID {
					imageParts = append(imageParts, msg.Content...)
				}
			}
			urls := upstream.CollectImageURLs([]model.Message{{Role: model.RoleUser, Content: imageParts}})
			var imgs []map[string]any
			for _, url := range urls {
				if id := uploadWithCtx(ctx, p, acct.ID, token, acct.UserID, device, url); id != "" {
					imgs = append(imgs, map[string]any{"url": id, "media_type": imageMediaType(url)})
				}
			}
			if len(imgs) > 0 {
				result["images"] = imgs
			}
			results = append(results, result)
		}
		body = upstream.V5BuildContinueBody(v5Turn, results, nil, skip || session.AfterCompaction)
		if len(followupTail) > 0 {
			lastIdx, _ := upstream.LastUserImage(followupTail)
			followupPrompt := upstream.RenderMessages(followupTail, 0, historyRefs, lastIdx)
			if strings.TrimSpace(followupPrompt) != "" {
				if input, ok := body["input"].(map[string]any); ok {
					input["user_message"] = map[string]any{"messages": upstream.V5TextMessages(followupPrompt)}
				}
			}
		}
		turn = v5Turn
	} else {
		if session != nil && session.AccountID == acct.ID && session.ContextID != "" && len(session.HistoryIDs) > 0 && v5HistoryMatchesPayload(session, req.Messages) {
			resume = true
		}
		if resume {
			lastAssistant := -1
			for i, msg := range req.Messages {
				if msg.Role == model.RoleAssistant {
					lastAssistant = i
				}
			}
			var tail []model.Message
			for _, msg := range req.Messages[lastAssistant+1:] {
				if msg.Role == model.RoleUser {
					tail = append(tail, msg)
				}
			}
			if len(tail) == 0 {
				for i := len(req.Messages) - 1; i >= 0; i-- {
					if req.Messages[i].Role == model.RoleUser {
						tail = []model.Message{req.Messages[i]}
						break
					}
				}
			}
			attachedIdx, _ := upstream.LastUserImage(tail)
			resumePrompt := upstream.RenderMessages(tail, 0, historyRefs, attachedIdx)
			var urls []string
			if _, imageContent := upstream.LastUserImage(req.Messages); len(imageContent) > 0 {
				urls = upstream.CollectImageURLs([]model.Message{{Role: model.RoleUser, Content: imageContent}})
			}
			urls = uniqueStrings(urls)
			uploaded := uploadNativeImages(ctx, p, acct.ID, token, acct.UserID, device, urls)
			if len(urls) > 0 && !hasUploadedImage(uploaded) {
				return nil, false
			}
			var imageIDs []string
			var pairs [][2]string
			for i, url := range urls {
				if i < len(uploaded) && uploaded[i] != "" {
					imageIDs = append(imageIDs, uploaded[i])
					pairs = append(pairs, [2]string{uploaded[i], imageMediaType(url)})
				}
			}
			agentRunID := session.AgentRunID
			if agentRunID == "" {
				agentRunID = "r_" + randomHex(8)
			}
			turn = &upstream.NativeTurn{
				ConversationID: session.ConversationID, SessionID: session.ConversationID, TaskID: session.TaskID,
				AgentRunID: agentRunID, RequestSeq: 1, Protocol: "v5", ContextID: session.ContextID,
				UserMessageID: "m_" + randomHex(8), HistoryIDs: append([]string(nil), session.HistoryIDs...),
				Histories: append([]map[string]any(nil), session.Histories...), AfterCompaction: session.AfterCompaction,
			}
			if rules := promptRules(choice, req.ParallelToolCalls, entries); rules != "" {
				resumePrompt += rules
			}
			body = upstream.V5BuildResumeBody(turn, resumePrompt, entries, upstream.V5BodyOptions{
				Effort: req.ReasoningEffort, ImageIDs: imageIDs, Histories: session.Histories,
				AfterCompaction: skip || session.AfterCompaction,
			})
			if len(pairs) > 0 && p.imageHistory != nil {
				_, _ = p.imageHistory.Append(ctx, imageKey, pairs)
			}
		} else {
			var carryTail []model.Message
			if !rebuild && replayReason != "builtin_subagent" {
				var sources []*upstream.NativeSession
				seen := map[string]bool{}
				for _, item := range sessions {
					if item.AccountID != acct.ID {
						continue
					}
					key := item.ConversationKey + "\x00" + item.ConversationID
					if !seen[key] {
						seen[key] = true
						sources = append(sources, item)
					}
				}
				familyKey := strings.TrimSpace(req.ConversationFamily)
				if familyKey == "" {
					familyKey = convKey
				}
				if siblings, listErr := p.nativeSessions.ListFamilyMeta(ctx, familyKey); listErr == nil {
					for _, item := range siblings {
						if item == nil || item.Protocol != "v5" || item.AccountID != acct.ID || !upstream.StateIsFresh(item, int64(p.cfg.NativeHistoryTTL)) {
							continue
						}
						key := item.ConversationKey + "\x00" + item.ConversationID
						if !seen[key] {
							seen[key] = true
							sources = append(sources, item)
						}
					}
				}
				loadHistories := func(item *upstream.NativeSession) {
					_ = p.nativeSessions.EnsureHistories(ctx, item)
				}
				carrySource, carryTail = v5CarryPlan(acct.ID, sources, req.Messages, loadHistories)
				if carrySource != nil && len(carryTail) == 0 {
					carrySource, carryTail = nil, nil
				}
			}
			replayMessages := req.Messages
			if carrySource != nil {
				replayMessages = carryTail
			}
			imageIDs, pairs, replayPrepared, err := p.prepareNativeImages(ctx, req, resolved, acct.ID, token, acct.UserID, device, imageKey, replayMessages)
			if err != nil {
				return nil, false
			}
			replayMessages = replayPrepared
			attachedIdx, _ := upstream.LastUserImage(replayMessages)
			var refs []upstream.ImageRef
			if carrySource == nil {
				refs = historyRefs
			}
			blocks := upstream.RenderMessageBlocks(replayMessages, refs, attachedIdx)
			limit := 0
			if carrySource == nil {
				promptChars, promptBytes := upstream.NativeBlocksMetrics(blocks)
				limit = computeNativeHistoryLimitForSize(promptChars, promptBytes, resolved, p.cfg.NativeHistoryRatio, p.cfg.NativeHistoryChars, convKey)
			}
			if maxPromptRunes > 0 && (limit == 0 || maxPromptRunes < limit) {
				limit = maxPromptRunes
			}
			prompt := upstream.JoinNativeBlocks(blocks, limit)
			if rules := promptRules(choice, req.ParallelToolCalls, entries); rules != "" {
				prompt += rules
			}
			if carrySource != nil {
				prompt = upstream.V5PromptWithRules(prompt, entries, upstream.V5ResumeToolRule)
			} else {
				prompt = upstream.V5PromptWithRules(prompt, entries, upstream.V5ToolProtocolRule)
				if rebuild && retryNote != "" {
					prompt += retryNote
				}
			}
			if outPromptChars != nil {
				*outPromptChars = utf8.RuneCountInString(prompt)
			}
			promptTokens := estimateTokens(prompt)
			if !rebuild && carrySource == nil {
				historyPromptChars = utf8.RuneCountInString(prompt)
			}
			inputLimit := 1_000_000
			if resolved != nil {
				inputLimit = promptTokenLimit(resolved.Entry)
			}
			v5Limit := upstream.V5MaxPromptTokens
			maxPrompt := inputLimit - 8000
			if maxPrompt < 0 {
				maxPrompt = 0
			}
			if maxPrompt < v5Limit {
				v5Limit = maxPrompt
			}
			if promptTokens > v5Limit {
				// 本地已判定超长：直接返回 400 请求错误，不回退 V3/文本、不请求上游。
				apiErr := model.NewAPIError(http.StatusBadRequest, "context_length_exceeded",
					fmt.Sprintf("prompt too long: estimated %d tokens exceeds limit %d; please compact or start a new conversation", promptTokens, v5Limit))
				return &firstErrorStream{err: nativeAccountFault(apiErr, false)}, true
			}
			convID := randomHex(12)
			turn = &upstream.NativeTurn{
				ConversationID: convID, SessionID: convID, AgentRunID: "r_" + randomHex(8),
				RequestSeq: 1, Protocol: "v5", UserMessageID: "m_" + randomHex(8),
			}
			var carriedIDs []string
			var carried []map[string]any
			if carrySource != nil {
				carriedIDs = append([]string(nil), carrySource.HistoryIDs...)
				carried = append([]map[string]any(nil), carrySource.Histories...)
			}
			body = upstream.V5BuildNewBody(resolved, entries, prompt, turn, upstream.V5BodyOptions{
				Effort: req.ReasoningEffort, ImageIDs: imageIDs, HistoryIDList: carriedIDs, Histories: carried,
				AfterCompaction: skip,
			})
			if len(pairs) > 0 && p.imageHistory != nil {
				_, _ = p.imageHistory.Append(ctx, imageKey, pairs)
			}
		}
	}
	streamRetries := retries
	if isContinuation {
		streamRetries = 0
	}
	internalTools := map[string]bool{upstream.ViewImageName: true}
	origContextID := turn.ContextID
	origHistLen := len(turn.HistoryIDs)
	streamCtx, cancel := context.WithCancel(ctx)
	streamCtx = upstream.WithNativeRequestID(streamCtx, req.RequestID)
	s := &nativeChatStream{out: make(chan model.ChatEvent, 32), cancel: cancel, ctx: streamCtx, channel: "v5", usageID: turn.UsageID(), afterComp: turn.AfterCompaction}
	toolsExpected := len(req.Tools) > 0 && (choice == nil || choice.Mode != "none")
	tr := &upstream.Translator{
		Tools: req.Tools, ToolsExpected: toolsExpected, ToolSchemas: upstream.ToolSchemaMap(req.Tools),
		ToolsRequired:      toolsExpected && choice != nil && choice.Mode == "required",
		ReasoningAsContent: p.cfg.ReasoningAsContent, StrictToolArgs: p.cfg.StrictToolArgs,
		StreamToolArgs: true,
	}
	go func() {
		defer close(s.out)
		defer cancel()
		if p.billing != nil {
			p.billing.Before(streamCtx, turn.UsageID(), token, req.RequestID, acct.ID, modelKeyStr)
		}
		usageSeen := false
		streamCompacted := false
		billingDone := false
		var billingPrompt, billingReported, billingCompletion, billingCached int
		var billingWeight float64
		if p.billing != nil {
			defer func() {
				if !billingDone {
					p.billing.Drop(turn.UsageID(), req.RequestID)
				}
			}()
		}
		events := upstream.V5AdaptFull(streamCtx, p.client, p.cfg, p.endpoints, token, acct.UserID, device, turn, body, backMap, streamRetries, upstream.V5AdaptOptions{
			AutoTool: func(item map[string]any, arguments string) map[string]any {
				return p.v5AutoTool(streamCtx, imageKey, item, arguments)
			},
			InternalTools: internalTools,
		})
		var finalEvents []model.ChatEvent
		hadError := false
		serverActivity := false
		errorPath := false
		for raw := range events {
			name, _ := raw["event"].(string)
			data, _ := raw["data"].(map[string]any)
			if name == "token_usage" && data != nil {
				if c, ok := data["upstream_compaction"].(bool); ok && c {
					streamCompacted = true
				}
			}
			if name == "error" {
				errorPath = true
				hadError = true
				if fallback, _ := data["fallback"].(bool); fallback {
					if deterministic, _ := data["deterministic"].(bool); deterministic {
						p.noteNativeUnsupported(acct.ID, req.Model)
					}
					code := strValue(data["code"])
					message := strValue(data["message"])
					finalEvents = append(finalEvents, model.ChatEvent{Type: model.EventError, Err: nativeAccountFault(&model.APIError{Status: http.StatusBadGateway, Code: "native_fallback", Message: message + code}, false)})
				} else {
					finalEvents = append(finalEvents, model.ChatEvent{Type: model.EventError, Err: nativeV5ErrorAPIError(data)})
				}
				// 等适配器完全退出，确保 turn 状态不再并发写入，再做收尾。
				for range events {
				}
				break
			}
			serverActivity = true
			for _, outEv := range tr.FeedEvent(name, data) {
				if streamCompacted && outEv.Usage != nil {
					outEv.ContextCompacted = true
				}
				if outEv.Type == model.EventUsage && outEv.Usage != nil && !usageSeen {
					usageSeen = true
					if historyPromptChars > 0 && outEv.Usage.PromptTokens > 0 {
						upstream.RememberTextHistoryRatio(convKey, historyPromptChars, outEv.Usage.PromptTokens)
					}
					if p.billing != nil {
						billingPrompt = turn.BilledPromptTokens
						billingReported = outEv.Usage.PromptTokens
						billingWeight = nativeBillingWeight(p.db, turn.BilledPromptTokens, turn.BilledCachedTokens, turn.BilledCompletionTokens)
						billingCompletion = turn.BilledCompletionTokens
						billingCached = turn.BilledCachedTokens
					}
				}
				if outEv.Type == model.EventFinish || outEv.Type == model.EventError {
					if outEv.Type == model.EventError {
						hadError = true
					}
					finalEvents = append(finalEvents, outEv)
					continue
				}
				s.emit(outEv)
			}
		}
		if !errorPath && !tr.IsFinalized() {
			for _, outEv := range tr.Finalize() {
				if outEv.Type == model.EventError {
					hadError = true
				}
				finalEvents = append(finalEvents, outEv)
			}
		}
		if p.billing != nil {
			if !usageSeen || hadError {
				p.billing.Drop(turn.UsageID(), req.RequestID)
			} else {
				billingDone = true
				afterCtx, afterCancel := context.WithTimeout(context.Background(), 3*time.Second)
				p.billing.After(afterCtx, turn.UsageID(), req.RequestID, billingPrompt, billingReported, billingWeight, billingCompletion, billingCached)
				afterCancel()
			}
		}
		s.setMeta(turn.UsageID(), turn.AfterCompaction)
		// 本轮确实在服务端启动过才发 stop；HTTP 层直接拒绝时不动旧的健康上下文。
		turnStarted := serverActivity || (turn.ContextID != "" && turn.ContextID != origContextID) || len(turn.HistoryIDs) > origHistLen
		stopSent := !turn.Completed && turnStarted && stopV5OnIncomplete(p, token, acct.UserID, device, turn)
		// 只保存自然完整结束的轮次；未完成/取消/出错轮次不覆盖好会话，已 stop 或半截上下文直接剔除。
		canSave := turn.Completed && !hadError && !stopSent && streamCtx.Err() == nil
		saveCtx, saveCancel := context.WithTimeout(context.Background(), 3*time.Second)
		if canSave {
			saved := p.persistNativeSession(saveCtx, convKey, turn.ConversationID, turn.TaskID, turn.AgentRunID, acct.ID, turn.RequestSeq, turn.Pending, "v5", turn.ContextID, turn.UserMessageID, turn.HistoryIDs, turn.Histories, turn.AutoResults, turn.AfterCompaction, req.ConversationFamily, modelKeyStr)
			if saved && carrySource != nil && carrySource.ConversationID != "" {
				_ = p.nativeSessions.Clear(saveCtx, carrySource.ConversationKey, carrySource.ConversationID)
			}
			if saved && !isContinuation && !resume {
				pruneReplacedV5Sessions(p, saveCtx, convKey, acct.ID, modelKeyStr, turn.ConversationID)
			}
		} else if turn.ConversationID != "" && (stopSent || turnStarted || origContextID == "") && p.nativeSessions != nil {
			_ = p.nativeSessions.Clear(saveCtx, convKey, turn.ConversationID)
		}
		saveCancel()
		// 持久化完成后再放最终事件，避免 nativeRewriteStream 在落库前 reopen。
		for _, ev := range finalEvents {
			if streamCompacted && ev.Usage != nil {
				ev.ContextCompacted = true
			}
			s.emit(ev)
		}
	}()
	if outTurn != nil {
		*outTurn = turn
	}
	first, gotFirst, peekStream, err := firstNativeEvent(ctx, s, nativeFirstPeekTimeout)
	if err != nil {
		_ = s.Close()
		return nil, false
	}
	if !gotFirst {
		return newFallbackPeekStream(peekStream, fullFallback, func(apiErr *model.APIError) {
			kind := upstream.V5ErrorKind(errors.New(apiErr.Message))
			// busy/transient 时原会话状态仍有效；其它失败清理对应会话再回退，
			// 避免回退后继续续上坏上下文。
			if kind != "busy" && kind != "transient" && p.nativeSessions != nil {
				_ = p.nativeSessions.Clear(ctx, convKey, turn.ConversationID)
			}
		}), true
	}
	if first.Type == model.EventError && isFallbackError(first.Err) {
		kind := upstream.V5ErrorKind(errors.New(first.Err.Message))
		_ = s.Close()
		// busy/transient 时原会话状态仍有效，重试会继续用它；其它失败才清理，
		// 避免重建时续上坏上下文。
		if kind != "busy" && kind != "transient" && p.nativeSessions != nil {
			_ = p.nativeSessions.Clear(ctx, convKey, turn.ConversationID)
		}
		if outKind != nil {
			*outKind = kind
		}
		return nil, false
	}
	if first.Type == model.EventError {
		_ = s.Close()
		return &firstErrorStream{err: first.Err}, true
	}
	return &peekedStream{inner: s, first: &first}, true
}
