package account

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/many-mouth/many-mouth/internal/core/egress"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// 官方默认值（WorkBuddy 5.13.2 CLI 线；默认平台仍为 WorkBuddy）。
const (
	DefaultEndpoint   = "https://www.workbuddy.cn"
	DefaultPrefixPath = "/plugin"
	DefaultPlatform   = "workbuddy"
	DefaultUserAgent  = DefaultWorkBuddyUserAgent
	DefaultIDEVersion = "5.13.2"
)

// DefaultAccountInterval 是同一账号两次上游调用的默认最小间隔。
const DefaultAccountInterval = time.Second

// 请求头常量；X-No-* 与官方一致，用于声明本次请求不带鉴权与身份头。
const (
	headerDomain           = "X-Domain"
	headerRefreshToken     = "X-Refresh-Token"
	headerRefreshSource    = "X-Auth-Refresh-Source"
	headerNoAuthorization  = "X-No-Authorization"
	headerNoUserID         = "X-No-User-Id"
	headerNoEnterpriseID   = "X-No-Enterprise-Id"
	headerNoDepartmentInfo = "X-No-Department-Info"
	headerNoTenantID       = "X-No-Tenant-Id"
	headerUserID           = "X-User-Id"
	headerEnterpriseID     = "X-Enterprise-Id"
	headerTenantID         = "X-Tenant-Id"
	headerDepartmentInfo   = "X-Department-Info"
	headerIDEVersion       = "X-IDE-Version"
	headerDeviceToken      = "X-Device-Token"
	headerDeviceTokenError = "X-Device-Token-Error"
	headerCustomChannelID  = "X-Custom-Channel-Id"
	headerDeviceID         = "X-Device-Id"
	headerChannelDeviceID  = "X-Channel-Device-Id"
	headerDeviceIDList     = "X-Device-Id-List"
	headerDeviceName       = "X-Device-Name"
	headerProduct          = "X-Product"
	headerProductVersion   = "X-Product-Version"
	headerEnvID            = "X-Env-ID"
	headerRequestTraceID   = "X-Request-Trace-Id"
	headerCodeBuddyRequest = "x-codebuddy-request"
	headerUserinfo         = "X-Userinfo"
	headerAuthMethod       = "X-Auth-Method"
	headerIDSource         = "X-Id-Source"
	headerClientVersion    = "X-Client-Version"
	headerClientPlatform   = "X-Client-Platform"
	headerClientProduct    = "X-Client-Product"
	headerWBUA             = "X-WB-UA"
	headerAgentPurpose     = "X-Agent-Purpose"
	headerPrivateData      = "X-Private-Data"
	headerFeatureModule    = "X-Feature-Module"
	headerRequestedWith    = "X-Requested-With"
	headerRootRequestID    = "X-Root-Request-ID"
	headerParentConvID     = "X-Parent-Conversation-ID"
	headerCompaction       = "X-Compaction"
	headerContextCompacted = "X-Context-Compacted"

	headerConversationID        = "X-Conversation-ID"
	headerConversationRequestID = "X-Conversation-Request-ID"
	headerConversationMessageID = "X-Conversation-Message-ID"
	headerRequestID             = "X-Request-ID"
	headerAgentIntent           = "X-Agent-Intent"
	headerAgentRuntime          = "X-Agent-Runtime"
	headerAgentType             = "X-Agent-Type"
	headerAgentCore             = "X-Agent-Core"
	headerModelID               = "X-Model-ID"
	headerLanguage              = "X-Language"
	headerIDEType               = "X-IDE-Type"
	headerIDEName               = "X-IDE-Name"
	// headerProductCode 是旅行奖励领取带的产品代码，与官方客户端的 productHeaders 一致。
	headerProductCode = "X-Product-Code"

	refreshSourcePlugin = "plugin"
)

