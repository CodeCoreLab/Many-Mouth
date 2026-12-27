package buddy

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/credit"
)

// newBillingUpstream 模拟计费接口：个人账号汇总返回一个资源包，其余路径返回空数据。
func newBillingUpstream(t *testing.T, uid string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/billing/meter/get-user-resource-summary" {
			if r.Header.Get("X-User-Id") != uid || r.Header.Get("Authorization") == "" {
				_, _ = io.WriteString(w, `{"code":401,"msg":"unauthorized","data":null}`)
				return
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"Packages":[{"PackageCode":"free","CycleTotalCapacity":1000,"CycleRemainCapacity":800}]}}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"Accounts":[]}}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestCreditsRefreshAndAdminEndpoints(t *testing.T) {
	srv := newBillingUpstream(t, "u-credits")
	// 令牌未到续期窗口：积分刷新不触发换票，直接查询上游。
	t.Setenv("BUDDY_REFRESH_WINDOW", "60")
	p, db, deps := newAuthTestProvider(t, srv.URL)
	ctx := context.Background()
	seedAccount(t, p, "u-credits", srv.URL)

	p.refreshCredits(ctx, "u-credits", "")
	snap, err := p.accounts.LoadBilling(ctx, "u-credits")
	if err != nil || snap == nil || snap.Available != 800 || snap.SyncedAt == 0 {
		t.Fatalf("billing snapshot not saved: %+v (%v)", snap, err)
	}
	// 首次同步把余额写入统一积分快照。
	creditSnap, err := credit.Snapshot(ctx, db, credit.ProviderBuddy, "u-credits")
	if err != nil || creditSnap == nil || creditSnap.Available != 800 || creditSnap.SyncedAt == 0 {
		t.Fatalf("credit snapshot not written: %+v (%v)", creditSnap, err)
	}
	events, err := p.accounts.Events(ctx, "u-credits", 20)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	found := false
	for _, ev := range events {
		if ev.Event == "credit_refresh_ok" {
			found = true
		}
	}
	if !found {
		t.Fatalf("want credit_refresh_ok event, got %+v", events)
	}
	if _, category := account.PageEvent("credit_refresh_ok"); category != "credit" {
		t.Fatalf("credit events should map to the credit category, got %q", category)
	}

	h := p.AdminHandler(deps)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/credits", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /credits status=%d body=%s", rec.Code, rec.Body.String())
	}
	var summary struct {
		Supported bool `json:"supported"`
		Available float64
		Accounts  []struct {
			AccountID string  `json:"account_id"`
			Balance   float64 `json:"balance"`
			Plan      string  `json:"plan"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
		t.Fatalf("decode credits: %v (%s)", err, rec.Body.String())
	}
	if !summary.Supported || summary.Available != 800 || len(summary.Accounts) != 1 ||
		summary.Accounts[0].AccountID != "u-credits" || summary.Accounts[0].Balance != 800 || summary.Accounts[0].Plan != "personal" {
		t.Fatalf("unexpected credits payload: %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/credits/history?range=week", nil))
	var history struct {
		Series []map[string]any `json:"series"`
		Totals struct {
			Income  float64 `json:"income"`
			Expense float64 `json:"expense"`
		} `json:"totals"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &history); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("GET /credits/history status=%d err=%v body=%s", rec.Code, err, rec.Body.String())
	}
	// 首次同步的余额记为收入。
	if len(history.Series) != 7 || history.Totals.Income != 800 || history.Totals.Expense != 0 {
		t.Fatalf("unexpected credits history: %+v", history)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/credits?refresh=1&account_id=u-credits", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("POST /credits status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 统一入口 /credits/refresh 同样接受 account_id，同步返回 refreshed 结果。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/credits/refresh", strings.NewReader(`{"account_id":"u-credits"}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) || !strings.Contains(rec.Body.String(), `"started"`) || !strings.Contains(rec.Body.String(), `"refreshed"`) {
		t.Fatalf("POST /credits/refresh status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestBuddyNativeUsageEstimateWritesCreditsAndSnapshot 断言 buddy 原生成功请求会按模型倍率估算积分，
// 回填 usage_events 与 usage_daily、扣减统一快照，且重复执行不会重复扣减。
func TestBuddyNativeUsageEstimateWritesCreditsAndSnapshot(t *testing.T) {
	p, db := newStatsTestProvider(t)
	ctx := context.Background()
	statsTestSeed(t, p, account.Record{ID: "u-est", Label: "tester-est"}, false)
	if _, err := credit.Sync(ctx, db, credit.ProviderBuddy, "u-est", 100, ""); err != nil {
		t.Fatalf("sync snapshot: %v", err)
	}
	if _, err := db.Write().ExecContext(ctx,
		`INSERT INTO usage_events(request_id, api_key_id, account_id, provider, model, status, prompt_tokens, completion_tokens, total_tokens, cached_tokens, credits, billing_ok, billing_type, created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"req-est", "", "u-est", "buddy", "deepseek-v4.1-flash", 200, 1000000, 0, 1000000, 0, 0, 0, "unknown", time.Now().Unix()-60); err != nil {
		t.Fatalf("insert usage event: %v", err)
	}

	p.estimateStaleUsageCredits(ctx)
	// 倍率 0.11 × (570 × 1,000,000) × 1e-6 = 62.7。
	const wantCredits = 62.7
	var credits float64
	var billingType string
	if err := db.Read().QueryRowContext(ctx, "SELECT credits, billing_type FROM usage_events WHERE request_id = ?", "req-est").Scan(&credits, &billingType); err != nil {
		t.Fatalf("read usage event: %v", err)
	}
	if billingType != "estimated" || math.Abs(credits-wantCredits) > 0.01 {
		t.Fatalf("usage event credits=%v type=%q, want %v estimated", credits, billingType, wantCredits)
	}
	snap, err := credit.Snapshot(ctx, db, credit.ProviderBuddy, "u-est")
	if err != nil || snap == nil || math.Abs(snap.Available-(100-wantCredits)) > 0.01 {
		t.Fatalf("credit snapshot after estimate = %+v (%v), want available %v", snap, err, 100-wantCredits)
	}
	var daily float64
	if err := db.Read().QueryRowContext(ctx, "SELECT credits FROM usage_daily WHERE day = ?", time.Now().Format("2006-01-02")).Scan(&daily); err != nil || math.Abs(daily-wantCredits) > 0.01 {
		t.Fatalf("usage_daily credits=%v (%v), want %v", daily, err, wantCredits)
	}

	// 再跑一轮不应重复估算或扣减。
	p.estimateStaleUsageCredits(ctx)
	snap2, _ := credit.Snapshot(ctx, db, credit.ProviderBuddy, "u-est")
	if snap2 == nil || math.Abs(snap2.Available-(100-wantCredits)) > 0.01 {
		t.Fatalf("snapshot after second sweep = %+v, want unchanged available %v", snap2, 100-wantCredits)
	}
}

func TestCreditsRefreshSkipsDisabledAndPending(t *testing.T) {
	srv := newBillingUpstream(t, "u-skip")
	t.Setenv("BUDDY_REFRESH_WINDOW", "60")
	p, _, _ := newAuthTestProvider(t, srv.URL)
	ctx := context.Background()
	seedAccount(t, p, "u-skip", srv.URL)
	if err := p.accounts.SetEnabled(ctx, "u-skip", true); err != nil {
		t.Fatalf("disable account: %v", err)
	}

	p.refreshCredits(ctx, "", "")
	if snap, _ := p.accounts.LoadBilling(ctx, "u-skip"); snap != nil {
		t.Fatalf("disabled account must not be refreshed, got %+v", snap)
	}
	if rec, _ := p.accounts.Get(ctx, "u-skip"); rec == nil || creditsRefreshable(*rec) {
		t.Fatalf("disabled account should not be refreshable: %+v", rec)
	}
}

func TestCreditsRefreshPoolScope(t *testing.T) {
	// 计费接口对任何带令牌的请求都返回同一个资源包，用来区分哪些账号被刷新。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/billing/meter/get-user-resource-summary" && r.Header.Get("Authorization") != "" {
			_, _ = io.WriteString(w, `{"code":0,"data":{"Packages":[{"PackageCode":"free","CycleTotalCapacity":1000,"CycleRemainCapacity":800}]}}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"Accounts":[]}}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BUDDY_REFRESH_WINDOW", "60")
	p, _, _ := newAuthTestProvider(t, srv.URL)
	ctx := context.Background()
	seedAccount(t, p, "u-pool-a", srv.URL)
	seedAccount(t, p, "u-pool-b", srv.URL)
	seedAccount(t, p, "u-nopool", srv.URL)
	for id, poolID := range map[string]string{"u-pool-a": "pool-a", "u-pool-b": "pool-b", "u-nopool": ""} {
		if err := p.accounts.SetPool(ctx, id, poolID); err != nil {
			t.Fatalf("set pool: %v", err)
		}
	}

	p.refreshCredits(ctx, "", "pool-a")
	if snap, _ := p.accounts.LoadBilling(ctx, "u-pool-a"); snap == nil || snap.Available != 800 {
		t.Fatalf("account in the selected pool must be refreshed: %+v", snap)
	}
	for _, id := range []string{"u-pool-b", "u-nopool"} {
		if snap, _ := p.accounts.LoadBilling(ctx, id); snap != nil {
			t.Fatalf("%s is outside the selected pool and must not be refreshed: %+v", id, snap)
		}
	}

	// none 表示未分组的账号。
	p.refreshCredits(ctx, "", "none")
	if snap, _ := p.accounts.LoadBilling(ctx, "u-nopool"); snap == nil || snap.Available != 800 {
		t.Fatalf("ungrouped account must be refreshed by pool_id=none: %+v", snap)
	}
	if snap, _ := p.accounts.LoadBilling(ctx, "u-pool-b"); snap != nil {
		t.Fatalf("grouped accounts must be skipped by pool_id=none: %+v", snap)
	}

	// 单个账号优先于池范围：账号不在池里也照常刷新。
	p.refreshCredits(ctx, "u-pool-b", "pool-a")
	if snap, _ := p.accounts.LoadBilling(ctx, "u-pool-b"); snap == nil || snap.Available != 800 {
		t.Fatalf("explicit account must be refreshed regardless of the pool: %+v", snap)
	}
}

func TestCalendarRange(t *testing.T) {
	loc := creditsLoc
	start, end := calendarRange("today")
	if !start.Equal(end) || start.Format("15:04") != "00:00" || start.Location() != loc {
		t.Fatalf("unexpected today range: %v - %v", start, end)
	}
	start, end = calendarRange("week")
	if end.Sub(start).Hours() != 6*24 || int(start.Weekday()) != 1 {
		t.Fatalf("week should be Monday to Sunday: %v - %v", start, end)
	}
	start, end = calendarRange("14d")
	if end.Sub(start).Hours() != 13*24 {
		t.Fatalf("unexpected 14d range: %v - %v", start, end)
	}
}

// TestCreditsRefreshSyncsProfile 断言积分刷新成功后顺带同步套餐资料与资源包列表，
// /credits 的账号明细里带上套餐名称、套餐字段与资源包摘要，原有字段保持不变。
func TestCreditsRefreshSyncsProfile(t *testing.T) {
	srv, up := newProfileUpstream(t, "u-prof")
	t.Setenv("BUDDY_REFRESH_WINDOW", "60")
	p, _, deps := newAuthTestProvider(t, srv.URL)
	ctx := context.Background()
	seedAccount(t, p, "u-prof", srv.URL)

	p.refreshCredits(ctx, "u-prof", "")
	if prof, err := p.accounts.LoadProfile(ctx, "u-prof"); err != nil || prof == nil || !prof.IsPro || prof.SyncedAt == 0 {
		t.Fatalf("profile must be synced together with credits: %+v (%v)", prof, err)
	}
	if snap, err := p.accounts.LoadPackages(ctx, "u-prof"); err != nil || snap == nil || len(snap.Packages) != 2 {
		t.Fatalf("packages must be synced together with credits: %+v (%v)", snap, err)
	}
	if n := up.calls(profileTestAccountsPath); n != 1 {
		t.Fatalf("account list must be fetched once per credit refresh, got %d", n)
	}
	events, err := p.accounts.Events(ctx, "u-prof", 20)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	var okEvent, packagesFailed bool
	for _, ev := range events {
		switch ev.Event {
		case "credit_refresh_ok":
			okEvent = true
		case "credit_packages_failed":
			packagesFailed = true
		}
	}
	if !okEvent || packagesFailed {
		t.Fatalf("a successful sync must not log credit_packages_failed: %+v", events)
	}

	rec := httptest.NewRecorder()
	p.AdminHandler(deps).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/credits", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /credits status=%d body=%s", rec.Code, rec.Body.String())
	}
	var summary struct {
		Supported bool `json:"supported"`
		Available float64
		Accounts  []struct {
			AccountID    string           `json:"account_id"`
			Balance      float64          `json:"balance"`
			UsedToday    float64          `json:"used_today"`
			Plan         string           `json:"plan"`
			Unlimited    bool             `json:"unlimited"`
			Expiring     []map[string]any `json:"expiring"`
			AccountType  string           `json:"account_type"`
			IsPro        *bool            `json:"is_pro"`
			Edition      string           `json:"edition"`
			PlanExpireAt *int64           `json:"plan_expire_at"`
			AutoRenew    *bool            `json:"auto_renew"`
			Packages     []map[string]any `json:"packages"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
		t.Fatalf("decode credits: %v (%s)", err, rec.Body.String())
	}
	assertNoProfileLeak(t, rec.Body.String())
	if !summary.Supported || summary.Available != 800 || len(summary.Accounts) != 1 {
		t.Fatalf("unexpected credits payload: %s", rec.Body.String())
	}
	item := summary.Accounts[0]
	// 原有字段不变；plan 从账号类型换成套餐名称，账号类型改由 account_type 给出。
	if item.AccountID != "u-prof" || item.Balance != 800 || item.UsedToday != 0 || item.Plan != "Pro Monthly" ||
		item.Unlimited || len(item.Expiring) != 1 || item.Expiring[0]["name"] != "Pro Monthly" || item.AccountType != "personal" {
		t.Fatalf("unexpected account item: %+v", item)
	}
	if item.IsPro == nil || !*item.IsPro || item.Edition != "pro-edition" || item.PlanExpireAt == nil ||
		*item.PlanExpireAt != 1800000000 || item.AutoRenew == nil || !*item.AutoRenew {
		t.Fatalf("unexpected profile facts: %+v", item)
	}
	if len(item.Packages) != 2 || item.Packages[0]["name"] != "Pro Monthly" || item.Packages[0]["remaining"] != 750.0 ||
		item.Packages[0]["total"] != 1000.0 || item.Packages[0]["auto_renew"] != true ||
		item.Packages[1]["name"] != "Free Pack" || item.Packages[1]["remaining"] != 500.0 || item.Packages[1]["auto_renew"] != false {
		t.Fatalf("unexpected packages: %+v", item.Packages)
	}
}

// TestCreditsRefreshProfileFailuresDoNotFailCredits 断言套餐资料与资源包列表的同步失败不影响积分刷新：
// 积分快照照常写入，不记 credit_refresh_failed；只有资源包列表没取到时才记 credit_packages_failed，且每次刷新只记一条。
func TestCreditsRefreshProfileFailuresDoNotFailCredits(t *testing.T) {
	cases := []struct {
		name            string
		failAccounts    bool // 账号列表接口失败
		failList        bool // 两个资源包列表接口都失败（临期资源包查询也一起失败）
		failFullList    bool // 只有完整资源包列表的请求失败，临期资源包查询照常成功
		wantProfile     bool
		wantPackages    int
		wantFailedEvent int
	}{
		{name: "profile only", failAccounts: true, wantPackages: 2},
		{name: "package endpoints down", failAccounts: true, failList: true, wantFailedEvent: 1},
		{name: "full list only", failAccounts: true, failFullList: true, wantFailedEvent: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, up := newProfileUpstream(t, "u-fail")
			t.Setenv("BUDDY_REFRESH_WINDOW", "60")
			p, _, _ := newAuthTestProvider(t, srv.URL)
			ctx := context.Background()
			seedAccount(t, p, "u-fail", srv.URL)
			up.setFail(profileTestAccountsPath, tc.failAccounts)
			up.setFail(profileTestPaidPath, tc.failList)
			up.setFail(profileTestFreePath, tc.failList)
			up.setFailFullList(tc.failFullList)

			p.refreshCredits(ctx, "u-fail", "")

			// 积分刷新的结果不受影响。
			snap, err := p.accounts.LoadBilling(ctx, "u-fail")
			if err != nil || snap == nil || snap.Available != 800 {
				t.Fatalf("credit snapshot must still be saved: %+v (%v)", snap, err)
			}
			// 套餐资料与资源包列表：取到的照常保存，没取到的不留下半份结果。
			prof, _ := p.accounts.LoadProfile(ctx, "u-fail")
			if got := prof != nil; got != tc.wantProfile {
				t.Fatalf("profile saved = %v, want %v (%+v)", got, tc.wantProfile, prof)
			}
			packs, _ := p.accounts.LoadPackages(ctx, "u-fail")
			saved := 0
			if packs != nil {
				saved = len(packs.Packages)
			}
			if saved != tc.wantPackages {
				t.Fatalf("saved %d packages, want %d", saved, tc.wantPackages)
			}
			events, err := p.accounts.Events(ctx, "u-fail", 20)
			if err != nil {
				t.Fatalf("list events: %v", err)
			}
			var okEvent, refreshFailed, packagesFailed int
			for _, ev := range events {
				switch ev.Event {
				case "credit_refresh_ok":
					okEvent++
				case "credit_refresh_failed":
					refreshFailed++
				case "credit_packages_failed":
					packagesFailed++
				}
			}
			if okEvent != 1 || refreshFailed != 0 || packagesFailed != tc.wantFailedEvent {
				t.Fatalf("unexpected events (ok=%d refresh_failed=%d packages_failed=%d, want packages_failed=%d): %+v",
					okEvent, refreshFailed, packagesFailed, tc.wantFailedEvent, events)
			}
		})
	}
}

// TestCreditsWithoutProfileKeepsExistingShape 断言没有同步过套餐资料的账号，/credits 明细里原有字段的取值不变，
// 新增的套餐字段为空值、packages 为空数组。
func TestCreditsWithoutProfileKeepsExistingShape(t *testing.T) {
	srv := newBillingUpstream(t, "u-plain")
	t.Setenv("BUDDY_REFRESH_WINDOW", "60")
	p, _, deps := newAuthTestProvider(t, srv.URL)
	seedAccount(t, p, "u-plain", srv.URL)

	rec := httptest.NewRecorder()
	p.AdminHandler(deps).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/credits", nil))
	var summary struct {
		Accounts []map[string]any `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil || rec.Code != http.StatusOK || len(summary.Accounts) != 1 {
		t.Fatalf("GET /credits status=%d err=%v body=%s", rec.Code, err, rec.Body.String())
	}
	item := summary.Accounts[0]
	for key, want := range map[string]any{
		"account_id": "u-plain", "plan": "personal", "is_pro": nil, "edition": "", "plan_expire_at": nil,
		"auto_renew": nil, "account_type": "personal", "packages": []any{}, "unlimited": false, "expiring": []any{},
	} {
		if !reflect.DeepEqual(item[key], want) {
			t.Fatalf("%s = %#v, want %#v", key, item[key], want)
		}
	}
}
