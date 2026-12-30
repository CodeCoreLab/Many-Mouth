package trae

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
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

// openNativeV3Chat 打开 V3 原生通道；不可用返回 false 由调用方回退。
func (p *Provider) openNativeV3Chat(ctx context.Context, req *model.ChatRequest, acct *model.AccountRef, token string, device account.DeviceProfile, resolved *upstream.ResolvedModel, fullFallback func() (model.ChatStream, error)) (model.ChatStream, bool) {
	stream, ok := p.openNativeV3ChatWith(ctx, req, acct, token, device, resolved, fullFallback, false, "")
	if !ok {
		return nil, false
	}
	if _, already := stream.(*nativeRewriteStream); already {
		return stream, true
	}
	return &nativeRewriteStream{
		inner: stream, max: maxNativeRewriteAttempts,
		beforeReopen: func() {
			if p.billing != nil {
				if u, ok := stream.(interface{ UsageSessionID() string }); ok {
					if sid := u.UsageSessionID(); sid != "" {
						p.billing.Drop(sid, req.RequestID)
					}
				}
			}
		},
		reopen: func(attempt int) (model.ChatStream, bool) {
			return p.openNativeV3ChatWith(ctx, req, acct, token, device, resolved, fullFallback, true, "")
		},
	}, true
}

