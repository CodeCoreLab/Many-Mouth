package buddy

import (
	"context"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/credit"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// TestBuddySelectionAlignsWithTrae 覆盖与 Trae 对齐的选号规则：
// 余额高优先、临期积分优先、积分闸值过滤、冷却到期回写、并发上限与轮转游标。
func TestBuddySelectionAlignsWithTrae(t *testing.T) {
	p, db, _ := newAuthTestProvider(t, "http://example.invalid")
	ctx := context.Background()
	for _, id := range []string{"u-low", "u-high", "u-exp"} {
		seedAccount(t, p, id, "http://example.invalid")
	}
	if _, err := credit.Sync(ctx, db, credit.ProviderBuddy, "u-low", 50, ""); err != nil {
		t.Fatalf("sync low: %v", err)
	}
	if _, err := credit.Sync(ctx, db, credit.ProviderBuddy, "u-high", 900, ""); err != nil {
		t.Fatalf("sync high: %v", err)
	}
	if _, err := credit.Sync(ctx, db, credit.ProviderBuddy, "u-exp", 300, ""); err != nil {
		t.Fatalf("sync exp: %v", err)
	}
	// u-exp 有一个 7 天内到期的资源包，开启临期优先后应先选中它。
	if err := p.accounts.SaveBilling(ctx, "u-exp", account.BillingSnapshot{
		Available: 300, Expiring: []account.BillingPack{{Name: "p", Remaining: 100, ExpireAt: time.Now().Unix() + 3600}},
	}); err != nil {
		t.Fatalf("save billing: %v", err)
	}
	req := &model.ChatRequest{Model: "m"}

	// 默认配置：MinAccountCredits=100（50 的 u-low 被过滤），临期优先生效。
	p.ApplyConfig(&config.Config{MinAccountCredits: 100, PreferExpiringCredits: true, DefaultConcurrency: 3})
	acct, err := p.PickAccount(ctx, req, model.PickPolicy{})
	if err != nil {
		t.Fatalf("pick: %v", err)
	}
	if acct.ID != "u-exp" {
		t.Fatalf("expiring account should win, got %s", acct.ID)
	}
	p.ReleaseAccount(acct.ID)

	// 关闭临期优先后按余额高优先。
	p.ApplyConfig(&config.Config{MinAccountCredits: 100, PreferExpiringCredits: false, DefaultConcurrency: 3})
	acct, err = p.PickAccount(ctx, req, model.PickPolicy{})
	if err != nil || acct.ID != "u-high" {
		t.Fatalf("highest balance should win, got %+v (%v)", acct, err)
	}
	p.ReleaseAccount(acct.ID)

	// 并发上限 1：连续选号应落到下一个有容量的账号，而不是把负载堆在同一账号。
	p.ApplyConfig(&config.Config{MinAccountCredits: 100, PreferExpiringCredits: false, DefaultConcurrency: 1})
	first, err := p.PickAccount(ctx, req, model.PickPolicy{})
	if err != nil {
		t.Fatalf("pick first: %v", err)
	}
	second, err := p.PickAccount(ctx, req, model.PickPolicy{})
	if err != nil {
		t.Fatalf("pick second: %v", err)
	}
	if first.ID == second.ID {
		t.Fatalf("concurrency limit 1 must spread picks, both %s", first.ID)
	}
	p.ReleaseAccount(first.ID)
	p.ReleaseAccount(second.ID)

	// 冷却到期：选号前回写为 active。
	if err := p.accounts.SetStatus(ctx, "u-exp", account.StatusCooldown, "limited", time.Now().Unix()-1); err != nil {
		t.Fatalf("cool: %v", err)
	}
	acct, err = p.PickAccount(ctx, req, model.PickPolicy{PoolID: "", ExcludeAccounts: []string{"u-high"}})
	if err != nil || acct.ID != "u-exp" {
		t.Fatalf("expired cooldown should reactivate, got %+v (%v)", acct, err)
	}
	p.ReleaseAccount(acct.ID)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if rec, _ := p.accounts.Get(ctx, "u-exp"); rec != nil && rec.Status == account.StatusActive {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("expired cooldown should be written back as active")
}

// TestBuddyBackendCreditSettingsOverrideGlobal 验证 buddy 自己设置的最低积分闸值与单会话消耗占比
// 覆盖全局配置（含显式设为 0 取消限制），未设置时沿用全局。
func TestBuddyBackendCreditSettingsOverrideGlobal(t *testing.T) {
	p, db, _ := newAuthTestProvider(t, "http://example.invalid")
	ctx := context.Background()
	for _, id := range []string{"b-low", "b-high"} {
		seedAccount(t, p, id, "http://example.invalid")
	}
	if _, err := credit.Sync(ctx, db, credit.ProviderBuddy, "b-low", 50, ""); err != nil {
		t.Fatalf("sync low: %v", err)
	}
	if _, err := credit.Sync(ctx, db, credit.ProviderBuddy, "b-high", 500, ""); err != nil {
		t.Fatalf("sync high: %v", err)
	}
	req := &model.ChatRequest{Model: "m"}
	pickLow := func() (*model.AccountRef, error) {
		return p.PickAccount(ctx, req, model.PickPolicy{AllowedAccounts: []string{"b-low"}})
	}

	// 全局闸值 100：余额 50 的 b-low 被过滤。
	p.ApplyConfig(&config.Config{MinAccountCredits: 100, PreferExpiringCredits: false, DefaultConcurrency: 3})
	if acct, err := pickLow(); err == nil {
		p.ReleaseAccount(acct.ID)
		t.Fatalf("global gate should filter b-low, picked %s", acct.ID)
	}

	// 全局闸值关闭、buddy 单独设 100：同样过滤 b-low。
	p.ApplyConfig(&config.Config{MinAccountCredits: 0, PreferExpiringCredits: false, DefaultConcurrency: 3, AccountRotationCreditShare: 0.2})
	refresh := p.loadRefreshSettings(ctx)
	minCredits := 100.0
	refresh.MinCredits = &minCredits
	if err := p.saveRefreshSettings(ctx, refresh); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	if acct, err := pickLow(); err == nil {
		p.ReleaseAccount(acct.ID)
		t.Fatalf("buddy gate should filter b-low, picked %s", acct.ID)
	}

	// buddy 闸值显式设为 0：覆盖全局 100，余额 50 的 b-low 也能接单。
	p.ApplyConfig(&config.Config{MinAccountCredits: 100, PreferExpiringCredits: false, DefaultConcurrency: 3, AccountRotationCreditShare: 0.2})
	zero := 0.0
	share := 35.0
	refresh = p.loadRefreshSettings(ctx)
	refresh.MinCredits = &zero
	refresh.CreditShare = &share
	if err := p.saveRefreshSettings(ctx, refresh); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	acct, err := pickLow()
	if err != nil || acct.ID != "b-low" {
		t.Fatalf("buddy zero gate should allow b-low, got %+v (%v)", acct, err)
	}
	p.ReleaseAccount(acct.ID)

	cfg := p.selectionConfig(ctx)
	if cfg.MinCredits != 0 || cfg.RotationCreditShare != 0.35 {
		t.Fatalf("selection config = %+v, want MinCredits=0 RotationCreditShare=0.35", cfg)
	}
}
