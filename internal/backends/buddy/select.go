package buddy

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/credit"
	"github.com/many-mouth/many-mouth/internal/core/egress"
	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/provider"
)

// selectionConfig 是选号用的全局配置快照；为零值时使用与 Trae 一致的默认值。
type selectionConfig struct {
	AffinityTTL         int64
	CooldownSeconds     int64
	DefaultConcurrency  int
	MinCredits          float64
	PreferExpiring      bool
	ExpiringWindow      int64
	RotationIdleSeconds int64
	RotationCreditShare float64
}

func (p *Provider) selectionConfig(ctx context.Context) selectionConfig {
	out := selectionConfig{
		AffinityTTL:         config.SecondsPerDay,
		CooldownSeconds:     120,
		DefaultConcurrency:  3,
		ExpiringWindow:      7 * config.SecondsPerDay,
		RotationIdleSeconds: 1800,
		RotationCreditShare: 0,
	}
	if p == nil {
		return out
	}
	p.mu.RLock()
	cfg := p.cfg
	p.mu.RUnlock()
	if cfg != nil {
		if cfg.ConversationAffinityTTL > 0 {
			out.AffinityTTL = int64(cfg.ConversationAffinityTTL)
		}
		if cfg.AccountCooldown > 0 {
			out.CooldownSeconds = int64(cfg.AccountCooldown)
		}
		if cfg.DefaultConcurrency > 0 {
			out.DefaultConcurrency = cfg.DefaultConcurrency
		}
		out.MinCredits = cfg.MinAccountCredits
		out.PreferExpiring = cfg.PreferExpiringCredits
		if cfg.AccountRotationIdleSeconds > 0 {
			out.RotationIdleSeconds = int64(cfg.AccountRotationIdleSeconds)
		}
		out.RotationCreditShare = cfg.AccountRotationCreditShare
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if settings := p.loadRefreshSettings(ctx); settings.PreferExpiring != nil || settings.DefaultConcurrency != nil || settings.MinCredits != nil || settings.CreditShare != nil {
		if settings.PreferExpiring != nil {
			out.PreferExpiring = *settings.PreferExpiring
		}
		if settings.DefaultConcurrency != nil {
			out.DefaultConcurrency = *settings.DefaultConcurrency
		}
		if settings.MinCredits != nil {
			out.MinCredits = *settings.MinCredits
		}
		if settings.CreditShare != nil {
			out.RotationCreditShare = *settings.CreditShare / 100
		}
	}
	return out
}

// pickNativeAccount 按与 Trae 一致的规则选号：
// 池/白名单/排除过滤 → 冷却到期恢复 → 积分闸值 → 会话粘性 → 临期积分/余额/在途/游标排序 →
// 第一个未满并发容量的账号（全满退回最空闲账号）。
func (p *Provider) pickNativeAccount(ctx context.Context, policy model.PickPolicy) (*model.AccountRef, error) {
	cfg := p.selectionConfig(ctx)
	records, err := p.accounts.List(ctx)
	if err != nil {
		return nil, model.NewAPIError(http.StatusInternalServerError, providerID+"_store_error", err.Error())
	}
	allowed := map[string]bool{}
	for _, id := range policy.AllowedAccounts {
		if id = strings.TrimSpace(id); id != "" {
			allowed[id] = true
		}
	}
	excluded := map[string]bool{}
	for _, id := range policy.ExcludeAccounts {
		if id = strings.TrimSpace(id); id != "" {
			excluded[id] = true
		}
	}
	now := time.Now().Unix()
	disabledPools := egress.DisabledPools(ctx, p.db)

	p.nativeMu.Lock()
	defer p.nativeMu.Unlock()
	if p.nativeStats == nil {
		p.nativeStats = map[string]*nativeStat{}
		p.nativeConversations = map[string]string{}
		p.nativeConversationAt = map[string]int64{}
	}
	if p.nativeCursors == nil {
		p.nativeCursors = map[string]int{}
	}

	// 冷却到期：回写为 active，与原 EffectiveStatus 的语义一致。
	// 停用且带冷却到期时间的是积分耗尽停用，到期同样恢复；手动停用没有到期时间。
	var reactivated []string
	candidates := make([]account.Record, 0, len(records))
	for i := range records {
		rec := records[i]
		if (rec.Status == account.StatusCooldown || rec.Status == account.StatusDisabled) && rec.CooldownUntil > 0 && rec.CooldownUntil <= now {
			rec.Status = account.StatusActive
			rec.StatusReason = ""
			rec.CooldownUntil = 0
			reactivated = append(reactivated, rec.ID)
		}
		if account.PendingAccount(rec.ID) || rec.Status != account.StatusActive || !rec.ModelRequestsEnabled {
			continue
		}
		if excluded[rec.ID] {
			continue
		}
		if rec.PoolID != "" && disabledPools[rec.PoolID] {
			continue
		}
		if policy.PoolID != "" {
			if rec.PoolID != policy.PoolID {
				continue
			}
		} else if len(allowed) > 0 && !allowed[rec.ID] && !allowed[rec.UID] {
			continue
		}
		candidates = append(candidates, rec)
	}
	if len(reactivated) > 0 {
		go func(ids []string) {
			bg, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			for _, id := range ids {
				_ = p.accounts.SetStatus(bg, id, account.StatusActive, "", 0)
			}
		}(reactivated)
	}
	if len(candidates) == 0 {
		return nil, p.noAccountError(policy.PoolID, len(records))
	}

	// 积分闸值：有余额记录的账号低于门槛时不再接新请求。
	balances := map[string]float64{}
	if snaps, err := credit.Snapshots(ctx, p.db, credit.ProviderBuddy); err == nil {
		for id, snap := range snaps {
			balances[id] = snap.Available
		}
	}
	if cfg.MinCredits > 0 {
		filtered := make([]account.Record, 0, len(candidates))
		for _, rec := range candidates {
			if balance, ok := balances[rec.ID]; !ok || balance >= cfg.MinCredits {
				filtered = append(filtered, rec)
			}
		}
		candidates = filtered
		if len(candidates) == 0 {
			return nil, p.noAccountError(policy.PoolID, len(records))
		}
	}

	// 会话粘性：绑定账号仍有并发容量时优先沿用；过期、空闲超时、余额耗尽或对话消耗占比超阈值时轮转。
	if key := strings.TrimSpace(policy.ConversationKey); key != "" {
		if bound := p.affinityOrRotate(ctx, key, cfg, &balances); bound != "" {
			for i := range candidates {
				if candidates[i].ID != bound {
					continue
				}
				st := p.statForNativeLocked(bound)
				if st.inflight < int64(p.concurrencyOf(candidates[i], cfg)) {
					return p.commitNativePick(policy, candidates[i], st, now), nil
				}
				break
			}
		}
	}

	var expiring map[string]int64
	if cfg.PreferExpiring {
		expiring = p.accounts.ExpiringAccounts(ctx, cfg.ExpiringWindow)
	}
	scope := selectionScopeKey(candidates)
	cursor := p.nativeCursors[scope]
	ordered := make([]account.Record, len(candidates))
	copy(ordered, candidates)
	total := len(ordered)
	positions := make(map[string]int, total)
	for i, rec := range ordered {
		positions[rec.ID] = i
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		return provider.SelectionLess(a.ID, b.ID, int(p.statForNativeLocked(a.ID).inflight), int(p.statForNativeLocked(b.ID).inflight), balances, expiring, cursor, total, positions)
	})
	chosen := ordered[0]
	for _, rec := range ordered {
		st := p.statForNativeLocked(rec.ID)
		if st.inflight < int64(p.concurrencyOf(rec, cfg)) {
			chosen = rec
			break
		}
	}
	if st := p.statForNativeLocked(chosen.ID); st.inflight >= int64(p.concurrencyOf(chosen, cfg)) {
		chosen = ordered[0]
		for _, rec := range ordered[1:] {
			if p.statForNativeLocked(rec.ID).inflight < p.statForNativeLocked(chosen.ID).inflight {
				chosen = rec
			}
		}
	}
	idx := 0
	for i, rec := range candidates {
		if rec.ID == chosen.ID {
			idx = i
			break
		}
	}
	p.nativeCursors[scope] = (idx + 1) % len(candidates)
	st := p.statForNativeLocked(chosen.ID)
	return p.commitNativePick(policy, chosen, st, now), nil
}

