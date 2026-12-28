package xhx

import (
	"context"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/credit"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// TestXhxCreditExhaustedZerosBalance 覆盖积分耗尽适配：业务码 1000007 或文本「积分不足」
// 都把统一积分快照压到 0、写入 credit_exhausted 事件，并固定冷却 7 天。
func TestXhxCreditExhaustedZerosBalance(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	ctx := context.Background()
	if err := p.store.saveAccount(ctx, &Account{AccountID: "u1", Nickname: "号1", AccessToken: "tok-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := credit.Sync(ctx, db, credit.ProviderXhx, "u1", 500, ""); err != nil {
		t.Fatalf("sync: %v", err)
	}
	p.updateBalance("u1", 500, nil, nil)

	p.ReportFailure("u1", model.NewAPIError(200, "1000007", "积分不足"))

	if snap, err := credit.Snapshot(ctx, db, credit.ProviderXhx, "u1"); err != nil || snap == nil || snap.Available != 0 {
		t.Fatalf("credit snapshot = %+v (%v), want available 0", snap, err)
	}
	if st := p.statFor("u1"); st.points != 0 {
		t.Fatalf("stats points = %d, want 0", st.points)
	}
	now := float64(time.Now().UnixNano()) / 1e9
	st := p.statFor("u1")
	if left := st.cooldownLeft(now); left < 7*24*3600-5 || left > 7*24*3600+5 {
		t.Fatalf("cooldown left = %d, want 604800 (fixed 7 days)", left)
	}
	if acc, _ := p.store.getAccount(ctx, "u1"); acc == nil || !acc.Disabled {
		t.Fatalf("account = %+v, want disabled", acc)
	}
	events, _, _, err := p.store.accountEvents(ctx, "u1", "credit", 20, 0)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	found := false
	for _, item := range events {
		if asStringValue(item["event"]) == "credit_exhausted" {
			found = true
		}
	}
	if !found {
		t.Fatalf("want credit_exhausted event, got %+v", events)
	}
}

// TestXhxCreditExhaustedByText 覆盖文本命中的积分耗尽（未带业务码时也走同一路径）。
func TestXhxCreditExhaustedByText(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	ctx := context.Background()
	if err := p.store.saveAccount(ctx, &Account{AccountID: "u2", Nickname: "号2", AccessToken: "tok-2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := credit.Sync(ctx, db, credit.ProviderXhx, "u2", 300, ""); err != nil {
		t.Fatalf("sync: %v", err)
	}
	p.ReportFailure("u2", model.NewAPIError(400, "200506", "余额不足"))
	if snap, err := credit.Snapshot(ctx, db, credit.ProviderXhx, "u2"); err != nil || snap == nil || snap.Available != 0 {
		t.Fatalf("credit snapshot = %+v (%v), want available 0", snap, err)
	}
}
