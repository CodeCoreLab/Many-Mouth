package buddy

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/many-mouth/many-mouth/internal/core/checkinslot"
	"os"
	"strings"
	"time"
)

// refreshSettingsKey 是 buddy 自动刷新设置（积分/令牌时刻、抖动与账号间隔）在 settings 表中的 key。
const (
	refreshSettingsKey                  = "backend:buddy:refresh"
	refreshSchedDoneKey                 = "backend:buddy:refresh_sched_done"
	defaultCreditRefreshTimes           = "10:00"
	defaultTokenRefreshTimes            = "10:30"
	defaultRefreshScheduleJitterMinutes = 10
	defaultRefreshStaggerSeconds        = 10
	defaultRefreshJitterSeconds         = 10
)

// refreshSettings 对应前端 Buddy 设置页里的自动刷新字段。
// Buddy 风控比 Trae/Xhx 严，节奏给宽一点：默认间隔 10 秒、抖动 10 秒（合计 10~20 秒），
// 定时启动再随机延迟最多 10 分钟；200 个账号一轮约 50~67 分钟，避免定时任务互相挤占。
type refreshSettings struct {
	CreditRefreshTimes    string `json:"credit_refresh_times"`
	TokenRefreshTimes     string `json:"token_refresh_times"`
	ScheduleJitterMinutes int    `json:"schedule_jitter_minutes"`
	AccountStaggerSeconds int    `json:"account_stagger_seconds"`
	AccountJitterSeconds  int    `json:"account_jitter_seconds"`
	TokenRefreshEnabled   bool   `json:"token_refresh_enabled"`
	// PreferExpiring 控制选号是否优先临期积分；nil 表示未单独设置，沿用全局配置。
	PreferExpiring *bool `json:"prefer_expiring,omitempty"`
	// DefaultConcurrency 是单账号并发数；nil 表示未单独设置，沿用全局配置（默认 3）。
	DefaultConcurrency *int `json:"default_concurrency,omitempty"`
	// MinCredits 是选号最低积分闸值；nil 表示未单独设置，沿用全局配置。
	MinCredits *float64 `json:"min_account_credits,omitempty"`
	// CreditShare 是单会话消耗占比（%）；nil 表示未单独设置，沿用全局配置。
	CreditShare *float64 `json:"session_credit_share,omitempty"`
}

func defaultRefreshSettings() refreshSettings {
	s := refreshSettings{
		CreditRefreshTimes:    defaultCreditRefreshTimes,
		TokenRefreshTimes:     defaultTokenRefreshTimes,
		ScheduleJitterMinutes: defaultRefreshScheduleJitterMinutes,
		AccountStaggerSeconds: defaultRefreshStaggerSeconds,
		AccountJitterSeconds:  defaultRefreshJitterSeconds,
		TokenRefreshEnabled:   true,
	}
	// 兼容旧的 BUDDY_CREDITS_REFRESH_TIME 环境变量：数据库里没有设置时作为默认值。
	if raw := strings.TrimSpace(os.Getenv(envPrefix + "CREDITS_REFRESH_TIME")); raw != "" {
		if normalized := checkinslot.NormalizeScheduleTimes(raw); normalized != "" {
			s.CreditRefreshTimes = normalized
		}
	}
	return s
}

