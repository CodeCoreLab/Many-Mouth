package xhx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/credit"
	"github.com/many-mouth/many-mouth/internal/core/egress"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// accountStat 保存进程内账号观测与轮转状态，重启后清零。
type accountStat struct {
	lastUsed         float64
	cooldownUntil    float64
	failures         int
	requests         int
	successes        int
	totalFailures    int
	promptTokens     int
	completionTokens int
	lastError        string
	lastErrorAt      string
	cooldownReason   string
	inflight         int
	points           int
	expiringPoints   int
	expireAt         float64
	hard             bool
	authFailed       bool
	requestTimes     []int64
	// v2DeniedUntil 是 200114 后的短时 v2 不可用截止时间（Unix 秒），期间直接走 v1 非流式旁路；不是冷却。
	v2DeniedUntil float64
}

func (s *accountStat) cooling(now float64) bool {
	return s.cooldownUntil > now
}

func (s *accountStat) cooldownLeft(now float64) int64 {
	if s.cooldownUntil <= now {
		return 0
	}
	return int64(s.cooldownUntil - now)
}

func (p *Provider) ensureStats() {
	if p.stats == nil {
		p.stats = map[string]*accountStat{}
	}
	if p.renewLocks == nil {
		p.renewLocks = map[string]*sync.Mutex{}
	}
}

func (p *Provider) statFor(accountID string) *accountStat {
	p.statsMu.Lock()
	defer p.statsMu.Unlock()
	p.ensureStats()
	st := p.stats[accountID]
	if st == nil {
		st = &accountStat{}
		p.stats[accountID] = st
	}
	return st
}

func (p *Provider) renewLock(accountID string) *sync.Mutex {
	p.statsMu.Lock()
	defer p.statsMu.Unlock()
	p.ensureStats()
	l := p.renewLocks[accountID]
	if l == nil {
		l = &sync.Mutex{}
		p.renewLocks[accountID] = l
	}
	return l
}

func (p *Provider) inflightAccounts() int {
	p.statsMu.Lock()
	defer p.statsMu.Unlock()
	count := 0
	for _, st := range p.stats {
		if st.inflight > 0 {
			count++
		}
	}
	return count
}

func (p *Provider) totalInflight() int {
	p.statsMu.Lock()
	defer p.statsMu.Unlock()
	total := 0
	for _, st := range p.stats {
		if st.inflight > 0 {
			total += st.inflight
		}
	}
	return total
}

