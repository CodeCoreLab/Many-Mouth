package buddy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

const (
	fakeAccessToken  = "AT-fake-access"
	fakeRefreshToken = "RT-fake-refresh"
)

type recordedRequest struct {
	Method string
	Path   string
	Query  string
	Header http.Header
}

// newFakeUpstream 起一个只记录请求、不连真实上游的假上游。
func newFakeUpstream(t *testing.T) (*httptest.Server, func() []recordedRequest) {
	t.Helper()
	var mu sync.Mutex
	var requests []recordedRequest
	tokenCalls := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, recordedRequest{
			Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Header: r.Header.Clone(),
		})
		if r.URL.Path == "/v2/plugin/auth/token" {
			tokenCalls++
		}
		call := tokenCalls
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v2/plugin/auth/state":
			fmt.Fprint(w, `{"data":{"state":"st-1","authUrl":"https://www.workbuddy.cn/oneid/login?state=st-1"}}`)
		case "/v2/plugin/auth/token":
			if call == 1 {
				// 首次轮询：上游返回“继续等待”业务码。
				fmt.Fprint(w, `{"code":11217,"msg":"pending"}`)
				return
			}
			fmt.Fprint(w, `{"data":{"accessToken":"`+fakeAccessToken+`","refreshToken":"`+fakeRefreshToken+
				`","tokenType":"bearerToken","expiresIn":3600,"refreshExpiresIn":86400,"domain":"www.workbuddy.cn"}}`)
		case "/v2/plugin/login/account":
			fmt.Fprint(w, `{"data":{"uid":"u-1","uin":"123","nickname":"tester","type":"personal"}}`)
		case "/v2/plugin/auth/logout":
			fmt.Fprint(w, `{"data":{}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"code":404,"msg":"not found"}`)
		}
	}))
	t.Cleanup(srv.Close)

	return srv, func() []recordedRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedRequest(nil), requests...)
	}
}

func findRequest(t *testing.T, requests []recordedRequest, path string) recordedRequest {
	t.Helper()
	for i := len(requests) - 1; i >= 0; i-- {
		if requests[i].Path == path {
			return requests[i]
		}
	}
	t.Fatalf("no request recorded for %s", path)
	return recordedRequest{}
}

func countRequests(requests []recordedRequest, path string) int {
	n := 0
	for _, req := range requests {
		if req.Path == path {
			n++
		}
	}
	return n
}

// assertAnonymous 断言请求不带鉴权与身份头。
func assertAnonymous(t *testing.T, req recordedRequest) {
	t.Helper()
	if got := req.Header.Get("Authorization"); got != "" {
		t.Fatalf("%s must not carry Authorization, got %q", req.Path, got)
	}
	for _, header := range []string{"X-User-Id", "X-Enterprise-Id", "X-Tenant-Id", "X-Department-Info"} {
		if got := req.Header.Get(header); got != "" {
			t.Fatalf("%s must not carry %s, got %q", req.Path, header, got)
		}
	}
}

func newAuthTestProvider(t *testing.T, endpoint string) (*Provider, *store.DB, adminapi.Deps) {
	t.Helper()
	t.Setenv("BUDDY_BASE_URL", "")
	t.Setenv("BUDDY_API_KEY", "")
	t.Setenv("BUDDY_MODELS", "")
	t.Setenv("BUDDY_MODEL_PREFIX", "")
	t.Setenv("BUDDY_ENDPOINT", endpoint)
	// 关闭后台轮询，测试内手工推进，避免竞态。
	t.Setenv("BUDDY_LOGIN_POLL_INTERVAL", "3600")
	// 关闭积分后台刷新，避免启动时的补刷请求干扰对上游请求的断言。
	t.Setenv("BUDDY_CREDITS_REFRESH", "0")
	// 关闭自动签到的后台循环：调度类测试自己拨动时钟，后台循环可能抢先发起同一轮而与测试相撞。
	t.Setenv("BUDDY_CHECKIN", "0")

	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	p := New(&config.Config{MasterKey: key}, db).(*Provider)
	if p.auth == nil || !p.auth.Available() {
		t.Fatal("auth service unavailable")
	}
	return p, db, adminapi.Deps{DB: db}
}

func doAdmin(t *testing.T, h http.Handler, method, target string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec.Code, rec.Body.String()
}

