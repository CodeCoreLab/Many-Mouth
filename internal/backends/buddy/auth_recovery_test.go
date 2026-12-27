package buddy

import (
	"context"
	"net/http"
	"testing"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
)

// TestCheckinRecoversFrom401ByForcingRefresh 签到提交收到 401 时强制换票一次，用新令牌重试成功。
func TestCheckinRecoversFrom401ByForcingRefresh(t *testing.T) {
	p, up, _ := newCheckinProvider(t, "60")
	ctx := context.Background()
	seedCheckinAccount(t, p, "u-401", "tok-old", "http://example.invalid")
	up.claim("tok-old", http.StatusUnauthorized, `{"code":401,"msg":"unauthorized"}`)
	up.claim("AT-checkin-new", 0, checkinTestClaimOK)
	rec, _ := p.accounts.Get(ctx, "u-401")

	res := p.checkinRunner().checkinAccount(ctx, p, *rec, nil)
	if !res.Claimed {
		t.Fatalf("want claimed after refresh, got %+v", res)
	}
	got := up.tokens(checkinTestClaimPath)
	if len(got) != 2 || got[0] != "tok-old" || got[1] != "AT-checkin-new" {
		t.Fatalf("want claim with old token then refreshed token, got %v", got)
	}
	if up.count(refreshPath) != 1 {
		t.Fatalf("want one forced refresh, got %d", up.count(refreshPath))
	}
	if latest, _ := p.accounts.Get(ctx, "u-401"); latest == nil || latest.Status != account.StatusActive {
		t.Fatalf("account should stay active: %+v", latest)
	}
}

// TestCheckinMarksReloginWhenRefreshRevoked 401 后换票被上游撤销（12153）时，账号直接标为需要重新登录。
func TestCheckinMarksReloginWhenRefreshRevoked(t *testing.T) {
	p, up, _ := newCheckinProvider(t, "60")
	ctx := context.Background()
	seedCheckinAccount(t, p, "u-revoked", "tok-revoked", "http://example.invalid")
	up.claim("tok-revoked", http.StatusUnauthorized, `{"code":401,"msg":"unauthorized"}`)
	up.revokeRefresh(http.StatusUnauthorized, `{"code":12153,"msg":"refresh token revoked"}`)
	rec, _ := p.accounts.Get(ctx, "u-revoked")

	res := p.checkinRunner().checkinAccount(ctx, p, *rec, nil)
	if res.OK || res.Claimed {
		t.Fatalf("want failed checkin, got %+v", res)
	}
	if up.count(refreshPath) != 1 {
		t.Fatalf("want one refresh attempt, got %d", up.count(refreshPath))
	}
	latest, _ := p.accounts.Get(ctx, "u-revoked")
	if latest == nil || latest.Status != account.StatusRelogin {
		t.Fatalf("account should require relogin: %+v", latest)
	}
}
