package gateway

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/features"
	"github.com/many-mouth/many-mouth/internal/core/fingerprint"
	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/protocol"
	"github.com/many-mouth/many-mouth/internal/core/provider"
	"github.com/many-mouth/many-mouth/internal/core/runtime"
	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/store"
	"github.com/many-mouth/many-mouth/internal/core/update"
)

// Gateway 负责下游 API Key 鉴权、模型路由与聊天主链路。
type Gateway struct {
	cfg     *config.Config
	db      *store.DB
	reg     *provider.Registry
	info    *runtime.Info
	metrics *Metrics
	client  *http.Client

	usageMu        sync.Mutex
	usageQueue     []usageRecord
	usageNotify    chan struct{}
	usageStop      chan struct{}
	usageDone      chan struct{}
	usageStarted   bool
	usageClosed    bool
	usagePending   map[string]*pendingKeyUsage
	usageInflight  map[string]*pendingKeyUsage
	usageWriteHook func([]usageRecord) error

	attachRetryMu  sync.Mutex
	attachRetrying map[string]*attachBillingRetryEntry

	billingMu      sync.Mutex
	billingStop    chan struct{}
	billingDone    chan struct{}
	billingStarted bool
	billingClosed  bool

	lifeMu        sync.Mutex
	lifeClosed    bool
	lifeCtx       context.Context
	lifeCancel    context.CancelFunc
	lifeWG        sync.WaitGroup
	closeWaitOnce sync.Once
	closeWaitDone chan struct{}
}

// Metrics 保存进程内基础计数指标。
type Metrics struct {
	RequestsTotal       atomic.Int64
	ErrorsTotal         atomic.Int64
	ChatRequests        atomic.Int64
	TokensTotal         atomic.Int64
	UsageWriteFailures  atomic.Int64
	UsageRecordsDropped atomic.Int64
}

// New 创建网关实例。
func New(cfg *config.Config, db *store.DB, reg *provider.Registry, info *runtime.Info) *Gateway {
	if info == nil {
		info = runtime.NewInfo()
	}
	// 载入别名、指纹清洗规则与账号×模型限流状态（存量非法数据按空处理）。
	features.Load(context.Background(), db)
	fingerprint.Load(context.Background(), db)
	loadDetachedState(db)
	g := &Gateway{
		cfg:     cfg,
		db:      db,
		reg:     reg,
		info:    info,
		metrics: &Metrics{},
		client:  newGatewayHTTPClient(),
	}
	g.lifeCtx, g.lifeCancel = context.WithCancel(context.Background())
	g.StartBillingLoop()
	return g
}

// lifecycleContext 返回网关生命周期 context；Close 开始后返回 ok=false。
func (g *Gateway) lifecycleContext() (context.Context, bool) {
	if g == nil {
		return nil, false
	}
	g.lifeMu.Lock()
	defer g.lifeMu.Unlock()
	if g.lifeClosed {
		return nil, false
	}
	if g.lifeCtx == nil {
		g.lifeCtx, g.lifeCancel = context.WithCancel(context.Background())
	}
	return g.lifeCtx, true
}

// runBackground 启动受 Close 管理与等待的后台任务；网关关闭后返回 false。
func (g *Gateway) runBackground(fn func(context.Context)) bool {
	if g == nil {
		return false
	}
	g.lifeMu.Lock()
	if g.lifeClosed {
		g.lifeMu.Unlock()
		return false
	}
	if g.lifeCtx == nil {
		g.lifeCtx, g.lifeCancel = context.WithCancel(context.Background())
	}
	ctx := g.lifeCtx
	g.lifeWG.Add(1)
	g.lifeMu.Unlock()
	go func() {
		defer g.lifeWG.Done()
		fn(ctx)
	}()
	return true
}