// pickAccount 选号优先级：临期积分 → 余额多 → 在途少 → 最久未用。
func (p *Provider) pickAccount(ctx context.Context, policy model.PickPolicy) (*Account, *model.AccountRef, error) {
	cfg := p.currentConfig()
	accounts, err := p.store.listAccounts(ctx)
	if err != nil {
		return nil, nil, model.NewAPIError(http.StatusInternalServerError, "xhx_store_error", err.Error())
	}
	// 统一积分快照的可用余额（校准余额 - 本地扣减），用于积分闸值与会话轮换判断。
	balances := map[string]float64{}
	if snaps, serr := credit.Snapshots(ctx, p.db, credit.ProviderXhx); serr == nil {
		for id, snap := range snaps {
			balances[id] = snap.Available
		}
	}
	disabledPools := egress.DisabledPools(ctx, p.db)
	allowed := map[string]bool{}
	for _, id := range policy.AllowedAccounts {
		if id != "" {
			allowed[id] = true
		}
	}
	excluded := map[string]bool{}
	for _, id := range policy.ExcludeAccounts {
		if id != "" {
			excluded[id] = true
		}
	}
	nowMono := float64(time.Now().UnixNano()) / 1e9
	boundID := ""
	if key := strings.TrimSpace(policy.ConversationKey); key != "" && p.store != nil {
		storeKey := xhxConversationKey(key)
		if bound, updatedAt, ok := p.store.conversationAffinity(ctx, storeKey); ok {
			ttl := p.conversationAffinityTTL()
			if ttl > 0 && time.Now().Unix()-updatedAt > ttl {
				_ = p.store.unbindConversation(ctx, storeKey)
			} else if p.conversationShouldRotate(ctx, key, bound, balances, cfg) {
				// 余额耗尽或本会话在该账号上的消耗达到余额占比：解绑旧号，本次改选新号，成功后重新绑定。
				_ = p.store.unbindConversation(ctx, storeKey)
				p.store.addEvent(ctx, "affinity", bound, "rotate",
					fmt.Sprintf("会话 %s 触发轮换（余额耗尽或本会话消耗达余额占比），解绑账号 %s", xhxConversationLabel(key), bound))
			} else {
				boundID = bound
			}
		}
	}
	p.statsMu.Lock()
	p.ensureStats()
	type candidate struct {
		key     [5]float64
		account Account
	}
	candidates := make([]candidate, 0, len(accounts))
	for _, acc := range accounts {
		if acc.Disabled || acc.ModelDisabled {
			continue
		}
		if acc.PoolID != "" && disabledPools[acc.PoolID] {
			continue
		}
		if policy.PoolID != "" && acc.PoolID != policy.PoolID {
			continue
		}
		// 绑定了账号池时以池为准；未绑定时才套用白名单/指定账号。
		if policy.PoolID == "" && len(allowed) > 0 && !allowed[acc.AccountID] {
			continue
		}
		if excluded[acc.AccountID] {
			continue
		}
		// 积分闸值：有余额快照的账号低于门槛时不再接新请求；没有记录的不受限。
		if cfg.MinCredits > 0 {
			if balance, ok := balances[acc.AccountID]; ok && balance < cfg.MinCredits {
				continue
			}
		}
		st := p.stats[acc.AccountID]
		if st == nil {
			st = &accountStat{}
			p.stats[acc.AccountID] = st
		}
		if st.cooling(nowMono) {
			continue
		}
		if cfg.MaxInflight > 0 && st.inflight >= cfg.MaxInflight {
			continue
		}
		urgent := 1.0
		expire := 0.0
		if cfg.PreferExpiring && st.expiringPoints > 0 {
			urgent = 0
			expire = st.expireAt
		}
		balance := -float64(st.points)
		candidates = append(candidates, candidate{
			key:     [5]float64{urgent, expire, balance, float64(st.inflight), st.lastUsed},
			account: acc,
		})
	}
	if len(candidates) == 0 {
		total := len(accounts)
		p.statsMu.Unlock()
		if policy.PoolID != "" {
			return nil, nil, model.NewAPIError(http.StatusServiceUnavailable, "no_account", fmt.Sprintf("账号池内没有可用账号（共 %d 个账号）", total))
		}
		return nil, nil, model.NewAPIError(http.StatusServiceUnavailable, "no_account", fmt.Sprintf("没有可用账号（共 %d 个，全部停用/仅签到/冷却/在途已满）", total))
	}
	best := 0
	boundHit := false
	if boundID != "" {
		for i := range candidates {
			if candidates[i].account.AccountID == boundID {
				best = i
				boundHit = true
				break
			}
		}
	}
	if !boundHit {
		sort.SliceStable(candidates, func(i, j int) bool {
			a, b := candidates[i].key, candidates[j].key
			for k := range a {
				if a[k] != b[k] {
					return a[k] < b[k]
				}
			}
			return false
		})
	}
	chosen := candidates[best].account
	st := p.stats[chosen.AccountID]
	st.lastUsed = nowMono
	st.inflight++
	p.statsMu.Unlock()
	ref := &model.AccountRef{
		ID: chosen.AccountID, Provider: providerID, UserID: chosen.AccountID,
		Label: chosen.Nickname, Status: "active", ModelRequestsEnabled: true,
	}
	if ref.Label == "" {
		ref.Label = chosen.AccountID
	}
	return &chosen, ref, nil
}

