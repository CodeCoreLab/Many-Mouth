package buddy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
)

// 签到接口路径，与 account 包里未导出的常量一致。
const (
	checkinTestClaimPath  = "/v2/billing/meter/daily-checkin"
	checkinTestStatusPath = "/v2/billing/meter/checkin-activity-status"
)

// checkinUpstream 模拟签到相关的上游接口：按访问令牌区分账号并返回预设结果，同时记录请求；绝不连接真实上游。
type checkinUpstream struct {
	mu            sync.Mutex
	claims        map[string]string // 访问令牌 → 签到接口的响应正文；没有预设时返回未授权
	claimStatuses map[string]int    // 访问令牌 → 签到接口的 HTTP 状态码，缺省 200
	statuses      map[string]string // 访问令牌 → 签到活动状态的响应正文；没有预设时表示今天未签
	refreshStatus int               // 换票接口的 HTTP 状态码，缺省 200
	refreshBody   string            // 换票接口的响应正文，为空时返回固定成功响应
	requests      []checkinUpstreamRequest
}

type checkinUpstreamRequest struct {
	path  string
	token string
	body  string
}

func (f *checkinUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	f.mu.Lock()
	f.requests = append(f.requests, checkinUpstreamRequest{path: r.URL.Path, token: token, body: string(raw)})
	claim, hasClaim := f.claims[token]
	status, claimStatus := f.statuses[token], f.claimStatuses[token]
	refreshStatus, refreshBody := f.refreshStatus, f.refreshBody
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case checkinTestClaimPath:
		if !hasClaim {
			_, _ = io.WriteString(w, `{"code":401,"msg":"unknown token"}`)
			return
		}
		if claimStatus != 0 {
			w.WriteHeader(claimStatus)
		}
		_, _ = io.WriteString(w, claim)
	case checkinTestStatusPath:
		if status == "" {
			status = `{"code":0,"data":{"active":true,"today_checked_in":false}}`
		}
		_, _ = io.WriteString(w, status)
	case refreshPath:
		if refreshStatus != 0 {
			w.WriteHeader(refreshStatus)
		}
		if refreshBody == "" {
			refreshBody = `{"data":{"accessToken":"AT-checkin-new","refreshToken":"RT-checkin-new","expiresIn":3600,"refreshExpiresIn":86400,"domain":"www.workbuddy.cn"}}`
		}
		_, _ = io.WriteString(w, refreshBody)
	case "/billing/meter/get-user-resource-summary":
		// 签到成功后会刷新积分，这里返回一个固定的余额。
		_, _ = io.WriteString(w, `{"code":0,"data":{"Packages":[{"PackageCode":"free","CycleTotalCapacity":1000,"CycleRemainCapacity":800}]}}`)
	case "/billing/meter/get-user-resource-paid-packages", "/billing/meter/get-user-resource-free-packages":
		_, _ = io.WriteString(w, `{"code":0,"data":{"Accounts":[]}}`)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"code":404,"msg":"not found"}`)
	}
}

// claim 设定某个访问令牌的签到结果；status 为 0 表示 HTTP 200。
func (f *checkinUpstream) claim(token string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims[token] = body
	if status != 0 {
		f.claimStatuses[token] = status
	} else {
		delete(f.claimStatuses, token)
	}
}

// revokeRefresh 让换票接口返回指定失败响应，模拟 refresh token 被上游撤销。
func (f *checkinUpstream) revokeRefresh(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshStatus, f.refreshBody = status, body
}

// checkedIn 让某个访问令牌的签到活动状态返回今天已签。
func (f *checkinUpstream) checkedIn(token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses[token] = `{"code":0,"data":{"active":true,"today_checked_in":true}}`
}

func (f *checkinUpstream) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, req := range f.requests {
		if req.path == path {
			n++
		}
	}
	return n
}

func (f *checkinUpstream) tokens(path string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, req := range f.requests {
		if req.path == path {
			out = append(out, req.token)
		}
	}
	return out
}

const (
	checkinTestClaimOK     = `{"code":0,"msg":"OK","credit":50,"streak_days":3}`
	checkinTestClaimFailed = `{"code":1002,"msg":"当前账号不可签到"}`
)

// newCheckinProvider 起一个带假上游的 Provider。refreshWindow 是令牌的续期窗口（秒），
// 传小值时签到前不会换票，传大值时临期令牌会先换票。
func newCheckinProvider(t *testing.T, refreshWindow string) (*Provider, *checkinUpstream, http.Handler) {
	t.Helper()
	up := &checkinUpstream{claims: map[string]string{}, claimStatuses: map[string]int{}, statuses: map[string]string{}}
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	t.Setenv("BUDDY_REFRESH_WINDOW", refreshWindow)
	p, _, deps := newAuthTestProvider(t, srv.URL)
	t.Cleanup(func() {
		// 先停掉调度循环，并等签到后的积分刷新结束，避免它落到数据库关闭之后。
		p.checkinRunner().stop()
		waitFor(t, func() bool { return !p.creditsRefreshing.Load() })
	})
	return p, up, p.AdminHandler(deps)
}

// seedCheckinAccount 落一个可用账号，访问令牌用于在假上游里区分账号；token 为空时清掉令牌。
func seedCheckinAccount(t *testing.T, p *Provider, id, token, endpoint string) {
	t.Helper()
	seedAccount(t, p, id, endpoint)
	if token == "" {
		if err := p.accounts.ClearTokens(context.Background(), id); err != nil {
			t.Fatalf("clear tokens: %v", err)
		}
		return
	}
	now := time.Now().Unix()
	if err := p.accounts.SaveTokens(context.Background(), id, account.Tokens{
		AccessToken: token, RefreshToken: "RT-" + id, AccessExpiresAt: now + 3600, RefreshExpiresAt: now + 86400,
	}); err != nil {
		t.Fatalf("save tokens: %v", err)
	}
}

// checkinClock 是测试用的可调时钟：停在北京时间当天，测试里手动拨动。
// 日期与真实时间一致，账号日志里的时间戳才能落在「今天」的范围内。
type checkinClock struct {
	mu  sync.Mutex
	now time.Time
}

func newCheckinClock(t *testing.T) *checkinClock {
	t.Helper()
	real := time.Now().In(creditsLoc)
	// 真实时间临近午夜时把日期往前拨一天，避免测试跨过零点后日期对不上。
	if real.Hour() >= 23 {
		real = real.AddDate(0, 0, -1)
	}
	return &checkinClock{now: time.Date(real.Year(), real.Month(), real.Day(), 9, 5, 0, 0, creditsLoc)}
}

func (c *checkinClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *checkinClock) at(hour, minute int) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = time.Date(c.now.Year(), c.now.Month(), c.now.Day(), hour, minute, 0, 0, creditsLoc)
	return c.now
}

func checkinIDs(records []account.Record) []string {
	out := make([]string, 0, len(records))
	for _, rec := range records {
		out = append(out, rec.ID)
	}
	sort.Strings(out)
	return out
}

func checkinStringsEqual(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestCheckinAccountOutcomes(t *testing.T) {
	cases := []struct {
		name        string
		noToken     bool
		claimStatus int
		claim       string
		status      string
		want        checkinAccountResult
		wantEvent   string
		wantDetail  string
		claimCalls  int
	}{
		{
			name:       "签到成功",
			claim:      checkinTestClaimOK,
			want:       checkinAccountResult{OK: true, Claimed: true, Message: "OK", Credit: 50, StreakDays: 3},
			wantEvent:  "checkin_ok",
			wantDetail: "签到成功，获得 50 积分",
			claimCalls: 1,
		},
		{
			name:       "签到活动状态显示今天已签",
			status:     `{"code":0,"data":{"active":true,"today_checked_in":true,"streak_days":2}}`,
			want:       checkinAccountResult{OK: true, Already: true, Message: "already checked in", StreakDays: 2},
			wantEvent:  "checkin_already",
			wantDetail: "今日已签",
			claimCalls: 0,
		},
		{
			name:       "签到接口返回今日已签",
			claim:      `{"code":1001,"msg":"今日已签到"}`,
			want:       checkinAccountResult{OK: true, Already: true, Code: 1001, Message: "already checked in"},
			wantEvent:  "checkin_already",
			wantDetail: "今日已签",
			claimCalls: 1,
		},
		{
			name:        "被上游限流",
			claimStatus: http.StatusTooManyRequests,
			claim:       `{"code":7,"msg":"slow down"}`,
			want:        checkinAccountResult{RateLimited: true, RetryIn: 15, Code: 7, Message: "slow down"},
			wantEvent:   "checkin_rate_limited",
			wantDetail:  "slow down",
			claimCalls:  1,
		},
		{
			name:       "当前不可签到",
			claim:      checkinTestClaimFailed,
			want:       checkinAccountResult{Code: 1002, Message: "当前账号不可签到"},
			wantEvent:  "checkin_failed",
			wantDetail: "当前账号不可签到",
			claimCalls: 1,
		},
		{
			name:       "签到响应无法识别",
			claim:      `{"code":0,"msg":"OK","data":{}}`,
			want:       checkinAccountResult{Message: `{"code":0,"msg":"OK","data":{}}`},
			wantEvent:  "checkin_failed",
			wantDetail: `{"code":0,"msg":"OK","data":{}}`,
			claimCalls: 1,
		},
		{
			name:       "缺少访问令牌",
			noToken:    true,
			claim:      checkinTestClaimOK,
			want:       checkinAccountResult{Message: "缺少访问令牌，无法签到"},
			wantEvent:  "checkin_failed",
			wantDetail: "缺少访问令牌，无法签到",
			claimCalls: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, up, _ := newCheckinProvider(t, "60")
			ctx := context.Background()
			endpoint := "http://example.invalid"
			if tc.noToken {
				seedCheckinAccount(t, p, "u-checkin", "", endpoint)
			} else {
				seedCheckinAccount(t, p, "u-checkin", "tok-checkin", endpoint)
				up.claim("tok-checkin", tc.claimStatus, tc.claim)
				if tc.status != "" {
					up.mu.Lock()
					up.statuses["tok-checkin"] = tc.status
					up.mu.Unlock()
				}
			}
			rec, err := p.accounts.Get(ctx, "u-checkin")
			if err != nil || rec == nil {
				t.Fatalf("get account: %v", err)
			}

			got := p.checkinRunner().checkinAccount(ctx, p, *rec, nil)
			if got.AccountID != "u-checkin" || got.AccountLabel != "tester" || got.OK != tc.want.OK ||
				got.Already != tc.want.Already || got.Claimed != tc.want.Claimed || got.RateLimited != tc.want.RateLimited ||
				got.Code != tc.want.Code || got.Message != tc.want.Message || got.Credit != tc.want.Credit ||
				got.StreakDays != tc.want.StreakDays || got.RetryIn != tc.want.RetryIn {
				t.Fatalf("got %+v\nwant %+v", got, tc.want)
			}
			if up.count(checkinTestClaimPath) != tc.claimCalls {
				t.Fatalf("claim requests = %d, want %d", up.count(checkinTestClaimPath), tc.claimCalls)
			}
			events, err := p.accounts.Events(ctx, "u-checkin", 10)
			if err != nil || len(events) == 0 {
				t.Fatalf("list events: %v (%d)", err, len(events))
			}
			if events[0].Event != tc.wantEvent || !strings.HasPrefix(events[0].Detail, tc.wantDetail) {
				t.Fatalf("latest event = %+v, want %s %q", events[0], tc.wantEvent, tc.wantDetail)
			}

			// 再签一次：签成或今天已签的账号不再请求上游；冷却中的账号也不再请求上游；没签成的账号会重新请求。
			statusCalls, claimCalls := up.count(checkinTestStatusPath), up.count(checkinTestClaimPath)
			again := p.checkinRunner().checkinAccount(ctx, p, *rec, nil)
			switch {
			case tc.want.Claimed || tc.want.Already:
				if up.count(checkinTestStatusPath) != statusCalls || up.count(checkinTestClaimPath) != claimCalls {
					t.Fatal("a signed account must not call the upstream again")
				}
				if !again.OK || !again.Already || again.Claimed {
					t.Fatalf("second check-in should report already, got %+v", again)
				}
			case tc.want.RateLimited:
				if up.count(checkinTestStatusPath) != statusCalls || up.count(checkinTestClaimPath) != claimCalls {
					t.Fatal("a cooling account must not call the upstream again")
				}
				if !again.RateLimited || again.RetryIn != 15 || again.Message != "限流冷却中，15 分钟后再试" {
					t.Fatalf("second check-in should report the cooldown, got %+v", again)
				}
			default:
				// 没有令牌的账号连状态都查不了，再次签到也不会请求上游。
				wantCalls := statusCalls
				if !tc.noToken {
					wantCalls++
				}
				if !again.OK && again.Message != tc.want.Message || up.count(checkinTestStatusPath) != wantCalls {
					t.Fatalf("a failed account should be retried, got %+v (status calls %d -> %d)", again, statusCalls, up.count(checkinTestStatusPath))
				}
			}
		})
	}
}

func TestCheckinRequestOrderAndHeaders(t *testing.T) {
	p, up, _ := newCheckinProvider(t, "60")
	ctx := context.Background()
	seedCheckinAccount(t, p, "u-order", "tok-order", "http://example.invalid")
	up.claim("tok-order", 0, checkinTestClaimOK)
	rec, _ := p.accounts.Get(ctx, "u-order")

	if res := p.checkinRunner().checkinAccount(ctx, p, *rec, nil); !res.Claimed {
		t.Fatalf("want claimed, got %+v", res)
	}
	// 先查签到活动状态，再提交签到；两次请求带的都是账号自己的访问令牌，请求体是空对象。
	if len(up.requests) != 2 || up.requests[0].path != checkinTestStatusPath || up.requests[1].path != checkinTestClaimPath {
		t.Fatalf("unexpected request order: %+v", up.requests)
	}
	for _, req := range up.requests {
		if req.token != "tok-order" || req.body != "{}" {
			t.Fatalf("unexpected request: %+v", req)
		}
	}
}

func TestCheckinRefreshesDueTokenFirst(t *testing.T) {
	// 续期窗口大于令牌剩余有效期：签到前先换票，再用新令牌签到。
	p, up, _ := newCheckinProvider(t, "86400")
	ctx := context.Background()
	seedCheckinAccount(t, p, "u-due", "tok-due-old", "http://example.invalid")
	up.claim("AT-checkin-new", 0, checkinTestClaimOK)
	rec, _ := p.accounts.Get(ctx, "u-due")

	res := p.checkinRunner().checkinAccount(ctx, p, *rec, nil)
	if !res.Claimed {
		t.Fatalf("want claimed, got %+v", res)
	}
	var paths []string
	for _, req := range up.requests {
		// 换票成功后会先重拉账号资料（accounts / account），这些查询不计入签到顺序。
		if req.path == "/v2/plugin/accounts" || req.path == "/v2/plugin/account" {
			continue
		}
		paths = append(paths, req.path)
	}
	if strings.Join(paths, "|") != refreshPath+"|"+checkinTestStatusPath+"|"+checkinTestClaimPath {
		t.Fatalf("want refresh, status then claim, got %v", paths)
	}
	if got := up.tokens(checkinTestClaimPath); len(got) != 1 || got[0] != "AT-checkin-new" {
		t.Fatalf("claim must use the refreshed token, got %v", got)
	}
	if tokens, _ := p.accounts.LoadTokens(ctx, "u-due"); tokens.AccessToken != "AT-checkin-new" {
		t.Fatalf("access token was not refreshed: %q", tokens.AccessToken)
	}
}

func TestCheckinSplitAccounts(t *testing.T) {
	p, _, h := newCheckinProvider(t, "60")
	ctx := context.Background()
	endpoint := "http://example.invalid"
	for _, id := range []string{"u-free", "u-off", "u-relogin", "u-cool", "u-a", "u-b"} {
		seedCheckinAccount(t, p, id, "tok-"+id, endpoint)
	}
	// 导入后尚未确认身份的临时账号。
	pendingID := account.PendingAccountID("rt-fake-pending")
	if err := p.accounts.Upsert(ctx, account.Record{ID: pendingID, UID: pendingID, Status: account.StatusActive, CreatedAt: time.Now().Unix()}); err != nil {
		t.Fatalf("upsert pending account: %v", err)
	}
	if err := p.accounts.SetEnabled(ctx, "u-off", true); err != nil {
		t.Fatalf("disable account: %v", err)
	}
	now := time.Now().Unix()
	if err := p.accounts.SetStatus(ctx, "u-relogin", account.StatusRelogin, "revoked", 0); err != nil {
		t.Fatalf("set relogin: %v", err)
	}
	if err := p.accounts.SetStatus(ctx, "u-cool", account.StatusCooldown, "limited", now+600); err != nil {
		t.Fatalf("set cooldown: %v", err)
	}
	_, body := adminJSON(t, h, http.MethodPost, "/pools", `{"name":"甲"}`)
	poolA, _ := body["pool"].(map[string]any)["id"].(string)
	_, body = adminJSON(t, h, http.MethodPost, "/pools", `{"name":"乙"}`)
	poolB, _ := body["pool"].(map[string]any)["id"].(string)
	for id, poolID := range map[string]string{"u-a": poolA, "u-b": poolB} {
		if code, body := adminJSON(t, h, http.MethodPatch, "/accounts/"+id, `{"pool_id":"`+poolID+`"}`); code != http.StatusOK {
			t.Fatalf("move %s into pool: code=%d body=%v", id, code, body)
		}
	}
	// 乙池关闭自动签到。
	if code, _ := adminJSON(t, h, http.MethodPatch, "/pools/"+poolB, `{"checkin_enabled":false}`); code != http.StatusOK {
		t.Fatalf("disable pool checkin: %d", code)
	}

	// 停用、需重登与临时账号不参与；冷却只影响模型请求，照常签到。未分组账号默认参与。
	included, excluded := p.checkinSplitAccounts(ctx, checkinSettings{AutoTime: defaultCheckinTime})
	checkinStringsEqual(t, checkinIDs(included), "u-a", "u-cool", "u-free")
	checkinStringsEqual(t, checkinIDs(excluded), "u-b")

	// 关闭「未分组账号参与自动签到」后，未分组账号被排除，池内账号不受影响。
	off := false
	included, excluded = p.checkinSplitAccounts(ctx, checkinSettings{AutoTime: defaultCheckinTime, Ungrouped: &off})
	checkinStringsEqual(t, checkinIDs(included), "u-a")
	checkinStringsEqual(t, checkinIDs(excluded), "u-b", "u-cool", "u-free")
}

func TestCheckinRunPass(t *testing.T) {
	p, up, _ := newCheckinProvider(t, "60")
	ctx := context.Background()
	disableCheckinScheduleJitter(t, p)
	clock := newCheckinClock(t)
	s := p.checkinRunner()
	s.setClock(clock.Now)
	s.setSpacing(time.Hour, time.Millisecond, time.Millisecond)
	endpoint := "http://example.invalid"
	seedCheckinAccount(t, p, "u-a", "tok-a", endpoint)
	seedCheckinAccount(t, p, "u-b", "tok-b", endpoint)
	seedCheckinAccount(t, p, "u-c", "tok-c", endpoint)
	up.claim("tok-a", 0, checkinTestClaimOK)
	up.checkedIn("tok-b")
	up.claim("tok-c", 0, checkinTestClaimFailed)

	// 第一轮（第一个时间段）：三个账号里只签按 ID 排序的前一半 a、b；c 留给第二个时间段。
	// a 签到成功，b 今天已签；只查了 a、b 两次状态，提交了 a 一次签到。
	now := clock.at(9, 5)
	summary := s.runPass(ctx, p, now)
	if summary == nil || summary.Total != 2 || summary.Signed != 2 || summary.Failed != 0 || summary.Pending != 1 ||
		summary.RateLimited != 0 || summary.Skipped != 0 || summary.Day != checkinDay(now) || summary.Trigger != "auto" {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if up.count(checkinTestClaimPath) != 1 || up.count(checkinTestStatusPath) != 2 {
		t.Fatalf("unexpected upstream calls: claims=%d statuses=%d", up.count(checkinTestClaimPath), up.count(checkinTestStatusPath))
	}
	byID := map[string]checkinItem{}
	for _, item := range summary.Items {
		byID[item.AccountID] = item
	}
	if _, ok := byID["u-c"]; ok {
		t.Fatalf("u-c must wait for the second slot: %+v", summary.Items)
	}
	if item := byID["u-a"]; item.Status != "signed" || item.Label != "tester" || item.Detail != "签到成功，获得 50 积分" {
		t.Fatalf("unexpected item for u-a: %+v", item)
	}
	if item := byID["u-b"]; item.Status != "signed" || item.Detail != "今日已签" {
		t.Fatalf("unexpected item for u-b: %+v", item)
	}
	state := p.loadCheckinState(ctx)
	if state.Day != checkinDay(now) || state.LastRun != now.Unix() || state.Done || state.Last == nil ||
		state.Last.Total != summary.Total || state.Last.Signed != summary.Signed || len(state.Last.Items) != len(summary.Items) {
		t.Fatalf("unexpected state after first pass: %+v", state)
	}
	// 第一个时间段分到的账号都签完了，只剩留给第二个时间段的 c；自动签到没有打开，所以没有下一次运行时间。
	status := s.status(ctx, p)
	if status["running"] != false || status["next_run"] != nil || status["enabled"] != false {
		t.Fatalf("unexpected status: %v", status)
	}
	checkinStringsEqual(t, checkinStatusStrings(t, status, "pending"), "u-c")

	// 第二轮仍在第一个时间段内：分到的 a、b 都已签，不再请求上游，也不碰留给第二段的 c。
	if second := s.runPass(ctx, p, clock.at(9, 35)); second == nil || second.Total != 2 || second.Signed != 2 {
		t.Fatalf("unexpected retry summary: %+v", second)
	}
	if up.count(checkinTestClaimPath) != 1 || up.count(checkinTestStatusPath) != 2 {
		t.Fatalf("signed accounts must not hit the upstream again: claims=%d statuses=%d", up.count(checkinTestClaimPath), up.count(checkinTestStatusPath))
	}

	// 打开自动签到；到第二个时间段（21:00）后 c 才参与签到，签成后当天完成，下一次是明天第一个时间段。
	up.claim("tok-c", 0, checkinTestClaimOK)
	if err := p.saveCheckinSettings(ctx, checkinSettings{Auto: true, AutoTime: "09:00"}); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	summary = s.runPass(ctx, p, clock.at(21, 5))
	if summary == nil || summary.Total != 3 || summary.Signed != 3 || summary.Pending != 0 || up.count(checkinTestClaimPath) != 2 {
		t.Fatalf("unexpected summary: %+v claims=%d", summary, up.count(checkinTestClaimPath))
	}
	if state = p.loadCheckinState(ctx); !state.Done {
		t.Fatalf("state should be done: %+v", state)
	}
	status = s.status(ctx, p)
	checkinStringsEqual(t, checkinStatusStrings(t, status, "pending"))
	tomorrow := time.Date(now.Year(), now.Month(), now.Day(), 9, 0, 0, 0, creditsLoc).AddDate(0, 0, 1)
	if status["next_run"] != tomorrow.Unix() {
		t.Fatalf("next_run = %v, want %v", status["next_run"], tomorrow)
	}
}

func checkinStatusStrings(t *testing.T, status map[string]any, key string) []string {
	t.Helper()
	items, ok := status[key].([]string)
	if !ok {
		t.Fatalf("%s is not a string slice: %#v", key, status[key])
	}
	return items
}

func TestCheckinRateLimitCooldown(t *testing.T) {
	p, up, _ := newCheckinProvider(t, "60")
	ctx := context.Background()
	disableCheckinScheduleJitter(t, p)
	clock := newCheckinClock(t)
	s := p.checkinRunner()
	s.setClock(clock.Now)
	s.setSpacing(time.Hour, time.Millisecond, time.Millisecond)
	seedCheckinAccount(t, p, "u-limited", "tok-limited", "http://example.invalid")
	up.claim("tok-limited", http.StatusTooManyRequests, `{"code":7,"msg":"slow down"}`)

	// 被限流的账号进入 15 分钟冷却，之后的两轮只登记冷却、不请求上游。
	summary := s.runPass(ctx, p, clock.at(9, 5))
	if summary == nil || summary.RateLimited != 1 || summary.Pending != 1 || summary.Signed != 0 || summary.Failed != 0 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if item := summary.Items[0]; item.Status != "rate_limited" {
		t.Fatalf("unexpected item: %+v", item)
	}
	for _, at := range [][2]int{{9, 10}, {9, 19}} {
		summary = s.runPass(ctx, p, clock.at(at[0], at[1]))
		if item := summary.Items[0]; item.Status != "cooldown" || !strings.Contains(item.Detail, "限流冷却中") {
			t.Fatalf("unexpected item at %02d:%02d: %+v", at[0], at[1], item)
		}
		if summary.RateLimited != 1 || summary.Failed != 0 {
			t.Fatalf("cooldown items count as rate limited: %+v", summary)
		}
	}
	if up.count(checkinTestClaimPath) != 1 {
		t.Fatalf("cooling account must not hit the claim endpoint, got %d calls", up.count(checkinTestClaimPath))
	}
	status := s.status(ctx, p)
	if remaining, ok := status["cooldown"].(map[string]int64)["u-limited"]; !ok || remaining <= 0 || remaining > 900 {
		t.Fatalf("unexpected cooldown: %v", status["cooldown"])
	}
	checkinStringsEqual(t, checkinStatusStrings(t, status, "pending"), "u-limited")

	// 冷却期满后重新签到。
	up.claim("tok-limited", 0, checkinTestClaimOK)
	summary = s.runPass(ctx, p, clock.at(9, 21))
	if summary == nil || summary.Signed != 1 || summary.Pending != 0 || up.count(checkinTestClaimPath) != 2 {
		t.Fatalf("account should be retried after the cooldown: %+v claims=%d", summary, up.count(checkinTestClaimPath))
	}
	if remaining, ok := s.status(ctx, p)["cooldown"].(map[string]int64); ok && len(remaining) != 0 {
		t.Fatalf("cooldown should be cleared: %v", remaining)
	}
}

func disableCheckinScheduleJitter(t *testing.T, p *Provider) {
	t.Helper()
	s := defaultRefreshSettings()
	s.ScheduleJitterMinutes = 0
	if err := p.saveRefreshSettings(context.Background(), s); err != nil {
		t.Fatalf("save refresh settings: %v", err)
	}
}

func TestCheckinSchedulerTick(t *testing.T) {
	p, up, _ := newCheckinProvider(t, "60")
	ctx := context.Background()
	if err := p.saveRefreshSettings(ctx, refreshSettings{
		CreditRefreshTimes: defaultCreditRefreshTimes, TokenRefreshTimes: defaultTokenRefreshTimes,
		ScheduleJitterMinutes: 0, AccountStaggerSeconds: 20, AccountJitterSeconds: 40, TokenRefreshEnabled: true,
	}); err != nil {
		t.Fatalf("save refresh settings: %v", err)
	}
	clock := newCheckinClock(t)
	s := p.checkinRunner()
	s.setClock(clock.Now)
	s.setSpacing(time.Hour, time.Millisecond, time.Millisecond)
	endpoint := "http://example.invalid"
	seedCheckinAccount(t, p, "u-fail", "tok-fail", endpoint)
	up.claim("tok-fail", 0, checkinTestClaimFailed)
	if err := p.saveCheckinSettings(ctx, checkinSettings{Auto: true, AutoTime: "09:00"}); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	// 没到点不发起；到点后发起第一轮，失败的账号进入补签。
	clock.at(8, 59)
	if s.tick(ctx, p) {
		t.Fatal("must not run at 08:59")
	}
	now := clock.at(9, 0)
	if !s.tick(ctx, p) {
		t.Fatal("must run at 09:00")
	}
	if state := p.loadCheckinState(ctx); state.Day != checkinDay(now) || state.LastRun != now.Unix() || state.Done {
		t.Fatalf("unexpected state: %+v", state)
	}
	if s.tick(ctx, p) {
		t.Fatal("must not run twice at the same time")
	}
	clock.at(9, 29)
	if s.tick(ctx, p) {
		t.Fatal("must not retry before the retry interval")
	}
	clock.at(9, 30)
	if !s.tick(ctx, p) {
		t.Fatal("must retry after the retry interval")
	}

	// 签完后当天不再发起；新纳入范围的账号会再触发一轮。
	up.claim("tok-fail", 0, checkinTestClaimOK)
	clock.at(10, 0)
	if !s.tick(ctx, p) {
		t.Fatal("must retry at 10:00")
	}
	if state := p.loadCheckinState(ctx); !state.Done {
		t.Fatalf("state should be done: %+v", state)
	}
	clock.at(10, 5)
	if s.tick(ctx, p) {
		t.Fatal("must not run again once today is done")
	}
	// 新纳入范围的账号按 ID 排序落在后半：第一个时间段不签它，等到第二个时间段（21:00）才签。
	seedCheckinAccount(t, p, "u-new", "tok-new", endpoint)
	up.claim("tok-new", 0, checkinTestClaimOK)
	clock.at(10, 10)
	if s.tick(ctx, p) {
		t.Fatal("the account assigned to the second slot must wait for it")
	}
	clock.at(20, 59)
	if s.tick(ctx, p) {
		t.Fatal("must not run the second slot before 21:00")
	}
	clock.at(21, 0)
	if !s.tick(ctx, p) {
		t.Fatal("the second slot must sign the remaining half")
	}
	clock.at(21, 5)
	if s.tick(ctx, p) {
		t.Fatal("must not run again after the new account is signed")
	}

	// 23:30 之后当天不再发起，即使今天还没有运行过。
	seedCheckinAccount(t, p, "u-late", "tok-late", endpoint)
	up.claim("tok-late", 0, checkinTestClaimOK)
	if err := p.saveCheckinState(ctx, checkinState{}); err != nil {
		t.Fatalf("reset state: %v", err)
	}
	clock.at(23, 30)
	if s.tick(ctx, p) {
		t.Fatal("must not run at 23:30")
	}
	clock.at(23, 29)
	if !s.tick(ctx, p) {
		t.Fatal("must run before 23:30")
	}

	// 关闭自动签到，或签到时刻无效时都不发起；状态接口如实报告。
	if err := p.saveCheckinState(ctx, checkinState{}); err != nil {
		t.Fatalf("reset state: %v", err)
	}
	if err := p.saveCheckinSettings(ctx, checkinSettings{AutoTime: "09:00"}); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	clock.at(11, 0)
	if s.tick(ctx, p) {
		t.Fatal("must not run when auto check-in is off")
	}
	if err := p.saveCheckinSettings(ctx, checkinSettings{Auto: true, AutoTime: "9:00"}); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	if s.tick(ctx, p) {
		t.Fatal("must not run with an invalid time")
	}
	status := s.status(ctx, p)
	if status["time_valid"] != false || status["time"] != "9:00" || status["next_run"] != nil {
		t.Fatalf("unexpected status: %v", status)
	}
}

func TestCheckinNextRun(t *testing.T) {
	clock := newCheckinClock(t)
	today := clock.Now()
	day := func(hour, minute int) time.Time {
		return time.Date(today.Year(), today.Month(), today.Day(), hour, minute, 0, 0, creditsLoc)
	}
	date := checkinDay(today)
	on := checkinSettings{Auto: true, AutoTime: "09:00,21:00"}
	cases := []struct {
		name          string
		now           time.Time
		settings      checkinSettings
		state         checkinState
		dueUnsigned   bool
		laterUnsigned bool
		want          time.Time // 零值表示不发起（nil）
	}{
		{name: "未开启", now: day(10, 0), settings: checkinSettings{AutoTime: "09:00"}},
		{name: "时刻无效", now: day(10, 0), settings: checkinSettings{Auto: true, AutoTime: "25:00"}},
		{name: "还没到第一个时间段", now: day(8, 0), settings: on, want: day(9, 0)},
		{name: "已过第一个时间段且分到的账号还没签", now: day(10, 0), settings: on, dueUnsigned: true, want: day(10, 0)},
		{name: "第一个时间段签完等第二个时间段", now: day(10, 0), settings: on, laterUnsigned: true, want: day(21, 0)},
		{name: "没签完，按补签间隔", now: day(9, 20), settings: on, state: checkinState{Day: date, LastRun: day(9, 5).Unix()}, dueUnsigned: true, want: day(9, 35)},
		{name: "补签时间过了 23:30", now: day(23, 10), settings: on, state: checkinState{Day: date, LastRun: day(23, 0).Unix()}, dueUnsigned: true, want: day(9, 0).AddDate(0, 0, 1)},
		{name: "今天签完且没有新账号", now: day(10, 0), settings: on, state: checkinState{Day: date, Done: true}, want: day(9, 0).AddDate(0, 0, 1)},
		{name: "今天签完但有新账号", now: day(10, 0), settings: on, state: checkinState{Day: date, Done: true}, dueUnsigned: true, want: day(10, 0)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := checkinNextRun(tc.now, tc.settings, tc.state, tc.dueUnsigned, tc.laterUnsigned)
			if tc.want.IsZero() {
				if got != nil {
					t.Fatalf("want nil, got %v", got)
				}
				return
			}
			if got == nil || *got != tc.want.Unix() {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCheckinDayWindow(t *testing.T) {
	// 「今天」按北京时间划分：UTC 16:00（北京时间 0 点）是分界。
	now := time.Date(2026, 12, 24, 15, 59, 0, 0, time.UTC)
	start, end := checkinDayWindow(now)
	if checkinDay(now) != "2026-12-24" || start != time.Date(2026, 12, 24, 0, 0, 0, 0, creditsLoc).Unix() || end-start != 86400 {
		t.Fatalf("unexpected window: %d-%d (%s)", start, end, checkinDay(now))
	}
	if checkinDay(now.Add(time.Minute)) != "2026-12-25" {
		t.Fatalf("day should flip at Beijing midnight, got %s", checkinDay(now.Add(time.Minute)))
	}
}

func TestCheckinLoop(t *testing.T) {
	// 用很短的检查间隔验证调度循环：到点后自动跑完一轮，之后不重复发起。
	p, up, _ := newCheckinProvider(t, "60")
	ctx := context.Background()
	disableCheckinScheduleJitter(t, p)
	clock := newCheckinClock(t)
	s := p.checkinRunner()
	s.setClock(clock.Now)
	s.setSpacing(20*time.Millisecond, time.Millisecond, time.Millisecond)
	for _, id := range []string{"u-loop-a", "u-loop-b"} {
		seedCheckinAccount(t, p, id, "tok-"+id, "http://example.invalid")
		up.claim("tok-"+id, 0, checkinTestClaimOK)
	}
	if err := p.saveCheckinSettings(ctx, checkinSettings{Auto: true, AutoTime: "09:00"}); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	p.startCheckinLoop()
	// 第一个时间段只签一半账号：两个账号里先签一个，另一个留给第二个时间段。
	waitFor(t, func() bool {
		state := p.loadCheckinState(ctx)
		return state.Last != nil && state.Last.Signed == 1 && !state.Done
	})
	// 等签到后的积分刷新结束，避免请求落到测试收尾之后。
	waitFor(t, func() bool { return !p.creditsRefreshing.Load() })
	if up.count(checkinTestClaimPath) != 1 {
		t.Fatalf("the first slot must claim half the accounts, got %d claim calls", up.count(checkinTestClaimPath))
	}
	// 到第二个时间段（21:00）后循环自动签剩下的那一半，当天完成。
	clock.at(21, 0)
	waitFor(t, func() bool { return p.loadCheckinState(ctx).Done })
	waitFor(t, func() bool { return !p.creditsRefreshing.Load() })

	state := p.loadCheckinState(ctx)
	if state.Last == nil || state.Last.Signed != 2 || state.Last.Total != 2 || state.Day != checkinDay(clock.Now()) {
		t.Fatalf("unexpected state: %+v", state)
	}
	// 循环再跑几个检查周期也不会重复签到。
	time.Sleep(60 * time.Millisecond)
	if up.count(checkinTestClaimPath) != 2 {
		t.Fatalf("each account must be claimed once, got %d claim calls", up.count(checkinTestClaimPath))
	}
	if status := s.status(ctx, p); status["running"] != false || status["enabled"] != true {
		t.Fatalf("unexpected status: %v", status)
	}
	s.stop()
}

func TestCheckinMinutesRoundsUp(t *testing.T) {
	for seconds, want := range map[int64]int{1: 1, 60: 1, 61: 2, 900: 15} {
		if got := checkinMinutes(seconds); got != want {
			t.Fatalf("checkinMinutes(%d) = %d, want %d", seconds, got, want)
		}
	}
	if !(checkinSettings{AutoTime: " 23:59 "}).timeValid() {
		t.Fatal("23:59 should be a valid time")
	}
	for _, invalid := range []string{"24:00", "9:00", "09:60", "abc", ""} {
		if (checkinSettings{AutoTime: invalid}).timeValid() {
			t.Fatalf("%q should be invalid", invalid)
		}
	}
}