func (g *Gateway) waitBackgroundTasks(timeout time.Duration) {
	if g == nil {
		return
	}
	g.closeWaitOnce.Do(func() {
		done := make(chan struct{})
		g.closeWaitDone = done
		go func() {
			g.lifeWG.Wait()
			close(done)
		}()
	})
	if g.closeWaitDone == nil {
		return
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	select {
	case <-g.closeWaitDone:
	case <-time.After(timeout):
		log.Printf("gateway: close timed out waiting for background tasks")
	}
}

// StartBillingLoop 启动账单兜底扫描与系数校准后台循环。
func (g *Gateway) StartBillingLoop() {
	if g == nil || g.cfg == nil || g.db == nil || g.cfg.BillingScanSeconds <= 0 {
		return
	}
	g.billingMu.Lock()
	if g.billingClosed || g.billingStarted {
		g.billingMu.Unlock()
		return
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	if !g.runBackground(func(ctx context.Context) { g.billingLoop(ctx, stop, done) }) {
		g.billingMu.Unlock()
		return
	}
	g.billingStop = stop
	g.billingDone = done
	g.billingStarted = true
	g.billingMu.Unlock()
}

// Metrics 返回网关指标对象。
func (g *Gateway) Metrics() *Metrics { return g.metrics }

// 长流式请求期间定时刷新最近请求时间，避免自动更新把仍在进行的请求误判为空闲。
var requestActivityInterval = 10 * time.Second

// trackRequestActivity 在自动更新开启时记录最近请求活动时间，
// 返回的 stop 在请求结束时调用：停止刷新并再写一次最终时间。
func (g *Gateway) trackRequestActivity(ctx context.Context) func() {
	if g == nil || g.db == nil || g.cfg == nil || !g.cfg.AutoUpdate {
		return func() {}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	note := func() {
		stamp := fmt.Sprintf("%.6f", float64(time.Now().UnixNano())/1e9)
		writeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = g.db.SetSetting(writeCtx, update.LastRequestKey, stamp)
	}
	note()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		interval := requestActivityInterval
		if interval <= 0 {
			interval = 10 * time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				note()
			case <-stop:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stop)
			<-done
			note()
		})
	}
}

// Routes 把网关接口注册到 mux。
func (g *Gateway) Routes(mux *http.ServeMux) {
	mux.HandleFunc("/v1/chat/completions", g.handleChat("/v1/chat/completions", protocol.ParseOpenAIChatRequest))
	mux.HandleFunc("/v1/messages", g.handleAnthropicMessages)
	mux.HandleFunc("/v1/messages/count_tokens", g.handleAnthropicCountTokens)
	mux.HandleFunc("/v1/responses", g.handleResponses)
	mux.HandleFunc("/v1/responses/", g.handleResponsesRetrieve)
	mux.HandleFunc("/v1/models", g.handleModels)
	mux.HandleFunc("/v1/status", g.handleStatus)
	mux.HandleFunc("/v1/usage/", g.handleUsage)
	mux.HandleFunc("/v1/sessions/", g.handleSessions)
	mux.HandleFunc("/v1/images/generations", g.handleImageGenerations)
	mux.HandleFunc("/v1/videos/generations", g.handleVideoGenerations)
	mux.HandleFunc("/v1/videos/generations/", g.handleVideoJob)
	mux.HandleFunc("/v1/media/", g.handlePublicMedia)
}

// Auth 是鉴权通过后的下游调用方上下文。
type Auth struct {
	KeyID           string
	KeyName         string
	Static          bool
	Scopes          map[string]bool
	AllowedAccounts []string
	PoolID          string
	PoolIDs         map[string]string
	ServiceBackend  string
	releaseQuota    func()
}

// ReleaseQuota 释放鉴权时占用的 API Key 在途名额；可重复调用。
func (a *Auth) ReleaseQuota() {
	if a == nil || a.releaseQuota == nil {
		return
	}
	release := a.releaseQuota
	a.releaseQuota = nil
	release()
}

