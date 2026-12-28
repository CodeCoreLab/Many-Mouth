package account

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestClassifyFailure(t *testing.T) {
	cases := []struct {
		name   string
		status int
		code   int
		want   FailureKind
		wide   bool
	}{
		// 风控码：带风控码的 403 是风控而不是鉴权失败。
		{"risk_11140", http.StatusForbidden, 11140, FailureRisk, true},
		{"risk_11141", http.StatusBadGateway, 11141, FailureRisk, true},
		{"risk_11142", http.StatusForbidden, 11142, FailureRisk, true},
		{"risk_17271", http.StatusForbidden, 17271, FailureRisk, true},
		{"risk_17276", http.StatusForbidden, 17276, FailureRisk, true},
		{"revoked_12153", http.StatusUnauthorized, 12153, FailureRevoked, true},
		{"channel_11128", http.StatusBadRequest, 11128, FailureChannel, true},
		{"auth_expired_14015", http.StatusUnauthorized, 14015, FailureAuthExpired, true},
		// 额度耗尽。
		{"exhausted_14001", http.StatusTooManyRequests, 14001, FailureQuotaExhausted, true},
		{"exhausted_14002", http.StatusForbidden, 14002, FailureQuotaExhausted, true},
		{"exhausted_14012", http.StatusForbidden, 14012, FailureQuotaExhausted, true},
		{"exhausted_14013", http.StatusForbidden, 14013, FailureQuotaExhausted, true},
		{"exhausted_14014", http.StatusForbidden, 14014, FailureQuotaExhausted, true},
		{"exhausted_14018", http.StatusForbidden, 14018, FailureQuotaExhausted, true},
		{"exhausted_14022", http.StatusForbidden, 14022, FailureQuotaExhausted, true},
		{"exhausted_14023", http.StatusForbidden, 14023, FailureQuotaExhausted, true},
		{"exhausted_14024", http.StatusForbidden, 14024, FailureQuotaExhausted, true},
		{"not_activated_14016", http.StatusForbidden, 14016, FailureQuotaExhausted, true},
		{"not_activated_14017", http.StatusForbidden, 14017, FailureQuotaExhausted, true},
		// 频控。
		{"request_limit_14003", http.StatusTooManyRequests, 14003, FailureRateLimit, true},
		{"request_limit_6005", http.StatusTooManyRequests, 6005, FailureRateLimit, true},
		{"request_limit_6008", http.StatusTooManyRequests, 6008, FailureRateLimit, true},
		{"token_limit_6000", http.StatusTooManyRequests, 6000, FailureRateLimit, true},
		{"token_limit_6004", http.StatusTooManyRequests, 6004, FailureRateLimit, true},
		// 只影响本次请求，不改账号状态。
		{"active_session_10105", http.StatusBadRequest, 10105, FailureQuotaScope, false},
		{"web_search_15001", http.StatusBadRequest, 15001, FailureQuotaScope, false},
		// 业务码不在表里时看 HTTP 状态。
		{"bare_429", http.StatusTooManyRequests, 0, FailureRateLimit, true},
		{"bare_401", http.StatusUnauthorized, 0, FailureAuthExpired, true},
		{"bare_403", http.StatusForbidden, 0, FailureAuthForbidden, true},
		{"server_error_503", http.StatusServiceUnavailable, 0, FailureTransient, true},
		{"business_400", http.StatusBadRequest, 11101, "", false},
		{"business_404", http.StatusNotFound, 0, "", false},
		{"ok", http.StatusOK, 0, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, wide := ClassifyFailure(tc.status, tc.code)
			if kind != tc.want || wide != tc.wide {
				t.Fatalf("ClassifyFailure(%d, %d) = %q, %v; want %q, %v", tc.status, tc.code, kind, wide, tc.want, tc.wide)
			}
			if got := IsRiskCode(tc.code); got != (tc.want == FailureRisk) {
				t.Fatalf("IsRiskCode(%d) = %v", tc.code, got)
			}
		})
	}
}

