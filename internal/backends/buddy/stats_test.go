package buddy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/credit"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

var (
	_ adminapi.AccountStatusProvider = (*Provider)(nil)
	_ adminapi.CreditBalanceProvider = (*Provider)(nil)
	_ adminapi.StickySessionProvider = (*Provider)(nil)
)

// newStatsTestProvider 构造账号池可用的 buddy Provider，并关闭积分后台刷新，
// 测试全程只读写内存数据库，不访问上游。
func newStatsTestProvider(t *testing.T) (*Provider, *store.DB) {
	t.Helper()
	t.Setenv("BUDDY_BASE_URL", "")
	t.Setenv("BUDDY_MODELS", "")
	t.Setenv("BUDDY_CREDITS_REFRESH", "0")
	// 上游地址指向本机一个无人监听的端口：即使有遗漏的请求路径，也到不了真实上游。
	t.Setenv("BUDDY_ENDPOINT", "http://127.0.0.1:9")
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// 明显的假主密钥，只用于在内存库里加密测试凭据。
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 3)
	}
	p := New(&config.Config{MasterKey: key}, db).(*Provider)
	if !p.nativeReady() {
		t.Fatal("buddy account pool unavailable")
	}
	return p, db
}

// statsTestSeed 写入一个测试账号；withRefresh 决定是否同时保存一对假的令牌。
// 未指定有效期时访问令牌默认 30 天后过期，即默认不属于「登录态即将过期」。
func statsTestSeed(t *testing.T, p *Provider, rec account.Record, withRefresh bool) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().Unix()
	if rec.Status == "" {
		rec.Status = account.StatusActive
	}
	if rec.TokenExpiresAt == 0 {
		rec.TokenExpiresAt = now + 30*86400
	}
	rec.ModelRequestsEnabled = true
	if err := p.accounts.Upsert(ctx, rec); err != nil {
		t.Fatalf("upsert account %s: %v", rec.ID, err)
	}
	if withRefresh {
		if err := p.accounts.SaveTokens(ctx, rec.ID, account.Tokens{
			AccessToken: "fake-stats-access-token", RefreshToken: "fake-stats-refresh-token",
			AccessExpiresAt: rec.TokenExpiresAt, RefreshExpiresAt: rec.RefreshExpiresAt,
		}); err != nil {
			t.Fatalf("save tokens %s: %v", rec.ID, err)
		}
	}
}

func TestBuddyAccountStatusSummary(t *testing.T) {
	p, _ := newStatsTestProvider(t)
	ctx := context.Background()
	now := time.Now().Unix()
	statsTestSeed(t, p, account.Record{ID: "u-active-a", Label: "tester-a"}, false)
	statsTestSeed(t, p, account.Record{ID: "u-active-b", Label: "tester-b"}, false)
	statsTestSeed(t, p, account.Record{ID: "u-cooldown", Label: "tester-c", Status: account.StatusCooldown, CooldownUntil: now + 600}, false)
	// 冷却期已结束的账号重新视为可用。
	statsTestSeed(t, p, account.Record{ID: "u-cooldown-over", Label: "tester-d", Status: account.StatusCooldown, CooldownUntil: now - 60}, false)
	statsTestSeed(t, p, account.Record{ID: "u-relogin", Label: "tester-e", Status: account.StatusRelogin}, false)
	// 被上游风控限制的账号无法自动恢复，与需要重登的账号一起计入失效。
	statsTestSeed(t, p, account.Record{ID: "u-risk", Label: "tester-f", Status: account.StatusRisk}, false)
	statsTestSeed(t, p, account.Record{ID: "u-disabled", Label: "tester-g", Status: account.StatusDisabled}, false)
	// 刷新令牌 2 天后过期：登录态即将失效。
	statsTestSeed(t, p, account.Record{ID: "u-refresh-expiring", Label: "tester-h", RefreshExpiresAt: now + 2*86400}, true)
	// 刷新令牌还有 30 天：访问令牌即使快过期也能续期，不算临期。
	statsTestSeed(t, p, account.Record{ID: "u-refresh-long", Label: "tester-i", RefreshExpiresAt: now + 30*86400}, true)
	// 没有刷新令牌，访问令牌 1 小时后过期：登录态即将失效。
	statsTestSeed(t, p, account.Record{ID: "u-no-refresh", Label: "tester-j", TokenExpiresAt: now + 3600}, false)

	got := p.AccountStatusSummary(ctx)
	want := adminapi.AccountStatusSummary{Total: 10, Active: 6, Cooldown: 1, Expiring: 2, Relogin: 2, Disabled: 1}
	if got != want {
		t.Fatalf("AccountStatusSummary() = %+v, want %+v", got, want)
	}
}