// conversationShouldRotate 判断粘性会话是否该换号：余额耗尽，或本对话在该账号上已消耗积分达到余额的设定占比。
func (p *Provider) conversationShouldRotate(ctx context.Context, conversationKey, accountID string, balances map[string]float64, cfg Config) bool {
	balance, ok := balances[accountID]
	if !ok {
		return false
	}
	if balance <= 0 {
		return true
	}
	if cfg.CreditShare > 0 && p.store != nil {
		if used := p.store.conversationCredits(ctx, conversationKey, accountID); used > 0 && used >= balance*cfg.CreditShare/100 {
			return true
		}
	}
	return false
}

func (p *Provider) releaseAccount(accountID string) {
	p.statsMu.Lock()
	defer p.statsMu.Unlock()
	if st := p.stats[accountID]; st != nil && st.inflight > 0 {
		st.inflight--
	}
}

func (p *Provider) markSuccess(accountID string, usage *model.Usage) {
	p.statsMu.Lock()
	p.ensureStats()
	st := p.statForLocked(accountID)
	st.failures = 0
	st.cooldownUntil = 0
	st.cooldownReason = ""
	st.hard = false
	st.authFailed = false
	// 请求已成功，清掉上一次失败留下的错误信息，避免正常账号仍显示旧的设备/鉴权错误。
	st.lastError = ""
	st.lastErrorAt = ""
	st.requests++
	st.successes++
	if usage != nil {
		st.promptTokens += usage.PromptTokens
		st.completionTokens += usage.CompletionTokens
		if usage.PromptTokens == 0 && usage.CompletionTokens == 0 && usage.TotalTokens > 0 {
			st.promptTokens += usage.TotalTokens
		}
	}
	p.statsMu.Unlock()
	p.clearPersistedCooldown(accountID)
}

// markV2Unavailable 记录账号 v2 对话接口短时不可用（200114），期间直接走 v1 非流式旁路；
// 不设置 cooldownUntil，也不影响选号/冷却状态。
func (p *Provider) markV2Unavailable(accountID string, ttl time.Duration) {
	if p == nil || accountID == "" || ttl <= 0 {
		return
	}
	until := float64(time.Now().Add(ttl).UnixNano()) / 1e9
	p.statsMu.Lock()
	p.ensureStats()
	st := p.statForLocked(accountID)
	st.v2DeniedUntil = until
	p.statsMu.Unlock()
}

func (p *Provider) v2Unavailable(accountID string) bool {
	if p == nil || accountID == "" {
		return false
	}
	p.statsMu.Lock()
	defer p.statsMu.Unlock()
	st := p.stats[accountID]
	if st == nil || st.v2DeniedUntil <= 0 {
		return false
	}
	return st.v2DeniedUntil > float64(time.Now().UnixNano())/1e9
}

func (p *Provider) recordUsage(accountID string, usage *model.Usage) {
	if p == nil || accountID == "" || usage == nil {
		return
	}
	p.statsMu.Lock()
	defer p.statsMu.Unlock()
	p.ensureStats()
	st := p.statForLocked(accountID)
	st.promptTokens += usage.PromptTokens
	st.completionTokens += usage.CompletionTokens
	if usage.PromptTokens == 0 && usage.CompletionTokens == 0 && usage.TotalTokens > 0 {
		st.promptTokens += usage.TotalTokens
	}
}

func (p *Provider) statForLocked(accountID string) *accountStat {
	if p.stats == nil {
		p.stats = map[string]*accountStat{}
	}
	st := p.stats[accountID]
	if st == nil {
		st = &accountStat{}
		p.stats[accountID] = st
	}
	return st
}

func (p *Provider) updateBalance(accountID string, points int64, expiring *int64, expireAt *float64) {
	p.statsMu.Lock()
	defer p.statsMu.Unlock()
	p.ensureStats()
	st := p.statForLocked(accountID)
	if points < 0 {
		points = 0
	}
	st.points = int(points)
	if expiring != nil {
		v := *expiring
		if v < 0 {
			v = 0
		}
		st.expiringPoints = int(v)
	}
	if expireAt != nil {
		st.expireAt = *expireAt
	}
}