// poolForProvider 返回该 Key 对指定后端生效的账号池：
// 全部后端时从 pool_ids 按后端取；指定后端时用 pool_id（兼容 pool_ids）。
func (a *Auth) poolForProvider(providerID string) string {
	if a == nil {
		return ""
	}
	providerID = strings.ToLower(strings.TrimSpace(providerID))
	if providerID == "" {
		return ""
	}
	if a.ServiceBackend == "" {
		return strings.TrimSpace(a.PoolIDs[providerID])
	}
	if providerID != a.ServiceBackend {
		return ""
	}
	if id := strings.TrimSpace(a.PoolID); id != "" {
		return id
	}
	return strings.TrimSpace(a.PoolIDs[providerID])
}

// backendAllowed 返回该 Key 是否允许访问指定后端；空值表示默认（全部后端）。
func (a *Auth) backendAllowed(providerID string) bool {
	if a == nil || a.Static || a.ServiceBackend == "" {
		return true
	}
	return strings.EqualFold(a.ServiceBackend, strings.TrimSpace(providerID))
}

func (a *Auth) allows(scope string) bool {
	if a == nil {
		return false
	}
	if a.Static {
		return true
	}
	return a.Scopes[scope]
}

// 支持静态 Key 的环境变量配置，多个用逗号分隔。
func (g *Gateway) staticKeys() []string {
	if g.cfg == nil || strings.TrimSpace(g.cfg.APIKey) == "" {
		return nil
	}
	var out []string
	for _, item := range strings.Split(g.cfg.APIKey, ",") {
		if key := strings.TrimSpace(item); key != "" {
			out = append(out, key)
		}
	}
	return out
}

func (g *Gateway) clientIP(r *http.Request) string {
	trust := false
	if g.cfg != nil {
		trust = g.cfg.TrustProxy
	}
	return security.ClientIP(r, trust)
}

func isLoopback(ip string) bool {
	ip = strings.TrimSpace(ip)
	if ip == "" {
		return false
	}
	if ip == "localhost" {
		return true
	}
	parsed := net.ParseIP(ip)
	return parsed != nil && parsed.IsLoopback()
}

// authorize 校验下游 API Key，支持静态 Key 与本机回环兜底。
func (g *Gateway) authorize(r *http.Request) (*Auth, *model.APIError) {
	supplied := ""
	header := r.Header.Get("Authorization")
	if len(header) >= 7 && strings.EqualFold(header[:7], "bearer ") {
		supplied = strings.TrimSpace(header[7:])
	}
	if supplied == "" {
		supplied = strings.TrimSpace(r.Header.Get("x-api-key"))
	}
	for _, key := range g.staticKeys() {
		if supplied != "" && subtleEqual(supplied, key) {
			return &Auth{KeyName: "static", Static: true}, nil
		}
	}
	if supplied != "" {
		record, apiErr := g.authorizeDBKey(supplied, g.clientIP(r))
		if apiErr != nil {
			return nil, apiErr
		}
		scopes := map[string]bool{}
		for _, item := range strings.Split(record.scopes, ",") {
			if s := strings.TrimSpace(item); s != "" {
				scopes[s] = true
			}
		}
		var allowed []string
		for _, item := range strings.Split(record.allowedAccounts, ",") {
			if s := strings.TrimSpace(item); s != "" {
				allowed = append(allowed, s)
			}
		}
		auth := &Auth{
			KeyID:           record.id,
			KeyName:         record.name,
			Scopes:          scopes,
			AllowedAccounts: allowed,
			PoolID:          record.poolID,
			PoolIDs:         record.poolIDs,
			ServiceBackend:  record.serviceBackend,
		}
		if record.reserved {
			keyID := record.id
			auth.releaseQuota = func() { g.releaseKeyQuota(keyID) }
		}
		return auth, nil
	}
	if len(g.staticKeys()) > 0 {
		return nil, model.NewAPIError(http.StatusUnauthorized, "invalid_api_key", "invalid api key")
	}
	if g.cfg != nil && g.cfg.AllowLocalNoAuth && isLoopback(g.clientIP(r)) {
		return &Auth{KeyName: "local", Static: true}, nil
	}
	return nil, model.NewAPIError(http.StatusForbidden, "api_key_not_configured",
		"TRAE_MOUTH_API_KEY is not configured; configure an API key or set TRAE_MOUTH_ALLOW_LOCAL_NO_AUTH=true for local no-auth access")
}

