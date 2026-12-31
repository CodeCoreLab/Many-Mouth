package buddy

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/egress"
)

// poolsHandler 暴露账号页与密钥页使用的 /pools 接口（相对路径），做法与 xhx 一致：
// 账号池记录写在公共的 account_pools 表（provider = buddy），成员关系记在 buddy_accounts.pool_id。
func (p *Provider) poolsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.accounts == nil || !p.accounts.Ready() {
			adminapi.WriteError(w, http.StatusServiceUnavailable, "buddy account pool unavailable")
			return
		}
		switch path := strings.TrimSuffix(r.URL.Path, "/"); {
		case path == "/pools":
			p.handlePools(w, r)
		case path == "/pools/order":
			p.handlePoolOrder(w, r)
		case strings.HasPrefix(path, "/pools/"):
			p.handlePoolItem(w, r, strings.TrimPrefix(path, "/pools/"))
		default:
			adminapi.WriteError(w, http.StatusNotFound, "not found")
		}
	})
}

// poolView 是账号页与密钥页使用的账号池字段；CheckinEnable 表示这个池的账号是否参与自动签到。
type poolView struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Note          string `json:"note"`
	SortOrder     int64  `json:"sort_order"`
	CreatedAt     int64  `json:"created_at"`
	UpdatedAt     int64  `json:"updated_at"`
	Provider      string `json:"provider"`
	AccountCount  int64  `json:"account_count"`
	KeyCount      int64  `json:"key_count"`
	CheckinEnable bool   `json:"checkin_enabled"`
	Disabled      bool   `json:"disabled"`
	DisableMode   string `json:"disable_mode"`
}

// checkin_enabled 是公共账号池表自带的字段，新建的池默认参与自动签到。
const poolSelect = `SELECT id, name, note, sort_order, created_at, updated_at, checkin_enabled, disabled, disable_mode
	FROM account_pools WHERE provider = ?`

// handlePools 处理账号池的列表与新建。
func (p *Provider) handlePools(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	switch r.Method {
	case http.MethodGet:
		pools, err := p.listPools(ctx)
		if err != nil {
			adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "pools": pools})
	case http.MethodPost:
		var body struct {
			Name string `json:"name"`
			Note string `json:"note"`
		}
		if err := adminapi.DecodeJSON(r, &body); err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		name := clip(strings.TrimSpace(body.Name), 40)
		if name == "" {
			adminapi.WriteError(w, http.StatusBadRequest, "账号池名称不能为空")
			return
		}
		var exists int
		_ = p.db.Read().QueryRowContext(ctx, "SELECT COUNT(*) FROM account_pools WHERE name = ? AND provider = ?", name, providerID).Scan(&exists)
		if exists > 0 {
			adminapi.WriteError(w, http.StatusBadRequest, "账号池名称已存在")
			return
		}
		poolID, err := newPoolID()
		if err != nil {
			adminapi.WriteError(w, http.StatusInternalServerError, "账号池创建失败")
			return
		}
		now := time.Now().Unix()
		var nextOrder int64
		_ = p.db.Read().QueryRowContext(ctx, "SELECT COALESCE(MAX(sort_order), -1) + 1 FROM account_pools WHERE provider = ?", providerID).Scan(&nextOrder)
		if _, err := p.db.Write().ExecContext(ctx,
			"INSERT INTO account_pools(id, name, note, sort_order, created_at, updated_at, provider) VALUES(?,?,?,?,?,?,?)",
			poolID, name, clip(strings.TrimSpace(body.Note), 200), nextOrder, now, now, providerID); err != nil {
			adminapi.WriteError(w, http.StatusInternalServerError, "账号池创建失败")
			return
		}
		pool, err := p.getPool(ctx, poolID)
		if err != nil || pool == nil {
			adminapi.WriteError(w, http.StatusNotFound, "账号池不存在")
			return
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "pool": pool})
	default:
		adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handlePoolItem 处理单个账号池的改名、备注、自动签到开关与删除；仍有密钥使用时不能删除。
