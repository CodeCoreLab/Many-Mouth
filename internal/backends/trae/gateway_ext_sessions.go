package trae

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/security"
)

// --- SessionProvider ---

func (p *Provider) gatewaySessionStore() *upstream.NativeSessionStore {
	if p == nil || p.db == nil {
		return nil
	}
	return upstream.NewNativeSessionStore(p.db)
}

// ResolveSessionKey 把外部会话 ID 解析成内部会话键（含 namespace 作用域与已有记录探测）。
func (p *Provider) ResolveSessionKey(ctx context.Context, externalID, namespace string) string {
	external := security.AsUUID(externalID)
	if external == "" {
		return ""
	}
	scoped := security.ScopedSessionKey(external, namespace)
	st := p.gatewaySessionStore()
	if st == nil {
		return scoped
	}
	if scoped != "" {
		if list, err := st.ListMeta(ctx, scoped); err == nil && len(list) > 0 {
			return scoped
		}
	}
	if list, err := st.ListMeta(ctx, external); err == nil && len(list) > 0 {
		return external
	}
	if scoped != "" {
		return scoped
	}
	return external
}

// ListSessions 返回内部会话键下的原生会话摘要。
func (p *Provider) ListSessions(ctx context.Context, conversationKey string) ([]model.NativeSessionInfo, error) {
	st := p.gatewaySessionStore()
	if st == nil {
		return []model.NativeSessionInfo{}, nil
	}
	sessions, err := st.List(ctx, conversationKey)
	if err != nil {
		return nil, err
	}
	out := make([]model.NativeSessionInfo, 0, len(sessions))
	for _, s := range sessions {
		if s == nil {
			continue
		}
		pendingNames := make([]string, 0, len(s.Pending))
		for _, item := range s.Pending {
			pendingNames = append(pendingNames, stringValue(item["name"]))
		}
		protocolName := s.Protocol
		if protocolName == "" {
			protocolName = "v3"
		}
		out = append(out, model.NativeSessionInfo{
			ConversationID:  s.ConversationID,
			Protocol:        protocolName,
			ContextID:       s.ContextID,
			UserMessageID:   s.UserMessageID,
			PendingTools:    pendingNames,
			HistoryIDCount:  len(s.HistoryIDs),
			HistoryCount:    len(s.Histories),
			AfterCompaction: s.AfterCompaction,
			AccountID:       s.AccountID,
			UpdatedAt:       s.UpdatedAt,
		})
	}
	return out, nil
}

// ClearSessions 删除内部会话键下的原生会话，返回删除条数。
func (p *Provider) ClearSessions(ctx context.Context, conversationKey string) (int, error) {
	st := p.gatewaySessionStore()
	if st == nil {
		return 0, nil
	}
	deleted := 0
	if sessions, err := st.ListMeta(ctx, conversationKey); err == nil {
		deleted = len(sessions)
	}
	if err := st.Clear(ctx, conversationKey, ""); err != nil {
		return deleted, err
	}
	return deleted, nil
}

// StopSession 对指定分支（空表示全部分支）执行 cancel/finish，返回每条分支的结果。
func (p *Provider) StopSession(ctx context.Context, conversationKey, branchID, action string) ([]map[string]any, error) {
	action = strings.ToLower(strings.TrimSpace(action))
	if action == "" {
		action = "cancel"
	}
	if action != "cancel" && action != "finish" {
		return nil, model.NewAPIError(http.StatusBadRequest, "invalid_request", "action must be cancel or finish")
	}
	st := p.gatewaySessionStore()
	if st == nil {
		return nil, model.NewAPIError(http.StatusNotFound, "not_found", "session not found")
	}
	sessions, err := st.ListMeta(ctx, conversationKey)
	if err != nil {
		return nil, model.NewAPIError(http.StatusInternalServerError, "internal_error", err.Error())
	}
	branchID = strings.TrimSpace(branchID)
	if branchID != "" {
		filtered := make([]*upstream.NativeSession, 0, len(sessions))
		for _, s := range sessions {
			if s != nil && s.ConversationID == branchID {
				filtered = append(filtered, s)
			}
		}
		sessions = filtered
	}
	if len(sessions) == 0 {
		return nil, model.NewAPIError(http.StatusNotFound, "not_found", "session not found")
	}
	results := make([]map[string]any, 0, len(sessions))
	for _, session := range sessions {
		if session == nil {
			continue
		}
		protocolName := session.Protocol
		if protocolName == "" {
			protocolName = "v3"
		}
		entry := map[string]any{
			"branch_id": session.ConversationID, "protocol": protocolName,
			"context_id": session.ContextID, "action": action, "ok": false,
		}
		if session.Protocol != "v5" || session.ContextID == "" {
			entry["error"] = "session has no v5 context"
			results = append(results, entry)
			continue
		}
		if session.AccountID == "" {
			entry["error"] = "session has no account"
			results = append(results, entry)
			continue
		}
		userID, token, device, credErr := p.sessionAccountCredentials(ctx, session.AccountID)
		if credErr != nil {
			entry["error"] = credErr.Error()
			results = append(results, entry)
			continue
		}
		ok := upstream.V5Stop(ctx, p.client, p.cfg, p.endpoints, token, userID, device, session.ContextID, action)
		entry["ok"] = ok
		results = append(results, entry)
	}
	return results, nil
}

