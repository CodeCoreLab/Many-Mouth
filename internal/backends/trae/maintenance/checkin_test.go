package maintenance

import (
	"context"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
)

// 积分用尽的账号（disabled + cooldown_until>0）仍要自动签到，面板上的「用尽·仅签到」才成立；
// 手动停用、待重登、已失效的账号继续跳过。
func TestAutoCheckinEligible(t *testing.T) {
	future := time.Now().Unix() + 3600
	for _, tc := range []struct {
		name          string
		status        string
		cooldownUntil int64
		want          bool
	}{
		{"active", account.StatusActive, 0, true},
		{"cooldown", account.StatusCooldown, future, true},
		{"credit exhausted (disabled + cooldown)", account.StatusDisabled, future, true},
		{"credit exhausted, cooldown just expired", account.StatusDisabled, 1, true},
		{"manual disable", account.StatusDisabled, 0, false},
		{"relogin required", account.StatusRelogin, future, false},
		{"invalid", account.StatusInvalid, 0, false},
		{"unknown status", "paused", future, false},
	} {
		if got := AutoCheckinEligible(tc.status, tc.cooldownUntil); got != tc.want {
			t.Errorf("AutoCheckinEligible(%q, %d) = %v, want %v", tc.status, tc.cooldownUntil, got, tc.want)
		}
	}
}

// splitAccounts 是自动签到挑选账号的入口：积分用尽账号必须进入 included，
// 手动停用账号必须留在 excluded（仍出现在签到列表里，只是不签）。
func TestSplitAccountsIncludesCreditExhaustedAccounts(t *testing.T) {
	db := newMaintTestDB(t)
	ctx := context.Background()
	accounts, active := addMaintAccount(t, db, "user-active")
	_, exhausted := addMaintAccount(t, db, "user-exhausted")
	_, manualDisabled := addMaintAccount(t, db, "user-manual-disabled")
	_, relogin := addMaintAccount(t, db, "user-relogin")

	if err := accounts.SetStatus(ctx, exhausted.ID, account.StatusDisabled, "积分用尽", time.Now().Unix()+7*config.SecondsPerDay); err != nil {
		t.Fatalf("mark exhausted: %v", err)
	}
	if err := accounts.SetStatus(ctx, manualDisabled.ID, account.StatusDisabled, "手动停用", 0); err != nil {
		t.Fatalf("mark manual disabled: %v", err)
	}
	if err := accounts.SetStatus(ctx, relogin.ID, account.StatusRelogin, "token expired", 0); err != nil {
		t.Fatalf("mark relogin: %v", err)
	}

	service := &CheckinService{Config: &config.Config{CheckinUngrouped: true}, DB: db, Accounts: accounts}
	auto := NewAutoCheckin(service)
	included, excluded := auto.splitAccounts(ctx)

	got := map[string]bool{}
	for _, rec := range included {
		got[rec.ID] = true
	}
	for _, id := range []string{active.ID, exhausted.ID} {
		if !got[id] {
			t.Errorf("account %s should be auto-checkin eligible, included=%v", id, includedIDs(included))
		}
	}
	for _, rec := range excluded {
		if rec.ID == manualDisabled.ID || rec.ID == relogin.ID {
			continue
		}
		t.Errorf("account %s unexpectedly excluded from auto checkin", rec.ID)
	}
}

func includedIDs(records []account.AccountRecord) []string {
	out := make([]string, 0, len(records))
	for _, rec := range records {
		out = append(out, rec.ID)
	}
	return out
}
