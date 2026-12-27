package admin

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/security"
)

// --- 管理令牌 tma_ ---

const (
	tokenPrefix           = "tma_"
	adminTokenScopes      = "readonly,admin"
	tokenLastUsedThrottle = 60
)

func normalizeTokenScope(value string) string {
	scope := strings.ToLower(strings.TrimSpace(value))
	if scope == "admin" {
		return "admin"
	}
	return "readonly"
}

type adminTokenRow struct {
	ID             int64
	Name           string
	Prefix         string
	Scope          string
	Enabled        bool
	ExpiresAt      *int64
	CreatedAt      int64
	CreatedBy      string
	ServiceBackend string
	LastUsedAt     *int64
	LastUsedIP     string
}

func adminTokenPublic(row adminTokenRow) map[string]any {
	var expires any
	if row.ExpiresAt != nil && *row.ExpiresAt != 0 {
		expires = *row.ExpiresAt
	}
	var lastUsed any
	if row.LastUsedAt != nil && *row.LastUsedAt != 0 {
		lastUsed = *row.LastUsedAt
	}
	return map[string]any{
		"id":              row.ID,
		"name":            row.Name,
		"prefix":          row.Prefix,
		"scope":           normalizeTokenScope(row.Scope),
		"service_backend": row.ServiceBackend,
		"enabled":         row.Enabled,
		"expires_at":      expires,
		"created_at":      row.CreatedAt,
		"created_by":      row.CreatedBy,
		"last_used_at":    lastUsed,
		"last_used_ip":    row.LastUsedIP,
	}
}

func adminTokenFromMap(row map[string]any) adminTokenRow {
	r := adminTokenRow{
		ID:             asInt64(row["id"]),
		Name:           asString(row["name"]),
		Prefix:         asString(row["prefix"]),
		Scope:          normalizeTokenScope(asString(row["scope"])),
		ServiceBackend: strings.ToLower(strings.TrimSpace(asString(row["service_backend"]))),
		Enabled:        asBool(row["enabled"]),
		CreatedAt:      asInt64(row["created_at"]),
		CreatedBy:      asString(row["created_by"]),
		LastUsedIP:     asString(row["last_used_ip"]),
	}
	if v, ok := row["expires_at"]; ok && v != nil {
		n := asInt64(v)
		if n != 0 {
			r.ExpiresAt = &n
		}
	}
	if v, ok := row["last_used_at"]; ok && v != nil {
		n := asInt64(v)
		if n != 0 {
			r.LastUsedAt = &n
		}
	}
	return r
}

func (a *Admin) listAdminTokens(ctx context.Context) []map[string]any {
	out := []map[string]any{}
	if a.db == nil || a.db.Read() == nil {
		return out
	}
	rows, err := queryRowsMap(a.db.Read(), "SELECT * FROM admin_tokens ORDER BY id DESC")
	if err != nil {
		return out
	}
	for _, row := range rows {
		out = append(out, adminTokenPublic(adminTokenFromMap(row)))
	}
	return out
}

func (a *Admin) getAdminToken(ctx context.Context, id int64) map[string]any {
	if a.db == nil || a.db.Read() == nil {
		return nil
	}
	row, err := queryRowMap(a.db.Read(), "SELECT * FROM admin_tokens WHERE id = ?", id)
	if err != nil {
		return nil
	}
	return adminTokenPublic(adminTokenFromMap(row))
}

func (a *Admin) createAdminToken(ctx context.Context, name, scope, serviceBackend string, expiresAt *int64, createdBy string) (map[string]any, string, error) {
	token := tokenPrefix + security.NewToken(32)
	if token == tokenPrefix {
		token += randomID()
	}
	now := time.Now().Unix()
	name = truncateRunes(strings.TrimSpace(name), 64)
	var expires any
	if expiresAt != nil && *expiresAt != 0 {
		expires = *expiresAt
	}
	if a.db == nil || a.db.Write() == nil {
		return nil, "", errors.New("database unavailable")
	}
	normalizedBackend, _ := normalizeServiceBackend(serviceBackend)
	prefix := token
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	res, err := a.db.Write().ExecContext(ctx,
		"INSERT INTO admin_tokens(name, token_hash, prefix, scope, service_backend, enabled, expires_at, created_at, created_by) VALUES(?,?,?,?,?,1,?,?,?)",
		name, security.HashToken(token), prefix, normalizeTokenScope(scope), normalizedBackend, expires, now, truncateRunes(createdBy, 64),
	)
	if err != nil {
		return nil, "", err
	}
	id, _ := res.LastInsertId()
	record := a.getAdminToken(ctx, id)
	if record == nil {
		return nil, "", errors.New("admin token insert failed")
	}
	return record, token, nil
}