// loadRefreshSettings 读取自动刷新设置；缺失字段用默认值，兼容旧版本未保存过的情况，
// 也兼容旧键 credits_refresh_times（统一到 credit_refresh_times）。
func (p *Provider) loadRefreshSettings(ctx context.Context) refreshSettings {
	s := defaultRefreshSettings()
	if p.db == nil || p.db.Read() == nil {
		return s
	}
	raw, ok, err := p.db.GetSetting(ctx, refreshSettingsKey)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return s
	}
	var probe struct {
		CreditRefreshTimes        *string  `json:"credit_refresh_times"`
		LegacyCreditsRefreshTimes *string  `json:"credits_refresh_times"`
		TokenRefreshTimes         *string  `json:"token_refresh_times"`
		ScheduleJitterMinutes     *int     `json:"schedule_jitter_minutes"`
		AccountStaggerSeconds     *int     `json:"account_stagger_seconds"`
		AccountJitterSeconds      *int     `json:"account_jitter_seconds"`
		TokenRefreshEnabled       *bool    `json:"token_refresh_enabled"`
		PreferExpiring            *bool    `json:"prefer_expiring"`
		DefaultConcurrency        *int     `json:"default_concurrency"`
		MinCredits                *float64 `json:"min_account_credits"`
		CreditShare               *float64 `json:"session_credit_share"`
	}
	if json.Unmarshal([]byte(raw), &probe) != nil {
		return s
	}
	switch {
	case probe.CreditRefreshTimes != nil:
		s.CreditRefreshTimes = checkinslot.NormalizeScheduleTimes(*probe.CreditRefreshTimes)
	case probe.LegacyCreditsRefreshTimes != nil:
		s.CreditRefreshTimes = checkinslot.NormalizeScheduleTimes(*probe.LegacyCreditsRefreshTimes)
	}
	if probe.TokenRefreshTimes != nil {
		s.TokenRefreshTimes = checkinslot.NormalizeScheduleTimes(*probe.TokenRefreshTimes)
	}
	if probe.ScheduleJitterMinutes != nil {
		s.ScheduleJitterMinutes = min(max(*probe.ScheduleJitterMinutes, 0), 180)
	}
	if probe.AccountStaggerSeconds != nil {
		s.AccountStaggerSeconds = min(max(*probe.AccountStaggerSeconds, 0), 600)
	}
	if probe.AccountJitterSeconds != nil {
		s.AccountJitterSeconds = min(max(*probe.AccountJitterSeconds, 0), 3600)
	}
	if probe.TokenRefreshEnabled != nil {
		s.TokenRefreshEnabled = *probe.TokenRefreshEnabled
	}
	if probe.PreferExpiring != nil {
		s.PreferExpiring = probe.PreferExpiring
	}
	if probe.DefaultConcurrency != nil {
		v := min(max(*probe.DefaultConcurrency, 1), 1000)
		s.DefaultConcurrency = &v
	}
	if probe.MinCredits != nil {
		v := min(max(*probe.MinCredits, 0), 1e9)
		s.MinCredits = &v
	}
	if probe.CreditShare != nil {
		v := min(max(*probe.CreditShare, 0), 100)
		s.CreditShare = &v
	}
	return s
}

func (p *Provider) saveRefreshSettings(ctx context.Context, s refreshSettings) error {
	if p.db == nil || p.db.Write() == nil {
		return errors.New("database unavailable")
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return p.db.SetSetting(ctx, refreshSettingsKey, string(raw))
}

func (s refreshSettings) spacing() (time.Duration, time.Duration) {
	return time.Duration(s.AccountStaggerSeconds) * time.Second, time.Duration(s.AccountJitterSeconds) * time.Second
}

// applyRefreshSpacing 把设置里的账号间隔、随机抖动与令牌自动刷新开关应用到续期器。
func (p *Provider) applyRefreshSpacing(ctx context.Context) {
	if p.refresher == nil {
		return
	}
	settings := p.loadRefreshSettings(ctx)
	base, jitter := settings.spacing()
	p.refresher.SetRefreshSpacing(base, jitter)
	p.refresher.SetEnabled(settings.TokenRefreshEnabled)
}

// dueRefreshSlots 判断今天是否有配置的时刻已到执行时间且尚未触发；同时到点的多个时刻只触发一轮。
func (p *Provider) dueRefreshSlots(local time.Time, job, times string, jitterMinutes int) bool {
	date := local.Format("2006-01-02")
	p.refreshSchedMu.Lock()
	defer p.refreshSchedMu.Unlock()
	if p.refreshSchedDone == nil {
		p.refreshSchedDone = map[string]string{}
		if p.db != nil {
			if raw, ok, err := p.db.GetSetting(context.Background(), refreshSchedDoneKey); err == nil && ok && strings.TrimSpace(raw) != "" {
				var saved map[string]string
				if json.Unmarshal([]byte(raw), &saved) == nil && saved != nil {
					p.refreshSchedDone = saved
				}
			}
		}
	}
	changed := false
	for key, day := range p.refreshSchedDone {
		if day != date {
			delete(p.refreshSchedDone, key)
			changed = true
		}
	}
	hit := false
	for _, slot := range checkinslot.ScheduleTimeSlots(times) {
		key := job + "|" + slot
		if p.refreshSchedDone[key] == date {
			continue
		}
		at := checkinslot.SlotRunAt(local, slot, checkinslot.SlotDelay(date, job, slot, jitterMinutes))
		if at.IsZero() || local.Before(at) {
			continue
		}
		p.refreshSchedDone[key] = date
		hit = true
	}
	if hit || changed {
		p.saveRefreshSchedDoneLocked()
	}
	return hit
}

func (p *Provider) saveRefreshSchedDoneLocked() {
	if p == nil || p.db == nil {
		return
	}
	raw, err := json.Marshal(p.refreshSchedDone)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = p.db.SetSetting(ctx, refreshSchedDoneKey, string(raw))
}
