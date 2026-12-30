package trae

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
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
		reopenWithCode: func(attempt int, code string) (model.ChatStream, bool) {
			return p.openNativeV3ChatWith(ctx, req, acct, token, device, resolved, fullFallback, true, nativeRetryNote(code, req.ToolChoice))
		},
	}, true
}

func (p *Provider) openNativeV3ChatWith(ctx context.Context, req *model.ChatRequest, acct *model.AccountRef, token string, device account.DeviceProfile, resolved *upstream.ResolvedModel, fullFallback func() (model.ChatStream, error), rebuild bool, retryNote string) (model.ChatStream, bool) {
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
	if hasToolResult && choice != nil && choice.Mode != "none" {
		choice = nil
	}
	reqTools := req.Tools
	noneToolChoice := choice != nil && choice.Mode == "none"
	if noneToolChoice {
		reqTools = nil
		choice = nil
	}
	hasImages := messagesHaveImages(req.Messages)
	entries, backMap := upstream.NativeToolsForRequest(reqTools, choice, false, hasImages || len(p.historyImageRefs(ctx, imageKey)) > 0)
	if noneToolChoice {
		entries, backMap = nil, map[string]string{}
	}
	if len(entries) == 0 && !noneToolChoice {
		return nil, false
	}
	subagent := upstream.SubagentTargetFor(req.Tools, backMap)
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
		if candidate == nil || candidate.AccountID != acct.ID {
			continue
		}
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
		} else if upstream.HasFollowupInstruction(session, req.Messages, backMap) {
			_ = p.nativeSessions.Clear(ctx, convKey, session.ConversationID)
			session, matched, contents = nil, nil, nil
		}
	}
	retries := 0
	if p.cfg != nil && p.cfg.NativeRetries > 0 {
		retries = p.cfg.NativeRetries
	}

	commitLease := func() func() {
		if session != nil && len(matched) > 0 && session.AccountID == acct.ID {
			return p.acquireUpstreamSession(acct.ID, session.ConversationID)
		}
		return func() {}
	}()
	if session != nil && len(matched) > 0 && session.AccountID == acct.ID && commitLease != nil {
		failed := map[string]bool{}
		failedMessages := map[string]string{}
		toolImages := map[string][]map[string]any{}
		resultMsgs := upstream.PendingToolResultMessages(session, req.Messages)
		for _, item := range matched {
			callID := strValue(item["id"])
			text := contents[callID]
			if len(text) > 15000 {
				p.toolResults.Put(callID, text)
			}
			if msg, ok := resultMsgs[callID]; ok {
				if toolResultFailedMessage(msg) {
					failed[callID] = true
					failedMessages[callID] = strings.TrimSpace(upstreamTextOfMessage(msg))
				}
				urls := upstream.CollectImageURLs([]model.Message{msg})
				for _, url := range urls {
					if id := uploadWithCtx(ctx, p, acct.ID, token, acct.UserID, device, url); id != "" {
						toolImages[callID] = append(toolImages[callID], nativeToolCommitImage(id, url))
					}
				}
			}
		}
		commitPending := mergeUndeclaredCommitPendingFor(session, matched, contents, failed, backMap, subagent)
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
			Pending: commitPending, Contents: contents, Failed: failed, FailedMessages: failedMessages,
			UserID: acct.UserID, DeviceID: device.DeviceID, Images: toolImages,
		})
		stream, ok := p.startNativeV3Stream(ctx, req, acct, token, device, convKey, modelKeyStr, turn, body, upstream.NativeCommitPath, true, backMap, subagent, 0, true, fullFallback, commitLease)
		if !ok {
			commitLease()
		}
		return stream, ok
	}
	if session != nil && len(matched) > 0 && commitLease == nil {
		// 该上游会话正被另一请求提交，不重复 commit；落回下方全新会话全量重放。
		matched = nil
		session = nil
	}

	historyRefs := p.historyImageRefs(ctx, imageKey)
	// 服务端续聊（临时）：上一轮在同一服务端会话已完成且客户端历史对得上时，
	// 只发本轮新消息 + history_id_list，不再全量重放历史（重放超过上游 300k 限制必触发 4011）。
	var resume *upstream.NativeSession
	var resumeLease func()
	if !rebuild {
		resume, resumeLease = p.pickV3ResumeSession(sessions, req.Messages, acct.ID)
	}
	if resume != nil && resumeLease != nil {
		tail, tailOK := continuationTail(req.Messages, resume.ContSig, resume.ChainSig)
		if !tailOK {
			resumeLease()
		}
		if tailOK {
			// 续聊前先 query_history_state 核对服务端历史：missing 非空说明服务端找不到上下文，
			// 清掉本地会话并返回可换号错误，让网关换号后裁切重放（同账号重放拿不回已丢的上下文）。
			if missing, merr := p.queryV3HistoryState(ctx, acct, token, device, resume.HistoryIDs); merr == nil && len(missing) > 0 {
				resumeLease()
				p.clearNativeSessions(ctx, convKey, acct.ID, "v3", resume.ConversationID)
				log.Printf("[trae] native v3 query_history_state missing=%d conv=%s, switch account with truncated replay", len(missing), resume.ConversationID)
				return &firstErrorStream{err: nativeAccountFault(model.NewAPIError(http.StatusBadGateway, "history_missing", "native v3 history missing on account"), false)}, true
			} else if imageIDs, _, prepared, perr := p.prepareNativeImages(ctx, req, resolved, acct.ID, token, acct.UserID, device, imageKey, tail); perr == nil {
				attachedIndex, _ := upstream.LastUserImage(prepared)
				blocks := upstream.RenderMessageBlocks(prepared, historyRefs, attachedIndex)
				if sys := systemMessagesForResume(req.Messages); len(sys) > 0 {
					blocks = append(upstream.RenderMessageBlocks(sys, nil, -1), blocks...)
				}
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
				delete(body, "message_origin")
				body["user_id"] = acct.UserID
				body["device_id"] = device.DeviceID
				body["extra"] = map[string]any{"auth_token": token, "user_scope": "marscode"}
				stream, ok := p.startNativeV3Stream(ctx, req, acct, token, device, convKey, modelKeyStr, turn, body, upstream.NativeCreatePath, false, backMap, subagent, retries, true, fullFallback, resumeLease)
				if !ok {
					resumeLease()
				}
				return stream, ok
			}
			resumeLease()
		}
	}
	imageIDs, _, replayMessages, err := p.prepareNativeImages(ctx, req, resolved, acct.ID, token, acct.UserID, device, imageKey, nil)
	if err != nil {
		return nil, false
	}
	// 闸值换号（绑定账号余额低于闸值而主动换号）时，新账号没有服务端上下文，
	// 全量重放前先做网关侧压缩：保留 system 与最近轮次，旧历史压成短片段，避免直接被字节墙裁掉中间。
	localCompressed := false
	if p.shouldCompressSwitch(ctx, convKey, acct.ID) {
		if compressed, changed := compressReplayMessages(replayMessages); changed {
			replayMessages = compressed
			localCompressed = true
			log.Printf("[trae] native v3 switch compress: conv=%s messages=%d", convKey, len(replayMessages))
		}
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
	contextPartial := limit > 0 && limit < promptChars
	prompt, _ := joinReplayPromptSized(blocks, limit, promptBytes, promptChars, convKey)
	if rules := promptRules(choice, req.ParallelToolCalls, entries); rules != "" {
		prompt += rules
	}
	if rebuild && retryNote != "" {
		prompt += retryNote
	}
	convID := randomHex(12)
	turn := &upstream.NativeTurn{ConversationID: convID, SessionID: convID, RequestSeq: 1, Protocol: "v3", LocalCompressed: localCompressed}
	body := upstream.NativeCreateBody(resolved, p.cfg, device, convID, prompt, entries, req.ReasoningEffort, imageIDs, convID)
	body["user_id"] = acct.UserID
	body["device_id"] = device.DeviceID
	body["extra"] = map[string]any{"auth_token": token, "user_scope": "marscode"}
	return p.startNativeV3Stream(ctx, req, acct, token, device, convKey, modelKeyStr, turn, body, upstream.NativeCreatePath, false, backMap, subagent, retries, contextPartial, fullFallback, nil)
}

