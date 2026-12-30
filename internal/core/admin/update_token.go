package admin

import (
	"context"
	"net/http"
	"strings"

	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/update"
)

// loadGitHubToken 启动时从 settings 读取 GitHub Token（兼容密文与明文）。
func (a *Admin) loadGitHubToken() {
	if a.db == nil || a.db.Read() == nil {
		return
	}
	raw, ok, err := a.db.GetSetting(context.Background(), update.GitHubTokenKey)
	if err != nil || !ok {
		return
	}
	token := strings.TrimSpace(raw)
	if token != "" && a.box != nil {
		if plain, decErr := a.box.Decrypt(token); decErr == nil {
			token = strings.TrimSpace(plain)
		} else if strings.HasPrefix(token, "v1.") {
			token = ""
		}
	}
	update.SetGitHubToken(token)
}

// handleUpdateToken 读写检查更新使用的 GitHub Token；只返回是否已配置，不回传明文。
func (a *Admin) handleUpdateToken(w http.ResponseWriter, r *http.Request, userID string) {
	switch r.Method {
	case http.MethodGet:
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "configured": update.GitHubToken() != "",
		})
	case http.MethodPost:
		if a.selfUpdateDisabled() {
			writeAdminError(w, http.StatusForbidden, a.selfUpdateDisabledMessage())
			return
		}
		var body struct {
			Token string `json:"token"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		token := strings.TrimSpace(body.Token)
		if len(token) > 512 || strings.ContainsAny(token, " \t\r\n") {
			writeAdminError(w, http.StatusBadRequest, "GitHub Token 格式无效")
			return
		}
		if a.db == nil || a.db.Write() == nil {
			writeAdminError(w, http.StatusInternalServerError, "database unavailable")
			return
		}
		if token == "" {
			if _, err := a.db.Write().ExecContext(r.Context(), "DELETE FROM settings WHERE key = ?", update.GitHubTokenKey); err != nil {
				writeAdminError(w, http.StatusInternalServerError, "保存失败")
				return
			}
			update.SetGitHubToken("")
			a.audit(userID, "update_github_token", "cleared")
			adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "configured": false})
			return
		}
		stored := token
		if a.box != nil {
			enc, err := a.box.Encrypt(token)
			if err != nil {
				writeAdminError(w, http.StatusInternalServerError, "加密失败")
				return
			}
			stored = enc
		}
		if err := a.db.SetSetting(r.Context(), update.GitHubTokenKey, stored); err != nil {
			writeAdminError(w, http.StatusInternalServerError, "保存失败")
			return
		}
		update.SetGitHubToken(token)
		a.audit(userID, "update_github_token", "configured")
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "configured": true})
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}
