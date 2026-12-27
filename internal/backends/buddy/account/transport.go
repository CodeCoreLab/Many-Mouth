package account

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// DefaultEndpoints 是官方故障转移的三个来源（NetworkFailover.routes.core-api.trustedOrigins），顺序即优先级。
var DefaultEndpoints = []string{"https://www.workbuddy.cn", "https://copilot.tencent.com", "https://wb.tencentbuddy.com"}

// infraStatuses 是视为基础设施故障的 HTTP 状态；其余 4xx 是业务响应，不切换来源。
var infraStatuses = map[int]bool{
	http.StatusBadGateway:         true,
	http.StatusServiceUnavailable: true,
	http.StatusGatewayTimeout:     true,
}

// Header 是按指定顺序构造的一个请求头。
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Attempt 记录对某个来源的一次尝试，不含任何凭据。
type Attempt struct {
	Origin string `json:"origin"`
	Status int    `json:"status,omitempty"` // HTTP 状态；传输层失败时为 0
	Infra  bool   `json:"infra,omitempty"`  // 是否基础设施故障（计入熔断）
	Err    string `json:"err,omitempty"`    // 传输层错误
}

// CircuitSettings 是熔断参数；零值字段使用官方默认值。
type CircuitSettings struct {
	FailureWindow         time.Duration   // 统计基础设施故障的滑动窗口
	InfraFailureThreshold int             // 窗口内达到多少次故障后熔断
	OpenDuration          time.Duration   // 熔断持续多久
	FailedProbeBackoff    []time.Duration // 半开探测连续失败后的退避时长
}

func (s CircuitSettings) withDefaults() CircuitSettings {
	if s.FailureWindow <= 0 {
		s.FailureWindow = 60 * time.Second
	}
	if s.InfraFailureThreshold <= 0 {
		s.InfraFailureThreshold = 3
	}
	if s.OpenDuration <= 0 {
		s.OpenDuration = 15 * time.Second
	}
	if len(s.FailedProbeBackoff) == 0 {
		s.FailedProbeBackoff = []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second}
	}
	return s
}

// probeStale 是半开探测名额的最长占用时间：请求迟迟没有结果时释放名额，避免来源被一直跳过。
const probeStale = 30 * time.Second

type originState struct {
	failures     []time.Time // 窗口内的基础设施故障
	openUntil    time.Time   // 熔断截止时间；零值表示从未熔断或已恢复
	probeAt      time.Time   // 半开探测的发起时间；零值表示没有探测在途
	failedProbes int         // 熔断期间（含半开探测）连续失败的次数，决定下一次退避
}

// Router 实现官方 NetworkFailover 的来源健康度与熔断：按来源记录基础设施故障，
// 熔断期间跳过该来源，熔断结束后只放行一个探测，探测失败按 30/60/120 秒退避。
type Router struct {
	mu          sync.Mutex
	settings    CircuitSettings
	now         func() time.Time
	origins     map[string]*originState
	lastHealthy string
}

// NewRouter 用给定熔断参数构造路由器。
func NewRouter(settings CircuitSettings) *Router {
	return &Router{settings: settings.withDefaults(), now: time.Now, origins: map[string]*originState{}}
}

// SetClock 替换时钟，供测试推进时间。
func (r *Router) SetClock(now func() time.Time) {
	r.mu.Lock()
	r.now = now
	r.mu.Unlock()
}

// Settings 返回生效的熔断参数。
func (r *Router) Settings() CircuitSettings {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.settings
}

func (r *Router) state(origin string) *originState {
	st := r.origins[origin]
	if st == nil {
		st = &originState{}
		r.origins[origin] = st
	}
	return st
}

// IsOpen 判断来源是否处于熔断期。
func (r *Router) IsOpen(origin string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.origins[origin]
	return st != nil && r.now().Before(st.openUntil)
}

// Claim 为一次请求占用来源：未熔断直接放行；熔断期不放行；熔断结束后只放行一个探测。
// 返回 ok 表示可以用这个来源，probe 表示这次请求是半开探测。
func (r *Router) Claim(origin string) (probe, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.origins[origin]
	now := r.now()
	if st == nil || st.openUntil.IsZero() {
		return false, true
	}
	if now.Before(st.openUntil) {
		return false, false
	}
	if now.Before(st.probeAt.Add(probeStale)) {
		return true, false
	}
	st.probeAt = now
	return true, true
}