func clientToolDeclared(tools []model.Tool, name string) bool {
	for _, t := range tools {
		if t.Function.Name == name {
			return true
		}
	}
	return false
}

// mergeUndeclaredCommitPending 把上一轮未下发给客户端的未声明调用并入本次 commit：
// 客户端只会回传已声明工具的结果，未声明调用不一起回灌结果就会在上游 task 里一直悬空。
func mergeUndeclaredCommitPending(session *upstream.NativeSession, matched []map[string]any, contents map[string]string, failed map[string]bool) []map[string]any {
	return mergeUndeclaredCommitPendingFor(session, matched, contents, failed, nil, nil)
}

func mergeUndeclaredCommitPendingFor(session *upstream.NativeSession, matched []map[string]any, contents map[string]string, failed map[string]bool, backMap map[string]string, subagent *upstream.SubagentTarget) []map[string]any {
	out := append([]map[string]any(nil), matched...)
	if session == nil {
		return out
	}
	seen := make(map[string]bool, len(matched))
	for _, item := range matched {
		seen[strValue(item["id"])] = true
	}
	for _, item := range session.Pending {
		callID := strValue(item["id"])
		if callID == "" || seen[callID] {
			continue
		}
		// 只给真正未下发给客户端的未声明调用补不可用结果；已声明工具缺结果不得伪造失败。
		if backMap != nil && upstream.NativeIsClientTool(strValue(item["name"]), strValue(item["arguments"]), backMap, subagent) {
			continue
		}
		seen[callID] = true
		out = append(out, item)
		contents[callID] = upstream.UnsupportedToolResult
		failed[callID] = true
	}
	return out
}

