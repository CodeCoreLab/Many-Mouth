package buddy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
)

const refreshPath = "/v2/plugin/auth/token/refresh"

// refreshFake 是只服务换票路径的假上游：记录请求并按配置返回响应，绝不连真实上游。
type refreshFake struct {
	mu         sync.Mutex
	requests   []recordedRequest
	status     int
	body       string
	retryAfter string
	gate       chan struct{}
}

func newRefreshFake(t *testing.T) (*httptest.Server, *refreshFake) {
	t.Helper()
	f := &refreshFake{
		status: http.StatusOK,
		body:   `{"data":{"accessToken":"AT-new","refreshToken":"RT-new","expiresIn":3600,"refreshExpiresIn":86400,"domain":"www.workbuddy.cn"}}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, recordedRequest{
			Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Header: r.Header.Clone(),
		})
		status, body, retryAfter, gate := f.status, f.body, f.retryAfter, f.gate
		f.mu.Unlock()
		if gate != nil {
			<-gate
		}
		w.Header().Set("Content-Type", "application/json")
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		switch r.URL.Path {
		case refreshPath:
			w.WriteHeader(status)
			fmt.Fprint(w, body)
		case "/v2/plugin/accounts":
			fmt.Fprint(w, `{"code":0,"msg":"OK","data":{"accounts":[{"uid":"u-1"}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"code":404,"msg":"not found"}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, f
}

func (f *refreshFake) respond(status int, body, retryAfter string) {
	f.mu.Lock()
	f.status, f.body, f.retryAfter = status, body, retryAfter
	f.mu.Unlock()
}

func (f *refreshFake) setGate(gate chan struct{}) {
	f.mu.Lock()
	f.gate = gate
	f.mu.Unlock()
}

func (f *refreshFake) refreshRequests() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recordedRequest
	for _, req := range f.requests {
		if req.Path == refreshPath {
			out = append(out, req)
		}
	}
	return out
}

// seedAccount 直接落一个临期账号（令牌加密入库），供换票测试使用。
func seedAccount(t *testing.T, p *Provider, id, endpoint string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().Unix()
	if err := p.accounts.Upsert(ctx, account.Record{
		ID: id, UID: id, Label: "tester", Nickname: "tester",
		Domain: "www.workbuddy.cn", AccountType: "personal",
		DepartmentFullName: "Engineering", IDSource: "uid", AuthMethod: "password", Endpoint: endpoint,
		Status: account.StatusActive, ModelRequestsEnabled: true,
		TokenExpiresAt: now + 3600, RefreshExpiresAt: now + 86400,
		IssuedAt: now, LastLoginAt: now,
	}); err != nil {
		t.Fatalf("upsert account: %v", err)
	}
	if err := p.accounts.SaveTokens(ctx, id, account.Tokens{
		AccessToken: fakeAccessToken, RefreshToken: fakeRefreshToken,
		AccessExpiresAt: now + 3600, RefreshExpiresAt: now + 86400,
	}); err != nil {
		t.Fatalf("save tokens: %v", err)
	}
}

func newRefreshProvider(t *testing.T, endpoint string) *Provider {
	t.Helper()
	p, _, _ := newAuthTestProvider(t, endpoint)
	if p.refresher == nil || !p.refresher.Available() {
		t.Fatal("refresher unavailable")
	}
	return p
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}

// TestRefreshRequestShapeAndPersistence 断言 WorkBuddy 换票只发一次，带旧会话 Authorization 与身份头、
// 不发 X-No-* / X-IDE-Version / trace 头，专用头齐全，成功后立刻加密落盘；紧接着的第二次调用被尝试冷却拦住。
func TestRefreshRequestShapeAndPersistence(t *testing.T) {
	srv, fake := newRefreshFake(t)
	p := newRefreshProvider(t, srv.URL)
	ctx := context.Background()
	seedAccount(t, p, "u-1", srv.URL)

	res, err := p.refresher.Refresh(ctx, "u-1", false)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if !res.OK || res.Skipped || res.Message != "refreshed" {
		t.Fatalf("unexpected refresh result: %+v", res)
	}

	reqs := fake.refreshRequests()
	if len(reqs) != 1 {
		t.Fatalf("refresh must be sent exactly once, got %d", len(reqs))
	}
	req := reqs[0]
	if req.Method != http.MethodPost {
		t.Fatalf("refresh method=%s", req.Method)
	}
	// WorkBuddy 刷新走双令牌：带旧 access 的 Authorization 与身份头，不发 X-No-* / X-IDE-Version / trace 头。
	if got := req.Header.Get("Authorization"); got != "Bearer "+fakeAccessToken {
		t.Fatalf("refresh Authorization=%q, want old access bearer", got)
	}
	if got := req.Header.Get("X-User-Id"); got != "u-1" {
		t.Fatalf("refresh X-User-Id=%q", got)
	}
	if got := req.Header.Get("X-Department-Info"); got != "Engineering" {
		t.Fatalf("refresh X-Department-Info=%q", got)
	}
	for _, header := range []string{"X-No-Authorization", "X-No-User-Id", "X-No-Enterprise-Id", "X-No-Tenant-Id", "X-No-Department-Info"} {
		if got := req.Header.Get(header); got != "" {
			t.Fatalf("WorkBuddy refresh must not carry %s, got %q", header, got)
		}
	}
	for _, header := range []string{"X-IDE-Version", "traceparent", "b3", "X-B3-TraceId", "X-Trace-ID"} {
		if got := req.Header.Get(header); got != "" {
			t.Fatalf("WorkBuddy refresh must not carry %s, got %q", header, got)
		}
	}
	if got := req.Header.Get("X-Product"); got != account.DefaultProduct {
		t.Fatalf("refresh X-Product=%q", got)
	}
	if got := req.Header.Get("X-Request-ID"); got == "" {
		t.Fatal("refresh X-Request-ID missing")
	}
	if req.Header.Get("X-Client-Version") == "" || req.Header.Get("X-Client-Platform") == "" || req.Header.Get("X-Client-Product") == "" {
		t.Fatalf("refresh client headers missing: %v", req.Header)
	}
	if got := req.Header.Get("X-Refresh-Token"); got != fakeRefreshToken {
		t.Fatalf("refresh X-Refresh-Token=%q", got)
	}
	if got := req.Header.Get("X-Auth-Refresh-Source"); got != "plugin" {
		t.Fatalf("refresh X-Auth-Refresh-Source=%q", got)
	}
	if got := req.Header.Get("X-Domain"); got != "www.workbuddy.cn" {
		t.Fatalf("refresh X-Domain=%q", got)
	}

	tokens, err := p.accounts.LoadTokens(ctx, "u-1")
	if err != nil {
		t.Fatalf("load tokens: %v", err)
	}
	if tokens.AccessToken != "AT-new" || tokens.RefreshToken != "RT-new" {
		t.Fatalf("tokens were not persisted: %+v", tokens)
	}
	rec, err := p.accounts.Get(ctx, "u-1")
	if err != nil || rec == nil {
		t.Fatalf("get account: %v", err)
	}
	if rec.Status != account.StatusActive || rec.LastRefreshedAt == 0 || rec.LastError != "" {
		t.Fatalf("unexpected account state: %+v", rec)
	}

	var secretEnc string
	if err := p.db.Read().QueryRowContext(ctx,
		"SELECT secret_enc FROM account_credentials WHERE provider='buddy' AND account_id='u-1' AND kind='access_token'",
	).Scan(&secretEnc); err != nil {
		t.Fatalf("read credential: %v", err)
	}
	if secretEnc == "AT-new" || !strings.HasPrefix(secretEnc, "v1.") {
		t.Fatalf("refreshed access token must be stored encrypted, got %q", secretEnc)
	}

	// 尝试冷却：紧接着再刷一次必须被跳过，且不再产生上游请求。
	again, err := p.refresher.Refresh(ctx, "u-1", false)
	if err != nil {
		t.Fatalf("second refresh: %v", err)
	}
	if !again.OK || !again.Skipped || again.Message != "waiting to retry" {
		t.Fatalf("second refresh must be skipped by cooldown, got %+v", again)
	}
	if n := len(fake.refreshRequests()); n != 1 {
		t.Fatalf("cooldown must prevent a second upstream call, got %d", n)
	}
}

// TestRefreshCodeBuddyStaysAnonymous 断言 CodeBuddy 平台保持匿名刷新：不带 Authorization 与身份头，
// 但保留 X-No-* 开关与刷新专用头。
func TestRefreshCodeBuddyStaysAnonymous(t *testing.T) {
	t.Setenv("BUDDY_PLATFORM", "ide")
	srv, fake := newRefreshFake(t)
	p := newRefreshProvider(t, srv.URL)
	ctx := context.Background()
	seedAccount(t, p, "u-1", srv.URL)

	res, err := p.refresher.Refresh(ctx, "u-1", false)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if !res.OK || res.Skipped || res.Message != "refreshed" {
		t.Fatalf("unexpected refresh result: %+v", res)
	}
	reqs := fake.refreshRequests()
	if len(reqs) != 1 {
		t.Fatalf("refresh must be sent exactly once, got %d", len(reqs))
	}
	req := reqs[0]
	assertAnonymous(t, req)
	for _, header := range []string{"X-No-Authorization", "X-No-User-Id", "X-No-Enterprise-Id", "X-No-Tenant-Id", "X-No-Department-Info"} {
		if got := req.Header.Get(header); got != "true" {
			t.Fatalf("CodeBuddy refresh %s=%q, want true", header, got)
		}
	}
	if got := req.Header.Get("X-Refresh-Token"); got != fakeRefreshToken {
		t.Fatalf("refresh X-Refresh-Token=%q", got)
	}
	if got := req.Header.Get("X-Auth-Refresh-Source"); got != "plugin" {
		t.Fatalf("refresh X-Auth-Refresh-Source=%q", got)
	}
	if got := req.Header.Get("X-Domain"); got != "www.workbuddy.cn" {
		t.Fatalf("refresh X-Domain=%q", got)
	}
}

// TestRefreshSingleFlight 断言并发换票只在首个请求上真正执行（单飞），
// 避免撞一次性 refresh token 导致整条 RT 链作废。
func TestRefreshSingleFlight(t *testing.T) {
	srv, fake := newRefreshFake(t)
	gate := make(chan struct{})
	fake.setGate(gate)
	p := newRefreshProvider(t, srv.URL)
	seedAccount(t, p, "u-1", srv.URL)

	const callers = 8
	results := make(chan account.RefreshResult, callers)
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := p.refresher.Refresh(context.Background(), "u-1", false)
			results <- res
			errs <- err
		}()
	}
	waitFor(t, func() bool { return len(fake.refreshRequests()) >= 1 })
	time.Sleep(300 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(results)
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent refresh error: %v", err)
		}
	}
	executed, joined := 0, 0
	for res := range results {
		if !res.OK {
			t.Fatalf("unexpected concurrent result: %+v", res)
		}
		if res.Joined {
			joined++
			continue
		}
		if !res.Skipped {
			executed++
		}
	}
	if n := len(fake.refreshRequests()); n != 1 {
		t.Fatalf("single-flight must send exactly one upstream refresh, got %d", n)
	}
	if executed != 1 {
		t.Fatalf("exactly one caller may execute the refresh, got %d (joined=%d)", executed, joined)
	}
}

