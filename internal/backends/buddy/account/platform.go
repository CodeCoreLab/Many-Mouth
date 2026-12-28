package account

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// PlatformKind 是原生账号上游的平台分支：默认 WorkBuddy，可切换到 CodeBuddy CN。
type PlatformKind string

const (
	// PlatformWorkBuddy 是 WorkBuddy 桌面/CLI 平台。
	PlatformWorkBuddy PlatformKind = "workbuddy"
	// PlatformCodeBuddy 是 CodeBuddy CN（CodeBuddy IDE）平台。
	PlatformCodeBuddy PlatformKind = "codebuddy"
)

// CodeBuddy CN 与 WorkBuddy 的平台常量。
const (
	// DefaultCodeBuddyEndpoint 是 CodeBuddy CN 的默认上游地址。
	DefaultCodeBuddyEndpoint = "https://copilot.tencent.com"
	// DefaultCodeBuddyPlatform 是 CodeBuddy 登录建态使用的 platform 参数。
	DefaultCodeBuddyPlatform = "ide"
	// DefaultWorkBuddyAuthType 是 WorkBuddy 的认证类型。
	DefaultWorkBuddyAuthType = "account-scoped-external-link"
	// DefaultCodeBuddyAuthType 是 CodeBuddy 的认证类型。
	DefaultCodeBuddyAuthType = "external-link-v2"
	// DefaultWorkBuddyUserAgent 是 WorkBuddy 官方双段 UA。
	DefaultWorkBuddyUserAgent = "WorkBuddy/5.13.2 WorkBuddy/5.13.2 CLI/2.185.0"
	// DefaultCodeBuddyUserAgent 是 CodeBuddy 非对话后端请求的默认 UA（动态实测）。
	DefaultCodeBuddyUserAgent = "CodeBuddyIDE/5.1.1 CodeBuddy/5.1.1"
	// DefaultCodeBuddyChatUserAgent 是 CodeBuddy 对话请求的默认 UA（动态实测，带 Agent/CBC 段）。
	DefaultCodeBuddyChatUserAgent = "CodeBuddyIDE/5.1.1 CodeBuddy/5.1.1 Agent/CBC/0.2.0-snapshot-714220af3889215050c0d2e03f6803edebd59e51"
	// DefaultCodeBuddyIDEVersion 是 CodeBuddy IDE 的默认版本。
	DefaultCodeBuddyIDEVersion = "5.1.1"
	// DefaultCodeBuddyIDEType 是 CodeBuddy 的 IDE 标识。
	DefaultCodeBuddyIDEType = "CodeBuddyIDE"
	// DefaultCodeBuddyProductVersion 是 CodeBuddy 的产品版本。
	DefaultCodeBuddyProductVersion = "5.1.1"
	// DefaultCodeBuddyClientProduct 是 CodeBuddy 后端请求的客户端产品标识（main.js buddycn）。
	DefaultCodeBuddyClientProduct = "buddycn"
	// DefaultCodeBuddyClientVersion 是 CodeBuddy 后端请求的客户端版本。
	DefaultCodeBuddyClientVersion = "5.1.1"
	// DefaultCodeBuddyChatClientProduct / DefaultCodeBuddyChatClientVersion 是 CodeBuddy 对话请求的客户端标识。
	DefaultCodeBuddyChatClientProduct = "CodeBuddy"
	DefaultCodeBuddyChatClientVersion = "2.191.3"
	// DefaultWorkBuddyClientProduct 是 WorkBuddy 的客户端产品标识。
	DefaultWorkBuddyClientProduct = "WorkBuddy"
	// DefaultWorkBuddyHarnessVersion / DefaultCodeBuddyHarnessVersion 是 extra_vars.harnessMetadata 的 harnessVersion。
	DefaultWorkBuddyHarnessVersion = "2.185.0"
	DefaultCodeBuddyHarnessVersion = "2.191.3"
	// DefaultWorkBuddyTuringChannelID 是 WorkBuddy 的 Turing 渠道号。
	DefaultWorkBuddyTuringChannelID = "109144"
	// DefaultCodeBuddyTuringChannelID 是 CodeBuddy 国内 Turing 渠道号。
	DefaultCodeBuddyTuringChannelID = "109137"
	// DefaultCodeBuddyTuringOverseaChannelID 是 CodeBuddy 海外 Turing 渠道号。
	DefaultCodeBuddyTuringOverseaChannelID = "400101"
	// DefaultCodeBuddyTuringServerURL 是 CodeBuddy 海外 Turing 服务地址。
	DefaultCodeBuddyTuringServerURL = "https://sg.turingfraud.net"
	// DefaultFallbackIP 是官方 NetworkFailover 的兜底 IP。
	DefaultFallbackIP = "162.14.3.241"
	// DefaultDeviceWaitScenario 是令牌签发/刷新/签到场景的设备令牌等待上限。
	DefaultDeviceWaitScenario = 2 * time.Second
	// DefaultDeviceWaitDefault 是其余接口的设备令牌等待上限。
	DefaultDeviceWaitDefault = 3 * time.Second
	// DefaultCodeBuddyInitWait 是 CodeBuddy Turing SDK 初始化等待上限。
	DefaultCodeBuddyInitWait = 11 * time.Second
	// DefaultCodeBuddyTotalWait 是 CodeBuddy 设备令牌整次获取上限。
	DefaultCodeBuddyTotalWait = 22 * time.Second
	// DefaultHTTPDNSBootstrapIP1 / DefaultHTTPDNSBootstrapIP2 是官方 HTTPDNS 引导 IP。
	DefaultHTTPDNSBootstrapIP1 = "119.29.29.99"
	DefaultHTTPDNSBootstrapIP2 = "119.28.28.99"
	// DefaultMediaCode 是设备列表里的媒体归因渠道。
	DefaultMediaCode = "yyb"
	// DefaultEnvID 是 CodeBuddy 默认环境标识。
	DefaultEnvID = "production"
	// DefaultProduct 是默认部署类型。
	DefaultProduct = "SaaS"
)

