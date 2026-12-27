package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/provider"
)

func (g *Gateway) handleSessions(w http.ResponseWriter, r *http.Request) {
	g.metrics.RequestsTotal.Add(1)
	auth, apiErr := g.authorize(r)
	if apiErr != nil {
		g.writeError(w, r, apiErr)
		return
	}
	defer auth.ReleaseQuota()
	if !auth.allows("chat") {
		g.writeError(w, r, model.NewAPIError(http.StatusForbidden, "scope_denied", "api key scope denied"))
		return
	}
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/sessions/"), "/")
	if path == "" {
		g.writeError(w, r, model.NewAPIError(http.StatusNotFound, "not_found", "session not found"))
		return
	}
	parts := strings.Split(path, "/")
	sessionID := parts[0]
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}
	if action == "" {
		switch r.Method {
		case http.MethodGet:
			g.getSession(w, r, auth, sessionID)
		case http.MethodDelete:
			g.deleteSession(w, r, auth, sessionID)
		default:
			g.writeError(w, r, model.NewAPIError(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed"))
		}
		return
	}
	if r.Method != http.MethodPost {
		g.writeError(w, r, model.NewAPIError(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed"))
		return
	}
	switch action {
	case "stop":
		g.stopSession(w, r, auth, sessionID)
	case "compact":
		g.compactSession(w, r, auth, sessionID)
	default:
		g.writeError(w, r, model.NewAPIError(http.StatusNotFound, "not_found", "not found"))
	}
}

// sessionProvider 选取第一个实现 SessionProvider 能力的后端（优先 trae）。
func (g *Gateway) sessionProvider() (provider.Provider, provider.SessionProvider, bool) {
	if g == nil || g.reg == nil {
		return nil, nil, false
	}
	if p, ok := g.reg.Get("trae"); ok {
		if sp, ok := p.(provider.SessionProvider); ok {
			return p, sp, true
		}
	}
	for _, p := range g.reg.List() {
		if sp, ok := p.(provider.SessionProvider); ok {
			return p, sp, true
		}
	}
	return nil, nil, false
}

func sessionCapabilityUnavailable() *model.APIError {
	return model.NewAPIError(http.StatusServiceUnavailable, "capability_unavailable", "session capability unavailable")
}

func sessionNamespace(auth *Auth) string {
	if auth == nil {
		return ""
	}
	if auth.KeyID != "" {
		return auth.KeyID
	}
	return auth.KeyName
}

func (g *Gateway) sessionKey(ctx context.Context, sessionID string, auth *Auth) (string, error) {
	if asUUID(sessionID) == "" {
		return "", errors.New("session_id is required")
	}
	_, sp, ok := g.sessionProvider()
	if !ok {
		return "", sessionCapabilityUnavailable()
	}
	return sp.ResolveSessionKey(ctx, sessionID, sessionNamespace(auth)), nil
}

func sessionSummary(s model.NativeSessionInfo) map[string]any {
	pendingNames := append([]string{}, s.PendingTools...)
	protocolName := s.Protocol
	if protocolName == "" {
		protocolName = "v3"
	}
	return map[string]any{
		"branch_id":        s.ConversationID,
		"protocol":         protocolName,
		"context_id":       s.ContextID,
		"user_message_id":  s.UserMessageID,
		"pending_count":    len(pendingNames),
		"pending_tools":    pendingNames,
		"history_id_count": s.HistoryIDCount,
		"history_count":    s.HistoryCount,
		"after_compaction": s.AfterCompaction,
		"account_id":       s.AccountID,
		"updated_at":       s.UpdatedAt,
	}
}

func (g *Gateway) pickSessions(ctx context.Context, sessionID, branchID string, auth *Auth) (string, []model.NativeSessionInfo, *model.APIError) {
	key, err := g.sessionKey(ctx, sessionID, auth)
	if err != nil {
		var apiErr *model.APIError
		if errors.As(err, &apiErr) && apiErr != nil {
			return "", nil, apiErr
		}
		return "", nil, model.NewAPIError(http.StatusBadRequest, "invalid_request", err.Error())
	}
	_, sp, ok := g.sessionProvider()
	if !ok {
		return key, nil, sessionCapabilityUnavailable()
	}
	sessions, listErr := sp.ListSessions(ctx, key)
	if listErr != nil {
		var apiErr *model.APIError
		if errors.As(listErr, &apiErr) && apiErr != nil {
			return key, nil, apiErr
		}
		return key, nil, model.NewAPIError(http.StatusInternalServerError, "internal_error", listErr.Error())
	}
	branchID = strings.TrimSpace(branchID)
	if branchID != "" {
		filtered := make([]model.NativeSessionInfo, 0, len(sessions))
		for _, s := range sessions {
			if s.ConversationID == branchID {
				filtered = append(filtered, s)
			}
		}
		sessions = filtered
	}
	if len(sessions) == 0 {
		return key, nil, model.NewAPIError(http.StatusNotFound, "not_found", "session not found")
	}
	return key, sessions, nil
}

func (g *Gateway) getSession(w http.ResponseWriter, r *http.Request, auth *Auth, sessionID string) {
	key, sessions, apiErr := g.pickSessions(r.Context(), sessionID, "", auth)
	if apiErr != nil {
		g.writeError(w, r, apiErr)
		return
	}
	summaries := make([]map[string]any, 0, len(sessions))
	for _, s := range sessions {
		summaries = append(summaries, sessionSummary(s))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "trae.session", "session_id": sessionID,
		"conversation_key": key, "sessions": summaries,
	})
}

func (g *Gateway) deleteSession(w http.ResponseWriter, r *http.Request, auth *Auth, sessionID string) {
	key, err := g.sessionKey(r.Context(), sessionID, auth)
	if err != nil {
		var apiErr *model.APIError
		if errors.As(err, &apiErr) && apiErr != nil {
			g.writeError(w, r, apiErr)
			return
		}
		g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_request", err.Error()))
		return
	}
	_, sp, ok := g.sessionProvider()
	if !ok {
		g.writeError(w, r, sessionCapabilityUnavailable())
		return
	}
	deleted := 0
	if count, clearErr := sp.ClearSessions(r.Context(), key); clearErr == nil {
		deleted = count
	}
	if g.db != nil && g.db.Write() != nil {
		_, _ = g.db.Write().ExecContext(r.Context(), "DELETE FROM conversation_images WHERE conversation_key = ?", key)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "trae.session.deleted", "session_id": sessionID, "deleted": deleted,
	})
}

func (g *Gateway) readJSONBody(r *http.Request) (map[string]any, *model.APIError) {
	var maxBytes int64
	if g.cfg != nil {
		maxBytes = g.cfg.MaxRequestBytes
	}
	var reader io.Reader = r.Body
	if maxBytes > 0 {
		reader = io.LimitReader(r.Body, maxBytes+1)
	}
	raw, err := io.ReadAll(reader)
	if err != nil {
		return nil, model.NewAPIError(http.StatusBadRequest, "invalid_request", "invalid request body")
	}
	if maxBytes > 0 && int64(len(raw)) > maxBytes {
		return nil, model.NewAPIError(http.StatusRequestEntityTooLarge, "request_too_large", "request body too large")
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return map[string]any{}, nil
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(trimmed), &body); err != nil || body == nil {
		return nil, model.NewAPIError(http.StatusBadRequest, "invalid_json", "invalid JSON body")
	}
	return body, nil
}

func (g *Gateway) stopSession(w http.ResponseWriter, r *http.Request, auth *Auth, sessionID string) {
	body, apiErr := g.readJSONBody(r)
	if apiErr != nil {
		g.writeError(w, r, apiErr)
		return
	}
	action := strings.ToLower(strings.TrimSpace(anyString(body["action"])))
	if action == "" {
		action = "cancel"
	}
	if action != "cancel" && action != "finish" {
		g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_request", "action must be cancel or finish"))
		return
	}
	branchID := strings.TrimSpace(anyString(body["branch_id"]))
	key, err := g.sessionKey(r.Context(), sessionID, auth)
	if err != nil {
		var apiErr *model.APIError
		if errors.As(err, &apiErr) && apiErr != nil {
			g.writeError(w, r, apiErr)
			return
		}
		g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_request", err.Error()))
		return
	}
	_, sp, ok := g.sessionProvider()
	if !ok {
		g.writeError(w, r, sessionCapabilityUnavailable())
		return
	}
	results, stopErr := sp.StopSession(r.Context(), key, branchID, action)
	if stopErr != nil {
		var apiErr *model.APIError
		if errors.As(stopErr, &apiErr) && apiErr != nil {
			g.writeError(w, r, apiErr)
			return
		}
		g.writeError(w, r, model.NewAPIError(http.StatusBadGateway, "stop_failed", stopErr.Error()))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "trae.session.stop", "session_id": sessionID, "action": action, "results": results,
	})
}