// TestClassifyRefreshUsesRiskTable 覆盖换票结果按官方错误码表分类。
func TestClassifyRefreshUsesRiskTable(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		retryAfter string
		wantKind   FailureKind
		terminal   bool
		wantRetry  int64
	}{
		{"auth_expired", http.StatusUnauthorized, `{"code":14015,"msg":"auth expired"}`, "", FailureAuthExpired, true, 0},
		{"risk_range", http.StatusForbidden, `{"code":17275,"msg":"risk"}`, "", FailureRisk, true, 0},
		{"not_activated", http.StatusForbidden, `{"code":14016,"msg":"quota not activated"}`, "60", FailureQuotaExhausted, false, 60},
		{"balance_exhausted", http.StatusForbidden, `{"code":14024,"msg":"no balance"}`, "", FailureQuotaExhausted, false, DefaultRetryAfterSeconds},
		{"request_limit", http.StatusTooManyRequests, `{"code":14003,"msg":"slow down"}`, "30", FailureRateLimit, false, 30},
		{"scope_limit_is_not_terminal", http.StatusBadRequest, `{"code":10105,"msg":"too many sessions"}`, "", FailureQuotaScope, false, 0},
		// 不带业务码的 401 仍只认文本信号，不因状态码本身判死。
		{"bare_401_stays_transient", http.StatusUnauthorized, `{"code":0,"msg":"invalid_token"}`, "", FailureTransient, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			failure := classifyRefresh(tc.status, tc.retryAfter, []byte(tc.body))
			if failure == nil || failure.Kind != tc.wantKind || failure.Terminal() != tc.terminal || failure.RetryAfter != tc.wantRetry {
				t.Fatalf("unexpected failure: %+v", failure)
			}
		})
	}
}

// TestRefresherAppliesRiskTable 覆盖续期器按分类落地状态：登录态过期要求重新登录，额度未开通进入冷却。
func TestRefresherAppliesRiskTable(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		wantKind   FailureKind
		wantStatus string
		cooldown   bool
	}{
		{"auth_expired_needs_relogin", http.StatusUnauthorized, `{"code":14015,"msg":"auth expired"}`, FailureAuthExpired, StatusRelogin, false},
		{"not_activated_cools_down", http.StatusForbidden, `{"code":14016,"msg":"quota not activated"}`, FailureQuotaExhausted, StatusCooldown, true},
		{"risk_range_blocks", http.StatusForbidden, `{"code":17271,"msg":"risk"}`, FailureRisk, StatusRisk, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, fake := newFakeUpstream(t)
			fake.set(refreshPath, tc.status, tc.body)
			st := newTestStore(t)
			ctx := context.Background()
			seed(t, st, "u-1", time.Now().Unix()+3600)

			refresher := NewRefresher(st, NewClient(Config{Endpoint: srv.URL}, srv.Client()), DefaultRefreshWindow)
			res, err := refresher.Refresh(ctx, "u-1", true)
			if err != nil || res.OK || res.Kind != tc.wantKind {
				t.Fatalf("unexpected refresh result: %+v err=%v", res, err)
			}
			if n := fake.count(refreshPath); n != 1 {
				t.Fatalf("refresh must be sent exactly once, got %d", n)
			}
			rec, _ := st.Get(ctx, "u-1")
			if rec == nil || rec.Status != tc.wantStatus {
				t.Fatalf("status=%+v, want %q", rec, tc.wantStatus)
			}
			if tc.cooldown && (rec.CooldownUntil <= time.Now().Unix() || rec.CooldownUntil > time.Now().Add(DefaultRetryAfterSeconds*time.Second).Add(time.Minute).Unix()) {
				t.Fatalf("cooldown_until=%d must honour the default retry interval", rec.CooldownUntil)
			}
		})
	}
}

// TestLoginPollingCodes 覆盖登录轮询的业务码：继续等待的码接着轮询，许可类终止码立即结束并给出明确说明。
func TestLoginPollingCodes(t *testing.T) {
	t.Run("pending_code_keeps_polling", func(t *testing.T) {
		srv, fake := newFakeUpstream(t)
		fake.enqueue(tokenPath, fakeResponse{http.StatusUnauthorized, `{"code":11217,"msg":"token not ready"}`})
		st := newTestStore(t)
		svc := newTestService(t, srv, st)

		sess, err := svc.Start(context.Background(), "")
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		waitFor(t, func() bool {
			got, _ := st.Session(context.Background(), sess.State)
			return got != nil && got.Status == SessionDone
		})
		if fake.count(tokenPath) != 2 {
			t.Fatalf("a pending code must be polled again, got %d calls", fake.count(tokenPath))
		}
	})

	fatal := []struct {
		code int
		want string
	}{
		{12005, "code=12005"},
		{11212, "code=11212"},
		{11216, "code=11216"},
	}
	for _, tc := range fatal {
		t.Run(tc.want, func(t *testing.T) {
			srv, fake := newFakeUpstream(t)
			fake.set(tokenPath, http.StatusForbidden, `{"code":`+strconv.Itoa(tc.code)+`,"msg":"license rejected"}`)
			st := newTestStore(t)
			svc := newTestService(t, srv, st)

			sess, err := svc.Start(context.Background(), "")
			if err != nil {
				t.Fatalf("start: %v", err)
			}
			waitFor(t, func() bool {
				got, _ := st.Session(context.Background(), sess.State)
				return got != nil && got.Status != SessionPending
			})
			got, _ := st.Session(context.Background(), sess.State)
			if got.Status != SessionFailed || !strings.Contains(got.Error, tc.want) {
				t.Fatalf("session=%+v, want failed with %q", got, tc.want)
			}
			if fake.count(tokenPath) != 1 {
				t.Fatalf("a licence code must stop polling immediately, got %d calls", fake.count(tokenPath))
			}
		})
	}
}