// Release 归还没有用到的半开探测名额。
func (r *Router) Release(origin string) {
	r.mu.Lock()
	if st := r.origins[origin]; st != nil {
		st.probeAt = time.Time{}
	}
	r.mu.Unlock()
}

// Record 记录一次尝试的结果。业务响应（含 4xx）说明来源可达，清零故障计数；
// 只有连接错误、超时与 502/503/504 计入熔断。
func (r *Router) Record(origin string, attempt Attempt, probe bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.state(origin)
	now := r.now()
	st.probeAt = time.Time{}
	if !attempt.Infra {
		st.failures, st.failedProbes, st.openUntil = nil, 0, time.Time{}
		r.lastHealthy = origin
		return
	}
	window := now.Add(-r.settings.FailureWindow)
	kept := st.failures[:0]
	for _, at := range st.failures {
		if at.After(window) {
			kept = append(kept, at)
		}
	}
	st.failures = append(kept, now)
	switch {
	case probe || now.Before(st.openUntil):
		// 半开探测失败，或熔断期间在途的请求又失败：按探测退避延长熔断。
		idx := st.failedProbes
		if idx >= len(r.settings.FailedProbeBackoff) {
			idx = len(r.settings.FailedProbeBackoff) - 1
		}
		st.openUntil = now.Add(r.settings.FailedProbeBackoff[idx])
		st.failedProbes++
	case len(st.failures) >= r.settings.InfraFailureThreshold:
		st.openUntil = now.Add(r.settings.OpenDuration)
	}
}

// LastHealthy 返回最近一次正常应答的来源；没有记录时返回 fallback。
func (r *Router) LastHealthy(fallback string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastHealthy != "" {
		return r.lastHealthy
	}
	return fallback
}

// Health 返回各来源是否熔断，供诊断。
func (r *Router) Health() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	out := make(map[string]bool, len(r.origins))
	for origin, st := range r.origins {
		out[origin] = now.Before(st.openUntil)
	}
	return out
}

// normalizeOrigin 规整来源：小写的协议与主机、去掉结尾斜杠；不是 http(s) 地址时返回空串。
func normalizeOrigin(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return ""
	}
	return parsed.Scheme + "://" + strings.ToLower(parsed.Host)
}

func originOf(target *url.URL) string {
	if target == nil {
		return ""
	}
	return target.Scheme + "://" + strings.ToLower(target.Host)
}

func withOrigin(target *url.URL, origin string) *url.URL {
	out := *target
	if parsed, err := url.Parse(origin); err == nil && parsed.Host != "" {
		out.Scheme, out.Host = parsed.Scheme, parsed.Host
	}
	return &out
}

// candidates 给出一次请求的来源顺序：首选来源在前，其余按配置顺序跟在后面。
// 首选来源不在候选列表里（私有部署、旧账号）时不跨来源切换。
func (c *Client) candidates(target *url.URL) []string {
	preferred := originOf(target)
	out := make([]string, 0, len(c.cfg.Endpoints)+1)
	for _, origin := range c.cfg.Endpoints {
		if origin == preferred {
			out = append(out, origin)
		}
	}
	if len(out) == 0 {
		if preferred != "" {
			return []string{preferred}
		}
		return append(out, c.cfg.Endpoints...)
	}
	for _, origin := range c.cfg.Endpoints {
		if origin != preferred {
			out = append(out, origin)
		}
	}
	return out
}

// isInfraStatus 判断 HTTP 状态是否属于基础设施故障。
func isInfraStatus(status int) bool { return infraStatuses[status] }

// sanitizeTransportError 去掉传输层错误里地址中的查询串（登录 state 等不宜进日志）。
func sanitizeTransportError(err error) error {
	var uerr *url.Error
	if !errors.As(err, &uerr) {
		return err
	}
	index := strings.Index(uerr.URL, "?")
	if index < 0 {
		return err
	}
	clone := *uerr
	clone.URL = uerr.URL[:index]
	return &clone
}

// waitClassKey 把接口的设备令牌档位带进请求上下文，供传输层判断。
type waitClassKey struct{}

