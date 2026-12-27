package buddy

import (
	"context"
	"math"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/credit"
)

// AccountStatusSummary 汇总原生账号池的状态，供 /metrics 的账号与上游状态区块使用。
// 状态取冷却结束后的实际状态；需要重登与被上游风控限制的账号都计入 Relogin（无法自动恢复的失效账号）；
// Expiring 是 7 天内登录态将失效、需要重新登录的账号数（口径与 trae / xhx 的 expiring 一致）。
// 账号池未就绪或读取失败时返回零值。
func (p *Provider) AccountStatusSummary(ctx context.Context) adminapi.AccountStatusSummary {
	if !p.nativeReady() {
		return adminapi.AccountStatusSummary{}
	}
	records, err := p.accounts.List(ctx)
	if err != nil {
		return adminapi.AccountStatusSummary{}
	}
	out := adminapi.AccountStatusSummary{Total: int64(len(records))}
	// 刷新令牌即将过期，或没有刷新令牌而访问令牌即将过期：过期后无法续期，只能重新登录。
	now := time.Now().Unix()
	deadline := now + 7*config.SecondsPerDay
	for _, rec := range records {
		switch rec.EffectiveStatus() {
		case account.StatusActive:
			out.Active++
		case account.StatusCooldown:
			out.Cooldown++
		case account.StatusRelogin, account.StatusRisk:
			out.Relogin++
		case account.StatusDisabled:
			out.Disabled++
		}
		refreshExpiring := rec.RefreshExpiresAt > now && rec.RefreshExpiresAt <= deadline
		accessExpiring := !rec.HasRefreshToken && rec.TokenExpiresAt > now && rec.TokenExpiresAt <= deadline
		if refreshExpiring || accessExpiring {
			out.Expiring++
		}
	}
	return out
}

// AvailableCredits 返回原生账号池的可用积分合计，口径与 /credits 一致：
// 只累计已与上游同步过的账号快照，单账号余额不小于 0。
// 账号池未就绪或读取失败时 ok 为 false，表示余额未知。
func (p *Provider) AvailableCredits(ctx context.Context) (float64, bool) {
	if !p.nativeReady() {
		return 0, false
	}
	records, err := p.accounts.List(ctx)
	if err != nil {
		return 0, false
	}
	snaps, err := credit.Snapshots(ctx, p.db, credit.ProviderBuddy)
	if err != nil {
		return 0, false
	}
	total := 0.0
	for _, rec := range records {
		if snap, ok := snaps[rec.ID]; ok && snap.SyncedAt > 0 {
			total += math.Max(0, snap.Available)
		}
	}
	// 保留 4 位小数，与 /credits 的展示口径一致。
	return math.Round(total*10000) / 10000, true
}

// StickySessionCount 返回当前仍有效的原生会话归属数，对应仪表盘的「粘性会话」。
func (p *Provider) StickySessionCount(ctx context.Context) int64 {
	if p == nil {
		return 0
	}
	now := time.Now().Unix()
	ttl := int64(nativeConversationTTL.Seconds())
	p.nativeMu.Lock()
	defer p.nativeMu.Unlock()
	var count int64
	for key, id := range p.nativeConversations {
		if id == "" {
			continue
		}
		if now-p.nativeConversationAt[key] <= ttl {
			count++
		}
	}
	return count
}