// CompactSession 压缩指定会话的历史，返回含 branch_id/context_id/history_ids/updated/after_compaction 的结果。
func (p *Provider) CompactSession(ctx context.Context, conversationKey, branchID, prompt string) (map[string]any, error) {
	if strings.TrimSpace(prompt) == "" {
		prompt = "请压缩以上历史，保留关键信息与当前任务上下文。"
	}
	st := p.gatewaySessionStore()
	if st == nil {
		return nil, model.NewAPIError(http.StatusNotFound, "not_found", "session not found")
	}
	sessions, err := st.List(ctx, conversationKey)
	if err != nil {
		return nil, model.NewAPIError(http.StatusInternalServerError, "internal_error", err.Error())
	}
	branchID = strings.TrimSpace(branchID)
	if branchID != "" {
		filtered := make([]*upstream.NativeSession, 0, len(sessions))
		for _, s := range sessions {
			if s != nil && s.ConversationID == branchID {
				filtered = append(filtered, s)
			}
		}
		sessions = filtered
	}
	if len(sessions) == 0 {
		return nil, model.NewAPIError(http.StatusNotFound, "not_found", "session not found")
	}
	var session *upstream.NativeSession
	for _, item := range sessions {
		if item != nil && item.Protocol == "v5" && item.ContextID != "" && len(item.HistoryIDs) > 0 {
			session = item
			break
		}
	}
	if session == nil {
		return nil, model.NewAPIError(http.StatusConflict, "session_no_context", "session has no v5 context to compact")
	}
	turn := map[string]any{
		"user_message_id": "m_" + randomHex(8),
		"conversation_id": session.ConversationID,
		"agent_run_id":    session.AgentRunID,
	}
	compactBody := map[string]any{
		"context_id":      session.ContextID,
		"history_id_list": session.HistoryIDs,
		"turn":            turn,
		"prompt_source": map[string]any{
			"history_id_list": session.HistoryIDs,
			"input": map[string]any{
				"user_message": map[string]any{
					"messages": upstream.V5TextMessages(prompt),
				},
			},
			"intent_result": map[string]any{},
		},
	}
	if session.AccountID == "" {
		return nil, model.NewAPIError(http.StatusConflict, "session_no_account", "session has no account")
	}
	userID, token, device, credErr := p.sessionAccountCredentials(ctx, session.AccountID)
	if credErr != nil {
		return nil, model.NewAPIError(http.StatusNotFound, "session_account_not_found", credErr.Error())
	}
	updates, err := upstream.V5Compact(ctx, p.client, p.cfg, p.endpoints, token, userID, device, compactBody)
	if err != nil {
		var unavailable *upstream.NativeUnavailable
		if errors.As(err, &unavailable) {
			return nil, model.NewAPIError(http.StatusConflict, "native_unavailable", unavailable.Error())
		}
		status := http.StatusBadGateway
		var upErr *upstream.UpstreamError
		if errors.As(err, &upErr) && upErr.Status > 0 {
			status = upErr.Status
		}
		return nil, model.NewAPIError(status, "compact_failed", err.Error())
	}
	updateMap := map[string]map[string]any{}
	updatedList := make([]map[string]any, 0, len(updates))
	for _, item := range updates {
		if item == nil {
			continue
		}
		historyID := stringValue(item["history_id"])
		updateMap[historyID] = item
		updatedList = append(updatedList, map[string]any{
			"history_id":  historyID,
			"token_usage": intValue(item["token_usage"]),
			"summary":     stringValue(item["summary"]),
		})
	}
	newHistories := make([]map[string]any, 0, len(session.Histories))
	for _, entry := range session.Histories {
		copyEntry := map[string]any{}
		for k, v := range entry {
			copyEntry[k] = v
		}
		if update, ok := updateMap[stringValue(copyEntry["history_id"])]; ok {
			copyEntry["summary"] = stringValue(update["summary"])
			copyEntry["token_usage"] = intValue(update["token_usage"])
		}
		newHistories = append(newHistories, copyEntry)
	}
	updatedSession := *session
	updatedSession.Histories = newHistories
	updatedSession.AfterCompaction = true
	_ = st.Save(ctx, &updatedSession)
	return map[string]any{
		"branch_id": session.ConversationID, "context_id": session.ContextID,
		"history_ids": session.HistoryIDs, "updated": updatedList, "after_compaction": true,
	}, nil
}