// DefaultCodeBuddyEndpoints 是 CodeBuddy 的默认来源（可信端点）。
var DefaultCodeBuddyEndpoints = []string{DefaultCodeBuddyEndpoint}

// PlatformKindOf 把平台选择值归一为平台类型：默认 WorkBuddy。
func PlatformKindOf(raw string) PlatformKind {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "codebuddy", "code-buddy", "codebuddyide", "codebuddy-ide", "codebuddycn", "ide":
		return PlatformCodeBuddy
	}
	return PlatformWorkBuddy
}

// wirePlatform 返回登录建态等请求使用的 platform 参数。
func wirePlatform(kind PlatformKind) string {
	if kind == PlatformCodeBuddy {
		return DefaultCodeBuddyPlatform
	}
	return DefaultPlatform
}

// platformDefaults 是各平台在配置留空时使用的默认值。
type platformDefaults struct {
	endpoint               string
	endpoints              []string
	userAgent              string
	ideVersion             string
	ideType                string
	ideName                string
	authType               string
	product                string
	productVersion         string
	clientProduct          string
	clientVersion          string
	chatUserAgent          string
	chatClientProduct      string
	chatClientVersion      string
	harnessVersion         string
	envID                  string
	mediaCode              string
	fallbackIP             string
	turingChannelID        string
	turingOverseaChannelID string
	turingServerURL        string
	deviceWaitScenario     time.Duration
	deviceWaitDefault      time.Duration
	deviceInitWait         time.Duration
	deviceTotalWait        time.Duration
}

