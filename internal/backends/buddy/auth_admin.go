package buddy

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/adminapi"
)

// authHandler 暴露 buddy 原生账号鉴权接口（相对路径 /auth/...）。
// 响应只包含账号元信息，绝不返回访问令牌或刷新令牌。
func (p *Provider) authHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.auth == nil || !p.auth.Available() {
			adminapi.WriteError(w, http.StatusServiceUnavailable, "buddy account pool unavailable")
			return
		}
		path := strings.TrimSuffix(r.URL.Path, "/")
		switch {
		case path == "/auth/login/start":
			p.handleAuthLoginStart(w, r)
		case path == "/auth/login/poll":
			p.handleAuthLoginPoll(w, r)
		case path == "/auth/import":
			p.handleAuthImport(w, r)
		default:
			adminapi.WriteError(w, http.StatusNotFound, "not found")
		}
	})
}

// handleAuthLoginStart 建态并返回登录页地址；浏览器登录由调用方完成。
// 请求体可选 {"pool_id":"..."}：登录请求经该号池绑定的出口发出，登录成功后账号进该池。
func (p *Provider) handleAuthLoginStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		PoolID string `json:"pool_id"`
	}
	if err := adminapi.DecodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
		adminapi.WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	poolID := strings.TrimSpace(body.PoolID)
	if poolID != "" {
		pool, err := p.getPool(r.Context(), poolID)
		if err != nil {
			adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if pool == nil {
			adminapi.WriteError(w, http.StatusNotFound, "账号池不存在")
			return
		}
	}
	sess, err := p.auth.Start(r.Context(), poolID)
	if err != nil {
		adminapi.WriteError(w, http.StatusBadGateway, err.Error())
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "state": sess.State, "auth_url": sess.AuthURL,
		"endpoint": sess.Endpoint, "status": sess.Status, "expires_at": sess.ExpiresAt,
		"pool_id": sess.PoolID,
	})
}

// handleAuthLoginPoll 只读登录态会话，不触发任何上游请求。
func (p *Provider) handleAuthLoginPoll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	if state == "" {
		adminapi.WriteError(w, http.StatusBadRequest, "state is required")
		return
	}
	sess, err := p.auth.Status(r.Context(), state)
	if err != nil {
		adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sess == nil {
		adminapi.WriteError(w, http.StatusNotFound, "login session not found")
		return
	}
	payload := map[string]any{
		"ok": true, "state": sess.State, "status": sess.Status, "auth_url": sess.AuthURL,
		"account_id": sess.AccountID, "error": sess.Error,
		"created_at": sess.CreatedAt, "expires_at": sess.ExpiresAt, "updated_at": sess.UpdatedAt,
	}
	if sess.AccountID != "" {
		if rec, err := p.accounts.Get(r.Context(), sess.AccountID); err == nil && rec != nil {
			payload["account"] = authAccountPayload(*rec)
		}
	}
	adminapi.WriteJSON(w, http.StatusOK, payload)
}

func isTruthy(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func authAccountPayload(rec account.Record) map[string]any {
	return map[string]any{
		"id": rec.ID, "uid": rec.UID, "label": rec.Label, "nickname": rec.Nickname,
		"domain": rec.Domain, "enterprise_id": rec.EnterpriseID, "account_type": rec.AccountType,
		"endpoint": rec.Endpoint, "status": rec.Status, "status_reason": rec.StatusReason,
		"cooldown_until": rec.CooldownUntil, "model_requests_enabled": rec.ModelRequestsEnabled,
		"token_expires_at": rec.TokenExpiresAt, "refresh_expires_at": rec.RefreshExpiresAt,
		"issued_at": rec.IssuedAt, "last_used_at": rec.LastUsedAt,
		"last_refreshed_at": rec.LastRefreshedAt, "last_login_at": rec.LastLoginAt,
		"last_error": rec.LastError, "created_at": rec.CreatedAt, "updated_at": rec.UpdatedAt,
		"has_refresh_token": rec.HasRefreshToken,
	}
}