func (p *Provider) markFailure(accountID string, kind string, seconds int64, penalize bool, reason string) {
	if !penalize {
		return
	}
	cfg := p.currentConfig()
	now := float64(time.Now().UnixNano()) / 1e9
	fatal := kind == "认证失败"
	p.statsMu.Lock()
	p.ensureStats()
	st := p.statForLocked(accountID)
	st.failures++
	st.requests++
	st.totalFailures++
	st.lastError = truncateString(reason, 300)
	st.lastErrorAt = time.Now().Format(time.RFC3339)
	if seconds > 0 {
		st.cooldownUntil = now + float64(seconds)
	} else {
		backoff := cfg.Cooldown * float64(int(1)<<min(st.failures-1, 20))
		if backoff > 600 {
			backoff = 600
		}
		if fatal && backoff < 300 {
			backoff = 300
		}
		st.cooldownUntil = now + backoff
	}
	st.hard = seconds > 0
	st.authFailed = fatal
	reason = strings.TrimSpace(reason)
	if reason == "" {
		if fatal {
			reason = "auth failed"
		} else {
			reason = "upstream error"
		}
	}
	st.cooldownReason = reason
	until := st.cooldownUntil
	reasonOut := st.cooldownReason
	p.statsMu.Unlock()
	// 200109/200108 等「受限」类账号级硬冷却可持久化，重启后继续生效；
	// 积分不足停用同样持久化，重启后仍能显示到期时间并在到期后自动恢复。
	if (kind == "受限" || kind == "积分不足") && seconds > 0 {
		p.persistCooldown(accountID, until, reasonOut)
	}
}

func (p *Provider) clearPenalty(accountID string) {
	p.statsMu.Lock()
	p.ensureStats()
	st := p.statForLocked(accountID)
	st.failures = 0
	st.cooldownUntil = 0
	st.cooldownReason = ""
	st.hard = false
	st.authFailed = false
	p.statsMu.Unlock()
	p.clearPersistedCooldown(accountID)
}

// quotaDisabled 判断账号是否处于「积分耗尽停用」：停用并带有持久化的硬冷却到期时间。
func (p *Provider) quotaDisabled(accountID string) bool {
	if p == nil || accountID == "" {
		return false
	}
	p.statsMu.Lock()
	defer p.statsMu.Unlock()
	st := p.stats[accountID]
	return st != nil && st.hard && st.cooldownUntil > 0
}

// recoverExpiredQuotaDisabled 把积分耗尽停用已到期的账号恢复为启用。
func (p *Provider) recoverExpiredQuotaDisabled(ctx context.Context, accounts []Account, now time.Time) {
	if p == nil || p.store == nil {
		return
	}
	nowMono := float64(now.UnixNano()) / 1e9
	for _, acc := range accounts {
		if !acc.Disabled || !p.quotaDisabled(acc.AccountID) {
			continue
		}
		p.statsMu.Lock()
		st := p.stats[acc.AccountID]
		expired := st == nil || !st.cooling(nowMono)
		p.statsMu.Unlock()
		if !expired {
			continue
		}
		if err := p.store.setDisabled(ctx, acc.AccountID, false); err != nil {
			continue
		}
		p.clearPenalty(acc.AccountID)
		p.store.addEvent(ctx, "status", acc.AccountID, "enable", "积分耗尽冷却到期，已恢复启用")
	}
}

const (
	cooldownSettingKey     = "backend:xhx:cooldowns"
	rateLimitWindowSeconds = int64(3600)
)

type persistedCooldown struct {
	Until  float64 `json:"until"`
	Reason string  `json:"reason,omitempty"`
}