func defaultsFor(kind PlatformKind) platformDefaults {
	if kind == PlatformCodeBuddy {
		return platformDefaults{
			endpoint: DefaultCodeBuddyEndpoint, endpoints: append([]string(nil), DefaultCodeBuddyEndpoints...),
			userAgent: DefaultCodeBuddyUserAgent, chatUserAgent: DefaultCodeBuddyChatUserAgent, ideVersion: DefaultCodeBuddyIDEVersion,
			ideType: DefaultCodeBuddyIDEType, ideName: DefaultCodeBuddyIDEType,
			authType: DefaultCodeBuddyAuthType, product: DefaultProduct,
			productVersion: DefaultCodeBuddyProductVersion, clientProduct: DefaultCodeBuddyClientProduct,
			clientVersion: DefaultCodeBuddyClientVersion, chatClientProduct: DefaultCodeBuddyChatClientProduct,
			chatClientVersion: DefaultCodeBuddyChatClientVersion, harnessVersion: DefaultCodeBuddyHarnessVersion,
			envID: DefaultEnvID, mediaCode: DefaultMediaCode,
			fallbackIP: "", turingChannelID: DefaultCodeBuddyTuringChannelID,
			turingOverseaChannelID: DefaultCodeBuddyTuringOverseaChannelID, turingServerURL: DefaultCodeBuddyTuringServerURL,
			deviceWaitScenario: DefaultCodeBuddyInitWait, deviceWaitDefault: DefaultCodeBuddyInitWait,
			deviceInitWait: DefaultCodeBuddyInitWait, deviceTotalWait: DefaultCodeBuddyTotalWait,
		}
	}
	return platformDefaults{
		endpoint: DefaultEndpoint, endpoints: append([]string(nil), DefaultEndpoints...),
		userAgent: DefaultWorkBuddyUserAgent, chatUserAgent: DefaultWorkBuddyUserAgent, ideVersion: DefaultIDEVersion,
		ideType: DefaultIDEType, ideName: DefaultIDEName,
		authType: DefaultWorkBuddyAuthType, product: DefaultProduct,
		productVersion: DefaultIDEVersion, clientProduct: DefaultWorkBuddyClientProduct,
		clientVersion: DefaultIDEVersion, chatClientProduct: DefaultWorkBuddyClientProduct,
		chatClientVersion: DefaultIDEVersion, harnessVersion: DefaultWorkBuddyHarnessVersion,
		envID: DefaultEnvID, mediaCode: DefaultMediaCode,
		fallbackIP: DefaultFallbackIP, turingChannelID: DefaultWorkBuddyTuringChannelID,
		turingOverseaChannelID: DefaultWorkBuddyTuringChannelID, turingServerURL: "",
		deviceWaitScenario: DefaultDeviceWaitScenario, deviceWaitDefault: DefaultDeviceWaitDefault,
		deviceInitWait: DefaultDeviceWaitScenario, deviceTotalWait: DefaultDeviceWaitDefault,
	}
}

// PlatformCapabilities 是平台能力元数据：模型/工具/agent 数量与设备策略。
// 目录内容按平台动态加载；这里只给出静态可确认的能力配置，不编造模型列表。
type PlatformCapabilities struct {
	Kind                      PlatformKind  `json:"kind"`
	Platform                  string        `json:"platform"`
	AuthType                  string        `json:"auth_type"`
	ModelCount                int           `json:"model_count"`
	ToolCount                 int           `json:"tool_count"`
	AgentCount                int           `json:"agent_count"`
	TuringChannelID           string        `json:"turing_channel_id"`
	TuringOverseaChannelID    string        `json:"turing_oversea_channel_id"`
	TuringServerURL           string        `json:"turing_server_url"`
	DeviceInitWait            time.Duration `json:"device_init_wait"`
	DeviceTotalWait           time.Duration `json:"device_total_wait"`
	EnterpriseSkipDeviceToken bool          `json:"enterprise_skip_device_token"`
	DeviceTokenErrorCodes     []string      `json:"device_token_error_codes"`
}

// PlatformKind 返回客户端当前平台类型。
func (c *Client) PlatformKind() PlatformKind {
	if c == nil {
		return PlatformWorkBuddy
	}
	return PlatformKindOf(c.cfg.Platform)
}

