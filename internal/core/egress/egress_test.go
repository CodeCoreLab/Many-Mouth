package egress

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

func testDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func testBox(t *testing.T) *security.SecretBox {
	t.Helper()
	box, err := security.NewSecretBox([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("secret box: %v", err)
	}
	return box
}

func TestManagerProfileBindingsAndPersistence(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	m := NewManager()
	m.Load(ctx, db, testBox(t))

	if _, found, err := m.Resolve("trae", "pool-1"); found || err != nil {
		t.Fatalf("unbound pool should not resolve, found=%v err=%v", found, err)
	}

	p1, err := m.UpsertProfile(ctx, Profile{Name: "住宅 A", Type: TypeHTTP, Host: "127.0.0.1", Port: 8080, Username: "u", Password: "p", Enabled: true})
	if err != nil {
		t.Fatalf("create profile: %v", err)
	}
	if p1.ID == "" || !p1.HasPassword {
		t.Fatalf("unexpected created profile: %+v", p1)
	}
	p2, err := m.UpsertProfile(ctx, Profile{Name: "机房 B", Type: TypeSOCKS5, Host: "10.0.0.1", Port: 1080, Enabled: true})
	if err != nil {
		t.Fatalf("create second profile: %v", err)
	}
	// 名称重复必须拒绝
	if _, err := m.UpsertProfile(ctx, Profile{Name: "住宅 A", Type: TypeHTTP, Host: "1.1.1.1", Port: 80, Enabled: true}); err == nil {
		t.Fatalf("duplicate name should fail")
	}
	// 校验非法参数
	var ve *ValidationError
	if _, err := m.UpsertProfile(ctx, Profile{Name: "bad", Type: TypeHTTP, Host: "http://x", Port: 0, Enabled: true}); !errors.As(err, &ve) {
		t.Fatalf("invalid profile should return ValidationError, got %v", err)
	}

	if _, err := m.SetBindings(ctx, []Binding{
		{Provider: "trae", PoolID: "pool-1", EgressID: p1.ID},
		{Provider: "trae", PoolID: "", EgressID: p2.ID},
		{Provider: "buddy", PoolID: "pool-2", EgressID: p2.ID},
	}); err != nil {
		t.Fatalf("set bindings: %v", err)
	}
	// 池绑定优先于后端默认
	r, found, err := m.Resolve("trae", "pool-1")
	if err != nil || !found || r.ID != p1.ID {
		t.Fatalf("pool binding should win, got %+v found=%v err=%v", r, found, err)
	}
	// 未绑定的池走后端默认
	r, found, err = m.Resolve("trae", "pool-other")
	if err != nil || !found || r.ID != p2.ID {
		t.Fatalf("backend default should apply, got %+v found=%v err=%v", r, found, err)
	}
	// 其他后端未绑定则不生效
	if _, found, err := m.Resolve("xhx", "pool-1"); found || err != nil {
		t.Fatalf("unbound backend should not resolve, found=%v err=%v", found, err)
	}

	// 重新加载：配置与密码可恢复
	m2 := NewManager()
	m2.Load(ctx, db, testBox(t))
	loaded, ok := m2.Profile(p1.ID)
	if !ok || loaded.Password != "p" || loaded.Username != "u" {
		t.Fatalf("reloaded profile mismatch: %+v ok=%v", loaded, ok)
	}
	raw, _, _ := db.GetSetting(ctx, SettingKey)
	if strings.Contains(raw, `"password":"p"`) {
		t.Fatalf("password must not be stored in plaintext: %s", raw)
	}

	// 停用后命中绑定要报错，不能静默回退到直连
	p2.Enabled = false
	if _, err := m.UpsertProfile(ctx, p2); err != nil {
		t.Fatalf("disable profile: %v", err)
	}
	if _, found, err := m.Resolve("trae", "pool-other"); !found || err == nil {
		t.Fatalf("disabled profile should fail the bound request, found=%v err=%v", found, err)
	}

	// 删除出口会一并清理绑定
	if err := m.DeleteProfile(ctx, p1.ID); err != nil {
		t.Fatalf("delete profile: %v", err)
	}
	for _, b := range m.Bindings() {
		if b.EgressID == p1.ID {
			t.Fatalf("binding to deleted profile remains: %+v", b)
		}
	}
	if err := m.DeleteProfile(ctx, "missing"); err == nil {
		t.Fatalf("deleting missing profile should fail")
	}
}

func TestResolvePseudoPools(t *testing.T) {
	ctx := context.Background()
	m := NewManager()
	m.Load(ctx, testDB(t), testBox(t))

	all, err := m.UpsertProfile(ctx, Profile{Name: "all-egress", Type: TypeHTTP, Host: "127.0.0.1", Port: 8081, Enabled: true})
	if err != nil {
		t.Fatalf("upsert all: %v", err)
	}
	none, err := m.UpsertProfile(ctx, Profile{Name: "none-egress", Type: TypeHTTP, Host: "127.0.0.1", Port: 8082, Enabled: true})
	if err != nil {
		t.Fatalf("upsert none: %v", err)
	}
	if _, err := m.SetBindings(ctx, []Binding{
		{Provider: "trae", PoolID: PoolAll, EgressID: all.ID},
		{Provider: "trae", PoolID: PoolNone, EgressID: none.ID},
	}); err != nil {
		t.Fatalf("set bindings: %v", err)
	}
	// 具体包绑定的池走「全部账号」出口
	r, found, err := m.Resolve("trae", "pool-1")
	if err != nil || !found || r.ID != all.ID {
		t.Fatalf("named pool should use all binding, got %+v found=%v err=%v", r, found, err)
	}
	// 未分组账号（pool_id 为空）走「未分组」出口
	r, found, err = m.Resolve("trae", "")
	if err != nil || !found || r.ID != none.ID {
		t.Fatalf("ungrouped should use none binding, got %+v found=%v err=%v", r, found, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestRouterRoutesByAccountPool(t *testing.T) {
	ctx := context.Background()
	m := NewManager()
	m.Load(ctx, testDB(t), testBox(t))

	proxyHits := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits++
		_, _ = io.WriteString(w, "via-proxy")
	}))
	defer proxy.Close()
	host, port := splitHostPort(t, proxy.URL)

	profile, err := m.UpsertProfile(ctx, Profile{Name: "proxy", Type: TypeHTTP, Host: host, Port: port, Enabled: true})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if _, err := m.SetBindings(ctx, []Binding{{Provider: "trae", PoolID: "pool-1", EgressID: profile.ID}}); err != nil {
		t.Fatalf("bindings: %v", err)
	}
	old := defaultManager
	defaultManager = m
	t.Cleanup(func() { defaultManager = old })

	direct := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader("direct")),
			Header:     make(http.Header),
			Request:    req,
		}, nil
	})
	client := &http.Client{Transport: WrapTransport(direct, "trae", func(accountID string) string {
		if accountID == "acc-1" {
			return "pool-1"
		}
		return "pool-2"
	})}

	do := func(ctx context.Context) string {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://upstream.invalid/chat", nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}

	if got := do(WithAccount(ctx, "trae", "acc-1")); got != "via-proxy" {
		t.Fatalf("pool-bound account should use proxy, got %q", got)
	}
	if proxyHits == 0 {
		t.Fatalf("proxy was not hit")
	}
	if got := do(WithAccount(ctx, "trae", "acc-2")); got != "direct" {
		t.Fatalf("unbound account should use base transport, got %q", got)
	}
	if got := do(WithAccount(ctx, "buddy", "acc-1")); got != "direct" {
		t.Fatalf("other provider should use base transport, got %q", got)
	}
}

