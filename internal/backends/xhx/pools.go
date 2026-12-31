package xhx

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"errors"
	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/egress"
)

func (s *accountStore) setPoolID(ctx context.Context, accountID, poolID string) error {
	if !s.ready() {
		return errors.New("xhx store unavailable")
	}
	_, err := s.db.Write().ExecContext(ctx, "UPDATE xhx_accounts SET pool_id = ?, updated_at = ? WHERE uid = ?", strings.TrimSpace(poolID), time.Now().Unix(), accountID)
	return err
}

func (p *Provider) xhxPoolKeyCount(poolID string) int64 {
	if p.db == nil || p.db.Read() == nil {
		return 0
	}
	rows, err := queryAdminRows(p.db.Read(), "SELECT pool_id, pool_ids FROM api_keys")
	if err != nil {
		return 0
	}
	var n int64
	for _, row := range rows {
		if asStringValue(row["pool_id"]) == poolID {
			n++
			continue
		}
		raw := asStringValue(row["pool_ids"])
		if raw == "" {
			continue
		}
		var ids map[string]string
		if json.Unmarshal([]byte(raw), &ids) != nil {
			continue
		}
		for _, id := range ids {
			if id == poolID {
				n++
				break
			}
		}
	}
	return n
}

func (p *Provider) xhxPoolView(row map[string]any, settings checkinSettings) map[string]any {
	id := asStringValue(row["id"])
	checkin := settings.poolAllowed(id)
	var n int64
	if p.db != nil && p.db.Read() != nil {
		_ = p.db.Read().QueryRow("SELECT COUNT(*) FROM xhx_accounts WHERE pool_id = ?", id).Scan(&n)
	}
	disabled := asInt64Value(row["disabled"]) != 0
	disableMode := ""
	if disabled {
		disableMode = "checkin_only"
		if asStringValue(row["disable_mode"]) == "full" {
			disableMode = "full"
		}
	}
	return map[string]any{
		"id": id, "name": asStringValue(row["name"]), "note": asStringValue(row["note"]),
		"sort_order": row["sort_order"], "created_at": row["created_at"], "updated_at": row["updated_at"],
		"checkin_enabled": checkin, "account_count": n, "key_count": p.xhxPoolKeyCount(id), "provider": "xhx",
		"disabled": disabled, "disable_mode": disableMode,
	}
}

func (p *Provider) queryPoolRow(poolID string) map[string]any {
	if p.db == nil || p.db.Read() == nil {
		return nil
	}
	rows, err := queryAdminRows(p.db.Read(), "SELECT * FROM account_pools WHERE id = ? AND COALESCE(NULLIF(provider, ''), 'trae') = 'xhx'", poolID)
	if err != nil || len(rows) == 0 {
		return nil
	}
	return rows[0]
}

