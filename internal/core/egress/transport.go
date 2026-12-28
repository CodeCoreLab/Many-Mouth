package egress

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type routeCtxKey struct{}

type routeInfo struct {
	provider  string
	poolID    string
	accountID string
}

// WithAccount 把上游请求标记为来自指定后端的指定账号；传输层据此按账号所在池选择出口。
func WithAccount(ctx context.Context, providerID, accountID string) context.Context {
	if providerID == "" || accountID == "" {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, routeCtxKey{}, routeInfo{provider: strings.ToLower(providerID), accountID: accountID})
}

// AccountFrom 返回上下文里标记的后端账号 ID；没有标记时返回空串。
func AccountFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	info, ok := ctx.Value(routeCtxKey{}).(routeInfo)
	if !ok {
		return ""
	}
	return info.accountID
}

// WithPool 直接把上游请求标记为指定后端的指定账号池；优先级高于账号解析。
func WithPool(ctx context.Context, providerID, poolID string) context.Context {
	if providerID == "" || poolID == "" {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, routeCtxKey{}, routeInfo{provider: strings.ToLower(providerID), poolID: poolID})
}

// PoolFrom 返回上下文里直接标记的账号池 ID；没有标记时返回空串。
func PoolFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	info, ok := ctx.Value(routeCtxKey{}).(routeInfo)
	if !ok {
		return ""
	}
	return info.poolID
}

// TransportDeriver 是可选接口：基础传输层（如可热更新超时的 DynamicTransport）用它派生出同配置的新 Transport。
// 返回的 Transport 必须可被调用方修改（独立实例）。
type TransportDeriver interface {
	DeriveTransport() *http.Transport
	TransportVersion() uint64
}

// Router 按请求上下文中的账号/池信息选择出口 Transport；未命中时退回基础传输层。
type Router struct {
	base          http.RoundTripper
	providerID    string
	poolOfAccount func(accountID string) string

	mu          sync.Mutex
	cache       map[string]*http.Transport
	lastVersion uint64
}

// NewRouter 创建出口路由器；供需要自己保留传输层类型（如可热更新的 DynamicTransport）的调用方使用。
func NewRouter(base http.RoundTripper, providerID string, poolOfAccount func(accountID string) string) *Router {
	if base == nil {
		if def, ok := http.DefaultTransport.(*http.Transport); ok {
			base = def
		} else {
			base = &http.Transport{Proxy: http.ProxyFromEnvironment}
		}
	}
	return &Router{
		base:          base,
		providerID:    strings.ToLower(strings.TrimSpace(providerID)),
		poolOfAccount: poolOfAccount,
		cache:         map[string]*http.Transport{},
	}
}

// WrapTransport 用出口路由器包装基础传输层；重复包装同一个 Router 时直接返回。
func WrapTransport(base http.RoundTripper, providerID string, poolOfAccount func(accountID string) string) http.RoundTripper {
	if _, ok := base.(*Router); ok {
		return base
	}
	return NewRouter(base, providerID, poolOfAccount)
}

// WrapClient 返回使用出口路由器的 http.Client 副本，不修改传入的 client。
func WrapClient(client *http.Client, providerID string, poolOfAccount func(accountID string) string) *http.Client {
	if client == nil {
		client = &http.Client{}
	}
	copyClient := *client
	copyClient.Transport = WrapTransport(client.Transport, providerID, poolOfAccount)
	return &copyClient
}

// RoundTrip 实现 http.RoundTripper；命中绑定出口后绝不回退到基础传输层。
func (rt *Router) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, ok, err := rt.RoundTripMatched(req)
	if !ok && err == nil {
		return rt.base.RoundTrip(req)
	}
	return resp, err
}

// RoundTripMatched 用命中的出口 Transport 执行请求；未命中返回 ok=false。
// 出口被停用/不存在或经出口访问失败（含代理认证失败）时返回包装为 UnavailableError 的错误，不回落直连。
// 同一账号池连续达到阈值次数的出口报错会自动停用该账号池，任意成功请求会清零计数。
func (rt *Router) RoundTripMatched(req *http.Request) (*http.Response, bool, error) {
	profile, poolID, matched, err := rt.resolve(req.Context())
	if err != nil {
		return nil, true, err
	}
	if !matched {
		return nil, false, nil
	}
	tr, err := rt.transportFor(profile)
	if err != nil {
		return nil, true, &UnavailableError{Profile: profile.Name, Err: err}
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		Default().recordPoolFailure(rt.providerID, poolID, profile.Name)
		return nil, true, &UnavailableError{Profile: profile.Name, Err: err}
	}
	if profile.Type == TypeHTTP && resp != nil && resp.StatusCode == http.StatusProxyAuthRequired {
		_ = resp.Body.Close()
		Default().recordPoolFailure(rt.providerID, poolID, profile.Name)
		return nil, true, &UnavailableError{Profile: profile.Name, Reason: "proxy authentication required"}
	}
	Default().recordPoolSuccess(rt.providerID, poolID)
	return resp, true, nil
}