func TestBuddyAvailableCredits(t *testing.T) {
	p, db := newStatsTestProvider(t)
	ctx := context.Background()
	for _, id := range []string{"u-a", "u-b", "u-c", "u-d", "u-e"} {
		statsTestSeed(t, p, account.Record{ID: id, Label: "tester-" + id}, false)
	}
	// 已同步 100，随后本地扣减 30：可用 70。
	if _, err := credit.Sync(ctx, db, credit.ProviderBuddy, "u-a", 100, ""); err != nil {
		t.Fatalf("sync u-a: %v", err)
	}
	if err := credit.Debit(ctx, db, credit.ProviderBuddy, "u-a", 30, "fake-req-a"); err != nil {
		t.Fatalf("debit u-a: %v", err)
	}
	// 已同步 50.5。
	if _, err := credit.Sync(ctx, db, credit.ProviderBuddy, "u-b", 50.5, ""); err != nil {
		t.Fatalf("sync u-b: %v", err)
	}
	// u-c 没有快照。
	// u-d 只发生过本地扣减、从未与上游同步：余额未知，不能按负数或 0 计入。
	if err := credit.Debit(ctx, db, credit.ProviderBuddy, "u-d", 5, "fake-req-d"); err != nil {
		t.Fatalf("debit u-d: %v", err)
	}
	// u-e 已同步 10，本地扣减 25：可用余额为负，按 0 计。
	if _, err := credit.Sync(ctx, db, credit.ProviderBuddy, "u-e", 10, ""); err != nil {
		t.Fatalf("sync u-e: %v", err)
	}
	if err := credit.Debit(ctx, db, credit.ProviderBuddy, "u-e", 25, "fake-req-e"); err != nil {
		t.Fatalf("debit u-e: %v", err)
	}
	// 账号已删除后残留的快照不计入。
	if _, err := credit.Sync(ctx, db, credit.ProviderBuddy, "u-gone", 999, ""); err != nil {
		t.Fatalf("sync u-gone: %v", err)
	}

	got, ok := p.AvailableCredits(ctx)
	if !ok {
		t.Fatal("AvailableCredits() ok = false, want true when the account pool is ready")
	}
	if want := 70 + 50.5; got != want {
		t.Fatalf("AvailableCredits() = %v, want %v", got, want)
	}
}

func TestBuddyStatsWhenStoreNotReady(t *testing.T) {
	ctx := context.Background()
	p, _ := newStatsTestProvider(t)
	statsTestSeed(t, p, account.Record{ID: "u-a", Label: "tester-a"}, false)

	var nilProvider *Provider
	if got := nilProvider.AccountStatusSummary(ctx); got != (adminapi.AccountStatusSummary{}) {
		t.Fatalf("nil provider summary = %+v, want zero values", got)
	}
	if got, ok := nilProvider.AvailableCredits(ctx); ok || got != 0 {
		t.Fatalf("nil provider credits = %v ok=%v, want 0 and unknown", got, ok)
	}

	// 账号池不可用时返回零值，余额标记为未知。
	p.accounts = nil
	if got := p.AccountStatusSummary(ctx); got != (adminapi.AccountStatusSummary{}) {
		t.Fatalf("summary without store = %+v, want zero values", got)
	}
	if got, ok := p.AvailableCredits(ctx); ok || got != 0 {
		t.Fatalf("credits without store = %v ok=%v, want 0 and unknown", got, ok)
	}
}