// exchange 是全部上游请求的统一出口：按来源顺序尝试，基础设施故障才切换来源，并记录熔断。
// spec 为 nil 表示接口不在清单里：只向首选来源发一次，不切换。
func (c *Client) exchange(ctx context.Context, spec *EndpointSpec, method string, target *url.URL, body []byte, headers []Header) (*http.Response, []Attempt, error) {
	candidates := c.candidates(target)
	if len(candidates) == 0 {
		return nil, nil, fmt.Errorf("buddy: %s %s: no upstream origin", method, target.Path)
	}
	if spec == nil || !spec.Failover {
		candidates = candidates[:1]
	}
	// 只向当前可用的来源发请求；全部熔断时与官方一致，仍向首选来源发一次。
	usable := make([]string, 0, len(candidates))
	probes := make(map[string]bool, len(candidates))
	for _, origin := range candidates {
		probe, ok := c.router.Claim(origin)
		if ok {
			usable = append(usable, origin)
			probes[origin] = probe
		}
	}
	if len(usable) == 0 {
		usable = candidates[:1]
	}

	var attempts []Attempt
	for i, origin := range usable {
		req, err := c.newRequest(ctx, spec, method, withOrigin(target, origin), body, headers)
		if err != nil {
			return nil, attempts, fmt.Errorf("buddy: build request: %w", err)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			// 调用方取消或超时不是来源故障，也不切换来源。
			infra := ctx.Err() == nil
			err = sanitizeTransportError(err)
			c.router.Record(origin, Attempt{Infra: infra}, probes[origin])
			attempts = append(attempts, Attempt{Origin: origin, Infra: infra, Err: err.Error()})
			if infra && i < len(usable)-1 {
				continue
			}
			return nil, attempts, fmt.Errorf("buddy: %s %s: %w", method, target.Path, err)
		}
		infra := isInfraStatus(resp.StatusCode)
		c.router.Record(origin, Attempt{Infra: infra}, probes[origin])
		attempts = append(attempts, Attempt{Origin: origin, Status: resp.StatusCode, Infra: infra})
		if infra && i < len(usable)-1 && ctx.Err() == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			continue
		}
		for _, rest := range usable[i+1:] {
			if probes[rest] {
				c.router.Release(rest)
			}
		}
		return resp, attempts, nil
	}
	// 循环必然在最后一次尝试时返回，这里只是兜底。
	return nil, attempts, fmt.Errorf("buddy: %s %s: upstream unreachable", method, target.Path)
}

// Exchange 按接口策略发送一个请求并返回未读取的响应（流式接口由调用方自己读 body）。
// headers 需已按官方顺序构造；设备令牌、故障转移与熔断由本方法处理。attempts 记录各来源的尝试结果。
func (c *Client) Exchange(ctx context.Context, id EndpointID, method, target string, body []byte, headers []Header) (*http.Response, []Attempt, error) {
	spec, ok := EndpointByID(id)
	if !ok {
		return nil, nil, fmt.Errorf("buddy: unknown endpoint %q", id)
	}
	parsed, err := url.Parse(target)
	if err != nil || parsed.Host == "" {
		return nil, nil, fmt.Errorf("buddy: invalid upstream url for %q", id)
	}
	return c.exchange(ctx, &spec, method, parsed, body, headers)
}

// newRequest 构造请求：按给定顺序写入请求头，并把接口的设备令牌档位带进上下文。
func (c *Client) newRequest(ctx context.Context, spec *EndpointSpec, method string, target *url.URL, body []byte, headers []Header) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		payload := body
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(payload)), nil }
	}
	for _, h := range headers {
		req.Header.Set(h.Name, h.Value)
		if strings.EqualFold(h.Name, "Connection") && strings.EqualFold(h.Value, "close") {
			req.Close = true
		}
	}
	if spec != nil {
		req = req.WithContext(context.WithValue(ctx, waitClassKey{}, spec.DeviceWait))
	}
	return req, nil
}

// deviceTokenTransport 只在请求发往第一方来源时附加设备令牌头；跨来源重定向后的请求不再携带。
// 设备令牌等待预算由接口的 DeviceWait 档位决定：场景接口超时发 TIMEOUT，其余超时省略设备令牌；
// CodeBuddy 企业账号（非 auth-token 且带企业 ID）跳过设备令牌，并保留平台错误码。
type deviceTokenTransport struct {
	base   http.RoundTripper
	client *Client
}