// TestRefreshFailureClassification 断言各错误形态落到对应状态，且都只发一次、不重试。
func TestRefreshFailureClassification(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		retryAfter string
		wantKind   account.FailureKind
		wantStatus string
		wantCool   bool
	}{
		{
			name:       "revoked_by_business_code",
			status:     http.StatusUnauthorized,
			body:       `{"code":12153,"msg":"invalid_grant: refresh token revoked"}`,
			wantKind:   account.FailureRevoked,
			wantStatus: account.StatusRelogin,
		},
		{
			name:       "revoked_by_text",
			status:     http.StatusUnauthorized,
			body:       `{"code":0,"msg":"invalid_grant"}`,
			wantKind:   account.FailureRevoked,
			wantStatus: account.StatusRelogin,
		},
		{
			name:       "risk_blocked",
			status:     http.StatusForbidden,
			body:       `{"code":11140,"msg":"request illegal"}`,
			wantKind:   account.FailureRisk,
			wantStatus: account.StatusRisk,
		},
		{
			name:       "rate_limited",
			status:     http.StatusTooManyRequests,
			body:       `{"code":0,"msg":"too many requests"}`,
			retryAfter: "120",
			wantKind:   account.FailureRateLimit,
			wantStatus: account.StatusCooldown,
			wantCool:   true,
		},
		{
			name:       "channel_rejected",
			status:     http.StatusBadRequest,
			body:       `{"code":11128,"msg":"channel validation failed"}`,
			wantKind:   account.FailureChannel,
			wantStatus: account.StatusActive,
		},
		{
			name:       "invalid_token_is_not_terminal",
			status:     http.StatusUnauthorized,
			body:       `{"code":0,"msg":"invalid_token"}`,
			wantKind:   account.FailureTransient,
			wantStatus: account.StatusActive,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, fake := newRefreshFake(t)
			fake.respond(tc.status, tc.body, tc.retryAfter)
			p := newRefreshProvider(t, srv.URL)
			ctx := context.Background()
			seedAccount(t, p, "u-1", srv.URL)

			res, err := p.refresher.Refresh(ctx, "u-1", true)
			if err != nil {
				t.Fatalf("refresh: %v", err)
			}
			if res.OK || res.Skipped {
				t.Fatalf("failure must not be reported as ok: %+v", res)
			}
			if res.Kind != tc.wantKind {
				t.Fatalf("kind=%q want %q", res.Kind, tc.wantKind)
			}
			if n := len(fake.refreshRequests()); n != 1 {
				t.Fatalf("failure must not be retried, got %d upstream calls", n)
			}
			rec, err := p.accounts.Get(ctx, "u-1")
			if err != nil || rec == nil {
				t.Fatalf("get account: %v", err)
			}
			if rec.Status != tc.wantStatus {
				t.Fatalf("status=%q want %q (reason=%q)", rec.Status, tc.wantStatus, rec.StatusReason)
			}
			if rec.LastError == "" {
				t.Fatal("failure must be recorded in last_error")
			}
			if tc.wantCool {
				if rec.CooldownUntil <= time.Now().Unix() {
					t.Fatalf("cooldown_until=%d must be in the future", rec.CooldownUntil)
				}
				if res.RetryAfter != 120 {
					t.Fatalf("retry_after=%d want 120", res.RetryAfter)
				}
			} else if rec.CooldownUntil != 0 {
				t.Fatalf("unexpected cooldown_until=%d", rec.CooldownUntil)
			}
		})
	}
}