func (p *Provider) handleAdminPools(w http.ResponseWriter, r *http.Request) {
	if p.db == nil || p.db.Read() == nil || p.db.Write() == nil {
		writeAdminError(w, http.StatusInternalServerError, "database unavailable")
		return
	}
	ctx := r.Context()
	switch r.Method {
	case http.MethodGet:
		settings := p.loadCheckinSettings(ctx)
		rows, err := queryAdminRows(p.db.Read(), "SELECT * FROM account_pools WHERE COALESCE(NULLIF(provider, ''), 'trae') = 'xhx' ORDER BY sort_order ASC, created_at ASC")
		if err != nil {
			writeAdminError(w, http.StatusInternalServerError, err.Error())
			return
		}
		pools := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			pools = append(pools, p.xhxPoolView(row, settings))
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "pools": pools})
	case http.MethodPost:
		var body struct {
			Name string `json:"name"`
			Note string `json:"note"`
		}
		if err := decodeAdminJSON(r, &body); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		name := truncateString(strings.TrimSpace(body.Name), 40)
		if name == "" {
			writeAdminError(w, http.StatusBadRequest, "账号池名称不能为空")
			return
		}
		note := truncateString(strings.TrimSpace(body.Note), 200)
		if exist, _ := queryAdminRows(p.db.Read(), "SELECT id FROM account_pools WHERE name = ? AND COALESCE(NULLIF(provider, ''), 'trae') = 'xhx'", name); len(exist) > 0 {
			writeAdminError(w, http.StatusBadRequest, "账号池名称已存在")
			return
		}
		poolID := "pool_" + strings.ReplaceAll(newUUID(), "-", "")[:16]
		now := time.Now().Unix()
		var nextOrder int64
		_ = p.db.Read().QueryRow("SELECT COALESCE(MAX(sort_order), -1) + 1 FROM account_pools WHERE COALESCE(NULLIF(provider, ''), 'trae') = 'xhx'").Scan(&nextOrder)
		if _, err := p.db.Write().ExecContext(ctx, "INSERT INTO account_pools(id, name, note, sort_order, created_at, updated_at, provider) VALUES(?,?,?,?,?,?,'xhx')", poolID, name, note, nextOrder, now, now); err != nil {
			writeAdminError(w, http.StatusInternalServerError, "账号池创建失败")
			return
		}
		settings := p.loadCheckinSettings(ctx)
		if settings.PoolEnabled == nil {
			settings.PoolEnabled = map[string]bool{}
		}
		settings.PoolEnabled[poolID] = true
		_ = p.saveCheckinSettings(ctx, settings)
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "pool": p.xhxPoolView(p.queryPoolRow(poolID), settings)})
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// xhxFullDisabledPools 返回完整停用的账号池（停用模型请求且不参与签到）。
func (p *Provider) xhxFullDisabledPools(ctx context.Context) map[string]bool {
	out := map[string]bool{}
	if p.db == nil || p.db.Read() == nil {
		return out
	}
	rows, err := p.db.Read().QueryContext(ctx, "SELECT id FROM account_pools WHERE COALESCE(NULLIF(provider, ''), 'trae') = 'xhx' AND disabled = 1 AND disable_mode = 'full'")
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil && id != "" {
			out[id] = true
		}
	}
	return out
}

// xhxPoolDisabled 判断账号池是否已停用。
func (p *Provider) xhxPoolDisabled(ctx context.Context, poolID string) bool {
	if poolID == "" || p.db == nil || p.db.Read() == nil {
		return false
	}
	rows, err := queryAdminRows(p.db.Read(), "SELECT disabled FROM account_pools WHERE id = ? AND COALESCE(NULLIF(provider, ''), 'trae') = 'xhx'", poolID)
	if err != nil || len(rows) == 0 {
		return false
	}
	return asInt64Value(rows[0]["disabled"]) != 0
}

// handleAdminPoolOrder 保存 Xhx 账号池的展示顺序。
func (p *Provider) handleAdminPoolOrder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if p.db == nil || p.db.Read() == nil || p.db.Write() == nil {
		writeAdminError(w, http.StatusInternalServerError, "database unavailable")
		return
	}
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := decodeAdminJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	rows, err := queryAdminRows(p.db.Read(), "SELECT id FROM account_pools WHERE COALESCE(NULLIF(provider, ''), 'trae') = 'xhx' ORDER BY sort_order ASC, created_at ASC")
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	existing := make([]string, 0, len(rows))
	for _, row := range rows {
		existing = append(existing, asStringValue(row["id"]))
	}
	ordered := adminapi.OrderIDs(existing, body.IDs)
	now := time.Now().Unix()
	tx, err := p.db.Write().BeginTx(r.Context(), nil)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() { _ = tx.Rollback() }()
	for index, id := range ordered {
		if _, err := tx.ExecContext(r.Context(), "UPDATE account_pools SET sort_order = ?, updated_at = ? WHERE id = ? AND COALESCE(NULLIF(provider, ''), 'trae') = 'xhx'", index, now, id); err != nil {
			writeAdminError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "order": ordered})
}