// Config 是原生账号鉴权的上游参数；留空项使用官方默认值。
// Platform 同时是平台选择器：workbuddy（默认）或 codebuddy/ide；CodeBuddy 的线上 platform 参数为 ide。
type Config struct {
	Endpoint   string
	PrefixPath string
	Platform   string
	AuthType   string
	UserAgent  string
	// ChatUserAgent 是对话请求专用 UA；留空时用平台默认对话 UA（自定义 UserAgent 时沿用自定义值）。
	ChatUserAgent  string
	IDEVersion     string
	IDEType        string
	IDEName        string
	Product        string
	ProductVersion string
	ClientProduct  string
	ClientVersion  string
	EnvID          string
	DeviceToken    string

	// ClientPlatform 是 X-Client-Platform 自报的平台（windows/macos/linux）。
	// 留空时：UA 含 windows 则报 windows，否则按宿主 GOOS 推断。
	ClientPlatform string

	// 以下都是可选项。
	// Endpoints 是故障转移的候选来源（含首选），留空时只有 Endpoint。
	Endpoints []string
	// Circuit 是熔断参数，零值字段使用官方默认值。
	Circuit CircuitSettings
	// DeviceTokenFile 是设备令牌文件路径，文件内容变化时重新读取；DeviceToken 非空时以它为准。
	DeviceTokenFile string
	// DeviceTokenUnavailable 是没有设备令牌时改发的 X-Device-Token-Error 标记（如 TURING_NOT_CONFIGURED），留空则不发。
	DeviceTokenUnavailable string
	// DeviceID 是安装标识；留空时自动读取（Windows 取注册表 MachineGuid），读不到则生成并持久化到 DeviceIDFile。
	DeviceID     string
	DeviceIDFile string
	// Qimei36 / ClickID 是设备归因标识，无来源时留空、不伪造；同时写入 X-Device-Id-List。
	Qimei36   string
	ClickID   string
	MediaCode string
	// DeviceName 是 X-Device-Name；留空时取主机名并做 URL 编码。
	DeviceName string
	// FallbackIP 是 DNS 解析失败时的兜底 IP；WorkBuddy 默认 162.14.3.241，CodeBuddy 默认关闭。
	FallbackIP string
	// HTTPDNSToken / HTTPDNSBootstrapIPs 是官方 HTTPDNS 配置（当前用于记录与诊断）。
	HTTPDNSToken        string
	HTTPDNSBootstrapIPs []string
	// Turing 设备令牌渠道与等待预算；零值使用平台默认值。
	TuringChannelID        string
	TuringOverseaChannelID string
	TuringServerURL        string
	// TuringSDKDir / TuringNode / TuringProductVersion / TuringDeviceToken 控制运行时通过官方
	// turing-sdk 动态签发真实 X-Device-Token：SDK 目录与 node 命令默认自动发现，TuringDeviceToken
	// 由 provider.go 按环境变量默认开启。
	TuringSDKDir         string
	TuringNode           string
	TuringProductVersion string
	TuringDeviceToken    bool
	// TuringEngine 为空或 native 时用纯 Go 链路签发设备令牌；wine 才走旧的子进程链路。
	TuringEngine string
	// DeviceBucketOf 把账号映射到设备桶（虚拟机器）：桶内账号共用设备画像与令牌；
	// 为空时退回按账号隔离（每个账号一台虚拟机器）。
	DeviceBucketOf     func(accountID string) DeviceBucket
	DeviceWaitScenario time.Duration
	DeviceWaitDefault  time.Duration
	DeviceInitWait     time.Duration
	DeviceTotalWait    time.Duration
	// EnterpriseSkipDeviceToken 强制企业账号跳过设备令牌；CodeBuddy 平台默认开启。
	EnterpriseSkipDeviceToken bool
	// AccountMinInterval 是同一账号两次上游调用的最小间隔，零值使用默认 1 秒。
	AccountMinInterval time.Duration
}

// deviceTokenMarkers 是官方客户端会发送的 X-Device-Token-Error 取值。
var deviceTokenMarkers = map[string]bool{
	"TIMEOUT": true, "TURING_DISABLED": true, "TURING_NOT_CONFIGURED": true, "TURING_PENDING": true,
	"TURING_STOPPED": true, "TURING_UNAVAILABLE": true, "TURING_LOOKUP_TIMEOUT": true, "TURING_LOOKUP_FAILED": true,
	"sdk_not_initialized": true, "empty_token": true,
}

