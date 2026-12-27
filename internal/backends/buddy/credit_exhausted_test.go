package buddy

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/credit"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// TestBuddyCreditExhaustedZerosBalance 覆盖额度耗尽适配：业务码 14001/14024 等
// 把统一积分快照与 buddy_billing 余额压到 0、写 credit_exhausted 事件，并冷却到次日 0:05。
func TestBuddyCreditExhaustedZerosBalance(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"14001", `{"code":14001,"msg":"balance exhausted"}`},
		{"14024", `{"code":14024,"msg":"balance exhausted"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "1ms")
			srv, fake := newRouteFake(t)
			fake.set(nativeChatPath, nativeChatError(http.StatusForbidden, tc.body))
			p, db, _ := newAuthTestProvider(t, srv.URL)
			seedAccount(t, p, "u-credits", srv.URL)
			ctx := context.Background()
			if _, err := credit.Sync(ctx, db, credit.ProviderBuddy, "u-credits", 500, ""); err != nil {
				t.Fatalf("sync: %v", err)
			}
			if err := p.accounts.SaveBilling(ctx, "u-credits", account.BillingSnapshot{
				Available: 500, Total: 500, Expiring: []account.BillingPack{{Name: "p", Remaining: 100, ExpireAt: time.Now().Unix() + 3600}},
			}); err != nil {
				t.Fatalf("save billing: %v", err)
			}

			_, err := openNative(p, "u-credits", "")
			if err == nil {
				t.Fatal("want upstream error")
			}
			p.ReportFailure("u-credits", err)

			snap, err := credit.Snapshot(ctx, db, credit.ProviderBuddy, "u-credits")
			if err != nil || snap == nil || snap.Available != 0 {
				t.Fatalf("credit snapshot = %+v (%v), want available 0", snap, err)
			}
			billing, err := p.accounts.LoadBilling(ctx, "u-credits")
			if err != nil || billing == nil || billing.Available != 0 {
				t.Fatalf("billing snapshot = %+v (%v), want available 0", billing, err)
			}
			rec, _ := p.accounts.Get(ctx, "u-credits")
			if rec == nil || rec.Status != account.StatusCooldown {
				t.Fatalf("status = %+v, want cooldown", rec)
			}
			if remaining := rec.CooldownUntil - time.Now().Unix(); remaining < 24*3600-5 || remaining > 24*3600+5 {
				t.Fatalf("cooldown remaining = %ds, want 86400 (fixed one day)", remaining)
			}
			events, err := p.accounts.Events(ctx, "u-credits", 50)
			if err != nil {
				t.Fatalf("events: %v", err)
			}
			found := false
			for _, ev := range events {
				if ev.Event == "credit_exhausted" {
					found = true
				}
			}
			if !found {
				t.Fatalf("want credit_exhausted event, got %+v", events)
			}
		})
	}
}

// TestBuddyCreditExhaustedSelectsAnotherAccount 覆盖积分耗尽后选号跳过该账号。
func TestBuddyCreditExhaustedSelectsAnotherAccount(t *testing.T) {
	t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "1ms")
	srv, fake := newRouteFake(t)
	fake.set(nativeChatPath, nativeChatError(http.StatusForbidden, `{"code":14001,"msg":"balance exhausted"}`))
	p, db, _ := newAuthTestProvider(t, srv.URL)
	ctx := context.Background()
	for _, id := range []string{"u-a", "u-b"} {
		seedAccount(t, p, id, srv.URL)
	}
	if _, err := credit.Sync(ctx, db, credit.ProviderBuddy, "u-a", 500, ""); err != nil {
		t.Fatalf("sync: %v", err)
	}
	// u-a 耗尽后进入冷却，选号应落到 u-b。
	p.ReportFailure("u-a", model.NewAPIError(http.StatusForbidden, "14001", "balance exhausted"))
	acct, err := p.PickAccount(ctx, &model.ChatRequest{Model: "m"}, model.PickPolicy{})
	if err != nil || acct.ID != "u-b" {
		t.Fatalf("want u-b after u-a exhausted, got %+v (%v)", acct, err)
	}
	p.ReleaseAccount(acct.ID)
}