// commitNativePick 记在途与最近使用时间、更新会话归属，并返回账号引用。
func (p *Provider) commitNativePick(policy model.PickPolicy, chosen account.Record, st *nativeStat, now int64) *model.AccountRef {
	st.inflight++
	st.lastUsed = now
	if key := strings.TrimSpace(policy.ConversationKey); key != "" {
		if len(p.nativeConversations) >= nativeConversationLimit {
			p.nativeConversations, p.nativeConversationAt = map[string]string{}, map[string]int64{}
		}
		p.nativeConversations[key], p.nativeConversationAt[key] = chosen.ID, now
		go func(key, accountID string) {
			bg, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = p.accounts.BindConversationAccount(bg, key, accountID, time.Now().Unix()-p.selectionConfig(bg).AffinityTTL)
		}(key, chosen.ID)
	}
	return &model.AccountRef{
		ID: chosen.ID, Provider: providerID, UserID: chosen.UID,
		Label:                firstNonEmpty(chosen.Label, chosen.Nickname, chosen.UID, chosen.ID),
		Status:               "active",
		ModelRequestsEnabled: true,
	}
}

// affinityOrRotate 返回会话当前应沿用的账号；账号过期、空闲超时、余额耗尽或对话消耗占比超阈值时返回空串。
func (p *Provider) affinityOrRotate(ctx context.Context, key string, cfg selectionConfig, balances *map[string]float64) string {
	bound, updatedAt := p.nativeConversations[key], p.nativeConversationAt[key]
	if bound == "" {
		if id, updated, ok := p.accounts.ConversationAffinity(ctx, key); ok {
			bound, updatedAt = id, updated
		}
	}
	if bound == "" {
		return ""
	}
	if cfg.AffinityTTL > 0 && time.Now().Unix()-updatedAt > cfg.AffinityTTL {
		delete(p.nativeConversations, key)
		delete(p.nativeConversationAt, key)
		go func() {
			bg, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = p.accounts.UnbindConversationAccount(bg, key)
		}()
		return ""
	}
	if cfg.RotationIdleSeconds > 0 && time.Now().Unix()-updatedAt > cfg.RotationIdleSeconds {
		return ""
	}
	var balance *float64
	if *balances != nil {
		if v, ok := (*balances)[bound]; ok {
			copyV := v
			balance = &copyV
		}
	}
	if balance != nil && *balance <= 0 {
		return ""
	}
	if cfg.RotationCreditShare > 0 && balance != nil {
		if used := p.accounts.ConversationCredits(ctx, key, bound); used > 0 && used >= *balance*cfg.RotationCreditShare {
			return ""
		}
	}
	return bound
}

func (p *Provider) statForNativeLocked(id string) *nativeStat {
	st := p.nativeStats[id]
	if st == nil {
		st = &nativeStat{}
		p.nativeStats[id] = st
	}
	return st
}

func (p *Provider) concurrencyOf(rec account.Record, cfg selectionConfig) int64 {
	if cfg.DefaultConcurrency <= 0 {
		return 3
	}
	return int64(cfg.DefaultConcurrency)
}

func (p *Provider) noAccountError(poolID string, total int) *model.APIError {
	scope := "账号池内"
	if poolID == "" {
		scope = ""
	}
	return model.NewAPIError(http.StatusServiceUnavailable, "no_account",
		fmt.Sprintf("%s没有可用账号（共 %d 个账号）", scope, total))
}

func selectionScopeKey(records []account.Record) string {
	ids := make([]string, 0, len(records))
	for _, rec := range records {
		ids = append(ids, rec.ID)
	}
	return provider.ScopeKey(ids)
}