// TestWrapLoginError 覆盖登录链路错误包装：只包装许可类终止码，其余原样返回。
func TestWrapLoginError(t *testing.T) {
	cause := &UpstreamError{Method: http.MethodGet, Path: "/auth/token", Status: http.StatusForbidden, Code: CodeLicenseSeatLimit}
	wrapped := WrapLoginError(cause)
	var login *LoginError
	if !errors.As(wrapped, &login) || login.Code != CodeLicenseSeatLimit || !errors.Is(wrapped, cause) {
		t.Fatalf("licence errors must be wrapped with their cause: %v", wrapped)
	}
	if transientLoginError(wrapped) {
		t.Fatal("a licence error must end the login polling")
	}
	other := &UpstreamError{Method: http.MethodGet, Path: "/auth/token", Status: http.StatusBadGateway, Code: 500}
	if WrapLoginError(other) != other {
		t.Fatal("other errors must be returned unchanged")
	}
	if IsLoginPendingCode(CodeLicenseSeatLimit) || !IsLoginPendingCode(loginTokenPendingCode) || !IsLoginPendingCode(loginAccountPendingCode) {
		t.Fatal("only 11217 and 12151 are pending codes")
	}
}

// TestRevalidateSessionStates 覆盖登录态复核：账号列表正常返回才算有效；网络与 5xx 无法判断。
func TestRevalidateSessionStates(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   SessionState
	}{
		{"valid", http.StatusOK, `{"code":0,"data":{"accounts":[{"uid":"u-1"}]}}`, SessionValid},
		{"valid_data_array", http.StatusOK, `{"code":0,"data":[{"uid":"u-1"}]}`, SessionValid},
		{"empty_accounts", http.StatusOK, `{"code":0,"data":{"accounts":[]}}`, SessionInvalid},
		{"unauthorized", http.StatusUnauthorized, `{"code":401,"msg":"invalid token"}`, SessionInvalid},
		{"forbidden", http.StatusForbidden, `{"code":403,"msg":"forbidden"}`, SessionInvalid},
		{"business_code", http.StatusOK, `{"code":11140,"msg":"risk"}`, SessionInvalid},
		{"server_error", http.StatusServiceUnavailable, `{"code":503,"msg":"unavailable"}`, SessionUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var header http.Header
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				header = r.Header.Clone()
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)
			c := NewClient(Config{Endpoint: srv.URL}, srv.Client())

			state, _ := c.Revalidate(context.Background(), "AT-fake", "u-1", "ent-1", "www.workbuddy.cn")
			if state != tc.want {
				t.Fatalf("state=%v, want %v", state, tc.want)
			}
			// 复核请求与官方一致：带访问令牌与常规身份头。
			if header.Get("Authorization") != "Bearer AT-fake" || header.Get(headerUserID) != "u-1" ||
				header.Get(headerEnterpriseID) != "ent-1" || header.Get(headerTenantID) != "ent-1" || header.Get(headerDomain) != "www.workbuddy.cn" {
				t.Fatalf("unexpected revalidation headers: %v", header)
			}
		})
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	c := NewClient(Config{Endpoint: closed.URL}, nil)
	if state, err := c.Revalidate(context.Background(), "AT-fake", "", "", ""); state != SessionUnknown || err == nil {
		t.Fatalf("a transport failure is unknown, got %v (%v)", state, err)
	}
	if state, err := c.Revalidate(context.Background(), "  ", "", "", ""); state != SessionInvalid || err == nil {
		t.Fatalf("an empty access token is invalid, got %v (%v)", state, err)
	}
}

func TestRetryAfterSeconds(t *testing.T) {
	if got := RetryAfterSeconds(" 120 "); got != 120 {
		t.Fatalf("Retry-After=120 parsed as %d", got)
	}
	if got := RetryAfterSeconds(""); got != 0 {
		t.Fatalf("missing Retry-After must be 0, got %d", got)
	}
	if got := RetryAfterSeconds("nope"); got != 0 {
		t.Fatalf("invalid Retry-After must be 0, got %d", got)
	}
	if got := RetryAfterSeconds("999999999"); got != MaxRetryAfterSeconds {
		t.Fatalf("Retry-After above the cap must be clamped, got %d", got)
	}
}