func (p *Provider) handleAdminPoolItem(w http.ResponseWriter, r *http.Request, poolID string) {
	poolID = strings.TrimSpace(poolID)
	if poolID == "" || p.db == nil || p.db.Read() == nil || p.db.Write() == nil {
		writeAdminError(w, http.StatusNotFound, "账号池不存在")
		return
	}
	ctx := r.Context()
	settings := p.loadCheckinSettings(ctx)
	switch r.Method {
	case http.MethodPatch:
		if p.queryPoolRow(poolID) == nil {
			writeAdminError(w, http.StatusNotFound, "账号池不存在")
			return
		}
		var body struct {
			Name           *string `json:"name"`
			Note           *string `json:"note"`
			CheckinEnabled *bool   `json:"checkin_enabled"`
			Disabled       *bool   `json:"disabled"`
			DisableMode    *string `json:"disable_mode"`
		}
		if err := decodeAdminJSON(r, &body); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		if body.DisableMode != nil {
			mode := strings.TrimSpace(*body.DisableMode)
			if mode != "" && mode != "checkin_only" && mode != "full" {
				writeAdminError(w, http.StatusBadRequest, "disable_mode 只支持 checkin_only / full")
				return
			}
		}
		sets := []string{}
		args := []any{}
		if body.Name != nil {
			name := truncateString(strings.TrimSpace(*body.Name), 40)
			if name == "" {
				writeAdminError(w, http.StatusBadRequest, "账号池名称不能为空")
				return
			}
			sets = append(sets, "name = ?")
			args = append(args, name)
		}
		if body.Note != nil {
			sets = append(sets, "note = ?")
			args = append(args, truncateString(strings.TrimSpace(*body.Note), 200))
		}
		if body.Disabled != nil {
			if *body.Disabled {
				mode := "checkin_only"
				if body.DisableMode != nil && strings.TrimSpace(*body.DisableMode) == "full" {
					mode = "full"
				}
				sets = append(sets, "disabled = ?", "disable_mode = ?")
				args = append(args, 1, mode)
			} else {
				sets = append(sets, "disabled = ?", "disable_mode = ?")
				args = append(args, 0, "")
				egress.ResetPoolFailures("xhx", poolID)
			}
		} else if body.DisableMode != nil && strings.TrimSpace(*body.DisableMode) != "" {
			sets = append(sets, "disable_mode = ?")
			args = append(args, strings.TrimSpace(*body.DisableMode))
		}
		if len(sets) > 0 {
			sets = append(sets, "updated_at = ?")
			args = append(args, time.Now().Unix(), poolID)
			query := "UPDATE account_pools SET " + strings.Join(sets, ", ") + " WHERE id = ?"
			if _, err := p.db.Write().ExecContext(ctx, query, args...); err != nil {
				writeAdminError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		if body.CheckinEnabled != nil {
			if settings.PoolEnabled == nil {
				settings.PoolEnabled = map[string]bool{}
			}
			settings.PoolEnabled[poolID] = *body.CheckinEnabled
			if err := p.saveCheckinSettings(ctx, settings); err != nil {
				writeAdminError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "pool": p.xhxPoolView(p.queryPoolRow(poolID), settings)})
	case http.MethodDelete:
		if p.queryPoolRow(poolID) == nil {
			writeAdminError(w, http.StatusNotFound, "账号池不存在")
			return
		}
		if used := p.xhxPoolKeyCount(poolID); used > 0 {
			writeAdminError(w, http.StatusConflict, fmt.Sprintf("仍有 %d 个密钥在使用这个账号池，先给它们换池或改为全部账号", used))
			return
		}
		_, _ = p.db.Write().ExecContext(ctx, "UPDATE xhx_accounts SET pool_id = '', updated_at = ? WHERE pool_id = ?", time.Now().Unix(), poolID)
		_, _ = p.db.Write().ExecContext(ctx, "DELETE FROM account_pools WHERE id = ?", poolID)
		if settings.PoolEnabled != nil {
			delete(settings.PoolEnabled, poolID)
			_ = p.saveCheckinSettings(ctx, settings)
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// __FILE_SENTINEL_POOLS_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789__