// TestSaveRefreshedRejectsStaleSnapshot 断言更旧的快照不能覆盖已轮换的凭据。
func TestSaveRefreshedRejectsStaleSnapshot(t *testing.T) {
	srv, _ := newRefreshFake(t)
	p := newRefreshProvider(t, srv.URL)
	ctx := context.Background()
	seedAccount(t, p, "u-1", srv.URL)

	rec, err := p.accounts.Get(ctx, "u-1")
	if err != nil || rec == nil {
		t.Fatalf("get account: %v", err)
	}
	err = p.accounts.SaveRefreshed(ctx, "u-1", account.Tokens{
		AccessToken: "AT-old", RefreshToken: "RT-old",
		AccessExpiresAt: rec.TokenExpiresAt, RefreshExpiresAt: rec.RefreshExpiresAt,
	}, rec.IssuedAt-60)
	if !errors.Is(err, account.ErrStaleSnapshot) {
		t.Fatalf("want ErrStaleSnapshot, got %v", err)
	}
	tokens, err := p.accounts.LoadTokens(ctx, "u-1")
	if err != nil {
		t.Fatalf("load tokens: %v", err)
	}
	if tokens.AccessToken != fakeAccessToken || tokens.RefreshToken != fakeRefreshToken {
		t.Fatalf("stale snapshot must not overwrite credentials: %+v", tokens)
	}
}

