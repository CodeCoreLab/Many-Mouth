package account

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/egress"
)

// fakeOrigin 是一个可切换「故障 / 正常」的假来源，记录命中的路径与请求头。
type fakeOrigin struct {
	srv    *httptest.Server
	mu     sync.Mutex
	hits   int
	fail   atomic.Bool
	status int // 故障时返回的状态，默认 503
	header http.Header
}

func newFakeOrigin(t *testing.T) *fakeOrigin {
	t.Helper()
	o := &fakeOrigin{status: http.StatusServiceUnavailable}
	o.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.mu.Lock()
		o.hits++
		o.header = r.Header.Clone()
		o.mu.Unlock()
		if o.fail.Load() {
			w.WriteHeader(o.status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"accounts":[{"uid":"u-1"}]}}`))
	}))
	t.Cleanup(o.srv.Close)
	return o
}

func (o *fakeOrigin) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.hits
}

func (o *fakeOrigin) seen(header string) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.header.Get(header)
}

// newFailoverClient 构造首选 A、候选依次为 A、B 的客户端，并使用可控时钟。
func newFailoverClient(t *testing.T, origins ...*fakeOrigin) (*Client, func(time.Time)) {
	t.Helper()
	urls := make([]string, 0, len(origins))
	for _, o := range origins {
		urls = append(urls, o.srv.URL)
	}
	c := NewClient(Config{Endpoint: urls[0], Endpoints: urls}, origins[0].srv.Client())
	now := time.Unix(1_800_000_000, 0)
	c.Router().SetClock(func() time.Time { return now })
	return c, func(next time.Time) { now = next }
}

func callAccounts(ctx context.Context, c *Client) int {
	_, status, err := c.Do(ctx, EndpointConsoleAccounts, nil, nil, map[string]string{"Authorization": "Bearer AT-fake"})
	if err != nil {
		return 0
	}
	return status
}

// TestFailoverOrderAndThreshold 覆盖：首选来源故障时切到下一个来源；60 秒内 3 次故障后熔断 15 秒。
func TestFailoverOrderAndThreshold(t *testing.T) {
	a, b := newFakeOrigin(t), newFakeOrigin(t)
	a.fail.Store(true)
	c, setClock := newFailoverClient(t, a, b)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if status := callAccounts(ctx, c); status != http.StatusOK {
			t.Fatalf("call %d must fail over and succeed, got %d", i, status)
		}
	}
	if a.count() != 3 || b.count() != 3 {
		t.Fatalf("each call must try the preferred origin first: a=%d b=%d", a.count(), b.count())
	}
	if !c.Router().IsOpen(a.srv.URL) {
		t.Fatal("three infrastructure failures within the window must open the circuit")
	}
	// 熔断期间直接使用健康来源，不再请求首选来源。
	if status := callAccounts(ctx, c); status != http.StatusOK || a.count() != 3 || b.count() != 4 {
		t.Fatalf("open origin must be skipped: status=%d a=%d b=%d", status, a.count(), b.count())
	}
	// 首选来源恢复后，剩余来源顺序不变。
	a.fail.Store(false)
	setClock(time.Unix(1_800_000_000, 0).Add(16 * time.Second))
	if status := callAccounts(ctx, c); status != http.StatusOK || a.count() != 4 {
		t.Fatalf("half-open probe must go to the preferred origin: status=%d a=%d", status, a.count())
	}
	if c.Router().IsOpen(a.srv.URL) {
		t.Fatal("a successful probe must close the circuit")
	}
}

// TestFailoverNoSwitchOnBusinessError 覆盖：4xx 等业务响应不切换来源，也不计入熔断。
func TestFailoverNoSwitchOnBusinessError(t *testing.T) {
	a, b := newFakeOrigin(t), newFakeOrigin(t)
	a.fail.Store(true)
	a.status = http.StatusNotFound
	c, _ := newFailoverClient(t, a, b)
	ctx := context.Background()

	for i := 0; i < 4; i++ {
		if status := callAccounts(ctx, c); status != http.StatusNotFound {
			t.Fatalf("business error must be returned as is, got %d", status)
		}
	}
	if a.count() != 4 || b.count() != 0 {
		t.Fatalf("4xx must not fail over: a=%d b=%d", a.count(), b.count())
	}
	if c.Router().IsOpen(a.srv.URL) {
		t.Fatal("4xx responses must not count as infrastructure failures")
	}
}

// TestCircuitBreakerHalfOpenSingleProbe 覆盖：熔断结束后只放行一个探测，探测成功后恢复。
func TestCircuitBreakerHalfOpenSingleProbe(t *testing.T) {
	a, b := newFakeOrigin(t), newFakeOrigin(t)
	a.fail.Store(true)
	c, setClock := newFailoverClient(t, a, b)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		callAccounts(ctx, c)
	}
	// 熔断结束后，用一个会卡住的探测占住唯一名额。
	setClock(time.Unix(1_800_000_000, 0).Add(16 * time.Second))
	entered, release := make(chan struct{}, 1), make(chan struct{})
	var unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	a.fail.Store(false)
	old := a.srv.Config.Handler
	a.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		old.ServeHTTP(w, r)
	})
	done := make(chan int, 1)
	go func() { done <- callAccounts(ctx, c) }()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the half-open probe was not sent to the preferred origin")
	}
	// 探测在途时，同一来源不再放行第二个请求。
	if _, ok := c.Router().Claim(a.srv.URL); ok {
		t.Fatal("only one half-open probe is allowed")
	}
	unblock()
	if status := <-done; status != http.StatusOK {
		t.Fatalf("probe request failed: %d", status)
	}
	if c.Router().IsOpen(a.srv.URL) {
		t.Fatal("successful probe must close the circuit")
	}
}

// TestCircuitBreakerFailedProbeBackoff 覆盖：探测失败按 30 / 60 / 120 秒退避，之后维持 120 秒。
func TestCircuitBreakerFailedProbeBackoff(t *testing.T) {
	a, b := newFakeOrigin(t), newFakeOrigin(t)
	a.fail.Store(true)
	c, setClock := newFailoverClient(t, a, b)
	ctx := context.Background()
	start := time.Unix(1_800_000_000, 0)

	for i := 0; i < 3; i++ {
		callAccounts(ctx, c)
	}
	for i, backoff := range []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second, 120 * time.Second} {
		// 每一轮都安排在上一轮的熔断期之后：放行一个探测，探测失败后按退避重新熔断。
		now := start.Add(time.Duration(i+1) * 200 * time.Second)
		setClock(now)
		before := a.count()
		callAccounts(ctx, c)
		if a.count() != before+1 {
			t.Fatalf("round %d must send exactly one probe to the open origin", i)
		}
		if !c.Router().IsOpen(a.srv.URL) {
			t.Fatalf("round %d: a failed probe must re-open the circuit", i)
		}
		setClock(now.Add(backoff - time.Second))
		if !c.Router().IsOpen(a.srv.URL) {
			t.Fatalf("round %d: circuit must stay open for %v", i, backoff)
		}
		setClock(now.Add(backoff + time.Second))
		if c.Router().IsOpen(a.srv.URL) {
			t.Fatalf("round %d: circuit must be half-open after %v", i, backoff)
		}
	}
	// 探测成功后计数清零：两次故障不会再次熔断。
	a.fail.Store(false)
	callAccounts(ctx, c)
	a.fail.Store(true)
	callAccounts(ctx, c)
	callAccounts(ctx, c)
	if c.Router().IsOpen(a.srv.URL) {
		t.Fatal("failure counters must reset after a successful probe")
	}
}

// TestFailoverAllOriginsOpen 覆盖：全部来源都熔断时，仍向首选来源发一次，不反复尝试。
func TestFailoverAllOriginsOpen(t *testing.T) {
	a, b := newFakeOrigin(t), newFakeOrigin(t)
	a.fail.Store(true)
	b.fail.Store(true)
	c, _ := newFailoverClient(t, a, b)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if status := callAccounts(ctx, c); status != http.StatusServiceUnavailable {
			t.Fatalf("all origins failing must return the last status, got %d", status)
		}
	}
	if !c.Router().IsOpen(a.srv.URL) || !c.Router().IsOpen(b.srv.URL) {
		t.Fatal("both origins must be open")
	}
	if status := callAccounts(ctx, c); status != http.StatusServiceUnavailable {
		t.Fatalf("fallback attempt must return its status, got %d", status)
	}
	if a.count() != 4 || b.count() != 3 {
		t.Fatalf("all-open fallback must try only the preferred origin: a=%d b=%d", a.count(), b.count())
	}
}

// TestRefreshNeverFailsOver 覆盖：换票请求不切换来源（一次性凭据不能重放）。
func TestRefreshNeverFailsOver(t *testing.T) {
	a, b := newFakeOrigin(t), newFakeOrigin(t)
	a.fail.Store(true)
	c, _ := newFailoverClient(t, a, b)

	if _, failure := c.Refresh(context.Background(), "RT-fake-refresh", RefreshSession{}); failure == nil {
		t.Fatal("refresh must fail when the preferred origin is down")
	} else if failure.Kind != FailureTransient {
		t.Fatalf("an infrastructure failure on refresh is transient, got %q", failure.Kind)
	}
	if a.count() != 1 || b.count() != 0 {
		t.Fatalf("refresh must be sent exactly once to the preferred origin: a=%d b=%d", a.count(), b.count())
	}
}

// TestUnknownEndpointDoesNotFailOver 覆盖：清单外的路径只向首选来源发一次。
func TestUnknownEndpointDoesNotFailOver(t *testing.T) {
	a, b := newFakeOrigin(t), newFakeOrigin(t)
	a.fail.Store(true)
	c, _ := newFailoverClient(t, a, b)

	_, status, err := c.doURL(context.Background(), http.MethodPost, a.srv.URL+"/billing/pay/create-order", map[string]any{}, nil)
	if err != nil || status != http.StatusServiceUnavailable {
		t.Fatalf("unknown endpoint must return the preferred origin's response: status=%d err=%v", status, err)
	}
	if a.count() != 1 || b.count() != 0 {
		t.Fatalf("unknown endpoint must not fail over: a=%d b=%d", a.count(), b.count())
	}
}

// TestPreferredOutsideCandidateList 覆盖：首选来源不在候选列表里时不跨来源切换。
func TestPreferredOutsideCandidateList(t *testing.T) {
	a, b, other := newFakeOrigin(t), newFakeOrigin(t), newFakeOrigin(t)
	other.fail.Store(true)
	c := NewClient(Config{Endpoint: a.srv.URL, Endpoints: []string{a.srv.URL, b.srv.URL}}, a.srv.Client())

	_, status, err := c.doURL(context.Background(), http.MethodGet, other.srv.URL+"/console/accounts", nil, map[string]string{"Authorization": "Bearer AT-fake"})
	if err != nil || status != http.StatusServiceUnavailable {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if other.count() != 1 || a.count() != 0 || b.count() != 0 {
		t.Fatalf("an origin outside the candidate list must be used alone: other=%d a=%d b=%d", other.count(), a.count(), b.count())
	}
}

// TestTransportErrorFailsOverAndHidesQuery 覆盖：连接失败时切换来源，错误信息里不带查询串。
func TestTransportErrorFailsOverAndHidesQuery(t *testing.T) {
	a, b := newFakeOrigin(t), newFakeOrigin(t)
	a.srv.Close()
	c := NewClient(Config{Endpoint: a.srv.URL, Endpoints: []string{a.srv.URL, b.srv.URL}}, b.srv.Client())

	// 连续三次连接失败后，连不上的来源进入熔断。
	for i := 0; i < 3; i++ {
		_, status, err := c.Do(context.Background(), EndpointLoginToken, map[string][]string{"state": {"st-secret-state"}}, nil, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("connection errors must fail over: status=%d err=%v", status, err)
		}
	}
	if c.PreferredEndpoint() != b.srv.URL {
		t.Fatalf("last healthy origin must be remembered, got %q", c.PreferredEndpoint())
	}
	if !c.Router().IsOpen(a.srv.URL) {
		t.Fatal("connection errors count as infrastructure failures")
	}

	c2 := NewClient(Config{Endpoint: a.srv.URL}, b.srv.Client())
	_, _, err := c2.Do(context.Background(), EndpointLoginToken, map[string][]string{"state": {"st-secret-state"}}, nil, nil)
	if err == nil {
		t.Fatal("a closed origin must fail")
	}
	if strings.Contains(err.Error(), "st-secret-state") {
		t.Fatalf("transport errors must not leak the query string: %v", err)
	}
}

// TestCallerCancelledRequestDoesNotFailOver 覆盖：调用方取消请求不算来源故障，也不切换来源。
func TestCallerCancelledRequestDoesNotFailOver(t *testing.T) {
	a, b := newFakeOrigin(t), newFakeOrigin(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := NewClient(Config{Endpoint: a.srv.URL, Endpoints: []string{a.srv.URL, b.srv.URL}}, a.srv.Client())

	_, _, err := c.Do(ctx, EndpointConsoleAccounts, nil, nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context canceled, got %v", err)
	}
	if a.count() != 0 || b.count() != 0 || c.Router().IsOpen(a.srv.URL) {
		t.Fatalf("a cancelled request must not reach the origins or the circuit: a=%d b=%d", a.count(), b.count())
	}
}

// TestDeviceTokenOnlyToTrustedOrigins 覆盖：设备令牌只发给候选来源；调用方自带的设备令牌头会被替换。
func TestDeviceTokenOnlyToTrustedOrigins(t *testing.T) {
	a, b, other := newFakeOrigin(t), newFakeOrigin(t), newFakeOrigin(t)
	c := NewClient(Config{Endpoint: a.srv.URL, Endpoints: []string{a.srv.URL, b.srv.URL}, DeviceToken: "fake-device-token"}, a.srv.Client())

	if _, status, err := c.Do(context.Background(), EndpointConsoleAccounts, nil, nil, map[string]string{headerDeviceToken: "caller-supplied"}); err != nil || status != http.StatusOK {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if got := a.seen(headerDeviceToken); got != "fake-device-token" {
		t.Fatalf("X-Device-Token=%q, want the configured token", got)
	}
	if _, status, err := c.doURL(context.Background(), http.MethodGet, other.srv.URL+"/console/accounts", nil, nil); err != nil || status != http.StatusOK {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if other.seen(headerDeviceToken) != "" {
		t.Fatal("the device token must not be sent to an origin outside the candidate list")
	}
	// 重定向到清单外的来源后不再携带设备令牌。
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.srv.URL+"/console/accounts", http.StatusFound)
	}))
	t.Cleanup(target.Close)
	if _, status, err := c.doURL(context.Background(), http.MethodGet, target.URL+"/console/accounts", nil, nil); err != nil || status != http.StatusOK {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if other.seen(headerDeviceToken) != "" {
		t.Fatal("the device token must be stripped when a redirect leaves the trusted origins")
	}
}

// TestDeviceTokenIsolatedPerAccount 覆盖 X-Device-Token 按上游账号隔离：不同账号使用不同令牌，
// 同一账号稳定，不再把全局单例令牌注入所有账号。
func TestDeviceTokenIsolatedPerAccount(t *testing.T) {
	var mu sync.Mutex
	tokens := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tokens[r.URL.Query().Get("acct")] = r.Header.Get(headerDeviceToken)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"msg":"OK","data":{}}`))
	}))
	defer srv.Close()
	c := NewClient(Config{Endpoint: srv.URL, DeviceToken: "fake-device-token"}, srv.Client())
	call := func(accountID, tag string) string {
		t.Helper()
		ctx := context.Background()
		if accountID != "" {
			ctx = egress.WithAccount(ctx, "buddy", accountID)
		}
		if _, _, err := c.Do(ctx, EndpointConsoleAccounts, url.Values{"acct": {tag}}, nil, nil); err != nil {
			t.Fatalf("Do %s: %v", accountID, err)
		}
		mu.Lock()
		defer mu.Unlock()
		return tokens[tag]
	}
	tokenA1 := call("acct-a", "a1")
	tokenA2 := call("acct-a", "a2")
	tokenB := call("acct-b", "b1")
	tokenAnon := call("", "anon")
	if tokenA1 == "" || tokenA1 == "fake-device-token" {
		t.Fatalf("account token must not reuse global token: %q", tokenA1)
	}
	if tokenA1 != tokenA2 {
		t.Fatalf("same account token must stay stable: %q / %q", tokenA1, tokenA2)
	}
	if tokenB == "" || tokenB == "fake-device-token" || tokenB == tokenA1 {
		t.Fatalf("different accounts must not share device token: %q / %q", tokenA1, tokenB)
	}
	if tokenAnon != "fake-device-token" {
		t.Fatalf("anonymous login flow keeps configured token, got %q", tokenAnon)
	}
}

