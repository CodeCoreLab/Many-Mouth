package maintenance

import (
	"context"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
)

// 积分刷新任务的账号选择：积分用尽停用（disabled + cooldown_until）账号也要刷新积分，
// 手动停用、待重登账号仍跳过。
func TestCreditTargetsIncludeCreditExhaustedAccounts(t *testing.T) {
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

	m := &AccountMaintenance{DB: db, Accounts: accounts}
	got := map[string]bool{}
	for _, rec := range m.creditTargets(ctx) {
		got[rec.ID] = true
	}
	if !got[active.ID] || !got[exhausted.ID] {
		t.Fatalf("creditTargets = %v, want active %s and exhausted %s included", got, active.ID, exhausted.ID)
	}
	if got[manualDisabled.ID] || got[relogin.ID] {
		t.Fatalf("creditTargets should skip manual disabled/relogin accounts: %v", got)
	}

	exhaustedRec, err := accounts.Get(ctx, exhausted.ID)
	if err != nil || exhaustedRec == nil {
		t.Fatalf("get exhausted: %v", err)
	}
	if !CreditExhausted(*exhaustedRec) {
		t.Fatalf("CreditExhausted(exhausted) = false, want true")
	}
	manualRec, err := accounts.Get(ctx, manualDisabled.ID)
	if err != nil || manualRec == nil {
		t.Fatalf("get manual disabled: %v", err)
	}
	if CreditExhausted(*manualRec) {
		t.Fatalf("CreditExhausted(manual disabled) = true, want false")
	}
}