func (p *Provider) handlePoolItem(w http.ResponseWriter, r *http.Request, rest string) {
	poolID := strings.TrimSpace(strings.Split(rest, "/")[0])
	if poolID == "" {
		adminapi.WriteError(w, http.StatusNotFound, "账号池不存在")
		return
	}
	ctx := r.Context()
	pool, err := p.getPool(ctx, poolID)
	if err != nil {
		adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if pool == nil {
		adminapi.WriteError(w, http.StatusNotFound, "账号池不存在")
		return
	}
	switch r.Method {
	case http.MethodPatch:
		var body struct {
			Name           *string `json:"name"`
			Note           *string `json:"note"`
			CheckinEnabled *bool   `json:"checkin_enabled"`
			Disabled       *bool   `json:"disabled"`
			DisableMode    *string `json:"disable_mode"`
		}
		if err := adminapi.DecodeJSON(r, &body); err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		if body.DisableMode != nil {
			mode := strings.TrimSpace(*body.DisableMode)
			if mode != "" && mode != "checkin_only" && mode != "full" {
				adminapi.WriteError(w, http.StatusBadRequest, "disable_mode 只支持 checkin_only / full")
				return
			}
		}
		sets, args := []string{}, []any{}
		if body.Name != nil {
			name := clip(strings.TrimSpace(*body.Name), 40)
			if name == "" {
				adminapi.WriteError(w, http.StatusBadRequest, "账号池名称不能为空")
				return
			}
			sets, args = append(sets, "name = ?"), append(args, name)
		}
		if body.Note != nil {
			sets, args = append(sets, "note = ?"), append(args, clip(strings.TrimSpace(*body.Note), 200))
		}
		if body.CheckinEnabled != nil {
			// 账号池的自动签到开关存在公共账号池表里，与 trae 共用同一个字段。
			enabled := 0
			if *body.CheckinEnabled {
				enabled = 1
			}
			sets, args = append(sets, "checkin_enabled = ?"), append(args, enabled)
		}
		if body.Disabled != nil {
			if *body.Disabled {
				mode := "checkin_only"
				if body.DisableMode != nil && strings.TrimSpace(*body.DisableMode) == "full" {
					mode = "full"
				}
				sets, args = append(sets, "disabled = ?", "disable_mode = ?"), append(args, 1, mode)
			} else {
				sets, args = append(sets, "disabled = ?", "disable_mode = ?"), append(args, 0, "")
				egress.ResetPoolFailures(providerID, poolID)
			}
		} else if body.DisableMode != nil && strings.TrimSpace(*body.DisableMode) != "" {
			sets, args = append(sets, "disable_mode = ?"), append(args, strings.TrimSpace(*body.DisableMode))
		}
		if len(sets) > 0 {
			sets, args = append(sets, "updated_at = ?"), append(args, time.Now().Unix(), poolID, providerID)
			if _, err := p.db.Write().ExecContext(ctx,
				"UPDATE account_pools SET "+strings.Join(sets, ", ")+" WHERE id = ? AND provider = ?", args...); err != nil {
				adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		pool, err = p.getPool(ctx, poolID)
		if err != nil || pool == nil {
			adminapi.WriteError(w, http.StatusNotFound, "账号池不存在")
			return
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "pool": pool})
	case http.MethodDelete:
		if pool.KeyCount > 0 {
			adminapi.WriteError(w, http.StatusConflict, fmt.Sprintf("仍有 %d 个密钥在使用这个账号池，先给它们换池或改为全部账号", pool.KeyCount))
			return
		}
		// 删除前先把池里的账号移出，避免留下指向不存在账号池的成员关系。
		if _, err := p.db.Write().ExecContext(ctx,
			"UPDATE buddy_accounts SET pool_id = '', updated_at = ? WHERE pool_id = ?", time.Now().Unix(), poolID); err != nil {
			adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if _, err := p.db.Write().ExecContext(ctx,
			"DELETE FROM account_pools WHERE id = ? AND provider = ?", poolID, providerID); err != nil {
			adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// buddyPoolDisabled 判断账号池是否已停用。
func (p *Provider) buddyPoolDisabled(ctx context.Context, poolID string) bool {
	if poolID == "" || p.db == nil || p.db.Read() == nil {
		return false
	}
	var disabled sql.NullInt64
	if err := p.db.Read().QueryRowContext(ctx, "SELECT disabled FROM account_pools WHERE id = ? AND provider = ?", poolID, providerID).Scan(&disabled); err != nil {
		return false
	}
	return disabled.Int64 != 0
}

// handlePoolOrder 保存 Buddy 账号池的展示顺序。
func (p *Provider) handlePoolOrder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	ctx := r.Context()
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := adminapi.DecodeJSON(r, &body); err != nil {
		adminapi.WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	rows, err := p.db.Read().QueryContext(ctx, "SELECT id FROM account_pools WHERE provider = ? ORDER BY sort_order ASC, created_at ASC", providerID)
	if err != nil {
		adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	existing := []string{}
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil && id != "" {
			existing = append(existing, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	ordered := adminapi.OrderIDs(existing, body.IDs)
	now := time.Now().Unix()
	tx, err := p.db.Write().BeginTx(ctx, nil)
	if err != nil {
		adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() { _ = tx.Rollback() }()
	for index, id := range ordered {
		if _, err := tx.ExecContext(ctx, "UPDATE account_pools SET sort_order = ?, updated_at = ? WHERE id = ? AND provider = ?", index, now, id, providerID); err != nil {
			adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if err := tx.Commit(); err != nil {
		adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "order": ordered})
}

// listPools 返回 buddy 的全部账号池，按排序值与创建时间升序。
func (p *Provider) listPools(ctx context.Context) ([]poolView, error) {
	rows, err := p.db.Read().QueryContext(ctx, poolSelect+" ORDER BY sort_order ASC, created_at ASC", providerID)
	if err != nil {
		return nil, fmt.Errorf("buddy: list pools: %w", err)
	}
	defer rows.Close()
	pools := []poolView{}
	for rows.Next() {
		pool, err := scanPool(rows)
		if err != nil {
			return nil, fmt.Errorf("buddy: scan pool: %w", err)
		}
		pools = append(pools, pool)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("buddy: list pools: %w", err)
	}
	for i := range pools {
		p.fillPoolCounts(ctx, &pools[i])
	}
	return pools, nil
}

// getPool 读取单个 buddy 账号池，不存在或不属于 buddy 时返回 nil。
func (p *Provider) getPool(ctx context.Context, poolID string) (*poolView, error) {
	pool, err := scanPool(p.db.Read().QueryRowContext(ctx, poolSelect+" AND id = ?", providerID, poolID))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("buddy: get pool: %w", err)
	}
	p.fillPoolCounts(ctx, &pool)
	return &pool, nil
}

// fillPoolCounts 补上池里的账号数与引用该池的密钥数。
func (p *Provider) fillPoolCounts(ctx context.Context, pool *poolView) {
	_ = p.db.Read().QueryRowContext(ctx, "SELECT COUNT(*) FROM buddy_accounts WHERE pool_id = ?", pool.ID).Scan(&pool.AccountCount)
	// 密钥限定单个后端时用 pool_id，允许全部后端时用 pool_ids（按后端分组的 JSON）。
	rows, err := p.db.Read().QueryContext(ctx, "SELECT pool_id, pool_ids FROM api_keys")
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var poolID, poolIDs string
		if rows.Scan(&poolID, &poolIDs) != nil {
			continue
		}
		if poolID == pool.ID {
			pool.KeyCount++
			continue
		}
		var ids map[string]string
		if json.Unmarshal([]byte(poolIDs), &ids) != nil {
			continue
		}
		for provider, id := range ids {
			if provider == providerID && id == pool.ID {
				pool.KeyCount++
				break
			}
		}
	}
}

func scanPool(row interface{ Scan(...any) error }) (poolView, error) {
	var out poolView
	var name, note sql.NullString
	var checkinEnabled sql.NullInt64
	var disabled sql.NullInt64
	var disableMode sql.NullString
	if err := row.Scan(&out.ID, &name, &note, &out.SortOrder, &out.CreatedAt, &out.UpdatedAt, &checkinEnabled, &disabled, &disableMode); err != nil {
		return out, err
	}
	out.Name, out.Note, out.Provider = name.String, note.String, providerID
	out.CheckinEnable = checkinEnabled.Int64 != 0
	out.Disabled = disabled.Int64 != 0
	if out.Disabled {
		out.DisableMode = "checkin_only"
		if disableMode.String == "full" {
			out.DisableMode = "full"
		}
	}
	return out, nil
}

// poolExists 判断账号池是否存在且属于 buddy。
func (p *Provider) poolExists(ctx context.Context, poolID string) bool {
	pool, err := p.getPool(ctx, poolID)
	return err == nil && pool != nil
}

func newPoolID() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return "pool_" + hex.EncodeToString(buf[:]), nil
}

// clip 按字符数截断文本。
func clip(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit])
}
