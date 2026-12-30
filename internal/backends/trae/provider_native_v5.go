package trae

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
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

// buildV5Resume 用已保存的 V5 context_id + history_id_list 构造服务端续聊请求：
// 只把 tail（最后一条助手回复之后的新消息）作为本轮 user_message 发送，历史由服务端引用。
func (p *Provider) buildV5Resume(ctx context.Context, req *model.ChatRequest, resolved *upstream.ResolvedModel, acct *model.AccountRef, token string, device account.DeviceProfile, imageKey string, historyRefs []upstream.ImageRef, entries []map[string]any, choice *model.ToolChoice, session *upstream.NativeSession, tail []model.Message, maxPromptRunes int) (*upstream.NativeTurn, map[string]any, int, bool) {
	if session == nil || session.ContextID == "" || len(session.HistoryIDs) == 0 {
		return nil, nil, 0, false
	}
	imageIDs, _, prepared, err := p.prepareNativeImages(ctx, req, resolved, acct.ID, token, acct.UserID, device, imageKey, tail)
	if err != nil {
		return nil, nil, 0, false
	}
	attachedIdx, _ := upstream.LastUserImage(prepared)
	blocks := upstream.RenderMessageBlocks(prepared, historyRefs, attachedIdx)
	prompt := upstream.JoinNativeBlocks(blocks, maxPromptRunes)
	if rules := promptRules(choice, req.ParallelToolCalls, entries); rules != "" {
		prompt += rules
	}
	prompt = upstream.V5PromptWithRules(prompt, entries, upstream.V5ResumeToolRule)
	agentRunID := session.AgentRunID
	if agentRunID == "" {
		agentRunID = "r_" + randomHex(8)
	}
	turn := &upstream.NativeTurn{
		ConversationID: session.ConversationID, SessionID: session.ConversationID, TaskID: session.TaskID,
		AgentRunID: agentRunID, RequestSeq: 1, Protocol: "v5",
		ContextID: session.ContextID, UserMessageID: "m_" + randomHex(8),
		HistoryIDs:      append([]string(nil), session.HistoryIDs...),
		AfterCompaction: session.AfterCompaction,
	}
	body := upstream.V5BuildResumeBody(turn, prompt, entries, upstream.V5BodyOptions{
		Effort: req.ReasoningEffort, ImageIDs: imageIDs, AfterCompaction: session.AfterCompaction,
	})
	return turn, body, utf8.RuneCountInString(prompt), true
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
	reqTools := req.Tools
	if choice != nil && choice.Mode == "none" {
		reqTools = nil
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
	entries, backMap := upstream.NativeToolsForRequest(reqTools, choice, true, hasAnyImages)
	// 纯文本请求也走 V5；没有工具定义时 entries 为空是正常情况，
	// 只有请求带工具却筛不出任何条目时才视为不可用。
	if len(entries) == 0 && len(reqTools) > 0 {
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
		if candidate == nil || candidate.AccountID != acct.ID || len(candidate.Pending) == 0 || candidate.ContextID == "" {
			continue
		}
		hit, hitContents := upstream.PendingForMessages(candidate, req.Messages)
		if len(hit) > len(matched) {
			session, matched, contents = candidate, hit, hitContents
		}
	}
	if session != nil && upstream.BuiltinSubagentPending(session.Pending) {
		_ = p.nativeSessions.Clear(ctx, convKey, session.ConversationID)
		session, matched, contents = nil, nil, nil
	}
	// 服务端续聊（临时）：上一轮在同一 V5 上下文已完成且客户端历史对得上时，
	// 复用 context_id + history_id_list，只发本轮新消息，不再全量重放历史。
	var resumeSession *upstream.NativeSession
	if !rebuild && p.nativeContinuationEnabled() && (session == nil || len(matched) == 0) {
		for _, candidate := range sessions {
			if candidate == nil || candidate.AccountID != acct.ID || len(candidate.Pending) > 0 ||
				candidate.ContextID == "" || len(candidate.HistoryIDs) == 0 || candidate.ContSig == "" {
				continue
			}
			if _, ok := continuationTail(req.Messages, candidate.ContSig); ok {
				resumeSession = candidate
				break
			}
		}
	}
	retries := 0
	if p.cfg.NativeRetries > 0 {
		retries = p.cfg.NativeRetries
	}
	var turn *upstream.NativeTurn
	var body map[string]any
	isContinuation := session != nil && len(matched) > 0
	historyPromptChars := 0
	if isContinuation {
		// 仅续接尚未回传结果的工具任务（等同 V3 commit 的工具轮续接），不做用户追问上下文续用。
		v5Turn := &upstream.NativeTurn{
			ConversationID: session.ConversationID, SessionID: session.ConversationID,
			AgentRunID: session.AgentRunID, RequestSeq: 1, Protocol: "v5",
			ContextID: session.ContextID, UserMessageID: session.UserMessageID,
			HistoryIDs:      append([]string(nil), session.HistoryIDs...),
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
		body = upstream.V5BuildContinueBody(v5Turn, results, nil, session.AfterCompaction)
		turn = v5Turn
	}
	if turn == nil && resumeSession != nil {
		if tail, ok := continuationTail(req.Messages, resumeSession.ContSig); ok {
			if resumedTurn, resumedBody, resumedChars, ok := p.buildV5Resume(ctx, req, resolved, acct, token, device, imageKey, historyRefs, entries, choice, resumeSession, tail, maxPromptRunes); ok {
				turn, body = resumedTurn, resumedBody
				if outPromptChars != nil {
					*outPromptChars = resumedChars
				}
			}
		}
	}
	if turn == nil {
		// 新用户轮一律本地拼装完整 prompt 全新上下文发起，不复用服务端 context_id / history_id_list。
		imageIDs, pairs, replayMessages, err := p.prepareNativeImages(ctx, req, resolved, acct.ID, token, acct.UserID, device, imageKey, req.Messages)
		if err != nil {
			return nil, false
		}
		attachedIdx, _ := upstream.LastUserImage(replayMessages)
		blocks := upstream.RenderMessageBlocks(replayMessages, historyRefs, attachedIdx)
		promptChars, promptBytes := upstream.NativeBlocksMetrics(blocks)
		limit := computeNativeHistoryLimitForSize(promptChars, promptBytes, resolved, p.cfg.NativeHistoryRatio, p.cfg.NativeHistoryChars, convKey)
		if maxPromptRunes > 0 && (limit == 0 || maxPromptRunes < limit) {
			limit = maxPromptRunes
		}
		// 字节预算：上游请求体 ~256KB 硬墙（403/4011），预算取墙的 ~90%。与 V3 全量重放一致，
		// 未配置任何额度时按字节反推额度，已配置时取较小值。字符额度按实际字节/字符比换算。
		if byteLimit := nativeReplayByteLimit(promptBytes, promptChars); promptBytes > NativeReplayMaxBytes && (limit <= 0 || byteLimit < limit) {
			limit = byteLimit
		}
		prompt, _ := joinReplayPromptSized(blocks, limit, promptBytes, promptChars, convKey)
		if rules := promptRules(choice, req.ParallelToolCalls, entries); rules != "" {
			prompt += rules
		}
		prompt = upstream.V5PromptWithRules(prompt, entries, upstream.V5ToolProtocolRule)
		if rebuild && retryNote != "" {
			prompt += retryNote
		}
		if outPromptChars != nil {
			*outPromptChars = utf8.RuneCountInString(prompt)
		}
		if !rebuild {
			historyPromptChars = utf8.RuneCountInString(prompt)
		}
		convID := randomHex(12)
		turn = &upstream.NativeTurn{
			ConversationID: convID, SessionID: convID, AgentRunID: "r_" + randomHex(8),
			RequestSeq: 1, Protocol: "v5", UserMessageID: "m_" + randomHex(8),
		}
		body = upstream.V5BuildNewBody(resolved, entries, prompt, turn, upstream.V5BodyOptions{
			Effort: req.ReasoningEffort, ImageIDs: imageIDs,
		})
		if len(pairs) > 0 && p.imageHistory != nil {
			_, _ = p.imageHistory.Append(ctx, imageKey, pairs)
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
		ReasoningAsContent: p.cfg.ReasoningAsContent, StrictToolArgs: true,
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
		contSig := ""
		if p.nativeContinuationEnabled() && turn.ContextID != "" && len(turn.HistoryIDs) > 0 {
			contSig = assistantTextSig(s.textSnapshot())
		}
		if canSave && (len(turn.Pending) > 0 || contSig != "") {
			p.persistNativeSession(saveCtx, convKey, turn.ConversationID, turn.TaskID, turn.AgentRunID, acct.ID, turn.RequestSeq, turn.Pending, "v5", turn.ContextID, turn.UserMessageID, turn.HistoryIDs, nil, turn.AutoResults, turn.AfterCompaction, req.ConversationFamily, modelKeyStr, contSig)
			pruneReplacedV5Sessions(p, saveCtx, convKey, acct.ID, modelKeyStr, turn.ConversationID)
			// 隐式会话第 1 轮：按本轮回复重算「完整键」再落一份会话并补粘性绑定，保证第 2 轮起能续聊（与 V3 同逻辑）。
			if fullKey, ok := p.postReplyConversationKey(req, s.textSnapshot()); ok && fullKey != convKey {
				p.persistNativeSession(saveCtx, fullKey, turn.ConversationID, turn.TaskID, turn.AgentRunID, acct.ID, turn.RequestSeq, turn.Pending, "v5", turn.ContextID, turn.UserMessageID, turn.HistoryIDs, nil, turn.AutoResults, turn.AfterCompaction, req.ConversationFamily, modelKeyStr, contSig)
				pruneReplacedV5Sessions(p, saveCtx, fullKey, acct.ID, modelKeyStr, turn.ConversationID)
				p.BindConversationAccount(saveCtx, fullKey, acct.ID)
			}
		} else if turn.ConversationID != "" && p.nativeSessions != nil {
			_ = p.nativeSessions.Clear(saveCtx, convKey, turn.ConversationID)
			if canSave {
				pruneReplacedV5Sessions(p, saveCtx, convKey, acct.ID, modelKeyStr, "")
			}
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