func TestRouterDoesNotFallbackWhenEgressUnavailable(t *testing.T) {
	ctx := context.Background()
	m := NewManager()
	m.Load(ctx, testDB(t), testBox(t))

	// 拿一个已关闭的本地端口当不可达代理
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	host, port := splitHostPort(t, server.URL)
	server.Close()

	profile, err := m.UpsertProfile(ctx, Profile{Name: "dead-proxy", Type: TypeHTTP, Host: host, Port: port, Enabled: true})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if _, err := m.SetBindings(ctx, []Binding{{Provider: "trae", PoolID: "pool-1", EgressID: profile.ID}}); err != nil {
		t.Fatalf("bindings: %v", err)
	}
	old := defaultManager
	defaultManager = m
	t.Cleanup(func() { defaultManager = old })

	baseHits := 0
	direct := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		baseHits++
		return &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader("direct")),
			Header:     make(http.Header),
			Request:    req,
		}, nil
	})
	client := &http.Client{Transport: WrapTransport(direct, "trae", func(accountID string) string { return "pool-1" })}
	req, _ := http.NewRequestWithContext(WithAccount(ctx, "trae", "acc-1"), http.MethodGet, "http://upstream.invalid/chat", nil)
	resp, err := client.Do(req)
	if err == nil {
		if resp != nil {
			_ = resp.Body.Close()
		}
		t.Fatalf("expected egress error, got success")
	}
	if !IsUnavailable(err) {
		t.Fatalf("expected ErrUnavailable, got %v", err)
	}
	if baseHits != 0 {
		t.Fatalf("must not fall back to base transport, baseHits=%d", baseHits)
	}

	// 停用出口同样直接报错，不回落直连
	profile.Enabled = false
	if _, err := m.UpsertProfile(ctx, profile); err != nil {
		t.Fatalf("disable: %v", err)
	}
	req2, _ := http.NewRequestWithContext(WithAccount(ctx, "trae", "acc-1"), http.MethodGet, "http://upstream.invalid/chat", nil)
	if _, err := client.Do(req2); !IsUnavailable(err) {
		t.Fatalf("disabled egress should return ErrUnavailable, got %v", err)
	}
	if baseHits != 0 {
		t.Fatalf("disabled egress must not fall back to base transport, baseHits=%d", baseHits)
	}
}