func (p *Provider) openNativeV3ChatWith(ctx context.Context, req *model.ChatRequest, acct *model.AccountRef, token string, device account.DeviceProfile, resolved *upstream.ResolvedModel, fullFallback func() (model.ChatStream, error), rebuild bool, retryNote string) (model.ChatStream, bool) {
	_ = retryNote
	if p == nil || p.nativeSessions == nil || p.accounts == nil {
		return nil, false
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
	hasImages := messagesHaveImages(req.Messages)
	entries, backMap := upstream.NativeToolsForRequest(reqTools, choice, false, hasImages || len(p.historyImageRefs(ctx, imageKey)) > 0)
	if len(entries) == 0 {
		return nil, false
	}
	subagent := upstream.SubagentTargetFor(req.Tools, backMap)
	if rebuild {
		p.clearNativeSessions(ctx, convKey, acct.ID, "v3")
	}
	var sessions []*upstream.NativeSession
	if !rebuild {
		if list, err := p.nativeSessions.ListMeta(ctx, convKey); err == nil {
			for _, item := range list {
				if item == nil || item.Protocol == "v5" {
					continue
				}
				// 不再按模型过滤：上游 history_id_list 可跨模型续聊，切换模型也要能接上同一服务端会话。
				ttl := int64(0)
				if p.cfg != nil {
					ttl = int64(p.cfg.NativeHistoryTTL)
				}
				if !upstream.StateIsFresh(item, ttl) {
					continue
				}
				sessions = append(sessions, item)
			}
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
	if session != nil && len(matched) > 0 {
		if upstream.BuiltinSubagentPending(session.Pending) {
			_ = p.nativeSessions.Clear(ctx, convKey, session.ConversationID)
			session, matched, contents = nil, nil, nil
		} else if upstream.HasFollowupInstruction(session, req.Messages) {
			_ = p.nativeSessions.Clear(ctx, convKey, session.ConversationID)
			session, matched, contents = nil, nil, nil
		}
	}
	retries := 0
	if p.cfg != nil && p.cfg.NativeRetries > 0 {
		retries = p.cfg.NativeRetries
	}

	if session != nil && len(matched) > 0 && session.AccountID == acct.ID {
		failed := map[string]bool{}
		toolImages := map[string][]map[string]any{}
		for _, item := range matched {
			callID := strValue(item["id"])
			text := contents[callID]
			if len(text) > 15000 {
				p.toolResults.Put(callID, text)
			}
			for _, msg := range req.Messages {
				if msg.Role == model.RoleTool && msg.ToolCallID == callID {
					if toolResultFailedMessage(msg) {
						failed[callID] = true
					}
					urls := upstream.CollectImageURLs([]model.Message{msg})
					for _, url := range urls {
						if id := uploadWithCtx(ctx, p, acct.ID, token, acct.UserID, device, url); id != "" {
							toolImages[callID] = append(toolImages[callID], nativeToolCommitImage(id, url))
						}
					}
				}
			}
		}
		seq := session.RequestSeq + 1
		// UserMessageID 存的是本轮 create 的 session_id（计费与 usage 按它聚合 create+commit）。
		usageSession := session.UserMessageID
		if usageSession == "" {
			usageSession = session.ConversationID
		}
		turn := &upstream.NativeTurn{
			ConversationID: session.ConversationID, SessionID: usageSession,
			TaskID: session.TaskID, AgentRunID: session.AgentRunID, RequestSeq: seq, Protocol: "v3",
			HistoryIDs: append([]string(nil), session.HistoryIDs...),
		}
		body := upstream.NativeBuildCommitBody(upstream.CommitOptions{
			ConversationID: session.ConversationID, TaskID: session.TaskID, WindowType: nativeWindowType(resolved),
			Pending: matched, Contents: contents, Failed: failed, UserID: acct.UserID, DeviceID: device.DeviceID,
			Images: toolImages,
		})
		return p.startNativeV3Stream(ctx, req, acct, token, device, convKey, modelKeyStr, turn, body, upstream.NativeCommitPath, true, backMap, subagent, 0, fullFallback)
	}

	historyRefs := p.historyImageRefs(ctx, imageKey)
	// 服务端续聊（临时）：上一轮在同一服务端会话已完成且客户端历史对得上时，
	// 只发本轮新消息 + history_id_list，不再全量重放历史（重放超过上游 300k 限制必触发 4011）。
	if resume := pickV3ResumeSession(sessions, req.Messages, acct.ID); resume != nil && p.nativeContinuationEnabled() {
		if tail, ok := continuationTail(req.Messages, resume.ContSig); ok {
			if imageIDs, _, prepared, perr := p.prepareNativeImages(ctx, req, resolved, acct.ID, token, acct.UserID, device, imageKey, tail); perr == nil {
				attachedIndex, _ := upstream.LastUserImage(prepared)
				blocks := upstream.RenderMessageBlocks(prepared, historyRefs, attachedIndex)
				prompt := upstream.JoinNativeBlocks(blocks, 0)
				if rules := promptRules(choice, req.ParallelToolCalls, entries); rules != "" {
					prompt += rules
				}
				sessionID := randomHex(12)
				turn := &upstream.NativeTurn{
					ConversationID: resume.ConversationID, SessionID: sessionID,
					AgentRunID: resume.AgentRunID, RequestSeq: 1, Protocol: "v3",
					HistoryIDs: append([]string(nil), resume.HistoryIDs...),
				}
				body := upstream.NativeCreateBody(resolved, p.cfg, device, resume.ConversationID, prompt, entries, req.ReasoningEffort, imageIDs, sessionID)
				body["history_id_list"] = turn.HistoryIDs
				body["user_id"] = acct.UserID
				body["device_id"] = device.DeviceID
				body["extra"] = map[string]any{"auth_token": token, "user_scope": "marscode"}
				return p.startNativeV3Stream(ctx, req, acct, token, device, convKey, modelKeyStr, turn, body, upstream.NativeCreatePath, false, backMap, subagent, retries, fullFallback)
			}
		}
	}
	imageIDs, _, replayMessages, err := p.prepareNativeImages(ctx, req, resolved, acct.ID, token, acct.UserID, device, imageKey, nil)
	if err != nil {
		return nil, false
	}
	attachedIndex, _ := upstream.LastUserImage(replayMessages)
	blocks := upstream.RenderMessageBlocks(replayMessages, historyRefs, attachedIndex)
	promptChars, promptBytes := upstream.NativeBlocksMetrics(blocks)
	ratio, chars := 0.0, 0
	if p.cfg != nil {
		ratio = p.cfg.NativeHistoryRatio
		chars = p.cfg.NativeHistoryChars
	}
	limit := computeNativeHistoryLimitForSize(promptChars, promptBytes, resolved, ratio, chars, convKey)
	// 字节预算：上游请求体 ~256KB 硬墙（403/4011），预算取墙的 ~90%。token 额度未配置（limit=0）时也要裁；
	// 已配置时取两者较小值，保留原有 token 额度行为。字符额度按这段历史的实际字节/字符比换算。
	if byteLimit := nativeReplayByteLimit(promptBytes, promptChars); promptBytes > NativeReplayMaxBytes && (limit <= 0 || byteLimit < limit) {
		limit = byteLimit
	}
	prompt, _ := joinReplayPromptSized(blocks, limit, promptBytes, promptChars, convKey)
	if rules := promptRules(choice, req.ParallelToolCalls, entries); rules != "" {
		prompt += rules
	}
	convID := randomHex(12)
	turn := &upstream.NativeTurn{ConversationID: convID, SessionID: convID, RequestSeq: 1, Protocol: "v3"}
	body := upstream.NativeCreateBody(resolved, p.cfg, device, convID, prompt, entries, req.ReasoningEffort, imageIDs, convID)
	body["user_id"] = acct.UserID
	body["device_id"] = device.DeviceID
	body["extra"] = map[string]any{"auth_token": token, "user_scope": "marscode"}
	return p.startNativeV3Stream(ctx, req, acct, token, device, convKey, modelKeyStr, turn, body, upstream.NativeCreatePath, false, backMap, subagent, retries, fullFallback)
}

// pickV3ResumeSession 选出可做服务端续聊的已完成 V3 会话：同账号、无待回传工具调用、
// 有服务端 history 引用，且客户端最后一条助手回复与本轮保存的签名一致。
func pickV3ResumeSession(sessions []*upstream.NativeSession, messages []model.Message, accountID string) *upstream.NativeSession {
	for _, candidate := range sessions {
		if candidate == nil || candidate.AccountID != accountID || len(candidate.Pending) > 0 ||
			candidate.ConversationID == "" || len(candidate.HistoryIDs) == 0 || candidate.ContSig == "" {
			continue
		}
		if _, ok := continuationTail(messages, candidate.ContSig); ok {
			return candidate
		}
	}
	return nil
}

// createBodyHistoryIDs 返回 create 请求体里的 history_id_list（兼容 []string 与 []any）。
func createBodyHistoryIDs(body map[string]any) []string {
	switch ids := body["history_id_list"].(type) {
	case []string:
		return ids
	case []any:
		out := make([]string, 0, len(ids))
		for _, item := range ids {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func nativeWindowType(resolved *upstream.ResolvedModel) string {
	if resolved == nil {
		return "IDE"
	}
	switch resolved.Channel {
	case "solo":
		return "SOLO"
	case "agent":
		return "Agent"
	default:
		return "IDE"
	}
}

func nativeToolCommitImage(storeURI, source string) map[string]any {
	out := map[string]any{"url": storeURI}
	if mime, raw, ok := upstream.ParseDataURL(source); ok && strings.HasPrefix(mime, "image/") {
		if w, h := upstream.ImageSize(raw); w > 0 && h > 0 {
			out["size"] = map[string]any{"width": w, "height": h}
		}
	}
	return out
}

func createBodyPromptChars(body map[string]any) int {
	if body == nil {
		return 0
	}
	input, _ := body["user_input"].(map[string]any)
	if input == nil {
		return 0
	}
	switch messages := input["messages"].(type) {
	case []map[string]any:
		for _, msg := range messages {
			if typ, _ := msg["type"].(string); typ == "text" {
				if text, ok := msg["text_content"].(string); ok {
					return utf8.RuneCountInString(text)
				}
			}
		}
	case []any:
		for _, raw := range messages {
			msg, _ := raw.(map[string]any)
			if msg == nil {
				continue
			}
			if typ, _ := msg["type"].(string); typ == "text" {
				if text, ok := msg["text_content"].(string); ok {
					return utf8.RuneCountInString(text)
				}
			}
		}
	}
	return 0
}

func randomHexBytes(n int) string {
	buf := make([]byte, n)
	if _, err := cryptorand.Read(buf); err != nil {
		now := time.Now().UnixNano()
		for i := range buf {
			buf[i] = byte(now >> uint(i%8*8))
		}
	}
	return hex.EncodeToString(buf)
}

func randomHex(n int) string { return randomHexBytes(n) }

// startNativeV3Stream 运行 V3 原生轮次并转换为统一 ChatEvent；支持内部工具代答。
func (p *Provider) startNativeV3Stream(ctx context.Context, req *model.ChatRequest, acct *model.AccountRef, token string, device account.DeviceProfile, convKey, modelKeyStr string, turn *upstream.NativeTurn, body map[string]any, path string, isCommit bool, backMap map[string]string, subagent *upstream.SubagentTarget, retries int, fullFallback func() (model.ChatStream, error)) (model.ChatStream, bool) {
	historyPromptChars := 0
	if !isCommit && len(createBodyHistoryIDs(body)) == 0 {
		historyPromptChars = createBodyPromptChars(body)
	}
	imageKey := imageHistoryKey(req, convKey)
	windowType := "IDE"
	if biz, ok := body["biz_context"].(map[string]any); ok {
		if wt := strings.TrimSpace(strValue(biz["window_type"])); wt != "" {
			windowType = wt
		}
	}
	streamCtx, cancel := context.WithCancel(ctx)
	s := &nativeChatStream{out: make(chan model.ChatEvent, 32), cancel: cancel, ctx: streamCtx, channel: "v3", usageID: turn.UsageID()}
	// 续接轮次回退文本桥时清理旧 V3 会话（含 pending），避免后续新工具结果再次匹配旧 pending 重复提交。
	cleanupFallbackSession := func() {
		if p == nil || p.nativeSessions == nil || !isCommit {
			return
		}
		saveCtx, saveCancel := context.WithTimeout(context.Background(), 3*time.Second)
		p.clearNativeSessions(saveCtx, convKey, acct.ID, "v3")
		saveCancel()
	}
	hasToolResult := false
	for _, msg := range req.Messages {
		if msg.Role == model.RoleTool {
			hasToolResult = true
			break
		}
	}
	toolsExpected := len(req.Tools) > 0 && (req.ToolChoice == nil || req.ToolChoice.Mode != "none")
	tr := &upstream.Translator{
		Tools: req.Tools, ToolsExpected: toolsExpected, ToolSchemas: upstream.ToolSchemaMap(req.Tools),
		ToolsRequired:      toolsExpected && req.ToolChoice != nil && req.ToolChoice.Mode == "required" && !hasToolResult,
		ReasoningAsContent: p.cfg == nil || p.cfg.ReasoningAsContent,
		StrictToolArgs:     true,
		StreamToolArgs:     true,
	}
	if isCommit {
		retries = 0
	} else if p.cfg != nil && p.cfg.NativeRetries > 0 {
		retries = p.cfg.NativeRetries
	}
	_ = retries
	go func() {
		defer close(s.out)
		defer cancel()
		currentTurn := turn
		currentBody := body
		currentPath := path
		currentRetries := retries
		autoRounds := 0
		billingSessionID := turn.UsageID()
		usageRecorded := false
		var billingUsage *model.Usage
		if p.billing != nil && billingSessionID != "" {
			p.billing.Before(streamCtx, billingSessionID, token, req.RequestID, acct.ID, modelKeyStr)
		}
		defer func() {
			if p.billing != nil && !usageRecorded {
				p.billing.Drop(billingSessionID, req.RequestID)
			}
		}()
		var fallbackTail []map[string]any
		ratioRecorded := false
		streamCompacted := false
		// translateTail 返回尾事件转换结果与是否产生错误；未收到 done 时由 Finalize 报 stream_incomplete。
		translateTail := func(events []map[string]any) ([]model.ChatEvent, bool) {
			hadError := false
			collected := make([]model.ChatEvent, 0, len(events)+1)
			for _, ev := range events {
				name, _ := ev["event"].(string)
				data, _ := ev["data"].(map[string]any)
				for _, outEv := range tr.FeedEvent(name, data) {
					if outEv.Type == model.EventError {
						hadError = true
					}
					collected = append(collected, outEv)
				}
			}
			if !tr.IsFinalized() {
				for _, outEv := range tr.Finalize() {
					if outEv.Type == model.EventError {
						hadError = true
					}
					collected = append(collected, outEv)
				}
			}
			if streamCompacted {
				for i := range collected {
					if collected[i].Usage != nil {
						collected[i].ContextCompacted = true
					}
				}
			}
			return collected, hadError
		}
		emitTail := func(events []map[string]any) bool {
			collected, hadError := translateTail(events)
			for _, outEv := range collected {
				s.emit(outEv)
			}
			return hadError
		}
		for {
			if streamCtx.Err() != nil {
				return
			}
			events, closeFn, err := upstream.NativeStream(streamCtx, p.client, p.cfg, p.endpoints, token, acct.UserID, device, currentBody, currentPath, currentRetries)
			if err != nil {
				if len(fallbackTail) > 0 {
					emitTail(fallbackTail)
					return
				}
				var na *upstream.NativeUnavailable
				if errors.As(err, &na) {
					s.emit(model.ChatEvent{Type: model.EventError, Err: nativeAccountFault(&model.APIError{Status: http.StatusBadGateway, Code: "native_fallback", Message: na.Message}, false)})
					return
				}
				status := 502
				var ue *upstream.UpstreamError
				if errors.As(err, &ue) {
					if ue.Status > 0 {
						status = ue.Status
					}
					if upstream.IsContextLengthExceeded(ue.Code, ue.Message) || upstream.IsMessageTooLong(ue.Code, ue.Message) {
						// 上下文/单条消息超长：清掉旧 V3 会话，避免下次重复续接同一坏上下文。
						p.clearNativeSessions(streamCtx, convKey, acct.ID, "v3")
					}
				}
				s.emit(model.ChatEvent{Type: model.EventError, Err: nativeAccountFault(model.NewAPIError(status, "native_failed", err.Error()), status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusTooManyRequests || status >= http.StatusInternalServerError)})
				return
			}
			adapted := upstream.NativeAdapt(streamCtx, events, currentTurn, backMap, upstream.NativeAdaptOptions{Subagent: subagent})
			var tail []map[string]any
			hadPayload := false
			for ev := range adapted {
				name, _ := ev["event"].(string)
				data, _ := ev["data"].(map[string]any)
				if name == "token_usage" && data != nil {
					if c, ok := data["upstream_compaction"].(bool); ok && c {
						streamCompacted = true
					}
				}
				if name == "error" {
					if len(fallbackTail) > 0 {
						closeFn()
						emitTail(fallbackTail)
						return
					}
					if fallback, _ := data["fallback"].(bool); fallback && !hadPayload {
						closeFn()
						s.emit(model.ChatEvent{Type: model.EventError, Err: nativeAccountFault(&model.APIError{Status: http.StatusBadRequest, Code: "native_fallback", Message: strValue(data["message"])}, false)})
						return
					}
					code := strValue(data["code"])
					message := strValue(data["message"])
					status := classifyNativeError(code, message)
					if n := intValue(data["status"]); n > 0 {
						status = n
					}
					if upstream.IsContextLengthExceeded(code, message) || upstream.IsMessageTooLong(code, message) {
						// 上下文/单条消息超长：清掉旧 V3 会话，避免下次重复续接同一坏上下文。
						p.clearNativeSessions(streamCtx, convKey, acct.ID, "v3")
					}
					s.emit(model.ChatEvent{Type: model.EventError, Err: nativeAccountFault(model.NewAPIError(status, code, message), nativeErrorFault(data, code, message))})
					closeFn()
					return
				}
				if name == "tool_call" || name == "tool_call_start" || name == "turn_completion" || name == "done" || name == "workflow_finish" {
					tail = append(tail, ev)
					continue
				}
				if name == "text_delta" || name == "reasoning_delta" || name == "output" {
					hadPayload = true
				}
				for _, outEv := range tr.FeedEvent(name, data) {
					if streamCompacted && outEv.Usage != nil {
						outEv.ContextCompacted = true
					}
					if outEv.Type == model.EventTextDelta || outEv.Type == model.EventToolCallDelta {
						hadPayload = true
					}
					if outEv.Type == model.EventUsage && outEv.Usage != nil {
						if !ratioRecorded && historyPromptChars > 0 && outEv.Usage.PromptTokens > 0 {
							ratioRecorded = true
							upstream.RememberTextHistoryRatio(convKey, historyPromptChars, outEv.Usage.PromptTokens)
						}
						if billingUsage == nil {
							u := *outEv.Usage
							billingUsage = &u
						}
					}
					s.emit(outEv)
				}
			}
			closeFn()
			// 不依赖 Completed：上游遇到 new_context 等内置工具时，可能不按普通
			// turn_completion 收尾；若只认 Completed，未声明调用会留在 Pending 里，
			// 下一次续接对不上，表现为卡住/断流。只要已有 pending 且全是未声明工具，
			// 就由网关代答「不可用」。
			if len(currentTurn.Pending) > 0 {
				internal := map[string]string{}
				otherCalls := 0
				for _, item := range currentTurn.Pending {
					if strValue(item["name"]) == "" {
						continue
					}
					clientName, clientArgs := upstream.NativeClientCall(strValue(item["name"]), strValue(item["arguments"]), backMap)
					if clientName == upstream.ViewImageName || clientName == upstream.ReadToolResultName {
						internal[strValue(item["id"])] = clientName + "\x00" + clientArgs
					} else {
						otherCalls++
					}
				}
				if otherCalls == 0 && len(internal) > 0 {
					contents := map[string]string{}
					images := map[string][]map[string]any{}
					for callID, spec := range internal {
						parts := strings.SplitN(spec, "\x00", 2)
						clientName, argsJSON := parts[0], parts[1]
						var args map[string]any
						_ = json.Unmarshal([]byte(argsJSON), &args)
						if clientName == upstream.ReadToolResultName {
							contents[callID] = p.toolResults.ReadChunk(strValue(args["tool_call_id"]), intValue(args["offset"]), intValue(args["limit"]))
							continue
						}
						idx := intValue(args["index"])
						ref := p.imageHistory.Get(streamCtx, imageKey, idx)
						if ref != nil {
							contents[callID] = fmt.Sprintf("已查看历史图片 #%d", idx)
							images[callID] = []map[string]any{{"url": ref.ImageID}}
						} else {
							contents[callID] = fmt.Sprintf("没有找到历史图片 #%d", idx)
						}
					}
					currentTurn.RequestSeq++
					reply := &upstream.NativeTurn{ConversationID: currentTurn.ConversationID, SessionID: currentTurn.SessionID, TaskID: currentTurn.TaskID, AgentRunID: currentTurn.AgentRunID, RequestSeq: currentTurn.RequestSeq, Protocol: "v3", HistoryIDs: currentTurn.HistoryIDs}
					currentBody = upstream.NativeBuildCommitBody(upstream.CommitOptions{
						ConversationID: reply.ConversationID, TaskID: reply.TaskID, WindowType: windowType,
						Pending: currentTurn.Pending, Contents: contents, UserID: acct.UserID, DeviceID: device.DeviceID, Images: images,
					})
					currentTurn = reply
					currentPath = upstream.NativeCommitPath
					currentRetries = 0
					autoRounds++
					fallbackTail = tail
					continue
				}
				// 未声明的工具：全部待回灌调用都没有客户端实现时由网关代答
				if autoRounds < upstream.MaxAutoRounds && otherCalls+len(internal) > 0 && currentTurn.TaskID != "" {
					allUnsupported := true
					named := 0
					for _, item := range currentTurn.Pending {
						name := strValue(item["name"])
						if name == "" {
							continue
						}
						named++
						if upstream.NativeIsClientTool(name, strValue(item["arguments"]), backMap, subagent) {
							allUnsupported = false
							break
						}
					}
					if allUnsupported && named > 0 {
						contents := map[string]string{}
						failed := map[string]bool{}
						var pending []map[string]any
						for _, item := range currentTurn.Pending {
							if strValue(item["name"]) == "" {
								continue
							}
							id := strValue(item["id"])
							contents[id] = upstream.UnsupportedToolResult
							failed[id] = true
							pending = append(pending, item)
						}
						currentTurn.RequestSeq++
						reply := &upstream.NativeTurn{ConversationID: currentTurn.ConversationID, SessionID: currentTurn.SessionID, TaskID: currentTurn.TaskID, AgentRunID: currentTurn.AgentRunID, RequestSeq: currentTurn.RequestSeq, Protocol: "v3", HistoryIDs: currentTurn.HistoryIDs}
						currentBody = upstream.NativeBuildCommitBody(upstream.CommitOptions{
							ConversationID: reply.ConversationID, TaskID: reply.TaskID, WindowType: windowType,
							Pending: pending, Contents: contents, Failed: failed, UserID: acct.UserID, DeviceID: device.DeviceID,
						})
						currentTurn = reply
						currentPath = upstream.NativeCommitPath
						currentRetries = 0
						autoRounds++
						fallbackTail = tail
						continue
					}
				}
			}
			declared := map[string]bool{}
			for _, v := range backMap {
				declared[v] = true
			}
			var pending []map[string]any
			for _, item := range currentTurn.Pending {
				clientName, _ := upstream.NativeClientCall(strValue(item["name"]), strValue(item["arguments"]), backMap)
				if declared[clientName] {
					pending = append(pending, item)
				}
			}
			currentTurn.Pending = pending
			finalOut, hadError := translateTail(tail)
			if p.billing != nil && billingUsage != nil && !hadError {
				usageRecorded = true
				weight := nativeBillingWeight(p.db, currentTurn.BilledPromptTokens, currentTurn.BilledCachedTokens, currentTurn.BilledCompletionTokens)
				afterCtx, afterCancel := context.WithTimeout(context.Background(), 3*time.Second)
				p.billing.After(afterCtx, billingSessionID, req.RequestID, billingUsage.PromptTokens, billingUsage.PromptTokens, weight, billingUsage.CompletionTokens, billingUsage.CachedTokens)
				afterCancel()
			}
			saveCtx, saveCancel := context.WithTimeout(context.Background(), 3*time.Second)
			contSig := ""
			if p.nativeContinuationEnabled() {
				contSig = assistantTextSig(s.textSnapshot())
			}
			p.persistNativeSession(saveCtx, convKey, currentTurn.ConversationID, currentTurn.TaskID, currentTurn.AgentRunID, acct.ID, currentTurn.RequestSeq, currentTurn.Pending, "v3", "", currentTurn.SessionID, currentTurn.HistoryIDs, nil, nil, false, req.ConversationFamily, modelKeyStr, contSig)
			// 隐式会话第 1 轮：网关按不含助手回复的「临时键」计算 convKey，而第 2 轮请求历史里已带上助手回复，
			// 网关会算出不同的「完整键」。这里用本轮实际回复按同一材料重算完整键，再落一份同样的会话，
			// 并补上会话粘性绑定，保证第 2 轮起能接上同一服务端会话。
			if fullKey, ok := p.postReplyConversationKey(req, s.textSnapshot()); ok && fullKey != convKey {
				p.persistNativeSession(saveCtx, fullKey, currentTurn.ConversationID, currentTurn.TaskID, currentTurn.AgentRunID, acct.ID, currentTurn.RequestSeq, currentTurn.Pending, "v3", "", currentTurn.SessionID, currentTurn.HistoryIDs, nil, nil, false, req.ConversationFamily, modelKeyStr, contSig)
				p.BindConversationAccount(saveCtx, fullKey, acct.ID)
			}
			saveCancel()
			// 持久化完成后再放最终事件，避免后续请求在落库前续接旧状态。
			for _, outEv := range finalOut {
				s.emit(outEv)
			}
			return
		}
	}()
	first, gotFirst, peekStream, err := firstNativeEvent(ctx, s, nativeFirstPeekTimeout)
	if err != nil {
		_ = s.Close()
		return nil, false
	}
	if !gotFirst {
		return newFallbackPeekStream(peekStream, fullFallback, func(apiErr *model.APIError) {
			cleanupFallbackSession()
		}), true
	}
	if first.Type == model.EventError && isFallbackError(first.Err) {
		_ = s.Close()
		cleanupFallbackSession()
		if fullFallback != nil {
			if fb, ferr := fullFallback(); ferr == nil && fb != nil {
				return fb, true
			}
			return nil, false
		}
		return &firstErrorStream{err: first.Err}, true
	}
	if first.Type == model.EventError {
		_ = s.Close()
		if first.Err != nil && (upstream.IsContextLengthExceeded(first.Err.Code, first.Err.Message) || upstream.IsMessageTooLong(first.Err.Code, first.Err.Message)) {
			p.clearNativeSessions(ctx, convKey, acct.ID, "v3")
		}
		return &firstErrorStream{err: first.Err}, true
	}
	return &peekedStream{inner: s, first: &first}, true
}