func (t *deviceTokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !t.client.isTrustedOrigin(originOf(req.URL)) {
		return t.base.RoundTrip(req)
	}
	clone := req.Clone(req.Context())
	for name := range clone.Header {
		if isDeviceTokenHeader(name) {
			clone.Header.Del(name)
		}
	}
	// CodeBuddy 企业账号跳过设备令牌（auth-token 路径除外）。
	if t.client.skipDeviceTokenForRequest(clone) && !strings.HasSuffix(clone.URL.Path, "/auth/token") {
		return t.base.RoundTrip(clone)
	}
	// 设备令牌按请求上下文中的上游账号隔离：每个账号使用独立来源，禁止全局令牌注入所有账号。
	token := t.client.deviceToken(clone.Context())
	if token == "" && t.client.hasDeviceTokenSource(clone.Context()) {
		class := DeviceWaitClass("")
		if v, ok := clone.Context().Value(waitClassKey{}).(DeviceWaitClass); ok {
			class = v
		}
		if class == "" {
			class = DeviceWaitDefault
		}
		_, totalWait, timeoutMarker := t.client.deviceWaitPolicy(class)
		token = t.client.waitDeviceToken(clone.Context(), totalWait, totalWait)
		if token == "" && timeoutMarker != "" {
			clone.Header.Set(headerDeviceTokenError, timeoutMarker)
			return t.base.RoundTrip(clone)
		}
	}
	if token != "" {
		clone.Header.Set(headerDeviceToken, token)
	} else if marker := t.client.cfg.DeviceTokenUnavailable; marker != "" {
		clone.Header.Set(headerDeviceTokenError, marker)
	}
	return t.base.RoundTrip(clone)
}

func isDeviceTokenHeader(name string) bool {
	name = strings.ToLower(name)
	return name == strings.ToLower(headerDeviceToken) || name == strings.ToLower(headerDeviceTokenError)
}

// wrapClient 复制调用方的 HTTP 客户端并套上设备令牌传输层与官方兜底 IP 拨号，不改动调用方传入的对象。
func (c *Client) wrapClient(base *http.Client) *http.Client {
	clone := *base
	transport := base.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	transport = c.wrapFallbackTransport(transport)
	clone.Transport = &deviceTokenTransport{base: transport, client: c}
	return &clone
}

// wrapFallbackTransport 在原传输层之上加官方兜底 IP：只在官方第一方域名正常拨号失败时重拨兜底 IP。
func (c *Client) wrapFallbackTransport(base http.RoundTripper) http.RoundTripper {
	tr, ok := base.(*http.Transport)
	if !ok || strings.TrimSpace(c.cfg.FallbackIP) == "" {
		return base
	}
	clone := tr.Clone()
	orig := clone.DialContext
	if orig == nil {
		orig = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	clone.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := orig(ctx, network, addr)
		if err == nil {
			return conn, nil
		}
		host, port, splitErr := net.SplitHostPort(addr)
		if splitErr != nil {
			return nil, err
		}
		ip := c.fallbackIPForHost(host)
		if ip == "" {
			return nil, err
		}
		return orig(ctx, network, net.JoinHostPort(ip, port))
	}
	return clone
}

// isTrustedOrigin 判断来源是否属于第一方（候选来源列表）。
func (c *Client) isTrustedOrigin(origin string) bool {
	for _, candidate := range c.cfg.Endpoints {
		if candidate == origin {
			return true
		}
	}
	return origin != "" && origin == normalizeOrigin(c.cfg.Endpoint)
}

// TrustedOrigins 返回会附带设备令牌的第一方来源。
func (c *Client) TrustedOrigins() []string {
	return append([]string(nil), c.cfg.Endpoints...)
}

// AttemptsDesc 把尝试记录拼成一行诊断文本（不含凭据）。
func AttemptsDesc(attempts []Attempt) string {
	parts := make([]string, 0, len(attempts))
	for _, a := range attempts {
		if a.Err != "" {
			parts = append(parts, a.Origin+"(error)")
			continue
		}
		parts = append(parts, fmt.Sprintf("%s(%d)", a.Origin, a.Status))
	}
	return strings.Join(parts, " -> ")
}

// headerList 把请求头映射转成按名称排序的列表，输出稳定。
func headerList(headers map[string]string) []Header {
	out := make([]Header, 0, len(headers))
	for name, value := range headers {
		out = append(out, Header{Name: name, Value: value})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
