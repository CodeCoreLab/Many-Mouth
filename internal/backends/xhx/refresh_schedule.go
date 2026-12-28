package xhx

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/many-mouth/many-mouth/internal/core/checkinslot"
	"strings"
	"time"
)

const xhxSchedDoneKey = "backend:xhx:refresh_sched_done"

// xhxNextExactRun 返回某个每日固定时刻（无抖动）的下一次执行时间。
func xhxNextExactRun(local time.Time, slot string) any {
	for d := 0; d <= 1; d++ {
		day := local.AddDate(0, 0, d)
		at := checkinslot.SlotRunAt(day, slot, 0)
		if at.IsZero() {
			return nil
		}
		if at.After(local) {
			return at.Unix()
		}
	}
	return nil
}

// dueSlots 判断今天是否有配置的时刻已到执行时间且尚未跑过；同时到点的多个时刻只触发一轮。
func (p *Provider) dueSlots(local time.Time, job, times string, jitterMinutes int) bool {
	date := local.Format("2006-01-02")
	if !p.schedLoaded {
		p.schedLoaded = true
		if p.schedDone == nil {
			p.schedDone = map[string]string{}
		}
		if p.db != nil {
			if raw, ok, err := p.db.GetSetting(context.Background(), xhxSchedDoneKey); err == nil && ok && strings.TrimSpace(raw) != "" {
				var saved map[string]string
				if json.Unmarshal([]byte(raw), &saved) == nil && saved != nil {
					for key, day := range saved {
						p.schedDone[key] = day
					}
				}
			}
		}
	}
	if p.schedDone == nil {
		p.schedDone = map[string]string{}
	}
	changed := false
	for key, day := range p.schedDone {
		if day != date {
			delete(p.schedDone, key)
			changed = true
		}
	}
	hit := false
	for _, slot := range checkinslot.ScheduleTimeSlots(times) {
		key := job + "|" + slot
		if p.schedDone[key] == date {
			continue
		}
		at := checkinslot.SlotRunAt(local, slot, checkinslot.SlotDelay(date, job, slot, jitterMinutes))
		if at.IsZero() || local.Before(at) {
			continue
		}
		p.schedDone[key] = date
		hit = true
	}
	if hit || changed {
		p.saveSchedDone()
	}
	return hit
}

func (p *Provider) saveSchedDone() {
	if p == nil || p.db == nil {
		return
	}
	raw, err := json.Marshal(p.schedDone)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = p.db.SetSetting(ctx, xhxSchedDoneKey, string(raw))
}

// xhxPoolMatcher 把账号池参数换成筛选条件：空表示全部账号，none 表示未分组，其余为指定账号池。
func xhxPoolMatcher(poolID string) func(Account) bool {
	switch strings.TrimSpace(poolID) {
	case "":
		return nil
	case "none":
		return func(acc Account) bool { return strings.TrimSpace(acc.PoolID) == "" }
	}
	id := strings.TrimSpace(poolID)
	return func(acc Account) bool { return strings.TrimSpace(acc.PoolID) == id }
}

func xhxNonNeg(v int) time.Duration {
	if v < 0 {
		return 0
	}
	return time.Duration(v) * time.Second
}

// startPointsPass 在后台按账号池范围刷新积分；自动快照与顶部按钮共用，已有一轮在跑时返回 false。
func (p *Provider) startPointsPass(poolID string) bool {
	if !p.pointsRefreshing.CompareAndSwap(false, true) {
		return false
	}
	go func() {
		defer p.pointsRefreshing.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		_, _ = p.refreshPointsScope(ctx, "", poolID)
	}()
	return true
}

// refreshPointsScope 按 uid 或账号池范围刷新积分，账号之间按设置的基础间隔加随机抖动错峰。
func (p *Provider) refreshPointsScope(ctx context.Context, accountID, poolID string) ([]map[string]any, error) {
	accounts, err := p.store.listAccounts(ctx)
	if err != nil {
		return nil, err
	}
	match := xhxPoolMatcher(poolID)
	targets := []Account{}
	for _, acc := range accounts {
		if accountID != "" {
			if acc.AccountID == accountID {
				targets = append(targets, acc)
			}
			continue
		}
		if acc.Disabled && !p.quotaDisabled(acc.AccountID) {
			continue
		}
		if match != nil && !match(acc) {
			continue
		}
		targets = append(targets, acc)
	}
	if accountID != "" && len(targets) == 0 {
		return nil, errors.New("没有账号 " + accountID)
	}
	cfg := p.configSnapshot()
	base, jitter := xhxNonNeg(cfg.AccountStaggerSeconds), xhxNonNeg(cfg.AccountJitterSeconds)
	results := []map[string]any{}
	for i, acc := range targets {
		if i > 0 && !checkinslot.WaitStagger(ctx, base, jitter) {
			break
		}
		snap, err := p.refreshPointsFor(ctx, &acc)
		ok := err == nil && snap != nil && snap["balance"] != nil
		errText := ""
		if err != nil {
			errText = err.Error()
		} else if e, _ := snap["last_error"].(string); e != "" {
			errText = e
		}
		if ok {
			p.store.addEvent(ctx, "credit", acc.AccountID, "ok", "积分刷新成功")
		} else {
			p.store.addEvent(ctx, "credit", acc.AccountID, "failed", firstNonEmptyString(errText, "credits refresh failed"))
		}
		results = append(results, map[string]any{"uid": acc.AccountID, "ok": ok, "error": errText})
	}
	return results, nil
}

// startRenewDuePass 在后台续期范围内到期账号的令牌：自动续期与顶部按钮共用。
// allowRelogin 为 true 时（手动触发）到期账号可用保存的密码重登，自动轮次只做 refresh_token 换票。
func (p *Provider) startRenewDuePass(poolID string, allowRelogin bool) (started bool, pending int) {
	cfg := p.configSnapshot()
	accounts, err := p.store.listAccounts(context.Background())
	if err != nil {
		return false, 0
	}
	match := xhxPoolMatcher(poolID)
	targets := make([]Account, 0, len(accounts))
	for _, acc := range accounts {
		if (acc.Disabled && !p.quotaDisabled(acc.AccountID)) || acc.ExpiresAt == 0 || !expiresWithin(acc.ExpiresAt, cfg.RefreshDays) {
			continue
		}
		if match != nil && !match(acc) {
			continue
		}
		targets = append(targets, acc)
	}
	p.refreshAllMu.Lock()
	if p.refreshAllRunning || len(targets) == 0 {
		p.refreshAllMu.Unlock()
		return false, 0
	}
	p.refreshAllRunning = true
	p.refreshAllMu.Unlock()
	base, jitter := xhxNonNeg(cfg.AccountStaggerSeconds), xhxNonNeg(cfg.AccountJitterSeconds)
	go func(list []Account) {
		defer func() {
			p.refreshAllMu.Lock()
			p.refreshAllRunning = false
			p.refreshAllMu.Unlock()
		}()
		for i := range list {
			if i > 0 && !checkinslot.WaitStagger(context.Background(), base, jitter) {
				return
			}
			acc := list[i]
			accountID := acc.AccountID
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			if !allowRelogin && !acc.CanRefresh() {
				if tokenExpired(&acc) {
					p.disableUnrenewableAccount(ctx, accountID, "登录票据已过期且无法续期，已自动停用")
				}
				cancel()
				continue
			}
			if _, err := p.renewAccount(ctx, accountID, allowRelogin); err != nil {
				p.store.addEvent(ctx, "token", accountID, "failed", err.Error())
			}
			cancel()
		}
	}(targets)
	return true, len(targets)
}