type apiKeyRow struct {
	id              string
	name            string
	scopes          string
	allowedIPs      string
	allowedAccounts string
	poolID          string
	poolIDs         map[string]string
	serviceBackend  string
	quotaTokens     int64
	quotaRequests   int64
	usedTokens      int64
	usedRequests    int64
	expiresAt       sql.NullInt64
	disabled        bool
	reserved        bool
}

func parseKeyPoolIDs(raw string) map[string]string {
	out := map[string]string{}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return out
	}
	var parsed map[string]string
	if json.Unmarshal([]byte(raw), &parsed) != nil {
		return out
	}
	for k, v := range parsed {
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if k != "" && v != "" {
			out[k] = v
		}
	}
	return out
}

func (g *Gateway) authorizeDBKey(token, clientIP string) (*apiKeyRow, *model.APIError) {
	if g.db == nil || g.db.Read() == nil {
		return nil, model.NewAPIError(http.StatusUnauthorized, "invalid_api_key", "invalid api key")
	}
	row, err := queryRowMap(g.db.Read(), "SELECT * FROM api_keys WHERE key_hash = ?", security.HashToken(token))
	if err != nil {
		return nil, model.NewAPIError(http.StatusUnauthorized, "invalid_api_key", "invalid api key")
	}
	record := &apiKeyRow{
		id:              asString(row["id"]),
		name:            asString(row["name"]),
		scopes:          asString(row["scopes"]),
		allowedIPs:      asString(row["allowed_ips"]),
		allowedAccounts: asString(row["allowed_accounts"]),
		poolID:          asString(row["pool_id"]),
		poolIDs:         parseKeyPoolIDs(asString(row["pool_ids"])),
		serviceBackend:  strings.ToLower(strings.TrimSpace(asString(row["service_backend"]))),
		quotaTokens:     asInt64(row["quota_tokens"]),
		quotaRequests:   asInt64(row["quota_requests"]),
		usedTokens:      asInt64(row["used_tokens"]),
		usedRequests:    asInt64(row["used_requests"]),
		disabled:        asBool(row["disabled"]),
	}
	if v, ok := row["expires_at"]; ok && v != nil {
		record.expiresAt = sql.NullInt64{Int64: asInt64(v), Valid: true}
	}
	if record.disabled {
		return nil, model.NewAPIError(http.StatusUnauthorized, "api_key_disabled", "api key disabled")
	}
	if record.expiresAt.Valid && record.expiresAt.Int64 > 0 && record.expiresAt.Int64 <= time.Now().Unix() {
		return nil, model.NewAPIError(http.StatusUnauthorized, "api_key_expired", "api key expired")
	}
	if !ipAllowed(record.allowedIPs, clientIP) {
		return nil, model.NewAPIError(http.StatusForbidden, "api_key_ip_not_allowed", "api key ip not allowed")
	}
	if apiErr := g.reserveKeyQuota(record); apiErr != nil {
		return nil, apiErr
	}
	return record, nil
}