func TestConsecutiveEgressFailuresAutoDisablePool(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	if _, err := db.Write().ExecContext(ctx,
		"INSERT INTO account_pools(id, name, note, sort_order, created_at, updated_at, provider) VALUES('pool-1','p1','',0,1,1,'trae')"); err != nil {
		t.Fatalf("insert pool: %v", err)
	}
	m := NewManager()
	m.Load(ctx, db, testBox(t))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	host, port := splitHostPort(t, server.URL)
	server.Close()

	profile, err := m.UpsertProfile(ctx, Profile{Name: "dead-proxy", Type: TypeHTTP, Host: host, Port: port, Enabled: true})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if _, err := m.SetBindings(ctx, []Binding{{Provider: "trae", PoolID: "pool-1", EgressID: profile.ID}}); err != nil {
		t.Fatalf("bindings: %v", err)
	}
	old := defaultManager
	defaultManager = m
	t.Cleanup(func() { defaultManager = old })

	direct := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("direct")), Header: make(http.Header), Request: req}, nil
	})
	client := &http.Client{Transport: WrapTransport(direct, "trae", func(accountID string) string { return "pool-1" })}

	disabledInDB := func() int {
		var disabled int
		if err := db.Read().QueryRowContext(ctx, "SELECT disabled FROM account_pools WHERE id = 'pool-1'").Scan(&disabled); err != nil {
			t.Fatalf("query disabled: %v", err)
		}
		return disabled
	}

	for i := 1; i <= PoolFailureThreshold; i++ {
		req, _ := http.NewRequestWithContext(WithAccount(ctx, "trae", "acc-1"), http.MethodGet, "http://upstream.invalid/chat", nil)
		resp, err := client.Do(req)
		if err == nil {
			if resp != nil {
				_ = resp.Body.Close()
			}
			t.Fatalf("attempt %d: expected egress error", i)
		}
		if !IsUnavailable(err) {
			t.Fatalf("attempt %d: expected ErrUnavailable, got %v", i, err)
		}
		want := 0
		if i >= PoolFailureThreshold {
			want = 1
		}
		if got := disabledInDB(); got != want {
			t.Fatalf("attempt %d: pool disabled = %d, want %d", i, got, want)
		}
	}
	if pools := DisabledPools(ctx, db); !pools["pool-1"] {
		t.Fatalf("DisabledPools should include pool-1, got %v", pools)
	}

	// 手动重新启用后，失败计数清零
	ResetPoolFailures("trae", "pool-1")
	if _, err := db.Write().ExecContext(ctx, "UPDATE account_pools SET disabled = 0 WHERE id = 'pool-1'"); err != nil {
		t.Fatalf("re-enable: %v", err)
	}
	m.recordPoolFailure("trae", "pool-1", profile.Name)
	if got := disabledInDB(); got != 0 {
		t.Fatalf("pool should stay enabled after reset and 1 failure, got %d", got)
	}
}

func splitHostPort(t *testing.T, rawURL string) (string, int) {
	t.Helper()
	withoutScheme := strings.TrimPrefix(strings.TrimPrefix(rawURL, "http://"), "https://")
	parts := strings.Split(withoutScheme, ":")
	if len(parts) != 2 {
		t.Fatalf("unexpected url %q", rawURL)
	}
	port := 0
	for _, ch := range parts[1] {
		if ch < '0' || ch > '9' {
			t.Fatalf("unexpected port in %q", rawURL)
		}
		port = port*10 + int(ch-'0')
	}
	return parts[0], port
}