func (rt *Router) resolve(ctx context.Context) (Profile, string, bool, error) {
	if ctx == nil {
		return Profile{}, "", false, nil
	}
	info, ok := ctx.Value(routeCtxKey{}).(routeInfo)
	if !ok || (info.provider != "" && info.provider != rt.providerID) {
		return Profile{}, "", false, nil
	}
	poolID := info.poolID
	if poolID == "" && info.accountID != "" && rt.poolOfAccount != nil {
		poolID = rt.poolOfAccount(info.accountID)
	}
	profile, matched, err := Default().Resolve(rt.providerID, poolID)
	return profile, poolID, matched, err
}

func (rt *Router) transportFor(profile Profile) (*http.Transport, error) {
	base := rt.base
	version := uint64(0)
	deriver, isDeriver := base.(TransportDeriver)
	if isDeriver {
		version = deriver.TransportVersion()
	}
	key := fmt.Sprintf("%s|%d|%s|%s|%d|%s|%s", profile.ID, version, profile.Type, profile.Host, profile.Port, profile.Username, profile.Password)

	rt.mu.Lock()
	defer rt.mu.Unlock()
	if isDeriver && version != rt.lastVersion {
		for _, old := range rt.cache {
			if old != nil {
				old.CloseIdleConnections()
			}
		}
		rt.cache = map[string]*http.Transport{}
		rt.lastVersion = version
	}
	if tr := rt.cache[key]; tr != nil {
		return tr, nil
	}
	var tr *http.Transport
	switch {
	case isDeriver:
		tr = deriver.DeriveTransport()
	case func() bool { _, ok := base.(*http.Transport); return ok }():
		tr = base.(*http.Transport).Clone()
	default:
		if def, ok := http.DefaultTransport.(*http.Transport); ok {
			tr = def.Clone()
		} else {
			tr = &http.Transport{Proxy: http.ProxyFromEnvironment}
		}
	}
	if tr == nil {
		tr = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	if err := applyProfile(tr, profile); err != nil {
		tr.CloseIdleConnections()
		return nil, err
	}
	rt.cache[key] = tr
	return tr, nil
}

// applyProfile 把出口配置应用到 Transport：HTTP 代理走 Proxy，SOCKS5 代理替换 DialContext。
func applyProfile(tr *http.Transport, p Profile) error {
	switch p.Type {
	case TypeHTTP:
		u := &url.URL{Scheme: "http", Host: p.Addr()}
		if p.Username != "" {
			u.User = url.UserPassword(p.Username, p.Password)
		}
		tr.Proxy = http.ProxyURL(u)
	case TypeSOCKS5:
		addr := p.Addr()
		dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		tr.Proxy = nil
		tr.DialContext = socks5DialContext(dialer, addr, p.Username, p.Password)
	default:
		return fmt.Errorf("unsupported egress type %q", p.Type)
	}
	return nil
}

// NewClientForProfile 返回经指定出口访问外网的 http.Client（用于令牌签发等非账号请求链路）；
// 调用方用完应关闭其空闲连接。
func NewClientForProfile(p Profile, timeout time.Duration) (*http.Client, error) {
	p, err := NormalizeProfile(p)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{}
	if def, ok := http.DefaultTransport.(*http.Transport); ok {
		tr = def.Clone()
	}
	if err := applyProfile(tr, p); err != nil {
		tr.CloseIdleConnections()
		return nil, err
	}
	return &http.Client{Transport: tr, Timeout: timeout}, nil
}

// TestResult 是出口连通性测试结果。
type TestResult struct {
	IP        string `json:"ip"`
	LatencyMS int64  `json:"latency_ms"`
}

// TestProfile 通过指定出口访问外部 IP 回显服务，返回看到的出口 IP 与耗时。
func TestProfile(ctx context.Context, p Profile) (TestResult, error) {
	p, err := NormalizeProfile(p)
	if err != nil {
		return TestResult{}, err
	}
	tr := &http.Transport{}
	if def, ok := http.DefaultTransport.(*http.Transport); ok {
		tr = def.Clone()
	}
	if err := applyProfile(tr, p); err != nil {
		return TestResult{}, err
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 12 * time.Second}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	started := time.Now()
	var lastErr error
	for _, target := range []string{"https://api.ipify.org?format=text", "https://ifconfig.me/ip"} {
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if rerr != nil {
			lastErr = rerr
			continue
		}
		req.Header.Set("User-Agent", "many-mouth-egress-test/1.0")
		resp, derr := client.Do(req)
		if derr != nil {
			lastErr = derr
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		_ = resp.Body.Close()
		if resp.StatusCode >= http.StatusBadRequest {
			lastErr = fmt.Errorf("upstream HTTP %d", resp.StatusCode)
			continue
		}
		ip := strings.TrimSpace(string(body))
		if ip == "" {
			lastErr = fmt.Errorf("empty IP response")
			continue
		}
		return TestResult{IP: ip, LatencyMS: time.Since(started).Milliseconds()}, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("connectivity test failed")
	}
	return TestResult{}, lastErr
}