// reserveKeyQuota 在 usageMu 内原子校验并占用一个在途请求名额，防止并发请求同时通过配额检查。
// 已落库的 used_* 在锁内重新读取，避免“先读库、后读 pending”之间被批写提交插入造成漏算。
func (g *Gateway) reserveKeyQuota(record *apiKeyRow) *model.APIError {
	if g == nil || record == nil || record.id == "" {
		return nil
	}
	g.usageMu.Lock()
	defer g.usageMu.Unlock()
	usedTokens, usedRequests := record.usedTokens, record.usedRequests
	if g.db != nil && g.db.Read() != nil {
		var ut, ur int64
		if err := g.db.Read().QueryRow("SELECT used_tokens, used_requests FROM api_keys WHERE id = ?", record.id).Scan(&ut, &ur); err == nil {
			usedTokens, usedRequests = ut, ur
		}
	}
	var pendingTokens, pendingRequests int64
	if entry := g.usagePending[record.id]; entry != nil {
		pendingTokens, pendingRequests = entry.tokens, entry.requests
	}
	var inflightRequests int64
	if entry := g.usageInflight[record.id]; entry != nil {
		inflightRequests = entry.requests
	}
	if record.quotaRequests > 0 && usedRequests+pendingRequests+inflightRequests >= record.quotaRequests {
		return model.NewAPIError(http.StatusTooManyRequests, "quota_exceeded", "api key request quota exceeded")
	}
	if record.quotaTokens > 0 && usedTokens+pendingTokens+inflightRequests >= record.quotaTokens {
		return model.NewAPIError(http.StatusTooManyRequests, "quota_exceeded", "api key token quota exceeded")
	}
	if g.usageInflight == nil {
		g.usageInflight = map[string]*pendingKeyUsage{}
	}
	entry := g.usageInflight[record.id]
	if entry == nil {
		entry = &pendingKeyUsage{}
		g.usageInflight[record.id] = entry
	}
	entry.requests++
	record.reserved = true
	return nil
}

// releaseKeyQuota 释放鉴权时占用的在途名额。
func (g *Gateway) releaseKeyQuota(keyID string) {
	if g == nil || keyID == "" {
		return
	}
	g.usageMu.Lock()
	defer g.usageMu.Unlock()
	entry := g.usageInflight[keyID]
	if entry == nil {
		return
	}
	entry.requests--
	if entry.requests <= 0 {
		delete(g.usageInflight, keyID)
	}
}

func ipAllowed(rulesRaw, clientIP string) bool {
	rulesRaw = strings.ReplaceAll(rulesRaw, "\r", ",")
	rulesRaw = strings.ReplaceAll(rulesRaw, "\n", ",")
	var rules []string
	for _, item := range strings.Split(rulesRaw, ",") {
		if rule := strings.TrimSpace(item); rule != "" {
			rules = append(rules, rule)
		}
	}
	if len(rules) == 0 {
		return true
	}
	addr := net.ParseIP(strings.TrimSpace(clientIP))
	if addr == nil {
		return false
	}
	for _, rule := range rules {
		if strings.Contains(rule, "/") {
			_, network, err := net.ParseCIDR(rule)
			if err == nil && network.Contains(addr) {
				return true
			}
			continue
		}
		if ip := net.ParseIP(rule); ip != nil && ip.Equal(addr) {
			return true
		}
	}
	return false
}

func subtleEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var diff byte
	for i := 0; i < len(a); i++ {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}

// resolveProvider 解析 provider/model 或 provider-model 前缀，缺省走 trae。
func (g *Gateway) resolveProvider(name string) (provider.Provider, string, string, *model.APIError) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, "", "", model.NewAPIError(http.StatusBadRequest, "invalid_request", "model is required")
	}
	if g.reg == nil {
		return nil, "", "", model.NewAPIError(http.StatusServiceUnavailable, "provider_unavailable", "no provider registered")
	}
	if idx := strings.Index(name, "/"); idx > 0 {
		prefix := name[:idx]
		if p, ok := g.reg.Get(prefix); ok {
			return p, p.ID(), name[idx+1:], nil
		}
	}
	// 非 trae 后端模型在 /v1/models 中以 “provider-模型名” 暴露，这里按最长前缀路由。
	var matched provider.Provider
	matchedPrefix := ""
	for _, p := range g.reg.List() {
		if p.ID() == "trae" {
			continue
		}
		prefix := p.ID() + "-"
		if len(prefix) > len(matchedPrefix) && strings.HasPrefix(name, prefix) {
			matched, matchedPrefix = p, prefix
		}
	}
	if matched != nil {
		return matched, matched.ID(), strings.TrimPrefix(name, matchedPrefix), nil
	}
	if p, ok := g.reg.Get("trae"); ok {
		return p, p.ID(), name, nil
	}
	if len(g.reg.List()) == 0 {
		return nil, "", "", model.NewAPIError(http.StatusServiceUnavailable, "provider_unavailable", "no provider registered")
	}
	return nil, "", "", model.NewAPIError(http.StatusNotFound, "model_not_found",
		fmt.Sprintf("model '%s' cannot be routed: no matching provider", name))
}