// TestRefreshMergesAccountProfile 断言刷新成功后重拉账号列表并合并资料（昵称、企业、部门、身份来源、认证方式）。
func TestRefreshMergesAccountProfile(t *testing.T) {
	var mu sync.Mutex
	accountsStatus := http.StatusOK
	accountsBody := `{"code":0,"msg":"OK","data":{"accounts":[{"uid":"u-1","nickname":"NewName","type":"enterprise",` +
		`"enterpriseId":"ent-new","departmentFullName":"Platform","idSource":"sso","authMethod":"sso"}]}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case refreshPath:
			fmt.Fprint(w, `{"data":{"accessToken":"AT-new","refreshToken":"RT-new","expiresIn":3600,"refreshExpiresIn":86400}}`)
		case "/v2/plugin/accounts":
			mu.Lock()
			status, body := accountsStatus, accountsBody
			mu.Unlock()
			if status != http.StatusOK {
				w.WriteHeader(status)
			}
			fmt.Fprint(w, body)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"code":404,"msg":"not found"}`)
		}
	}))
	t.Cleanup(srv.Close)
	p := newRefreshProvider(t, srv.URL)
	ctx := context.Background()
	seedAccount(t, p, "u-1", srv.URL)

	res, err := p.refresher.Refresh(ctx, "u-1", false)
	if err != nil || !res.OK || res.Skipped || res.Message != "refreshed" {
		t.Fatalf("refresh: res=%+v err=%v", res, err)
	}
	rec, err := p.accounts.Get(ctx, "u-1")
	if err != nil || rec == nil {
		t.Fatalf("get account: %v", err)
	}
	if rec.Nickname != "NewName" || rec.Label != "NewName" || rec.EnterpriseID != "ent-new" ||
		rec.AccountType != "enterprise" || rec.DepartmentFullName != "Platform" ||
		rec.IDSource != "sso" || rec.AuthMethod != "sso" {
		t.Fatalf("account profile was not merged: %+v", rec)
	}
	if rec.Status != account.StatusActive || rec.LastRefreshedAt == 0 {
		t.Fatalf("refresh must keep the account active and record refresh time: %+v", rec)
	}
	tokens, err := p.accounts.LoadTokens(ctx, "u-1")
	if err != nil || tokens.AccessToken != "AT-new" || tokens.RefreshToken != "RT-new" {
		t.Fatalf("refreshed tokens must still be persisted: %+v (%v)", tokens, err)
	}
}