// allowAccountRequest 执行单账号滚动 1 小时请求上限；返回 false 时调用方直接限流不回退冷却。
func (p *Provider) allowAccountRequest(accountID string) bool {
	if p == nil || accountID == "" {
		return true
	}
	limit := p.configSnapshot().AccountRequestsPerHour
	if limit <= 0 {
		return true
	}
	now := time.Now().Unix()
	p.statsMu.Lock()
	p.ensureStats()
	st := p.statForLocked(accountID)
	cutoff := now - rateLimitWindowSeconds
	kept := st.requestTimes[:0]
	for _, ts := range st.requestTimes {
		if ts > cutoff {
			kept = append(kept, ts)
		}
	}
	st.requestTimes = kept
	if len(st.requestTimes) >= limit {
		p.statsMu.Unlock()
		return false
	}
	st.requestTimes = append(st.requestTimes, now)
	p.statsMu.Unlock()
	return true
}

func (p *Provider) readPersistedCooldowns(ctx context.Context) map[string]persistedCooldown {
	entries := map[string]persistedCooldown{}
	if p == nil || p.db == nil || p.db.Read() == nil {
		return entries
	}
	raw, ok, err := p.db.GetSetting(ctx, cooldownSettingKey)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return entries
	}
	_ = json.Unmarshal([]byte(raw), &entries)
	if entries == nil {
		entries = map[string]persistedCooldown{}
	}
	return entries
}

func (p *Provider) writePersistedCooldowns(ctx context.Context, entries map[string]persistedCooldown) {
	if p == nil || p.db == nil || p.db.Write() == nil {
		return
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return
	}
	_ = p.db.SetSetting(ctx, cooldownSettingKey, string(raw))
}

func (p *Provider) persistCooldown(accountID string, until float64, reason string) {
	if p == nil || p.db == nil || p.db.Write() == nil || accountID == "" || until <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	entries := p.readPersistedCooldowns(ctx)
	entries[accountID] = persistedCooldown{Until: until, Reason: reason}
	p.writePersistedCooldowns(ctx, entries)
}

func (p *Provider) clearPersistedCooldown(accountID string) {
	if p == nil || p.db == nil || p.db.Write() == nil || accountID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	entries := p.readPersistedCooldowns(ctx)
	if _, ok := entries[accountID]; !ok {
		return
	}
	delete(entries, accountID)
	p.writePersistedCooldowns(ctx, entries)
}

// loadPersistedCooldowns 在启动时恢复 200109/200108 等持久化硬冷却，
// 以及积分耗尽停用的冷却记录；已过期的记录也先载入，
// 由后台定时任务识别到期并恢复停用账号。
func (p *Provider) loadPersistedCooldowns() {
	if p == nil || p.db == nil || p.db.Read() == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	entries := p.readPersistedCooldowns(ctx)
	if len(entries) == 0 {
		return
	}
	p.statsMu.Lock()
	p.ensureStats()
	for accountID, entry := range entries {
		st := p.statForLocked(accountID)
		if entry.Until > st.cooldownUntil {
			st.cooldownUntil = entry.Until
			st.hard = true
			st.cooldownReason = firstNonEmptyString(entry.Reason, "upstream cooldown")
		}
	}
	p.statsMu.Unlock()
}