// filterUndeclaredToolTail 从尾事件里过滤掉未声明工具调用（其 ID 不在 allowedIDs 中）。
func filterUndeclaredToolTail(tail []map[string]any, allowedIDs map[string]bool) []map[string]any {
	out := make([]map[string]any, 0, len(tail))
	for _, ev := range tail {
		name, _ := ev["event"].(string)
		data, _ := ev["data"].(map[string]any)
		switch name {
		case "tool_call":
			if data == nil {
				continue
			}
			var kept []map[string]any
			switch list := data["tool_calls"].(type) {
			case []map[string]any:
				for _, tc := range list {
					if tc != nil && allowedIDs[strValue(tc["id"])] {
						kept = append(kept, tc)
					}
				}
			case []any:
				for _, raw := range list {
					if tc, ok := raw.(map[string]any); ok && tc != nil && allowedIDs[strValue(tc["id"])] {
						kept = append(kept, tc)
					}
				}
			}
			if len(kept) == 0 {
				continue
			}
			nextData := make(map[string]any, len(data))
			for k, v := range data {
				nextData[k] = v
			}
			nextData["tool_calls"] = kept
			nextEv := make(map[string]any, len(ev))
			for k, v := range ev {
				nextEv[k] = v
			}
			nextEv["data"] = nextData
			out = append(out, nextEv)
		case "tool_call_start":
			if data != nil {
				if tc, ok := data["tool_call"].(map[string]any); ok && tc != nil && !allowedIDs[strValue(tc["id"])] {
					continue
				}
			}
			out = append(out, ev)
		default:
			out = append(out, ev)
		}
	}
	return out
}

// pickV3ResumeSession 选出可做服务端续聊的已完成 V3 会话并占用其互斥租约：同账号、无待回传工具调用、
// 有服务端 history 引用、最后一条助手回复 cont_sig 一致且完整历史链 chain_sig 一致；忙碌候选自动跳过。
func (p *Provider) pickV3ResumeSession(sessions []*upstream.NativeSession, messages []model.Message, accountID string) (*upstream.NativeSession, func()) {
	if !p.nativeContinuationEnabled() {
		return nil, nil
	}
	for _, candidate := range sessions {
		if candidate == nil || candidate.AccountID != accountID || len(candidate.Pending) > 0 ||
			candidate.ConversationID == "" || len(candidate.HistoryIDs) == 0 || candidate.ContSig == "" || candidate.ChainSig == "" {
			continue
		}
		if _, ok := continuationTail(messages, candidate.ContSig, candidate.ChainSig); ok {
			if release := p.acquireUpstreamSession(candidate.AccountID, candidate.ConversationID); release != nil {
				return candidate, release
			}
		}
	}
	return nil, nil
}