func (g *Gateway) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"version": g.info.Version,
		"time":    time.Now().Unix(),
	})
}

func (g *Gateway) writeError(w http.ResponseWriter, r *http.Request, apiErr *model.APIError) {
	if apiErr == nil {
		apiErr = model.NewAPIError(http.StatusInternalServerError, "internal_error", "internal error")
	}
	status := apiErr.Status
	if status <= 0 {
		status = http.StatusInternalServerError
	}
	if r != nil && strings.HasPrefix(r.URL.Path, "/v1/messages") {
		typ := "api_error"
		switch status {
		case 400:
			typ = "invalid_request_error"
		case 401:
			typ = "authentication_error"
		case 403:
			typ = "permission_error"
		case 404:
			typ = "not_found_error"
		case 413:
			typ = "request_too_large"
		case 429:
			typ = "rate_limit_error"
		case 503:
			typ = "overloaded_error"
		}
		writeJSON(w, status, map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    typ,
				"message": apiErr.Message,
			},
		})
		return
	}
	if r != nil && strings.HasPrefix(r.URL.Path, "/v1/responses") {
		typ := "api_error"
		switch status {
		case 400:
			typ = "invalid_request_error"
		case 401:
			typ = "authentication_error"
		case 403:
			typ = "permission_error"
		case 404:
			typ = "not_found_error"
		case 413:
			typ = "request_too_large"
		case 429:
			typ = "rate_limit_error"
		}
		writeJSON(w, status, map[string]any{
			"error": map[string]any{
				"message": apiErr.Message,
				"type":    typ,
				"param":   nil,
				"code":    nil,
			},
		})
		return
	}
	// 非协议适配路径对齐 Python main.py 的 /v1/* HTTPException 处理：
	// type 按状态码分 invalid_request_error / upstream_error，code 为状态码。
	typ := "invalid_request_error"
	if status >= http.StatusInternalServerError {
		typ = "upstream_error"
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": apiErr.Message,
			"type":    typ,
			"code":    status,
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func newRequestID() string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("req_%d", time.Now().UnixNano())
	}
	return "req_" + hex.EncodeToString(buf)
}

func asString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	default:
		return fmt.Sprint(x)
	}
}

func asInt64(v any) int64 {
	switch x := v.(type) {
	case nil:
		return 0
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	case bool:
		if x {
			return 1
		}
		return 0
	case []byte:
		var n int64
		fmt.Sscan(string(x), &n)
		return n
	case string:
		var n int64
		fmt.Sscan(x, &n)
		return n
	default:
		return 0
	}
}

func asFloat(v any) float64 {
	switch x := v.(type) {
	case nil:
		return 0
	case float64:
		return x
	case int64:
		return float64(x)
	case []byte:
		var f float64
		fmt.Sscan(string(x), &f)
		return f
	case string:
		var f float64
		fmt.Sscan(x, &f)
		return f
	default:
		return 0
	}
}

func asBool(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case int64:
		return x != 0
	case int:
		return x != 0
	case float64:
		return x != 0
	case []byte:
		return string(x) == "1" || strings.EqualFold(string(x), "true")
	case string:
		return x == "1" || strings.EqualFold(x, "true")
	default:
		return false
	}
}

func queryRowMap(db *sql.DB, query string, args ...any) (map[string]any, error) {
	return queryRowMapContext(context.Background(), db, query, args...)
}

type rowQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func queryRowMapContext(ctx context.Context, q rowQuerier, query string, args ...any) (map[string]any, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, sql.ErrNoRows
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return nil, err
	}
	out := make(map[string]any, len(cols))
	for i, col := range cols {
		out[col] = vals[i]
	}
	return out, nil
}

func queryRowsMap(db *sql.DB, query string, args ...any) ([]map[string]any, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(cols))
		for i, col := range cols {
			row[col] = vals[i]
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