func (g *Gateway) compactSession(w http.ResponseWriter, r *http.Request, auth *Auth, sessionID string) {
	body, apiErr := g.readJSONBody(r)
	if apiErr != nil {
		g.writeError(w, r, apiErr)
		return
	}
	branchID := strings.TrimSpace(anyString(body["branch_id"]))
	prompt := anyString(body["prompt"])
	if strings.TrimSpace(prompt) == "" {
		prompt = "请压缩以上历史，保留关键信息与当前任务上下文。"
	}
	key, err := g.sessionKey(r.Context(), sessionID, auth)
	if err != nil {
		var apiErr *model.APIError
		if errors.As(err, &apiErr) && apiErr != nil {
			g.writeError(w, r, apiErr)
			return
		}
		g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_request", err.Error()))
		return
	}
	_, sp, ok := g.sessionProvider()
	if !ok {
		g.writeError(w, r, sessionCapabilityUnavailable())
		return
	}
	compacted, compactErr := sp.CompactSession(r.Context(), key, branchID, prompt)
	if compactErr != nil {
		var apiErr *model.APIError
		if errors.As(compactErr, &apiErr) && apiErr != nil {
			g.writeError(w, r, apiErr)
			return
		}
		g.writeError(w, r, model.NewAPIError(http.StatusBadGateway, "compact_failed", compactErr.Error()))
		return
	}
	payload := map[string]any{"object": "trae.session.compact", "session_id": sessionID}
	for _, field := range []string{"branch_id", "context_id", "history_ids", "updated", "after_compaction"} {
		if value, ok := compacted[field]; ok {
			payload[field] = value
		}
	}
	writeJSON(w, http.StatusOK, payload)
}
