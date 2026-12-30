package trae

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/provider"
)

var (
	_ provider.CatalogProvider = (*Provider)(nil)
	_ provider.AccountBinding  = (*Provider)(nil)
	_ provider.TokenRefresher  = (*Provider)(nil)
	_ provider.MediaProvider   = (*Provider)(nil)
	_ provider.SessionProvider = (*Provider)(nil)
)

// --- CatalogProvider ---

// Catalog 返回合并后的模型目录快照；没有可用目录时返回 nil。
func (p *Provider) Catalog(ctx context.Context) map[string]any {
	if p == nil {
		return nil
	}
	catalog, err := p.GetModelCatalog(ctx, "")
	if err != nil || catalog == nil {
		return nil
	}
	if groups, _ := catalog["groups"].(map[string]any); len(groups) == 0 {
		return nil
	}
	return catalog
}

// ResolveModel 在目录快照中解析模型（通道前缀、别名、档位后缀）。
func (p *Provider) ResolveModel(catalog map[string]any, name string, preferMax bool) *model.ResolvedModel {
	return upstream.ResolveModel(catalog, name, preferMax, "")
}

// ActiveAccountAvailable 判断在账号过滤条件下是否存在可用账号。
func (p *Provider) ActiveAccountAvailable(ctx context.Context, allowed map[string]bool, minCredits float64) bool {
	if p == nil || p.accounts == nil {
		return false
	}
	recs, err := p.accounts.List(ctx)
	if err != nil {
		return false
	}
	balances := map[string]float64{}
	hasBalance := map[string]bool{}
	if minCredits > 0 && p.db != nil && p.db.Read() != nil {
		if rows, qerr := p.db.Read().QueryContext(ctx, "SELECT account_id, balance FROM credit_balance"); qerr == nil {
			defer rows.Close()
			for rows.Next() {
				var id string
				var balance float64
				if rows.Scan(&id, &balance) != nil {
					continue
				}
				balances[id] = balance
				hasBalance[id] = true
			}
		}
	}
	now := time.Now().Unix()
	disabledPools := p.accounts.DisabledPools(ctx)
	for _, rec := range recs {
		if allowed != nil && !allowed[rec.ID] {
			continue
		}
		if rec.PoolID != "" && disabledPools[rec.PoolID] {
			continue
		}
		available := false
		switch rec.Status {
		case account.StatusActive:
			available = rec.ModelRequestsEnabled
		case account.StatusCooldown, account.StatusDisabled:
			if rec.CooldownUntil > 0 && rec.CooldownUntil <= now {
				// 冷却/积分耗尽停用到期自动恢复：落库 status=active/status_reason=''，不等 refresher。
				if p.db != nil && p.db.Write() != nil {
					_, _ = p.db.Write().ExecContext(ctx,
						"UPDATE accounts SET status = ?, status_reason = '', cooldown_until = NULL, updated_at = ? WHERE id = ? AND status = ?",
						account.StatusActive, time.Now().Unix(), rec.ID, rec.Status)
				}
				_ = p.accounts.LogEvent(ctx, rec.ID, "status_active", "account-router")
				available = true
			}
		}
		if !available {
			continue
		}
		if minCredits > 0 && hasBalance[rec.ID] && balances[rec.ID] < minCredits {
			continue
		}
		return true
	}
	return false
}

// --- AccountBinding ---

const (
	traeAccountExistsQuery  = "SELECT id FROM accounts WHERE id = ?"
	xhxAccountExistsQuery   = "SELECT uid FROM xhx_accounts WHERE uid = ?"
	buddyAccountExistsQuery = "SELECT id FROM buddy_accounts WHERE id = ?"
)

func queryRowExists(ctx context.Context, db *sql.DB, query string, args ...any) bool {
	if db == nil {
		return false
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return false
	}
	defer rows.Close()
	return rows.Next()
}

// FilterBoundAccounts 保留属于本后端的账号 ID；其他后端命中的 ID 跳过，未知 ID 保留。
func (p *Provider) FilterBoundAccounts(ctx context.Context, ids []string) []string {
	if len(ids) == 0 || p == nil || p.db == nil || p.db.Read() == nil {
		return ids
	}
	db := p.db.Read()
	foreignQueries := []string{xhxAccountExistsQuery, buddyAccountExistsQuery}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if queryRowExists(ctx, db, traeAccountExistsQuery, id) {
			out = append(out, id)
			continue
		}
		foreign := false
		for _, query := range foreignQueries {
			if queryRowExists(ctx, db, query, id) {
				foreign = true
				break
			}
		}
		if !foreign {
			out = append(out, id)
		}
	}
	return out
}

// PoolAccountIDs 返回指定账号池内的账号 ID 集合。
func (p *Provider) PoolAccountIDs(ctx context.Context, poolID string) (map[string]bool, error) {
	if p == nil || p.accounts == nil {
		return nil, errors.New("account store unavailable")
	}
	raw, err := p.accounts.PoolAccountIDs(ctx, poolID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(raw))
	for id := range raw {
		out[id] = true
	}
	return out, nil
}

// AccountExists 判断账号 ID 是否属于本后端。
func (p *Provider) AccountExists(ctx context.Context, accountID string) bool {
	if p == nil || p.accounts == nil || strings.TrimSpace(accountID) == "" {
		return false
	}
	rec, err := p.accounts.Get(ctx, accountID)
	return err == nil && rec != nil
}

// --- TokenRefresher ---

// ForceRefreshToken 强制刷新账号访问令牌。
func (p *Provider) ForceRefreshToken(ctx context.Context, accountID string, force bool) (bool, error) {
	if p == nil {
		return false, errors.New("provider unavailable")
	}
	res, err := p.RefreshAccountToken(ctx, accountID, force)
	return res.OK, err
}