func (p *Provider) snapshotAccounts(ctx context.Context) ([]map[string]any, map[string]int) {
	accounts, err := p.store.listAccounts(ctx)
	if err != nil {
		return []map[string]any{}, map[string]int{}
	}
	snapshots, _ := credit.Snapshots(ctx, p.db, credit.ProviderXhx)
	nowMono := float64(time.Now().UnixNano()) / 1e9
	realNow := float64(time.Now().Unix())
	cfg := p.configSnapshot()
	out := make([]map[string]any, 0, len(accounts))
	counts := map[string]int{"total": len(accounts), "disabled": 0, "cooling": 0, "ready": 0, "password_saved": 0}
	// 最近刷新时间取该账号最近一条续期事件，避免详情抽屉里永远为空。
	refreshedAt := map[string]int64{}
	if p.db != nil && p.db.Read() != nil {
		if rows, err := queryAdminRows(p.db.Read(),
			"SELECT uid, MAX(created_at) AS ts FROM xhx_events WHERE kind = 'token' AND uid <> '' GROUP BY uid"); err == nil {
			for _, row := range rows {
				refreshedAt[asStringValue(row["uid"])] = asInt64Value(row["ts"])
			}
		}
	}
	for _, acc := range accounts {
		st := p.statFor(acc.AccountID)
		p.statsMu.Lock()
		state := "ok"
		reason := ""
		expired := acc.ExpiresAt != 0 && float64(acc.ExpiresAt)/1000 <= realNow
		if acc.Disabled {
			state, reason = "disabled", "已手动停用"
			if st.hard && st.cooldownUntil > 0 && strings.TrimSpace(st.cooldownReason) != "" {
				// 积分耗尽停用：保留上游原文与到期时间，面板显示为「用尽停用」。
				reason = st.cooldownReason
			}
		} else if st.authFailed {
			state, reason = "error", firstNonEmptyString(st.cooldownReason, "auth failed")
		} else if expired {
			state, reason = "error", "票据已过期，需要重新登录"
		} else if st.cooling(nowMono) && st.hard {
			state, reason = "frozen", firstNonEmptyString(st.cooldownReason, "upstream cooldown")
		} else if st.cooling(nowMono) {
			state, reason = "cooling", firstNonEmptyString(st.cooldownReason, "cooldown after failures")
		}
		left := int64(0)
		if st.cooling(nowMono) {
			left = st.cooldownLeft(nowMono)
		}
		var expiresDays any
		if acc.ExpiresAt != 0 {
			expiresDays = float64(acc.ExpiresAt)/1000 - realNow
			if v, ok := expiresDays.(float64); ok {
				expiresDays = v / config.SecondsPerDay
			}
		}
		renew := acc.CanRefresh() || acc.CanRelogin()
		stateLeft := left
		stateUntil := int64(0)
		if left > 0 {
			stateUntil = int64(realNow) + left
		}
		label := acc.Nickname
		if label == "" {
			label = acc.AccountID
		}
		var cooldownUntil any
		if stateUntil > 0 {
			cooldownUntil = stateUntil
		}
		var tokenExpires any
		if acc.ExpiresAt > 0 {
			tokenExpires = acc.ExpiresAt / 1000
		}
		var lastUsedAt any
		if st.lastUsed > 0 {
			lastUsedAt = int64(st.lastUsed)
		}
		var lastRefreshedAt any
		if ts := refreshedAt[acc.AccountID]; ts > 0 {
			lastRefreshedAt = ts
		}
		points := st.points
		if snap, ok := snapshots[acc.AccountID]; ok {
			points = int(snap.Available)
			if points < 0 {
				points = 0
			}
		}
		items := map[string]any{
			"uid": acc.AccountID, "nickname": acc.Nickname, "disabled": acc.Disabled,
			"state": state, "state_reason": reason, "state_left": stateLeft, "state_until": stateUntil,
			"expires_at": acc.ExpiresAt, "expires_in_days": expiresDays, "renew": renew,
			"login_method": acc.LoginMethod, "has_password": acc.Password != "",
			"phone": acc.PhoneMasked(), "device_bound": acc.DeviceBound == "bound",
			"device_id": acc.DeviceID, "cooling": st.cooling(nowMono),
			"cooldown_left": st.cooldownLeft(nowMono), "cooldown_reason": st.cooldownReason,
			"failures": st.failures, "requests": st.requests, "successes": st.successes,
			"total_failures": st.totalFailures, "prompt_tokens": st.promptTokens,
			"completion_tokens": st.completionTokens, "last_error": st.lastError,
			"last_error_at": parseTimeValue(st.lastErrorAt), "last_used": st.lastUsed, "inflight": st.inflight,
			"points": points, "expiring_points": st.expiringPoints, "expire_at": st.expireAt,
			"token":        maskSecret(acc.AccessToken),
			"access_token": maskSecret(acc.AccessToken),
			// 与 Trae 账号页兼容的字段。
			"id": acc.AccountID, "user_id": acc.AccountID, "label": label, "username": label,
			"avatar_url": "", "edition": providerID, "host": cfg.Origin, "client_id": "",
			"plan": providerID, "status": traeCompatStatus(state), "status_reason": reason,
			"cooldown_until": cooldownUntil, "concurrency_limit": cfg.MaxInflight,
			"last_used_at": lastUsedAt, "last_refreshed_at": lastRefreshedAt, "source": acc.LoginMethod,
			"created_at": acc.CreatedAt, "updated_at": acc.UpdatedAt,
			"token_expires_at": tokenExpires, "refresh_expires_at": nil,
			"has_refresh_token": acc.CanRefresh(), "model_requests_enabled": !acc.Disabled && !acc.ModelDisabled,
			"credits": points, "pool_id": acc.PoolID, "detached_models": []string{},
			"sort_order": acc.SortOrder, "pool_sort_order": acc.PoolSortOrder,
			"note": acc.Note, "provider": providerID,
		}
		p.statsMu.Unlock()
		if acc.Disabled {
			counts["disabled"]++
		} else if st.cooling(nowMono) {
			counts["cooling"]++
		}
		if state == "ok" {
			counts["ready"]++
		}
		if acc.Password != "" {
			counts["password_saved"]++
		}
		out = append(out, items)
	}
	return out, counts
}