// AuthType 返回当前平台的认证类型。
func (c *Client) AuthType() string {
	if c == nil {
		return DefaultWorkBuddyAuthType
	}
	return c.cfg.AuthType
}

// ChatPath 返回对话接口路径；两个平台都是 /v2/chat/completions。
func (c *Client) ChatPath() string { return "/v2/chat/completions" }

// ActivityBannerPath 返回活动横幅读取路径：WorkBuddy 保留 workbuddy 路径，CodeBuddy 使用通用路径。
func (c *Client) ActivityBannerPath() string {
	if c != nil && c.PlatformKind() == PlatformCodeBuddy {
		return "/v2/activity/banner"
	}
	return "/v2/activity/workbuddy/banner"
}

// ProductCode 返回平台产品代码：CodeBuddy 为 codebuddy，WorkBuddy 为 workbuddy。
func (c *Client) ProductCode() string {
	if c != nil && c.PlatformKind() == PlatformCodeBuddy {
		return "codebuddy"
	}
	return "workbuddy"
}

// EnterpriseSkipDeviceTokenEnabled 返回企业账号是否跳过设备令牌。
func (c *Client) EnterpriseSkipDeviceTokenEnabled() bool {
	if c == nil {
		return false
	}
	return c.cfg.EnterpriseSkipDeviceToken || c.PlatformKind() == PlatformCodeBuddy
}

// PlatformCapabilities 返回平台能力配置。
func (c *Client) PlatformCapabilities() PlatformCapabilities {
	kind := PlatformWorkBuddy
	cfg := Config{}.withDefaults()
	if c != nil {
		kind = c.PlatformKind()
		cfg = c.cfg
	}
	if kind == PlatformCodeBuddy {
		return PlatformCapabilities{
			Kind: kind, Platform: cfg.Platform, AuthType: cfg.AuthType,
			ModelCount: 36, ToolCount: 47, AgentCount: 24,
			TuringChannelID: cfg.TuringChannelID, TuringOverseaChannelID: cfg.TuringOverseaChannelID,
			TuringServerURL: cfg.TuringServerURL,
			DeviceInitWait:  cfg.DeviceInitWait, DeviceTotalWait: cfg.DeviceTotalWait,
			EnterpriseSkipDeviceToken: c.EnterpriseSkipDeviceTokenEnabled(),
			DeviceTokenErrorCodes:     []string{"sdk_not_initialized", "empty_token"},
		}
	}
	return PlatformCapabilities{
		Kind: kind, Platform: cfg.Platform, AuthType: cfg.AuthType,
		ModelCount: 58, ToolCount: 67, AgentCount: 21,
		TuringChannelID: cfg.TuringChannelID, TuringOverseaChannelID: cfg.TuringOverseaChannelID,
		TuringServerURL: cfg.TuringServerURL,
		DeviceInitWait:  cfg.DeviceWaitScenario, DeviceTotalWait: cfg.DeviceWaitDefault,
		EnterpriseSkipDeviceToken: c.EnterpriseSkipDeviceTokenEnabled(),
		DeviceTokenErrorCodes:     []string{"TIMEOUT", "TURING_DISABLED", "TURING_NOT_CONFIGURED", "TURING_PENDING", "TURING_STOPPED", "TURING_UNAVAILABLE", "TURING_LOOKUP_TIMEOUT", "TURING_LOOKUP_FAILED"},
	}
}