// TestRefreshKeepsTokensWhenProfileMergeFails 断言刷新后的资料重拉失败不影响刷新成功与令牌保存。
func TestRefreshKeepsTokensWhenProfileMergeFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case refreshPath:
			fmt.Fprint(w, `{"data":{"accessToken":"AT-new","refreshToken":"RT-new","expiresIn":3600,"refreshExpiresIn":86400}}`)
		default:
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"code":500,"msg":"unavailable"}`)
		}
	}))
	t.Cleanup(srv.Close)
	p := newRefreshProvider(t, srv.URL)
	ctx := context.Background()
	seedAccount(t, p, "u-1", srv.URL)

	res, err := p.refresher.Refresh(ctx, "u-1", false)
	if err != nil || !res.OK || res.Skipped || res.Message != "refreshed" {
		t.Fatalf("profile lookup failure must not fail refresh: res=%+v err=%v", res, err)
	}
	tokens, err := p.accounts.LoadTokens(ctx, "u-1")
	if err != nil || tokens.AccessToken != "AT-new" || tokens.RefreshToken != "RT-new" {
		t.Fatalf("refreshed tokens must be saved despite profile failure: %+v (%v)", tokens, err)
	}
	rec, err := p.accounts.Get(ctx, "u-1")
	if err != nil || rec == nil || rec.Status != account.StatusActive || rec.DepartmentFullName != "Engineering" {
		t.Fatalf("existing profile must be kept when merge fails: %+v (%v)", rec, err)
	}
}