func TestBuddyMetricsStickySessionsAndStatus(t *testing.T) {
	p, db := newStatsTestProvider(t)
	// 没有可用账号时上游状态应为异常。
	statsTestSeed(t, p, account.Record{ID: "u-relogin", Label: "tester", Status: account.StatusRelogin}, false)
	now := time.Now().Unix()
	p.nativeMu.Lock()
	p.nativeConversations = map[string]string{"conv-live": "u-relogin", "conv-stale": "u-relogin"}
	p.nativeConversationAt = map[string]int64{
		"conv-live":  now,
		"conv-stale": now - int64(nativeConversationTTL.Seconds()) - 10,
	}
	p.nativeMu.Unlock()

	rec := httptest.NewRecorder()
	p.AdminHandler(adminapi.Deps{DB: db, Version: "9.9.9"}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Upstream struct {
			Status         string `json:"status"`
			StickySessions int64  `json:"sticky_sessions"`
		} `json:"upstream"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode metrics: %v (%s)", err, rec.Body.String())
	}
	if out.Upstream.Status != "unhealthy" || out.Upstream.StickySessions != 1 || out.Version != "9.9.9" {
		t.Fatalf("unexpected metrics: status=%q sticky=%d version=%q", out.Upstream.Status, out.Upstream.StickySessions, out.Version)
	}
}

func TestBuddyMetricsEndpointReportsAccountStats(t *testing.T) {
	p, db := newStatsTestProvider(t)
	ctx := context.Background()
	statsTestSeed(t, p, account.Record{ID: "u-a", Label: "tester-a"}, false)
	statsTestSeed(t, p, account.Record{ID: "u-b", Label: "tester-b", Status: account.StatusCooldown, CooldownUntil: time.Now().Unix() + 600}, false)
	statsTestSeed(t, p, account.Record{ID: "u-c", Label: "tester-c", Status: account.StatusRelogin}, false)
	if _, err := credit.Sync(ctx, db, credit.ProviderBuddy, "u-a", 321, ""); err != nil {
		t.Fatalf("sync u-a: %v", err)
	}

	rec := httptest.NewRecorder()
	p.AdminHandler(adminapi.Deps{DB: db}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics?range=7d", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Accounts struct {
			Total    int64 `json:"total"`
			Active   int64 `json:"active"`
			Cooldown int64 `json:"cooldown"`
			Expiring int64 `json:"expiring"`
			Relogin  int64 `json:"relogin"`
			Disabled int64 `json:"disabled"`
		} `json:"accounts"`
		Upstream struct {
			Status           string `json:"status"`
			HealthyAccounts  int64  `json:"healthy_accounts"`
			CooldownAccounts int64  `json:"cooldown_accounts"`
			ReloginAccounts  int64  `json:"relogin_accounts"`
		} `json:"upstream"`
		Credits struct {
			Available *float64 `json:"available"`
			Supported bool     `json:"supported"`
		} `json:"credits"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode metrics: %v (%s)", err, rec.Body.String())
	}
	if out.Accounts.Total != 3 || out.Accounts.Active != 1 || out.Accounts.Cooldown != 1 || out.Accounts.Relogin != 1 || out.Accounts.Expiring != 0 || out.Accounts.Disabled != 0 {
		t.Fatalf("accounts block = %+v, want total 3 / active 1 / cooldown 1 / relogin 1", out.Accounts)
	}
	if out.Upstream.Status != "healthy" || out.Upstream.HealthyAccounts != 1 || out.Upstream.CooldownAccounts != 1 || out.Upstream.ReloginAccounts != 1 {
		t.Fatalf("upstream block = %+v", out.Upstream)
	}
	if !out.Credits.Supported || out.Credits.Available == nil || *out.Credits.Available != 321 {
		t.Fatalf("credits block = %+v, want available 321 and supported", out.Credits)
	}
}