// deviceWaitPolicy 返回一次请求的设备令牌等待预算与超时标记。
// WorkBuddy：场景 2 秒（TIMEOUT），其余 3 秒（不带标记）；
// CodeBuddy：初始化等待 11 秒、总上限 22 秒，超时按错误码标记（没有 TIMEOUT）。
func (c *Client) deviceWaitPolicy(class DeviceWaitClass) (initWait, totalWait time.Duration, timeoutMarker string) {
	if c.PlatformKind() == PlatformCodeBuddy {
		initWait, totalWait = c.cfg.DeviceInitWait, c.cfg.DeviceTotalWait
		if totalWait < initWait {
			totalWait = initWait
		}
		if class == DeviceWaitScenario {
			return initWait, totalWait, "sdk_not_initialized"
		}
		return initWait, totalWait, "empty_token"
	}
	if class == DeviceWaitScenario {
		return c.cfg.DeviceWaitScenario, c.cfg.DeviceWaitScenario, "TIMEOUT"
	}
	return c.cfg.DeviceWaitDefault, c.cfg.DeviceWaitDefault, ""
}

// waitDeviceToken 在预算内轮询设备令牌（按请求上下文所属账号隔离）；调用方取消时立刻返回。
func (c *Client) waitDeviceToken(ctx context.Context, initWait, totalWait time.Duration) string {
	if token := c.deviceToken(ctx); token != "" {
		return token
	}
	if totalWait <= 0 {
		return ""
	}
	deadline := time.Now().Add(totalWait)
	interval := 25 * time.Millisecond
	if totalWait < interval {
		interval = totalWait
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ""
		case <-ticker.C:
			if token := c.deviceToken(ctx); token != "" {
				return token
			}
			if !time.Now().Before(deadline) {
				return ""
			}
		}
	}
}

// skipDeviceTokenForRequest 判断企业账号是否应跳过设备令牌（CodeBuddy 官方行为）。
func (c *Client) skipDeviceTokenForRequest(req *http.Request) bool {
	if !c.EnterpriseSkipDeviceTokenEnabled() {
		return false
	}
	return strings.TrimSpace(req.Header.Get(headerEnterpriseID)) != ""
}

// officialFallbackHosts 是官方 NetworkFailover 中的第一方域名：只有这些域名 DNS 解析失败时才走兜底 IP。
var officialFallbackHosts = map[string]bool{
	"www.workbuddy.cn":    true,
	"copilot.tencent.com": true,
	"wb.tencentbuddy.com": true,
}

// fallbackIPForHost 返回官方兜底 IP；只对官方第一方主机的非 IP 地址生效。
func (c *Client) fallbackIPForHost(host string) string {
	if c == nil || strings.TrimSpace(c.cfg.FallbackIP) == "" {
		return ""
	}
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" || host == "localhost" || isIPAddress(host) {
		return ""
	}
	if !officialFallbackHosts[host] {
		return ""
	}
	for _, origin := range c.cfg.Endpoints {
		if strings.EqualFold(hostOf(origin), host) {
			return c.cfg.FallbackIP
		}
	}
	if strings.EqualFold(hostOf(c.cfg.Endpoint), host) {
		return c.cfg.FallbackIP
	}
	return ""
}

func isIPAddress(host string) bool {
	for _, ch := range host {
		if (ch < '0' || ch > '9') && ch != '.' && ch != ':' && ch != '[' && ch != ']' {
			return false
		}
	}
	return true
}

// clientPlatform 返回本客户端出站自报的平台（X-Client-Platform）。
// 配置了 ClientPlatform 时以配置为准；否则固定报 windows —— 本客户端模拟的是
// Windows 桌面端 5.13.2（带设备令牌），官方 5.13.2 没有 Linux 版，在 Linux
// 服务器上跑时不能按宿主 GOOS 报 linux，否则会形成「自称 linux 却带设备令牌」
// 的不一致指纹，正是上游会判成「设备令牌缺失的可疑客户端」的那类。
func (c *Client) clientPlatform() string {
	if c != nil {
		if v := strings.ToLower(strings.TrimSpace(c.cfg.ClientPlatform)); v != "" {
			return v
		}
	}
	return "windows"
}