// queryV3HistoryState 续聊前向服务端查询缺失的 history_id；失败时返回错误，调用方照常续聊。
func (p *Provider) queryV3HistoryState(ctx context.Context, acct *model.AccountRef, token string, device account.DeviceProfile, historyIDs []string) ([]string, error) {
	if p == nil || acct == nil || len(historyIDs) == 0 {
		return nil, nil
	}
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return upstream.NativeQueryHistoryState(qctx, p.client, p.cfg, p.endpoints, token, acct.UserID, device, historyIDs)
}

// syncV3HistoryState 把本轮新增的根代理 history_id 同步给服务端；失败只记日志，不阻断对话。
func (p *Provider) syncV3HistoryState(acct *model.AccountRef, token string, device account.DeviceProfile, received []string) {
	if p == nil || acct == nil || len(received) == 0 {
		return
	}
	syncCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := upstream.NativeSyncHistoryState(syncCtx, p.client, p.cfg, p.endpoints, token, acct.UserID, device, received); err != nil {
		log.Printf("[trae] native v3 sync_history_state failed: received=%d err=%v", len(received), err)
	}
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
// contextPartial 表示本轮发往上游的 prompt 只是客户端请求的一部分（服务端续聊只发尾段，或全量重放被预算裁剪），
// 上游上报的 prompt_tokens 才是模型真实上下文，网关据此豁免 inputFloor。
func (p *Provider) startNativeV3Stream(ctx context.Context, req *model.ChatRequest, acct *model.AccountRef, token string, device account.DeviceProfile, convKey, modelKeyStr string, turn *upstream.NativeTurn, body map[string]any, path string, isCommit bool, backMap map[string]string, subagent *upstream.SubagentTarget, retries int, contextPartial bool, fullFallback func() (model.ChatStream, error), leaseRelease func()) (model.ChatStream, bool) {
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
	s := &nativeChatStream{out: make(chan model.ChatEvent, 32), cancel: cancel, ctx: streamCtx, channel: "v3", usageID: turn.UsageID(), convID: turn.ConversationID, leaseRelease: leaseRelease}
	// 续接轮次回退文本桥时清理旧 V3 会话（含 pending），避免后续新工具结果再次匹配旧 pending 重复提交。
	cleanupFallbackSession := func() {
		if p == nil || p.nativeSessions == nil || !isCommit {
			return
		}
		saveCtx, saveCancel := context.WithTimeout(context.Background(), 3*time.Second)
		p.clearNativeSessions(saveCtx, convKey, acct.ID, "v3", turn.ConversationID)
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
		defer s.releaseLease()
		currentTurn := turn
		currentBody := body
		currentPath := path
		currentRetries := retries
		autoRounds := 0
		turnHistoryStart := len(currentTurn.HistoryIDs)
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
		// localCompressed：本轮全量重放走了网关侧换号压缩，用量事件要和上游压缩一样标绿（ContextCompacted）。
		localCompressed := turn.LocalCompressed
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
					if contextPartial && outEv.Usage != nil {
						outEv.ContextPartial = true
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
			if streamCompacted || localCompressed {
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
						p.clearNativeSessions(streamCtx, convKey, acct.ID, "v3", currentTurn.ConversationID)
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
						p.clearNativeSessions(streamCtx, convKey, acct.ID, "v3", currentTurn.ConversationID)
					}
					if code == "history_missing" {
						// 服务端找不到上下文：清掉本账号的坏会话，错误交给网关换号后裁切重放。
						p.clearNativeSessions(streamCtx, convKey, acct.ID, "v3", currentTurn.ConversationID)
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
					if (streamCompacted || localCompressed) && outEv.Usage != nil {
						outEv.ContextCompacted = true
					}
					if contextPartial && outEv.Usage != nil {
						outEv.ContextPartial = true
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
					internalTool := (clientName == upstream.ViewImageName && !clientToolDeclared(req.Tools, upstream.ViewImageName)) ||
						(clientName == upstream.ReadToolResultName && !clientToolDeclared(req.Tools, upstream.ReadToolResultName))
					if internalTool {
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
			allowedIDs := map[string]bool{}
			for _, item := range currentTurn.Pending {
				clientName, _ := upstream.NativeClientCall(strValue(item["name"]), strValue(item["arguments"]), backMap)
				if declared[clientName] {
					allowedIDs[strValue(item["id"])] = true
				}
			}
			// currentTurn.Pending 保留未声明调用以便随下轮客户端工具结果一并 commit 闭环；
			// 下发给客户端的 tail 里剔除未声明调用，避免客户端收到未定义工具。
			finalOut, hadError := translateTail(filterUndeclaredToolTail(tail, allowedIDs))
			// 服务端续聊握手：一段请求（含内部代答子轮）结束后异步同步新增的根 history_id，不增加尾延迟。
			if p.nativeContinuationEnabled() && !hadError && len(currentTurn.HistoryIDs) > turnHistoryStart {
				newIDs := append([]string(nil), currentTurn.HistoryIDs[turnHistoryStart:]...)
				go p.syncV3HistoryState(acct, token, device, newIDs)
			}
			if p.billing != nil && billingUsage != nil && !hadError {
				usageRecorded = true
				weight := nativeBillingWeight(p.db, currentTurn.BilledPromptTokens, currentTurn.BilledCachedTokens, currentTurn.BilledCompletionTokens)
				afterCtx, afterCancel := context.WithTimeout(context.Background(), 3*time.Second)
				p.billing.After(afterCtx, billingSessionID, req.RequestID, billingUsage.PromptTokens, billingUsage.PromptTokens, weight, billingUsage.CompletionTokens, billingUsage.CachedTokens)
				afterCancel()
			}
			saveCtx, saveCancel := context.WithTimeout(context.Background(), 3*time.Second)
			contSig, chainSig := "", ""
			if p.nativeContinuationEnabled() {
				replyText := s.textSnapshot()
				contSig = assistantTextSig(replyText)
				if contSig != "" {
					chainSig = historyChainSigWithReply(req.Messages, replyText)
				}
			}
			if len(currentTurn.Pending) > 0 {
				chainSig = upstream.PendingSessionBaseSig(req.Messages, currentTurn.Pending)
			}
			if hadError || !currentTurn.Completed {
				// 断流/出错轮次不得把半截 Pending 覆盖到会话上；commit 不确定是否已被上游消费时同样清掉本地 pending，强制下轮全量重建。
				p.clearNativeSessions(saveCtx, convKey, acct.ID, "v3", currentTurn.ConversationID)
				saveCancel()
				for _, outEv := range finalOut {
					s.emit(outEv)
				}
				return
			}
			p.persistNativeSession(saveCtx, convKey, currentTurn.ConversationID, currentTurn.TaskID, currentTurn.AgentRunID, acct.ID, currentTurn.RequestSeq, currentTurn.Pending, "v3", "", currentTurn.SessionID, currentTurn.HistoryIDs, nil, nil, false, req.ConversationFamily, modelKeyStr, contSig, chainSig)
			// 隐式会话第 1 轮：网关按不含助手回复的「临时键」计算 convKey，而第 2 轮请求历史里已带上助手回复，
			// 网关会算出不同的「完整键」。这里用本轮实际回复按同一材料重算完整键，再落一份同样的会话，
			// 并补上会话粘性绑定，保证第 2 轮起能接上同一服务端会话。
			if fullKey, ok := p.postReplyConversationKey(req, s.textSnapshot()); ok && fullKey != convKey {
				p.persistNativeSession(saveCtx, fullKey, currentTurn.ConversationID, currentTurn.TaskID, currentTurn.AgentRunID, acct.ID, currentTurn.RequestSeq, currentTurn.Pending, "v3", "", currentTurn.SessionID, currentTurn.HistoryIDs, nil, nil, false, req.ConversationFamily, modelKeyStr, contSig, chainSig)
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
			p.clearNativeSessions(ctx, convKey, acct.ID, "v3", turn.ConversationID)
		}
		return &firstErrorStream{err: first.Err}, true
	}
	return &peekedStream{inner: s, first: &first}, true
}