func traeCompatStatus(state string) string {
	switch state {
	case "ok":
		return "active"
	case "cooling", "frozen":
		return "cooldown"
	case "error":
		return "relogin_required"
	case "disabled":
		return "disabled"
	}
	return state
}

func (p *Provider) accountView(acc *Account) map[string]any {
	st := p.statFor(acc.AccountID)
	var days any
	if acc.ExpiresAt != 0 {
		days = (float64(acc.ExpiresAt)/1000 - float64(time.Now().Unix())) / config.SecondsPerDay
	}
	return map[string]any{
		"uid": acc.AccountID, "nickname": acc.Nickname, "expires_at": acc.ExpiresAt,
		"expires_in_days": days, "login_method": acc.LoginMethod, "phone": acc.PhoneMasked(),
		"device_bound": acc.DeviceBound == "bound", "device_id": acc.DeviceID,
		"disabled": acc.Disabled, "model_requests_enabled": !acc.Disabled && !acc.ModelDisabled,
		"requests": st.requests, "successes": st.successes,
		"failures": st.failures, "points": st.points, "has_password": acc.Password != "",
		"note": acc.Note,
	}
}

// RefreshAccountToken 供网关 401 后调用：只走 legacy refresh，不自动密码重登。
func (p *Provider) RefreshAccountToken(ctx context.Context, accountID string) bool {
	if !p.configSnapshot().AutoRenew {
		return false
	}
	return p.renewIfDue(ctx, accountID, true) != nil
}

func (p *Provider) configureRuntime(cfg Config) {
	// 配置集中保存在 p.conf，运行时读取；这里保留钩子便于后续扩展。
	_ = cfg
}

func truncateString(value string, limit int) string {
	if limit <= 0 || len([]rune(value)) <= limit {
		return value
	}
	return string([]rune(value)[:limit])
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func maskSecret(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if len(value) <= 10 {
		return "********"
	}
	return value[:4] + "..." + value[len(value)-4:]
}

func asInt64Value(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int:
		return int64(n)
	case int64:
		return n
	case string:
		var out int64
		fmt.Sscanf(n, "%d", &out)
		return out
	}
	return 0
}

func asStringValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

var errNoMasterKey = errors.New("master key is not configured")

// ensureAccountDevice 确保持久化虚拟设备存在。
func (p *Provider) ensureAccountDevice(ctx context.Context, accountID string) (*DeviceProfile, error) {
	return p.store.ensureDevice(ctx, accountID)
}

// ensureAccountDeviceWithID 确保持久化虚拟设备存在并使用指定 client_device_id。
func (p *Provider) ensureAccountDeviceWithID(ctx context.Context, accountID, clientDeviceID string) (*DeviceProfile, error) {
	return p.store.ensureDeviceWithID(ctx, accountID, clientDeviceID)
}