// TestAuthLoginFlow 覆盖建态 → 轮询（继续等待）→ 落盘 的完整链路，
// 并逐条断言请求路径、请求头与“不带 Authorization / 身份头”。
func TestAuthLoginFlow(t *testing.T) {
	srv, recorded := newFakeUpstream(t)
	p, db, deps := newAuthTestProvider(t, srv.URL)
	h := p.AdminHandler(deps)
	ctx := context.Background()

	// 1. 建态
	status, body := doAdmin(t, h, http.MethodPost, "/auth/login/start")
	if status != http.StatusOK {
		t.Fatalf("login/start status=%d body=%s", status, body)
	}
	var started struct {
		State    string `json:"state"`
		AuthURL  string `json:"auth_url"`
		Endpoint string `json:"endpoint"`
		Status   string `json:"status"`
	}
	if err := json.Unmarshal([]byte(body), &started); err != nil {
		t.Fatalf("decode login/start: %v", err)
	}
	if started.State != "st-1" || started.AuthURL == "" || started.Status != "pending" {
		t.Fatalf("unexpected login/start payload: %+v", started)
	}
	if started.Endpoint != srv.URL {
		t.Fatalf("unexpected endpoint: %q", started.Endpoint)
	}

	stateReq := findRequest(t, recorded(), "/v2/plugin/auth/state")
	if stateReq.Method != http.MethodPost {
		t.Fatalf("auth/state method=%s", stateReq.Method)
	}
	if q := stateReq.Query; q != "platform=workbuddy" {
		t.Fatalf("auth/state query=%q", q)
	}
	assertAnonymous(t, stateReq)
	if got, want := stateReq.Header.Get("X-Domain"), mustHost(t, srv.URL); got != want {
		t.Fatalf("auth/state X-Domain=%q want %q", got, want)
	}

	// 2. 首次轮询：上游返回继续等待，会话保持 pending，不落盘
	sess, err := p.auth.PollOnce(ctx, "st-1")
	if err != nil {
		t.Fatalf("first poll: %v", err)
	}
	if sess == nil || sess.Status != "pending" {
		t.Fatalf("first poll should stay pending, got %+v", sess)
	}
	tokenReq := findRequest(t, recorded(), "/v2/plugin/auth/token")
	if tokenReq.Method != http.MethodGet {
		t.Fatalf("auth/token method=%s", tokenReq.Method)
	}
	if !strings.Contains(tokenReq.Query, "state=st-1") {
		t.Fatalf("auth/token query=%q", tokenReq.Query)
	}
	assertAnonymous(t, tokenReq)

	// 3. 第二次轮询：拿到令牌并落盘
	sess, err = p.auth.PollOnce(ctx, "st-1")
	if err != nil {
		t.Fatalf("second poll: %v", err)
	}
	if sess == nil || sess.Status != "completed" || sess.AccountID != "u-1" {
		t.Fatalf("second poll should complete, got %+v", sess)
	}
	accountReq := findRequest(t, recorded(), "/v2/plugin/login/account")
	if got, want := accountReq.Header.Get("Authorization"), "Bearer "+fakeAccessToken; got != want {
		t.Fatalf("login/account Authorization=%q want %q", got, want)
	}
	if got := accountReq.Header.Get("X-User-Id"); got != "" {
		t.Fatalf("login/account must not carry X-User-Id, got %q", got)
	}

	// 4. 令牌必须加密落库
	var secretEnc string
	if err := db.Read().QueryRowContext(ctx,
		"SELECT secret_enc FROM account_credentials WHERE provider = 'buddy' AND account_id = 'u-1' AND kind = 'access_token'",
	).Scan(&secretEnc); err != nil {
		t.Fatalf("read credential: %v", err)
	}
	if secretEnc == "" || secretEnc == fakeAccessToken || !strings.HasPrefix(secretEnc, "v1.") {
		t.Fatalf("access token must be stored encrypted, got %q", secretEnc)
	}

	// 5. 轮询接口只读，不产生新的上游请求
	before := len(recorded())
	status, body = doAdmin(t, h, http.MethodGet, "/auth/login/poll?state=st-1")
	if status != http.StatusOK || !strings.Contains(body, `"status":"completed"`) {
		t.Fatalf("login/poll status=%d body=%s", status, body)
	}
	if after := len(recorded()); after != before {
		t.Fatalf("login/poll must not call upstream: %d -> %d", before, after)
	}

	// 6. 本步骤不实现刷新：不得出现换票请求
	if n := countRequests(recorded(), "/v2/plugin/auth/token/refresh"); n != 0 {
		t.Fatalf("refresh path must not be called in step 1, got %d", n)
	}
}

// TestAuthLoginStateFailure 上游建态失败时不得落库、不得产生轮询。
func TestAuthLoginStateFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"code":401,"msg":"unauthorized"}`)
	}))
	defer srv.Close()

	p, _, deps := newAuthTestProvider(t, srv.URL)
	status, body := doAdmin(t, p.AdminHandler(deps), http.MethodPost, "/auth/login/start")
	if status != http.StatusBadGateway {
		t.Fatalf("login/start status=%d body=%s", status, body)
	}
}

func mustHost(t *testing.T, raw string) string {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return parsed.Host
}