// ChatUserAgent 返回对话请求使用的 User-Agent；未单独配置时回退到平台默认对话 UA。
func (c *Client) chatUserAgent() string {
	if c == nil {
		return DefaultWorkBuddyUserAgent
	}
	if ua := strings.TrimSpace(c.cfg.ChatUserAgent); ua != "" {
		return ua
	}
	if c.PlatformKind() == PlatformCodeBuddy {
		return DefaultCodeBuddyChatUserAgent
	}
	return firstNonEmpty(strings.TrimSpace(c.cfg.UserAgent), DefaultWorkBuddyUserAgent)
}

// HarnessVersionFor 返回平台对应的 harnessMetadata.harnessVersion。
func HarnessVersionFor(kind PlatformKind) string {
	if kind == PlatformCodeBuddy {
		return DefaultCodeBuddyHarnessVersion
	}
	return DefaultWorkBuddyHarnessVersion
}

// platformRequestHeaders 返回 CodeBuddy 非对话请求的平台标识头：
// 动态实测只带 X-IDE-*/X-Product*/X-Env-ID、X-Request-Trace-Id(UUID36) 与 Connection: close，
// 不含完整 W3C/B3 追踪头，也不含 x-codebuddy-request。
func (c *Client) platformRequestHeaders() map[string]string {
	return map[string]string{
		headerIDEType:        c.cfg.IDEType,
		headerIDEName:        c.cfg.IDEName,
		headerIDEVersion:     c.cfg.IDEVersion,
		headerProduct:        c.cfg.Product,
		headerProductVersion: c.cfg.ProductVersion,
		headerEnvID:          c.cfg.EnvID,
		headerRequestTraceID: newUUID(),
		"Connection":         "close",
	}
}

// deviceIDListHeader 构造 WorkBuddy 登录建态的设备归因列表 JSON（账号为空时以安装标识为 seed）。
func (c *Client) deviceIDListHeader() string {
	return c.deviceIDListHeaderFor("", c.deviceIdentityForAccount(""))
}

// deviceIDListHeaderFor 构造 X-Device-Id-List JSON：
// - CodeBuddy 不发送该头（动态实测无此头）；
// - WorkBuddy 仅在配置了 qimei36 或 clickId 时发送，二者皆无时省略整头；
// - mediaCode 只在 clickId 存在时随附（与官方条件一致）；
// - qimei36/clickId 按账号 seed 派生，避免跨账号复用全局配置值。
func (c *Client) deviceIDListHeaderFor(accountID, seed string) string {
	if c.PlatformKind() == PlatformCodeBuddy {
		return ""
	}
	qimei := strings.TrimSpace(c.cfg.Qimei36)
	clickID := strings.TrimSpace(c.cfg.ClickID)
	if qimei == "" && clickID == "" {
		return ""
	}
	seed = strings.TrimSpace(seed)
	if seed == "" {
		seed = strings.TrimSpace(accountID)
	}
	if seed == "" {
		seed = c.deviceIdentityForAccount("")
	}
	payload := struct {
		Qimei36   string `json:"qimei36,omitempty"`
		ClickID   string `json:"clickId,omitempty"`
		MediaCode string `json:"mediaCode,omitempty"`
	}{}
	if qimei != "" {
		payload.Qimei36 = deriveHex("qimei:"+qimei, seed, 36)
	}
	if clickID != "" {
		payload.ClickID = deriveHex("click:"+clickID, seed, 32)
		payload.MediaCode = firstNonEmpty(c.cfg.MediaCode, DefaultMediaCode)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return string(raw)
}

// encodeUserinfo 生成 X-Userinfo 的 Base64 JSON：动态实测只包含 uin 与 token_source。
func encodeUserinfo(uid, uin, tokenSource string) string {
	payload := map[string]string{}
	if value := strings.TrimSpace(firstNonEmpty(uin, uid)); value != "" {
		payload["uin"] = value
	}
	if value := strings.TrimSpace(tokenSource); value != "" {
		payload["token_source"] = value
	}
	if len(payload) == 0 {
		return ""
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(raw)
}