func (c Config) withDefaults() Config {
	// 平台选择：默认 WorkBuddy；codebuddy/ide 等选择值归一到 CodeBuddy，线上 platform 参数为 ide。
	kind := PlatformKindOf(c.Platform)
	platformRaw := strings.TrimSpace(c.Platform)
	switch {
	case platformRaw == "":
		c.Platform = DefaultPlatform
	case kind == PlatformCodeBuddy:
		c.Platform = DefaultCodeBuddyPlatform
	default:
		c.Platform = platformRaw
	}
	defaults := defaultsFor(kind)

	// 接口地址只做规整；写得不对的地址原样保留，让请求失败，而不是悄悄换成官方来源。
	c.Endpoint = strings.TrimRight(strings.TrimSpace(c.Endpoint), "/")
	if origin := normalizeOrigin(c.Endpoint); origin != "" {
		c.Endpoint = origin
	}
	// 候选来源去重规整：首选地址排在最前，其余按配置顺序，故障转移按这个顺序切换。
	endpoints := make([]string, 0, len(c.Endpoints)+1)
	for _, raw := range append([]string{c.Endpoint}, c.Endpoints...) {
		if origin := normalizeOrigin(raw); origin != "" && !slices.Contains(endpoints, origin) {
			endpoints = append(endpoints, origin)
		}
	}
	switch {
	case c.Endpoint == "":
		// 没有指定首选地址时用第一个候选来源；都没有时用平台默认来源。
		if len(endpoints) > 0 {
			c.Endpoint = endpoints[0]
		} else {
			c.Endpoint = defaults.endpoint
			endpoints = append(endpoints, defaults.endpoints...)
		}
	case len(endpoints) == 0:
		// 首选地址不是合法的 http(s) 来源：原样保留，只向它发请求。
		endpoints = append(endpoints, c.Endpoint)
	}
	c.Endpoints = endpoints
	c.Circuit = c.Circuit.withDefaults()
	c.PrefixPath = normalizePrefix(c.PrefixPath)

	c.AuthType = strings.TrimSpace(c.AuthType)
	if c.AuthType == "" {
		c.AuthType = defaults.authType
	}
	c.UserAgent = strings.TrimSpace(c.UserAgent)
	if c.UserAgent == "" {
		c.UserAgent = defaults.userAgent
	}
	c.ChatUserAgent = strings.TrimSpace(c.ChatUserAgent)
	if c.ChatUserAgent == "" {
		c.ChatUserAgent = defaults.chatUserAgent
		if c.UserAgent != defaults.userAgent {
			c.ChatUserAgent = c.UserAgent
		}
	}
	c.IDEVersion = strings.TrimSpace(c.IDEVersion)
	if c.IDEVersion == "" {
		c.IDEVersion = defaults.ideVersion
	}
	c.IDEType = strings.TrimSpace(c.IDEType)
	if c.IDEType == "" {
		c.IDEType = defaults.ideType
	}
	c.IDEName = strings.TrimSpace(c.IDEName)
	if c.IDEName == "" {
		c.IDEName = defaults.ideName
	}
	c.Product = strings.TrimSpace(c.Product)
	if c.Product == "" {
		c.Product = defaults.product
	}
	c.ProductVersion = strings.TrimSpace(c.ProductVersion)
	if c.ProductVersion == "" {
		c.ProductVersion = defaults.productVersion
	}
	c.ClientProduct = strings.TrimSpace(c.ClientProduct)
	if c.ClientProduct == "" {
		c.ClientProduct = defaults.clientProduct
	}
	c.ClientVersion = strings.TrimSpace(c.ClientVersion)
	if c.ClientVersion == "" {
		c.ClientVersion = defaults.clientVersion
	}
	c.EnvID = strings.TrimSpace(c.EnvID)
	if c.EnvID == "" {
		c.EnvID = defaults.envID
	}
	c.MediaCode = strings.TrimSpace(c.MediaCode)
	if c.MediaCode == "" {
		c.MediaCode = defaults.mediaCode
	}
	c.Qimei36 = strings.TrimSpace(c.Qimei36)
	c.ClickID = strings.TrimSpace(c.ClickID)
	c.DeviceName = strings.TrimSpace(c.DeviceName)
	c.FallbackIP = strings.TrimSpace(c.FallbackIP)
	if c.FallbackIP == "" {
		c.FallbackIP = defaults.fallbackIP
	}
	c.HTTPDNSToken = strings.TrimSpace(c.HTTPDNSToken)
	if len(c.HTTPDNSBootstrapIPs) == 0 {
		c.HTTPDNSBootstrapIPs = []string{DefaultHTTPDNSBootstrapIP1, DefaultHTTPDNSBootstrapIP2}
	}
	c.TuringChannelID = strings.TrimSpace(c.TuringChannelID)
	if c.TuringChannelID == "" {
		c.TuringChannelID = defaults.turingChannelID
	}
	c.TuringOverseaChannelID = strings.TrimSpace(c.TuringOverseaChannelID)
	if c.TuringOverseaChannelID == "" {
		c.TuringOverseaChannelID = defaults.turingOverseaChannelID
	}
	c.TuringServerURL = strings.TrimSpace(c.TuringServerURL)
	if c.TuringServerURL == "" {
		c.TuringServerURL = defaults.turingServerURL
	}
	if c.DeviceWaitScenario <= 0 {
		c.DeviceWaitScenario = defaults.deviceWaitScenario
	}
	if c.DeviceWaitDefault <= 0 {
		c.DeviceWaitDefault = defaults.deviceWaitDefault
	}
	if c.DeviceInitWait <= 0 {
		c.DeviceInitWait = defaults.deviceInitWait
	}
	if c.DeviceTotalWait <= 0 {
		c.DeviceTotalWait = defaults.deviceTotalWait
	}
	if c.DeviceTotalWait > 0 && c.DeviceTotalWait < c.DeviceInitWait {
		c.DeviceTotalWait = c.DeviceInitWait
	}
	c.DeviceToken = strings.TrimSpace(c.DeviceToken)
	c.DeviceTokenFile = strings.TrimSpace(c.DeviceTokenFile)
	// 无效标记一律丢弃，避免把任意文本写进请求头。
	c.DeviceTokenUnavailable = strings.TrimSpace(c.DeviceTokenUnavailable)
	if !deviceTokenMarkers[c.DeviceTokenUnavailable] {
		c.DeviceTokenUnavailable = ""
	}
	c.DeviceID = strings.TrimSpace(c.DeviceID)
	c.DeviceIDFile = strings.TrimSpace(c.DeviceIDFile)
	if c.AccountMinInterval < 0 {
		c.AccountMinInterval = 0
	}
	return c
}