// TestDeviceTokenUnavailableMarker 覆盖：没有设备令牌时默认不发送任何设备头；显式配置官方标记后才发送。
func TestDeviceTokenUnavailableMarker(t *testing.T) {
	a := newFakeOrigin(t)
	ctx := context.Background()

	plain := NewClient(Config{Endpoint: a.srv.URL}, a.srv.Client())
	if _, status, err := plain.Do(ctx, EndpointConsoleAccounts, nil, nil, nil); err != nil || status != http.StatusOK {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if a.seen(headerDeviceToken) != "" || a.seen(headerDeviceTokenError) != "" {
		t.Fatal("without a device token nothing must be sent by default")
	}

	marked := NewClient(Config{Endpoint: a.srv.URL, DeviceTokenUnavailable: "TURING_NOT_CONFIGURED"}, a.srv.Client())
	if _, status, err := marked.Do(ctx, EndpointConsoleAccounts, nil, nil, nil); err != nil || status != http.StatusOK {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if got := a.seen(headerDeviceTokenError); got != "TURING_NOT_CONFIGURED" {
		t.Fatalf("X-Device-Token-Error=%q", got)
	}

	bogus := NewClient(Config{Endpoint: a.srv.URL, DeviceTokenUnavailable: "made-up-value"}, a.srv.Client())
	if bogus.Config().DeviceTokenUnavailable != "" {
		t.Fatal("unknown markers must be dropped")
	}
}
