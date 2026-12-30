package account

import (
	"context"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/config"
)

func seedSwitchCompressBalance(t *testing.T, st *Store, accountID string, balance float64) {
	t.Helper()
	if _, err := st.DB().Write().ExecContext(context.Background(),
		"INSERT INTO credit_balance(account_id, balance, updated_at) VALUES(?,?,?) ON CONFLICT(account_id) DO UPDATE SET balance=excluded.balance",
		accountID, balance, 1); err != nil {
		t.Fatalf("seed balance: %v", err)
	}
}

func TestShouldCompressSwitchOnlyWhenBoundAccountBelowThreshold(t *testing.T) {
	st, router, _ := newAffinityTestRouter(t, RouterOptions{
		AffinityTTL:      config.SecondsPerDay,
		ContinuationMode: true,
		MinCredits:       25,
	})
	ctx := context.Background()
	a1 := bindTestAccount(t, st, "user-compress-1")
	a2 := bindTestAccount(t, st, "user-compress-2")
	router.BindConversation(ctx, "conv-compress", a1)

	// 没有绑定过的对话不是换号。
	if router.ShouldCompressSwitch(ctx, "conv-compress-new", a2) {
		t.Fatal("unbound conversation should not trigger compress switch")
	}
	// 未刷新过积分（无余额记录）：不触发。
	if router.ShouldCompressSwitch(ctx, "conv-compress", a2) {
		t.Fatal("no balance record should not trigger compress switch")
	}
	// 绑定账号余额充足：普通换号（错误重试 / TTL 过期）不压缩。
	seedSwitchCompressBalance(t, st, a1, 100)
	if router.ShouldCompressSwitch(ctx, "conv-compress", a2) {
		t.Fatal("healthy bound account should not trigger compress switch")
	}
	// 仍是同一账号：不算换号。
	seedSwitchCompressBalance(t, st, a1, 10)
	if router.ShouldCompressSwitch(ctx, "conv-compress", a1) {
		t.Fatal("same account is not a switch")
	}
	// 绑定账号低于闸值、本次落在别的账号：闸值换号 → 压缩。
	if !router.ShouldCompressSwitch(ctx, "conv-compress", a2) {
		t.Fatal("bound account below MinCredits should trigger compress switch")
	}
	// 余额耗尽同样算闸值换号。
	seedSwitchCompressBalance(t, st, a1, 0)
	if !router.ShouldCompressSwitch(ctx, "conv-compress", a2) {
		t.Fatal("exhausted bound account should trigger compress switch")
	}
}