func (a *Admin) updateAdminToken(ctx context.Context, id int64, fields map[string]any) map[string]any {
	if a.db == nil || a.db.Write() == nil {
		return nil
	}
	sets := []string{}
	args := []any{}
	for _, key := range []string{"name", "scope", "service_backend", "enabled", "expires_at"} {
		raw, ok := fields[key]
		if !ok {
			continue
		}
		switch key {
		case "name":
			sets = append(sets, "name = ?")
			args = append(args, truncateRunes(strings.TrimSpace(asString(raw)), 64))
		case "scope":
			sets = append(sets, "scope = ?")
			args = append(args, normalizeTokenScope(asString(raw)))
		case "service_backend":
			normalized, _ := normalizeServiceBackend(asString(raw))
			sets = append(sets, "service_backend = ?")
			args = append(args, normalized)
		case "enabled":
			v := 0
			if asBool(raw) {
				v = 1
			}
			sets = append(sets, "enabled = ?")
			args = append(args, v)
		case "expires_at":
			sets = append(sets, "expires_at = ?")
			if raw == nil {
				args = append(args, nil)
			} else {
				n := asInt64(raw)
				if n == 0 {
					args = append(args, nil)
				} else {
					args = append(args, n)
				}
			}
		}
	}
	if len(sets) == 0 {
		return a.getAdminToken(ctx, id)
	}
	args = append(args, id)
	res, err := a.db.Write().ExecContext(ctx, "UPDATE admin_tokens SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...)
	if err != nil {
		return nil
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	return a.getAdminToken(ctx, id)
}

func (a *Admin) deleteAdminToken(ctx context.Context, id int64) bool {
	if a.db == nil || a.db.Write() == nil {
		return false
	}
	res, err := a.db.Write().ExecContext(ctx, "DELETE FROM admin_tokens WHERE id = ?", id)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func (a *Admin) resolveAdminToken(ctx context.Context, token string) (adminTokenRow, bool) {
	if !strings.HasPrefix(token, tokenPrefix) || len(token) < 12 || a.db == nil || a.db.Read() == nil {
		return adminTokenRow{}, false
	}
	digest := security.HashToken(token)
	rows, err := queryRowsMap(a.db.Read(), "SELECT * FROM admin_tokens WHERE prefix = ?", token[:12])
	if err != nil {
		return adminTokenRow{}, false
	}
	for _, row := range rows {
		if subtle.ConstantTimeCompare([]byte(asString(row["token_hash"])), []byte(digest)) == 1 {
			return adminTokenFromMap(row), true
		}
	}
	return adminTokenRow{}, false
}

func (a *Admin) adminTokenUsable(row adminTokenRow) bool {
	if !row.Enabled {
		return false
	}
	if row.ExpiresAt != nil && *row.ExpiresAt != 0 && *row.ExpiresAt <= time.Now().Unix() {
		return false
	}
	return true
}

func (a *Admin) touchAdminToken(ctx context.Context, id int64, ip string) {
	if a.db == nil || a.db.Read() == nil || a.db.Write() == nil {
		return
	}
	now := time.Now().Unix()
	row, err := queryRowMap(a.db.Read(), "SELECT last_used_at FROM admin_tokens WHERE id = ?", id)
	if err == nil && row != nil && row["last_used_at"] != nil {
		last := asInt64(row["last_used_at"])
		if last != 0 && now-last < tokenLastUsedThrottle {
			return
		}
	}
	_, _ = a.db.Write().ExecContext(ctx,
		"UPDATE admin_tokens SET last_used_at = ?, last_used_ip = ? WHERE id = ?",
		now, truncateRunes(ip, 64), id)
}

func (a *Admin) handleAccessTokens(w http.ResponseWriter, r *http.Request, userID string) {
	switch r.Method {
	case http.MethodGet:
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "items": a.listAdminTokens(r.Context())})
	case http.MethodPost:
		var body struct {
			Name           string `json:"name"`
			Scope          string `json:"scope"`
			ServiceBackend string `json:"service_backend"`
			ExpiresAt      *int64 `json:"expires_at"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		name := strings.TrimSpace(body.Name)
		if name == "" {
			writeAdminError(w, http.StatusBadRequest, "令牌名称不能为空")
			return
		}
		if _, ok := normalizeServiceBackend(body.ServiceBackend); !ok {
			writeAdminError(w, http.StatusBadRequest, "服务后端无效")
			return
		}
		record, token, err := a.createAdminToken(r.Context(), name, body.Scope, body.ServiceBackend, body.ExpiresAt, userID)
		if err != nil {
			writeAdminError(w, http.StatusInternalServerError, err.Error())
			return
		}
		a.audit(userID, "access_token_create", asString(record["name"]))
		out := map[string]any{"ok": true, "token": token}
		for k, v := range record {
			out[k] = v
		}
		adminapi.WriteJSON(w, http.StatusOK, out)
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (a *Admin) handleAccessTokenPatch(w http.ResponseWriter, r *http.Request, userID, idRaw string) {
	id, err := strconv.ParseInt(idRaw, 10, 64)
	if err != nil {
		writeAdminError(w, http.StatusNotFound, "令牌不存在")
		return
	}
	var fields map[string]any
	if err := decodeJSON(r, &fields); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if raw, ok := fields["name"]; ok && strings.TrimSpace(asString(raw)) == "" {
		writeAdminError(w, http.StatusBadRequest, "令牌名称不能为空")
		return
	}
	if raw, ok := fields["service_backend"]; ok {
		normalized, valid := normalizeServiceBackend(asString(raw))
		if !valid {
			writeAdminError(w, http.StatusBadRequest, "服务后端无效")
			return
		}
		fields["service_backend"] = normalized
	}
	record := a.updateAdminToken(r.Context(), id, fields)
	if record == nil {
		writeAdminError(w, http.StatusNotFound, "令牌不存在")
		return
	}
	a.audit(userID, "access_token_update", strconv.FormatInt(id, 10))
	out := map[string]any{"ok": true}
	for k, v := range record {
		out[k] = v
	}
	adminapi.WriteJSON(w, http.StatusOK, out)
}

func (a *Admin) handleAccessTokenDelete(w http.ResponseWriter, r *http.Request, userID, idRaw string) {
	id, err := strconv.ParseInt(idRaw, 10, 64)
	if err != nil || !a.deleteAdminToken(r.Context(), id) {
		writeAdminError(w, http.StatusNotFound, "令牌不存在")
		return
	}
	a.audit(userID, "access_token_delete", strconv.FormatInt(id, 10))
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- API Keys ---

type createKeyBody struct {
	Name            string            `json:"name"`
	Note            string            `json:"note"`
	Key             string            `json:"key"`
	Scopes          string            `json:"scopes"`
	AllowedIPs      string            `json:"allowed_ips"`
	AllowedAccounts []string          `json:"allowed_accounts"`
	PoolID          string            `json:"pool_id"`
	PoolIDs         map[string]string `json:"pool_ids"`
	ServiceBackend  string            `json:"service_backend"`
	QuotaTokens     int64             `json:"quota_tokens"`
	QuotaRequests   int64             `json:"quota_requests"`
	ExpiresAt       *int64            `json:"expires_at"`
}

func (a *Admin) handleKeys(w http.ResponseWriter, r *http.Request, userID string) {
	switch r.Method {
	case http.MethodGet:
		keys := []map[string]any{}
		if a.db != nil && a.db.Read() != nil {
			provider := providerFromRequest(r)
			var rows []map[string]any
			var err error
			if provider == "" {
				// 密钥是全局资源；未带后端命名空间时返回全部密钥。
				rows, err = queryRowsMap(a.db.Read(), "SELECT * FROM api_keys ORDER BY created_at DESC")
			} else {
				rows, err = queryRowsMap(a.db.Read(), "SELECT * FROM api_keys WHERE COALESCE(NULLIF(provider, ''), 'trae') = ? ORDER BY created_at DESC", provider)
			}
			if err == nil {
				for _, row := range rows {
					keys = append(keys, a.keyPublic(row))
				}
			}
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "keys": keys})
	case http.MethodPost:
		var body createKeyBody
		if err := decodeJSON(r, &body); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		record, token, status, detail := a.createAPIKey(r.Context(), body, userID)
		if status != 0 {
			writeAdminError(w, status, detail)
			return
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "key": record, "token": token})
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (a *Admin) createAPIKey(ctx context.Context, body createKeyBody, userID string) (map[string]any, string, int, string) {
	if body.QuotaTokens < 0 || body.QuotaRequests < 0 {
		return nil, "", http.StatusUnprocessableEntity, "quota must be greater than or equal to 0"
	}
	provider := providerFromContext(ctx)
	if provider == "" {
		provider = "trae"
	}
	name := strings.TrimSpace(body.Name)
	if len([]rune(name)) > 100 {
		return nil, "", http.StatusBadRequest, "key 名称最多 100 个字符"
	}
	serviceBackend, ok := normalizeServiceBackend(body.ServiceBackend)
	if !ok {
		return nil, "", http.StatusBadRequest, "服务后端无效"
	}
	// service_backend 为空表示全部后端，此时绑定账号可以来自任一后端。
	if err := a.validateAccountsForProvider(ctx, serviceBackend, body.AllowedAccounts); err != nil {
		return nil, "", http.StatusBadRequest, err.Error()
	}
	poolID := strings.TrimSpace(body.PoolID)
	poolIDs := map[string]string{}
	if len(body.PoolIDs) > 0 {
		validated, err := a.validatePoolIDs(ctx, body.PoolIDs)
		if err != nil {
			return nil, "", http.StatusBadRequest, err.Error()
		}
		poolIDs = validated
	}
	if serviceBackend != "" {
		poolIDs = map[string]string{}
		if poolID != "" {
			if !backendSupportsPool(serviceBackend) {
				return nil, "", http.StatusBadRequest, "该后端不支持账号池"
			}
			pp, exists := a.poolProvider(ctx, poolID)
			if !exists {
				return nil, "", http.StatusNotFound, "账号池不存在"
			}
			if pp != serviceBackend {
				return nil, "", http.StatusBadRequest, "账号池不属于所选后端"
			}
		}
	} else if poolID != "" {
		pp, exists := a.poolProvider(ctx, poolID)
		if !exists {
			return nil, "", http.StatusNotFound, "账号池不存在"
		}
		if _, has := poolIDs[pp]; !has {
			poolIDs[pp] = poolID
		}
		poolID = ""
	}
	if err := validateIPRules(body.AllowedIPs); err != nil {
		return nil, "", http.StatusBadRequest, err.Error()
	}
	plaintext, err := normalizeCustomToken(body.Key)
	if err != nil {
		return nil, "", http.StatusBadRequest, err.Error()
	}
	if plaintext == "" {
		plaintext = "tm_" + security.NewToken(32)
		if plaintext == "tm_" {
			plaintext = "tm_" + randomID() + randomID()
		}
	}
	keyID := "key_" + security.NewToken(12)
	if keyID == "key_" {
		keyID = "key_" + randomID()
	}
	secret := ""
	if a.box != nil {
		if encrypted, err := a.box.Encrypt(plaintext); err == nil {
			secret = encrypted
		}
	}
	prefix := string([]rune(plaintext))
	if runes := []rune(prefix); len(runes) > 12 {
		prefix = string(runes[:12])
	}
	now := time.Now().Unix()
	var expires any
	if body.ExpiresAt != nil && *body.ExpiresAt != 0 {
		expires = *body.ExpiresAt
	}
	db := a.db.Write()
	if db == nil {
		return nil, "", http.StatusInternalServerError, "database unavailable"
	}
	if _, err := db.ExecContext(ctx,
		"INSERT INTO api_keys(id, name, note, key_hash, prefix, provider, service_backend, scopes, allowed_ips, allowed_accounts, pool_id, pool_ids, "+
			"quota_tokens, quota_requests, used_tokens, used_requests, created_at, updated_at, expires_at, disabled, key_secret) "+
			"VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,0,0,?,?,?,0,?)",
		keyID, name, strings.TrimSpace(body.Note), security.HashToken(plaintext), prefix, provider, serviceBackend,
		normalizeScopes(body.Scopes), body.AllowedIPs, normalizeAccounts(body.AllowedAccounts), poolID, marshalPoolIDs(poolIDs),
		body.QuotaTokens, body.QuotaRequests, now, now, expires, secret,
	); err != nil {
		return nil, "", http.StatusBadRequest, "密钥已存在"
	}
	a.audit(userID, "key_create", keyID+" "+name)
	key, _ := a.getKeyPublic(keyID)
	return key, plaintext, 0, ""
}

func (a *Admin) handleKeyPatch(w http.ResponseWriter, r *http.Request, userID, keyID string) {
	provider := providerFromRequest(r)
	if provider == "" {
		provider = a.keyProviderByID(keyID)
	}
	if provider == "" || !a.keyExistsForProvider(keyID, provider) {
		writeAdminError(w, http.StatusNotFound, "api key not found")
		return
	}
	var fields map[string]json.RawMessage
	if err := decodeJSON(r, &fields); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	currentService, currentPoolID, currentPoolIDsRaw := "", "", ""
	if row, err := queryRowMap(a.db.Read(), "SELECT service_backend, pool_id, pool_ids FROM api_keys WHERE id = ?", keyID); err == nil && row != nil {
		currentService = strings.ToLower(strings.TrimSpace(asString(row["service_backend"])))
		currentPoolID = strings.TrimSpace(asString(row["pool_id"]))
		currentPoolIDsRaw = asString(row["pool_ids"])
	}
	updates := map[string]any{}
	if raw, ok := fields["name"]; ok {
		var v string
		if json.Unmarshal(raw, &v) == nil {
			v = strings.TrimSpace(v)
			if len([]rune(v)) > 100 {
				writeAdminError(w, http.StatusBadRequest, "key 名称最多 100 个字符")
				return
			}
			updates["name"] = v
		}
	}
	if raw, ok := fields["note"]; ok {
		var v string
		if json.Unmarshal(raw, &v) == nil {
			updates["note"] = truncateRunes(strings.TrimSpace(v), 200)
		}
	}
	if raw, ok := fields["scopes"]; ok {
		var v any
		if json.Unmarshal(raw, &v) == nil {
			if scopes, ok := scopesFromAny(v); ok {
				updates["scopes"] = scopes
			}
		}
	}
	if raw, ok := fields["allowed_ips"]; ok {
		var v string
		if json.Unmarshal(raw, &v) == nil {
			if err := validateIPRules(v); err != nil {
				writeAdminError(w, http.StatusBadRequest, err.Error())
				return
			}
			updates["allowed_ips"] = v
		}
	}
	var pendingAccounts []string
	hasPendingAccounts := false
	if raw, ok := fields["allowed_accounts"]; ok {
		var v any
		if json.Unmarshal(raw, &v) == nil {
			pendingAccounts = accountsFromAny(v)
			hasPendingAccounts = true
		}
	}
	newService := currentService
	if raw, ok := fields["service_backend"]; ok {
		var v string
		if json.Unmarshal(raw, &v) == nil {
			normalized, valid := normalizeServiceBackend(v)
			if !valid {
				writeAdminError(w, http.StatusBadRequest, "服务后端无效")
				return
			}
			updates["service_backend"] = normalized
			newService = normalized
		}
	}
	if hasPendingAccounts {
		if err := a.validateAccountsForProvider(r.Context(), newService, pendingAccounts); err != nil {
			writeAdminError(w, http.StatusBadRequest, err.Error())
			return
		}
		updates["allowed_accounts"] = normalizeAccounts(pendingAccounts)
	}
	if raw, ok := fields["pool_ids"]; ok {
		var v map[string]string
		if json.Unmarshal(raw, &v) == nil {
			validated, err := a.validatePoolIDs(r.Context(), v)
			if err != nil {
				writeAdminError(w, http.StatusBadRequest, err.Error())
				return
			}
			updates["pool_ids"] = marshalPoolIDs(validated)
		}
	}
	if raw, ok := fields["pool_id"]; ok {
		var v string
		if json.Unmarshal(raw, &v) == nil {
			v = strings.TrimSpace(v)
			if v == "" {
				updates["pool_id"] = ""
			} else {
				pp, exists := a.poolProvider(r.Context(), v)
				if !exists {
					writeAdminError(w, http.StatusNotFound, "账号池不存在")
					return
				}
				if newService != "" {
					if pp != newService {
						writeAdminError(w, http.StatusBadRequest, "账号池不属于所选后端")
						return
					}
					updates["pool_id"] = v
				} else {
					if _, has := updates["pool_ids"]; !has {
						existing := parsePoolIDs(currentPoolIDsRaw)
						if _, exists := existing[pp]; !exists {
							existing[pp] = v
						}
						updates["pool_ids"] = marshalPoolIDs(existing)
					}
					updates["pool_id"] = ""
				}
			}
		}
	}
	// 服务后端切换时迁移或清理池绑定
	if _, changed := updates["service_backend"]; changed && newService != currentService {
		if newService == "" {
			if currentPoolID != "" && currentService != "" {
				if _, has := updates["pool_ids"]; !has {
					existing := parsePoolIDs(currentPoolIDsRaw)
					if _, exists := existing[currentService]; !exists {
						existing[currentService] = currentPoolID
					}
					updates["pool_ids"] = marshalPoolIDs(existing)
				}
				updates["pool_id"] = ""
			}
		} else {
			// 改为指定后端：把 pool_ids 里该后端的池提升为 pool_id，并清空 pool_ids，
			// 让列表与弹窗显示的池和网关实际使用的池保持一致。
			existing := parsePoolIDs(currentPoolIDsRaw)
			if raw, ok := updates["pool_ids"]; ok {
				if text, ok := raw.(string); ok {
					existing = parsePoolIDs(text)
				}
			}
			if _, has := updates["pool_id"]; !has {
				if id := strings.TrimSpace(existing[newService]); id != "" {
					updates["pool_id"] = id
				} else if currentPoolID != "" {
					if pp, ok := a.poolProvider(r.Context(), currentPoolID); ok && pp != newService {
						updates["pool_id"] = ""
					}
				}
			}
			if _, has := updates["pool_ids"]; !has {
				updates["pool_ids"] = marshalPoolIDs(map[string]string{})
			}
		}
	}
	if raw, ok := fields["quota_tokens"]; ok {
		var v int64
		if err := json.Unmarshal(raw, &v); err != nil {
			writeAdminError(w, http.StatusUnprocessableEntity, "quota_tokens must be an integer")
			return
		}
		if v < 0 {
			writeAdminError(w, http.StatusUnprocessableEntity, "quota_tokens must be greater than or equal to 0")
			return
		}
		updates["quota_tokens"] = v
	}
	if raw, ok := fields["quota_requests"]; ok {
		var v int64
		if err := json.Unmarshal(raw, &v); err != nil {
			writeAdminError(w, http.StatusUnprocessableEntity, "quota_requests must be an integer")
			return
		}
		if v < 0 {
			writeAdminError(w, http.StatusUnprocessableEntity, "quota_requests must be greater than or equal to 0")
			return
		}
		updates["quota_requests"] = v
	}
	if raw, ok := fields["expires_at"]; ok {
		var v *int64
		if json.Unmarshal(raw, &v) == nil {
			if v == nil || *v == 0 {
				updates["expires_at"] = nil
			} else {
				updates["expires_at"] = *v
			}
		}
	}
	if raw, ok := fields["disabled"]; ok {
		var v bool
		if json.Unmarshal(raw, &v) == nil {
			if v {
				updates["disabled"] = 1
			} else {
				updates["disabled"] = 0
			}
		}
	}
	if len(updates) > 0 {
		updates["updated_at"] = time.Now().Unix()
		var sets []string
		var args []any
		for col, val := range updates {
			sets = append(sets, col+" = ?")
			args = append(args, val)
		}
		args = append(args, keyID)
		if _, err := a.db.Write().ExecContext(r.Context(), "UPDATE api_keys SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...); err != nil {
			writeAdminError(w, http.StatusInternalServerError, "failed to update key")
			return
		}
	}
	a.audit(userID, "key_update", keyID)
	key, _ := a.getKeyPublic(keyID)
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "key": key})
}

func (a *Admin) handleKeyDelete(w http.ResponseWriter, r *http.Request, userID, keyID string) {
	if !a.keyExistsForRequest(r, keyID) {
		writeAdminError(w, http.StatusNotFound, "api key not found")
		return
	}
	if _, err := a.db.Write().ExecContext(r.Context(), "DELETE FROM api_keys WHERE id = ?", keyID); err != nil {
		writeAdminError(w, http.StatusInternalServerError, "failed to delete key")
		return
	}
	a.audit(userID, "key_delete", keyID)
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *Admin) handleKeyReset(w http.ResponseWriter, r *http.Request, userID, keyID string) {
	if !a.keyExistsForRequest(r, keyID) {
		writeAdminError(w, http.StatusNotFound, "api key not found")
		return
	}
	_, _ = a.db.Write().ExecContext(r.Context(),
		"UPDATE api_keys SET used_tokens = 0, used_requests = 0, updated_at = ? WHERE id = ?",
		time.Now().Unix(), keyID)
	a.audit(userID, "key_reset", keyID)
	key, _ := a.getKeyPublic(keyID)
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "key": key})
}

func (a *Admin) keyExists(keyID string) bool {
	if a.db == nil || a.db.Read() == nil {
		return false
	}
	row, err := queryRowMap(a.db.Read(), "SELECT id FROM api_keys WHERE id = ?", keyID)
	return err == nil && row != nil
}

func (a *Admin) keyExistsForRequest(r *http.Request, keyID string) bool {
	if providerFromRequest(r) == "" {
		return a.keyExists(keyID)
	}
	return a.keyExistsForProvider(keyID, providerScope(r))
}

func (a *Admin) keyProviderByID(keyID string) string {
	if a.db == nil || a.db.Read() == nil {
		return ""
	}
	row, err := queryRowMap(a.db.Read(), "SELECT COALESCE(NULLIF(provider, ''), 'trae') AS provider FROM api_keys WHERE id = ?", keyID)
	if err != nil || row == nil {
		return ""
	}
	return asString(row["provider"])
}

func (a *Admin) keyExistsForProvider(keyID, provider string) bool {
	if a.db == nil || a.db.Read() == nil {
		return false
	}
	if provider == "" {
		provider = "trae"
	}
	row, err := queryRowMap(a.db.Read(), "SELECT id FROM api_keys WHERE id = ? AND COALESCE(NULLIF(provider, ''), 'trae') = ?", keyID, provider)
	return err == nil && row != nil
}

func (a *Admin) getKeyPublic(keyID string) (map[string]any, bool) {
	if a.db == nil || a.db.Read() == nil {
		return nil, false
	}
	row, err := queryRowMap(a.db.Read(), "SELECT * FROM api_keys WHERE id = ?", keyID)
	if err != nil {
		return nil, false
	}
	return a.keyPublic(row), true
}

func (a *Admin) keyPublic(row map[string]any) map[string]any {
	secret := ""
	if a.box != nil {
		if enc := asString(row["key_secret"]); enc != "" {
			if plain, err := a.box.Decrypt(enc); err == nil {
				secret = plain
			}
		}
	}
	var expires any
	if v := row["expires_at"]; v != nil && asInt64(v) != 0 {
		expires = asInt64(v)
	}
	provider := asString(row["provider"])
	if provider == "" {
		provider = "trae"
	}
	return map[string]any{
		"provider":         provider,
		"id":               asString(row["id"]),
		"name":             asString(row["name"]),
		"note":             asString(row["note"]),
		"prefix":           asString(row["prefix"]),
		"secret":           secret,
		"scopes":           splitCSV(asString(row["scopes"])),
		"allowed_ips":      asString(row["allowed_ips"]),
		"allowed_accounts": splitCSV(asString(row["allowed_accounts"])),
		"pool_id":          asString(row["pool_id"]),
		"pool_ids":         parsePoolIDs(asString(row["pool_ids"])),
		"service_backend":  asString(row["service_backend"]),
		"quota_tokens":     asInt64(row["quota_tokens"]),
		"quota_requests":   asInt64(row["quota_requests"]),
		"used_tokens":      asInt64(row["used_tokens"]),
		"used_requests":    asInt64(row["used_requests"]),
		"created_at":       asInt64(row["created_at"]),
		"updated_at":       asInt64(row["updated_at"]),
		"last_used_at":     nullableInt(row["last_used_at"]),
		"expires_at":       expires,
		"disabled":         asBool(row["disabled"]),
	}
}

// normalizeServiceBackend 规范化 API Key 的服务后端：空字符串表示默认（全部后端）。
func normalizeServiceBackend(raw string) (string, bool) {
	value := strings.ToLower(strings.TrimSpace(raw))
	switch value {
	case "", "trae", "xhx", "buddy":
		return value, true
	default:
		return "", false
	}
}

// backendSupportsPool 判断后端是否支持账号池。
func backendSupportsPool(provider string) bool {
	switch provider {
	case "trae", "xhx", "buddy":
		return true
	}
	return false
}

func (a *Admin) validateAccounts(ctx context.Context, ids []string) error {
	return a.validateAccountsForProvider(ctx, "trae", ids)
}

// validateAccountsForProvider 按 Key 所属后端校验绑定账号是否存在；provider 为空表示全部后端。
func (a *Admin) validateAccountsForProvider(ctx context.Context, provider string, ids []string) error {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if a.db == nil || a.db.Read() == nil {
		return nil
	}
	var queries []string
	switch provider {
	case "":
		queries = []string{
			"SELECT id FROM accounts WHERE id = ?",
			"SELECT uid FROM xhx_accounts WHERE uid = ?",
			"SELECT id FROM buddy_accounts WHERE id = ?",
		}
	case "trae":
		queries = []string{"SELECT id FROM accounts WHERE id = ?"}
	case "xhx":
		queries = []string{"SELECT uid FROM xhx_accounts WHERE uid = ?"}
	case "buddy":
		queries = []string{"SELECT id FROM buddy_accounts WHERE id = ?"}
	default:
		return errors.New("该后端不支持指定账号")
	}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		found := false
		for _, query := range queries {
			if _, err := queryRowMap(a.db.Read(), query, id); err == nil {
				found = true
				break
			}
		}
		if !found {
			return errors.New("账号不存在: " + id)
		}
	}
	return nil
}

func (a *Admin) poolExists(ctx context.Context, poolID string) bool {
	if a.db == nil || a.db.Read() == nil || poolID == "" {
		return false
	}
	row, err := queryRowMap(a.db.Read(), "SELECT id FROM account_pools WHERE id = ?", poolID)
	return err == nil && row != nil
}

func (a *Admin) poolProvider(ctx context.Context, poolID string) (string, bool) {
	if a.db == nil || a.db.Read() == nil || poolID == "" {
		return "", false
	}
	row, err := queryRowMap(a.db.Read(), "SELECT COALESCE(NULLIF(provider, ''), 'trae') AS provider FROM account_pools WHERE id = ?", poolID)
	if err != nil || row == nil {
		return "", false
	}
	return asString(row["provider"]), true
}

func (a *Admin) validatePoolIDs(ctx context.Context, poolIDs map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for provider, poolID := range poolIDs {
		provider = strings.ToLower(strings.TrimSpace(provider))
		poolID = strings.TrimSpace(poolID)
		if poolID == "" {
			continue
		}
		if !backendSupportsPool(provider) {
			return nil, errors.New(provider + " 后端不支持账号池")
		}
		pp, ok := a.poolProvider(ctx, poolID)
		if !ok {
			return nil, errors.New("账号池不存在")
		}
		if pp != provider {
			return nil, errors.New("账号池不属于 " + provider + " 后端")
		}
		out[provider] = poolID
	}
	return out, nil
}

// --- 用量 ---

func (a *Admin) handleUsageSummary(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	days := 7
	if n, err := strconv.Atoi(q.Get("days")); err == nil {
		days = n
	}
	if days < 1 {
		days = 1
	}
	if days > 3650 {
		days = 3650
	}
	since := time.Now().Unix() - int64(days)*config.SecondsPerDay
	clauses := []string{"created_at >= ?"}
	args := []any{since}
	if v := strings.TrimSpace(q.Get("api_key_id")); v != "" {
		clauses = append(clauses, "api_key_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(q.Get("account_id")); v != "" {
		clauses = append(clauses, "account_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(q.Get("model")); v != "" {
		clauses = append(clauses, "model = ?")
		args = append(args, v)
	}
	where := " WHERE " + strings.Join(clauses, " AND ")
	rowsOut := []map[string]any{}
	if a.db != nil && a.db.Read() != nil {
		if rows, err := queryRowsMap(a.db.Read(),
			"SELECT date(created_at, 'unixepoch', 'localtime') AS day, api_key_id, account_id, model, "+
				"COUNT(*) AS requests, SUM(prompt_tokens) AS prompt_tokens, "+
				"SUM(completion_tokens) AS completion_tokens, SUM(total_tokens) AS total_tokens, "+
				"SUM(CASE WHEN status >= 400 THEN 1 ELSE 0 END) AS errors "+
				"FROM usage_events"+where+" GROUP BY day, api_key_id, account_id, model "+
				"ORDER BY day DESC, requests DESC", args...); err == nil {
			for _, row := range rows {
				rowsOut = append(rowsOut, map[string]any{
					"day": asString(row["day"]), "api_key_id": asString(row["api_key_id"]),
					"account_id": asString(row["account_id"]), "model": asString(row["model"]),
					"requests": asInt64(row["requests"]), "prompt_tokens": asInt64(row["prompt_tokens"]),
					"completion_tokens": asInt64(row["completion_tokens"]), "total_tokens": asInt64(row["total_tokens"]),
					"errors": asInt64(row["errors"]),
				})
			}
		}
	}
	keys := []map[string]any{}
	if a.db != nil && a.db.Read() != nil {
		if rows, err := queryRowsMap(a.db.Read(), "SELECT * FROM api_keys ORDER BY created_at DESC"); err == nil {
			for _, row := range rows {
				keys = append(keys, a.keyPublic(row))
			}
		}
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "since": since, "days": days, "rows": rowsOut, "keys": keys,
	})
}

// adminTokenAllowsProvider 返回管理令牌是否允许访问指定后端；空值表示全部后端。
func adminTokenAllowsProvider(token adminTokenRow, providerID string) bool {
	if token.ServiceBackend == "" {
		return true
	}
	return strings.EqualFold(token.ServiceBackend, strings.TrimSpace(providerID))
}

func (a *Admin) apiKeyProviderByID(id string) string {
	if a.db == nil || a.db.Read() == nil {
		return ""
	}
	row, err := queryRowMap(a.db.Read(), "SELECT COALESCE(NULLIF(provider, ''), 'trae') AS provider FROM api_keys WHERE id = ?", id)
	if err != nil || row == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(asString(row["provider"])))
}

// --- /api/keys 兼容接口（tma_ admin scope） ---

func (a *Admin) requireAdminAPIToken(w http.ResponseWriter, r *http.Request) (adminTokenRow, bool) {
	header := r.Header.Get("Authorization")
	token := ""
	if strings.HasPrefix(strings.ToLower(header), "bearer ") {
		token = strings.TrimSpace(header[7:])
	}
	record, ok := a.resolveAdminToken(r.Context(), token)
	if !ok || !a.adminTokenUsable(record) {
		writeAdminError(w, http.StatusUnauthorized, "invalid admin token")
		return adminTokenRow{}, false
	}
	if record.Scope != "admin" {
		writeAdminError(w, http.StatusForbidden, "admin scope required")
		return adminTokenRow{}, false
	}
	a.touchAdminToken(r.Context(), record.ID, a.clientIP(r))
	return record, true
}

func (a *Admin) getOrCreatePanelID(ctx context.Context, keyID string) int64 {
	if a.db == nil || a.db.Write() == nil {
		return 0
	}
	var id int64
	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, "SELECT panel_id FROM api_key_panel_ids WHERE key_id = ?", keyID).Scan(&id)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		res, err := tx.ExecContext(ctx, "INSERT INTO api_key_panel_ids(key_id) VALUES(?)", keyID)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	if err != nil {
		return 0
	}
	return id
}

func (a *Admin) keyIDForPanel(panelID int64) string {
	if a.db == nil || a.db.Read() == nil {
		return ""
	}
	var keyID string
	if err := a.db.Read().QueryRow("SELECT key_id FROM api_key_panel_ids WHERE panel_id = ?", panelID).Scan(&keyID); err != nil {
		return ""
	}
	return keyID
}

func (a *Admin) dropPanelID(ctx context.Context, panelID int64) {
	if a.db == nil || a.db.Write() == nil {
		return
	}
	_, _ = a.db.Write().ExecContext(ctx, "DELETE FROM api_key_panel_ids WHERE panel_id = ?", panelID)
}

func (a *Admin) handleCompatKeys(w http.ResponseWriter, r *http.Request) {
	token, ok := a.requireAdminAPIToken(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		items := []map[string]any{}
		if a.db != nil && a.db.Read() != nil {
			query := "SELECT id, name, prefix, disabled, expires_at, created_at, last_used_at FROM api_keys"
			var args []any
			if token.ServiceBackend != "" {
				query += " WHERE COALESCE(NULLIF(provider, ''), 'trae') = ?"
				args = append(args, token.ServiceBackend)
			}
			query += " ORDER BY rowid"
			if rows, err := queryRowsMap(a.db.Read(), query, args...); err == nil {
				for _, row := range rows {
					var expires any
					if v := row["expires_at"]; v != nil && asInt64(v) != 0 {
						expires = asInt64(v)
					}
					items = append(items, map[string]any{
						"id":           a.getOrCreatePanelID(r.Context(), asString(row["id"])),
						"name":         asString(row["name"]),
						"prefix":       asString(row["prefix"]),
						"enabled":      !asBool(row["disabled"]),
						"expires_at":   expires,
						"created_at":   asInt64(row["created_at"]),
						"last_used_at": nullableInt(row["last_used_at"]),
					})
				}
			}
		}
		adminapi.WriteJSON(w, http.StatusOK, items)
	case http.MethodPost:
		var body struct {
			Name        string `json:"name"`
			ExpiresAt   *int64 `json:"expires_at"`
			MaxIPs      int    `json:"max_ips"`
			QuotaCredit int64  `json:"quota_credit"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		name := truncateRunes(strings.TrimSpace(body.Name), 64)
		if name == "" {
			writeAdminError(w, http.StatusBadRequest, "密钥名称不能为空")
			return
		}
		ctx := r.Context()
		serviceBackend := ""
		if token.ServiceBackend != "" {
			ctx = context.WithValue(ctx, adminProviderContextKey{}, token.ServiceBackend)
			serviceBackend = token.ServiceBackend
		}
		record, plaintext, status, detail := a.createAPIKey(ctx, createKeyBody{
			Name: name, Note: "created by panel token", ServiceBackend: serviceBackend, ExpiresAt: body.ExpiresAt,
		}, "token:"+token.Name)
		if status != 0 {
			writeAdminError(w, status, detail)
			return
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{
			"id":         a.getOrCreatePanelID(r.Context(), asString(record["id"])),
			"name":       asString(record["name"]),
			"key":        plaintext,
			"prefix":     asString(record["prefix"]),
			"expires_at": record["expires_at"],
		})
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (a *Admin) handleCompatKeyItem(w http.ResponseWriter, r *http.Request) {
	token, ok := a.requireAdminAPIToken(w, r)
	if !ok {
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/keys/"), "/")
	panelID, err := strconv.ParseInt(rest, 10, 64)
	if err != nil {
		writeAdminError(w, http.StatusNotFound, "密钥不存在")
		return
	}
	internalID := a.keyIDForPanel(panelID)
	if internalID != "" && !adminTokenAllowsProvider(token, a.apiKeyProviderByID(internalID)) {
		writeAdminError(w, http.StatusNotFound, "密钥不存在")
		return
	}
	switch r.Method {
	case http.MethodPatch:
		if internalID == "" {
			writeAdminError(w, http.StatusNotFound, "密钥不存在")
			return
		}
		var fields map[string]json.RawMessage
		if err := decodeJSON(r, &fields); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		updates := map[string]any{}
		if raw, ok := fields["name"]; ok {
			var v string
			if json.Unmarshal(raw, &v) == nil {
				updates["name"] = strings.TrimSpace(v)
			}
		}
		if raw, ok := fields["expires_at"]; ok {
			var v *int64
			if json.Unmarshal(raw, &v) == nil {
				if v == nil || *v == 0 {
					updates["expires_at"] = nil
				} else {
					updates["expires_at"] = *v
				}
			}
		}
		if raw, ok := fields["enabled"]; ok {
			var v bool
			if json.Unmarshal(raw, &v) == nil {
				if v {
					updates["disabled"] = 0
				} else {
					updates["disabled"] = 1
				}
			}
		}
		if len(updates) > 0 {
			updates["updated_at"] = time.Now().Unix()
			var sets []string
			var args []any
			for col, val := range updates {
				sets = append(sets, col+" = ?")
				args = append(args, val)
			}
			args = append(args, internalID)
			if _, err := a.db.Write().ExecContext(r.Context(), "UPDATE api_keys SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...); err != nil {
				writeAdminError(w, http.StatusInternalServerError, "failed to update key")
				return
			}
		}
		updated, ok := a.getKeyPublic(internalID)
		if !ok {
			writeAdminError(w, http.StatusNotFound, "密钥不存在")
			return
		}
		a.audit("token:"+token.Name, "key_update", strconv.FormatInt(panelID, 10))
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{
			"id": panelID, "name": updated["name"], "expires_at": updated["expires_at"],
		})
	case http.MethodDelete:
		if internalID == "" {
			writeAdminError(w, http.StatusNotFound, "密钥不存在")
			return
		}
		if !a.keyExists(internalID) {
			a.dropPanelID(r.Context(), panelID)
			writeAdminError(w, http.StatusNotFound, "密钥不存在")
			return
		}
		_, _ = a.db.Write().ExecContext(r.Context(), "DELETE FROM api_keys WHERE id = ?", internalID)
		a.dropPanelID(r.Context(), panelID)
		a.audit("token:"+token.Name, "key_delete", strconv.FormatInt(panelID, 10))
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// --- 辅助 ---

func normalizeScopes(raw string) string {
	seen := map[string]bool{}
	var out []string
	for _, item := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(item); s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return "chat,models"
	}
	return strings.Join(out, ",")
}

func normalizeAccounts[T ~string | ~[]string](value T) string {
	var items []string
	switch v := any(value).(type) {
	case string:
		items = strings.Split(v, ",")
	case []string:
		items = v
	}
	seen := map[string]bool{}
	var out []string
	for _, item := range items {
		s := strings.TrimSpace(item)
		if runes := []rune(s); len(runes) > 64 {
			s = string(runes[:64])
		}
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return strings.Join(out, ",")
}

func accountsFromAny(v any) []string {
	switch x := v.(type) {
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			out = append(out, asString(item))
		}
		return out
	case string:
		return strings.Split(x, ",")
	default:
		return nil
	}
}

// scopesFromAny 解析 PATCH 请求里的 scopes：兼容逗号分隔字符串与数组两种写法。
func scopesFromAny(v any) (string, bool) {
	switch x := v.(type) {
	case []any:
		items := make([]string, 0, len(x))
		for _, item := range x {
			items = append(items, asString(item))
		}
		return normalizeScopes(strings.Join(items, ",")), true
	case string:
		return normalizeScopes(x), true
	default:
		return "", false
	}
}

func normalizeCustomToken(value string) (string, error) {
	token := strings.TrimSpace(value)
	if token == "" {
		return "", nil
	}
	if len(token) < 9 {
		return "", errors.New("自定义密钥需大于 8 位（至少 9 位）")
	}
	if len(token) > 128 {
		return "", errors.New("自定义密钥最多 128 位")
	}
	for _, ch := range token {
		if unicode.IsSpace(ch) || ch < 32 || ch == 127 {
			return "", errors.New("自定义密钥不能包含空白或控制字符")
		}
	}
	return token, nil
}

func splitCSV(raw string) []string {
	out := []string{}
	for _, item := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(item); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func masked(v string) string {
	if v == "" {
		return ""
	}
	return "***"
}

func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}

var _ = time.Now