// Normalize 返回补齐默认值与规整后的配置，供设置页展示当前生效值。
func (c Config) Normalize() Config {
	return c.withDefaults()
}

func normalizePrefix(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultPrefixPath
	}
	if !strings.HasPrefix(raw, "/") {
		raw = "/" + raw
	}
	return strings.TrimRight(raw, "/")
}

// UpstreamError 描述上游返回的非预期响应；Code 为业务码，0 表示缺失。
type UpstreamError struct {
	Method string
	Path   string
	Status int
	Code   int
	Msg    string
}

func (e *UpstreamError) Error() string {
	detail := fmt.Sprintf("HTTP %d", e.Status)
	if e.Code != 0 {
		detail += fmt.Sprintf(" code=%d", e.Code)
	}
	if e.Msg != "" {
		detail += ": " + e.Msg
	}
	return fmt.Sprintf("buddy: %s %s: %s", e.Method, e.Path, detail)
}

// envelope 是上游统一响应信封：{"code":n,"msg":"...","data":{...}}。
type envelope struct {
	Code    *int            `json:"code"`
	Msg     string          `json:"msg"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

// Client 是 WorkBuddy 账号鉴权的上游客户端。
// 除 http 外的运行时状态都是指针，复制 Client 时各副本共享同一份熔断、节奏与设备状态。
type Client struct {
	cfg    Config
	http   *http.Client
	domain string
	router *Router
	pacer  *Pacer
	tokens *deviceTokenSource
	device *deviceIdentity
}

// NewClient 构造客户端；httpClient 为 nil 时使用 30 秒超时的默认客户端。
// 传入的客户端不会被修改：内部用它的副本，并套上设备令牌传输层。
func NewClient(cfg Config, httpClient *http.Client) *Client {
	cfg = cfg.withDefaults()
	if httpClient == nil {
		httpClient = egress.NewHTTPClient(30 * time.Second)
	}
	c := &Client{cfg: cfg, domain: hostOf(cfg.Endpoint)}
	c.http = c.wrapClient(httpClient)
	c.router = NewRouter(cfg.Circuit)
	c.pacer = NewPacer(cfg.AccountMinInterval)
	tokens := newDeviceTokenSource(cfg.DeviceToken, cfg.DeviceTokenFile)
	tokens.turing = turingSourceFromConfig(cfg)
	device := newDeviceIdentity(cfg.DeviceID, cfg.DeviceIDFile)
	c.tokens, c.device = &tokens, &device
	return c
}

// Config 返回生效配置（含默认值）。
func (c *Client) Config() Config { return c.cfg }

// SetAccountMinInterval 热更新同一账号两次上游调用的最小间隔。
func (c *Client) SetAccountMinInterval(interval time.Duration) {
	if c == nil || c.pacer == nil {
		return
	}
	c.pacer.SetInterval(interval)
}

// Domain 返回 endpoint 的 authority，用于 X-Domain。
func (c *Client) Domain() string { return c.domain }

// Endpoints 返回故障转移的候选来源，首选来源在前。
func (c *Client) Endpoints() []string { return append([]string(nil), c.cfg.Endpoints...) }

// PreferredEndpoint 返回请求的首选来源：最近一次正常应答的来源，没有记录时用配置的接口地址。
func (c *Client) PreferredEndpoint() string { return c.router.LastHealthy(c.cfg.Endpoint) }

// Router 返回熔断路由器，供诊断与测试调整时钟。
func (c *Client) Router() *Router { return c.router }

func (c *Client) path(suffix string) string {
	return "/v2" + c.cfg.PrefixPath + suffix
}

// anonHeaders 构造不带鉴权与身份头的请求头。
func (c *Client) anonHeaders(domain string) map[string]string {
	headers := map[string]string{
		headerNoAuthorization:  "true",
		headerNoUserID:         "true",
		headerNoEnterpriseID:   "true",
		headerNoDepartmentInfo: "true",
		headerNoTenantID:       "true",
	}
	if d := firstNonEmpty(domain, c.domain); d != "" {
		headers[headerDomain] = d
	}
	return headers
}

// accountHeaders 构造带 Bearer、不带身份头的请求头。
func (c *Client) accountHeaders(accessToken, domain string) map[string]string {
	headers := map[string]string{
		"Authorization":        "Bearer " + accessToken,
		headerNoUserID:         "true",
		headerNoEnterpriseID:   "true",
		headerNoDepartmentInfo: "true",
	}
	if d := firstNonEmpty(domain, c.domain); d != "" {
		headers[headerDomain] = d
	}
	return headers
}

func (c *Client) do(ctx context.Context, method, suffix string, query url.Values, body any, headers map[string]string) (envelope, int, error) {
	target := c.cfg.Endpoint + c.path(suffix)
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	return c.doURL(ctx, method, target, body, headers)
}

// Do 按接口清单向某个上游接口发请求并解析统一响应信封；路径里的 {prefix} 按客户端配置展开。
// 新增接口优先用它：鉴权方式、设备令牌与故障转移都取自清单。
func (c *Client) Do(ctx context.Context, id EndpointID, query url.Values, body any, headers map[string]string) (envelope, int, error) {
	spec, ok := EndpointByID(id)
	if !ok {
		return envelope{}, 0, fmt.Errorf("buddy: unknown endpoint %q", id)
	}
	path := spec.Path()
	if id == EndpointActivityBanner && c.PlatformKind() == PlatformCodeBuddy && len(spec.Paths) > 1 {
		path = spec.Paths[1]
	}
	target := c.cfg.Endpoint + strings.ReplaceAll(path, "{prefix}", c.cfg.PrefixPath)
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	return c.doURL(ctx, spec.Method, target, body, headers)
}

// doURL 向完整地址发起请求并解析统一响应信封；供不走 /v2{prefixPath} 前缀的接口使用。
// 请求会按地址对应的接口清单条目套用鉴权方式、设备令牌与故障转移。
func (c *Client) doURL(ctx context.Context, method, target string, body any, headers map[string]string) (envelope, int, error) {
	var raw []byte
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return envelope{}, 0, fmt.Errorf("buddy: encode request: %w", err)
		}
		raw = encoded
	}
	parsed, err := url.Parse(target)
	if err != nil {
		return envelope{}, 0, fmt.Errorf("buddy: build request: %w", err)
	}
	if parsed.Host == "" {
		return envelope{}, 0, fmt.Errorf("buddy: build request: %s %s has no host", method, target)
	}
	return c.readEnvelope(ctx, method, parsed, raw, headers)
}

// readEnvelope 发送请求并读出统一响应信封。
func (c *Client) readEnvelope(ctx context.Context, method string, target *url.URL, raw []byte, headers map[string]string) (envelope, int, error) {
	spec, known := EndpointForPath(c.cfg.PrefixPath, target.Path)
	kind := c.PlatformKind()
	base := map[string]string{"Accept": "application/json"}
	if raw != nil {
		base["Content-Type"] = "application/json"
	}
	base["User-Agent"] = c.cfg.UserAgent
	if kind == PlatformCodeBuddy {
		// CodeBuddy 非对话请求动态实测：Accept 带 text/plain，POST 的 Content-Type 带 charset，
		// 平台头只含 X-IDE-*/X-Product*/X-Env-ID、X-Request-Trace-Id 与 Connection: close。
		base["Accept"] = "application/json, text/plain, */*"
		if raw != nil {
			base["Content-Type"] = "application/json;charset=UTF-8"
		}
		for key, value := range c.platformRequestHeaders() {
			base[key] = value
		}
		base[headerClientVersion] = c.cfg.ClientVersion
		base[headerClientPlatform] = c.clientPlatform()
		base[headerClientProduct] = c.cfg.ClientProduct
	} else {
		// WorkBuddy 非对话请求动态实测：统一带 X-Request-ID、X-Client-* 与 X-Product，不发 X-IDE-Version。
		base[headerRequestID] = DialogEgressRandomHex32()
		base[headerClientVersion] = c.cfg.ClientVersion
		base[headerClientPlatform] = c.clientPlatform()
		base[headerClientProduct] = c.cfg.ClientProduct
		base[headerProduct] = c.cfg.Product
	}
	for key, value := range headers {
		base[key] = value
	}
	if known {
		base = applyAuthPolicy(spec.Auth, base)
		if kind == PlatformCodeBuddy && spec.ID == EndpointActivityReport {
			// /v2/report 动态实测带 X-Request-ID 与 X-Private-Data: false。
			base[headerRequestID] = DialogEgressRandomHex32()
			base[headerPrivateData] = "false"
		}
		for _, extra := range c.extraHeadersForPath(ctx, spec, target.Path) {
			base[extra.Name] = extra.Value
		}
	}
	var specPtr *EndpointSpec
	if known {
		specPtr = &spec
	}
	resp, _, err := c.exchange(ctx, specPtr, method, target, raw, headerList(base))
	if err != nil {
		return envelope{}, 0, err
	}
	defer resp.Body.Close()
	payload, _ := readLimited(resp.Body)
	var env envelope
	if len(payload) > 0 {
		_ = json.Unmarshal(payload, &env)
	}
	return env, resp.StatusCode, nil
}

// upstreamBodyLimit 是读取上游响应正文的上限。
const upstreamBodyLimit = 1 << 20

func readLimited(r io.Reader) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, upstreamBodyLimit))
}

// extraHeaders 是接口清单里规定的附加请求头。
// 登录建态与官方一致带渠道头、安装标识头、设备列表与设备名；安装标识只在读到后才有。
// 旅行接口是成长中心网页发起的，需要带网页来源头（缺了派出会返回 400 invalid request）；
// 旅行奖励领取另外带产品代码 workbuddy，与官方客户端的 productHeaders 一致。
func (c *Client) extraHeaders(spec EndpointSpec) []Header {
	return c.extraHeadersForPath(context.Background(), spec, spec.Path())
}

// extraHeadersForPath 按实际请求路径决定附加头：WorkBuddy 活动横幅的特化头只在特化路径发送，
// 回退到通用 /v2/activity/banner 时使用通用头。
func (c *Client) extraHeadersForPath(ctx context.Context, spec EndpointSpec, path string) []Header {
	out := []Header{}
	switch spec.ID {
	case EndpointTravelConfig, EndpointTravelStatus, EndpointTravelDepart, EndpointTravelClaim:
		origin := firstNonEmpty(c.cfg.Endpoint, DefaultEndpoint)
		out = append(out,
			Header{Name: "X-Client-Platform", Value: "web"},
			Header{Name: "Origin", Value: origin},
			Header{Name: "Referer", Value: origin + "/profile/growth-center"},
		)
	}
	if spec.ID == EndpointTravelClaim {
		out = append(out, Header{Name: headerProductCode, Value: "workbuddy"})
	}
	// 活动横幅：WorkBuddy 特化路径带桌面标识与产品名；CodeBuddy 通用横幅动态实测不带 X-Product-Code。
	if spec.ID == EndpointActivityBanner || spec.ID == EndpointActivityBannerRead {
		if c.PlatformKind() == PlatformCodeBuddy {
			out = append(out,
				Header{Name: headerIDEType, Value: c.cfg.IDEType},
				Header{Name: headerIDEName, Value: c.cfg.IDEName},
				Header{Name: headerIDEVersion, Value: c.cfg.IDEVersion},
			)
		} else if path == "/v2/activity/workbuddy/banner" {
			out = append(out,
				Header{Name: "User-Agent", Value: "WorkBuddy/" + c.cfg.IDEVersion},
				Header{Name: headerIDEType, Value: c.cfg.IDEType},
				Header{Name: headerIDEName, Value: c.cfg.IDEName},
				Header{Name: headerIDEVersion, Value: c.cfg.IDEVersion},
				Header{Name: headerProduct, Value: c.cfg.IDEName},
			)
		}
	}
	// 消息中心请求固定带产品代码（CodeBuddy 为 codebuddy）。
	switch spec.ID {
	case EndpointMsgCenterSummary, EndpointMsgCenterList, EndpointMsgCenterPending,
		EndpointMsgCenterNotifyShown, EndpointMsgCenterRead:
		out = append(out, Header{Name: headerProductCode, Value: c.ProductCode()})
	}
	if spec.ID != EndpointLoginState {
		return out
	}
	// 登录建态设备头默认按账号稳定派生（有账号上下文时），不再安装级全局，也不再每次建态随机；
	// 平台门控：CodeBuddy 不带渠道头与设备归因列表。
	return append(out, c.deviceHeadersForAccount(deviceAccountFrom(ctx))...)
}

func newUpstreamError(method, suffix string, status int, env envelope) *UpstreamError {
	return &UpstreamError{
		Method: method,
		Path:   suffix,
		Status: status,
		Code:   envelopeCode(env),
		Msg:    firstNonEmpty(env.Msg, env.Message),
	}
}

func envelopeCode(env envelope) int {
	if env.Code == nil {
		return 0
	}
	return *env.Code
}

func hostOf(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	return parsed.Host
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
