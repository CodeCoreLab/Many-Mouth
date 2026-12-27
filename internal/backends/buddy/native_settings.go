package buddy

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
)

// nativeSettingsKey 是 Buddy 原生上游设置（接口地址、客户端标识与账号调用节奏）在 settings 表中的 key。
// 未保存过时沿用 BUDDY_* 环境变量与官方默认值；地址类字段修改后需重启服务生效。
const nativeSettingsKey = "backend:buddy:native"

// nativeSettings 是设置页「上游配置」保存的原生上游参数；指针为 nil 表示未覆盖，沿用环境变量。
type nativeSettings struct {
	Endpoint           *string   `json:"endpoint,omitempty"`
	Endpoints          *[]string `json:"endpoints,omitempty"`
	PrefixPath         *string   `json:"prefix_path,omitempty"`
	Platform           *string   `json:"platform,omitempty"`
	UserAgent          *string   `json:"user_agent,omitempty"`
	IDEVersion         *string   `json:"ide_version,omitempty"`
	AccountMinInterval *float64  `json:"account_min_interval,omitempty"`

	// 客户端标识。
	AuthType       *string `json:"auth_type,omitempty"`
	IDEType        *string `json:"ide_type,omitempty"`
	IDEName        *string `json:"ide_name,omitempty"`
	Product        *string `json:"product,omitempty"`
	ProductVersion *string `json:"product_version,omitempty"`
	ClientProduct  *string `json:"client_product,omitempty"`
	ClientVersion  *string `json:"client_version,omitempty"`
	EnvID          *string `json:"env_id,omitempty"`

	// 设备/风控。
	Qimei36                   *string `json:"qimei36,omitempty"`
	ClickID                   *string `json:"click_id,omitempty"`
	MediaCode                 *string `json:"media_code,omitempty"`
	DeviceName                *string `json:"device_name,omitempty"`
	FallbackIP                *string `json:"fallback_ip,omitempty"`
	TuringChannelID           *string `json:"turing_channel_id,omitempty"`
	TuringOverseaChannelID    *string `json:"turing_oversea_channel_id,omitempty"`
	TuringServerURL           *string `json:"turing_server_url,omitempty"`
	HTTPDNSBootstrapIPs       *string `json:"httpdns_bootstrap_ips,omitempty"`
	HTTPDNSToken              *string `json:"httpdns_token,omitempty"`
	EnterpriseSkipDeviceToken *bool   `json:"enterprise_skip_device_token,omitempty"`

	// 设备令牌等待预算（秒）。
	DeviceWaitScenario *float64 `json:"device_wait_scenario,omitempty"`
	DeviceWaitDefault  *float64 `json:"device_wait_default,omitempty"`
	DeviceInitWait     *float64 `json:"device_init_wait,omitempty"`
	DeviceTotalWait    *float64 `json:"device_total_wait,omitempty"`
}

// loadNativeSettings 读取已保存的原生上游设置；没有记录时返回空设置。
func (p *Provider) loadNativeSettings(ctx context.Context) nativeSettings {
	var out nativeSettings
	if p == nil || p.db == nil || p.db.Read() == nil {
		return out
	}
	raw, ok, err := p.db.GetSetting(ctx, nativeSettingsKey)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

// saveNativeSettings 保存原生上游设置。
func (p *Provider) saveNativeSettings(ctx context.Context, s nativeSettings) error {
	if p == nil || p.db == nil || p.db.Write() == nil {
		return errors.New("database unavailable")
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return p.db.SetSetting(ctx, nativeSettingsKey, string(raw))
}

// secondsToDuration 把秒数换算成时长；非法值按 0 处理（客户端会回落到默认间隔）。
func secondsToDuration(seconds float64) time.Duration {
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return 0
	}
	return time.Duration(seconds * float64(time.Second))
}

// effectiveNativeConfig 把环境变量与已保存设置合并成生效的原生上游配置。
func (p *Provider) effectiveNativeConfig(ctx context.Context) account.Config {
	cfg := accountConfigFromEnv()
	saved := p.loadNativeSettings(ctx)
	if saved.Endpoint != nil {
		cfg.Endpoint = *saved.Endpoint
		// 自定义接口地址单独使用，不混入官方候选来源（与 BUDDY_ENDPOINT 的语义一致）。
		if strings.TrimSpace(os.Getenv(envPrefix+"ENDPOINTS")) == "" {
			cfg.Endpoints = nil
		}
	}
	if saved.PrefixPath != nil {
		cfg.PrefixPath = *saved.PrefixPath
	}
	if saved.Platform != nil {
		previousKind := account.PlatformKindOf(cfg.Platform)
		cfg.Platform = *saved.Platform
		nextKind := account.PlatformKindOf(cfg.Platform)
		// 只通过设置页切换平台、且没有显式配置地址时，改用新平台的官方默认来源。
		if previousKind != nextKind && saved.Endpoint == nil &&
			strings.TrimSpace(os.Getenv(envPrefix+"ENDPOINT")) == "" && strings.TrimSpace(os.Getenv(envPrefix+"ENDPOINTS")) == "" {
			cfg.Endpoint = ""
			if nextKind == account.PlatformCodeBuddy {
				cfg.Endpoints = append([]string(nil), account.DefaultCodeBuddyEndpoints...)
			} else {
				cfg.Endpoints = append([]string(nil), account.DefaultEndpoints...)
			}
		}
	}
	// 显式保存的候选来源优先于上面的默认来源与自定义地址清空逻辑；
	// 未单独保存 endpoint 时，候选来源的第一项即首选地址。
	if saved.Endpoints != nil && len(*saved.Endpoints) > 0 {
		if saved.Endpoint == nil {
			cfg.Endpoint = ""
		}
		cfg.Endpoints = append([]string(nil), (*saved.Endpoints)...)
	}
	if saved.UserAgent != nil {
		cfg.UserAgent = *saved.UserAgent
	}
	if saved.IDEVersion != nil {
		cfg.IDEVersion = *saved.IDEVersion
	}
	if saved.AuthType != nil {
		cfg.AuthType = *saved.AuthType
	}
	if saved.IDEType != nil {
		cfg.IDEType = *saved.IDEType
	}
	if saved.IDEName != nil {
		cfg.IDEName = *saved.IDEName
	}
	if saved.Product != nil {
		cfg.Product = *saved.Product
	}
	if saved.ProductVersion != nil {
		cfg.ProductVersion = *saved.ProductVersion
	}
	if saved.ClientProduct != nil {
		cfg.ClientProduct = *saved.ClientProduct
	}
	if saved.ClientVersion != nil {
		cfg.ClientVersion = *saved.ClientVersion
	}
	if saved.EnvID != nil {
		cfg.EnvID = *saved.EnvID
	}
	if saved.Qimei36 != nil {
		cfg.Qimei36 = *saved.Qimei36
	}
	if saved.ClickID != nil {
		cfg.ClickID = *saved.ClickID
	}
	if saved.MediaCode != nil {
		cfg.MediaCode = *saved.MediaCode
	}
	if saved.DeviceName != nil {
		cfg.DeviceName = *saved.DeviceName
	}
	if saved.FallbackIP != nil {
		cfg.FallbackIP = *saved.FallbackIP
	}
	if saved.TuringChannelID != nil {
		cfg.TuringChannelID = *saved.TuringChannelID
	}
	if saved.TuringOverseaChannelID != nil {
		cfg.TuringOverseaChannelID = *saved.TuringOverseaChannelID
	}
	if saved.TuringServerURL != nil {
		cfg.TuringServerURL = *saved.TuringServerURL
	}
	if saved.HTTPDNSToken != nil {
		cfg.HTTPDNSToken = *saved.HTTPDNSToken
	}
	if saved.HTTPDNSBootstrapIPs != nil {
		cfg.HTTPDNSBootstrapIPs = splitListText(*saved.HTTPDNSBootstrapIPs)
	}
	if saved.EnterpriseSkipDeviceToken != nil {
		cfg.EnterpriseSkipDeviceToken = *saved.EnterpriseSkipDeviceToken
	}
	if saved.DeviceWaitScenario != nil {
		cfg.DeviceWaitScenario = secondsToDuration(*saved.DeviceWaitScenario)
	}
	if saved.DeviceWaitDefault != nil {
		cfg.DeviceWaitDefault = secondsToDuration(*saved.DeviceWaitDefault)
	}
	if saved.DeviceInitWait != nil {
		cfg.DeviceInitWait = secondsToDuration(*saved.DeviceInitWait)
	}
	if saved.DeviceTotalWait != nil {
		cfg.DeviceTotalWait = secondsToDuration(*saved.DeviceTotalWait)
	}
	if saved.AccountMinInterval != nil {
		cfg.AccountMinInterval = secondsToDuration(*saved.AccountMinInterval)
	}
	return cfg.Normalize()
}

// splitListText 把逗号或换行分隔的文本拆成去空去重的列表。
func splitListText(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r'
	})
	out := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, part := range parts {
		item := strings.TrimSpace(part)
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	return out
}

// enterpriseSkipDeviceToken 返回生效的跳过设备令牌策略（CodeBuddy 平台默认开启）。
func enterpriseSkipDeviceToken(cfg account.Config) bool {
	return cfg.EnterpriseSkipDeviceToken || account.PlatformKindOf(cfg.Platform) == account.PlatformCodeBuddy
}

// effectiveMinIntervalSeconds 返回设置页显示的账号最小调用间隔（秒）：未保存过时沿用环境变量或默认 1 秒。
func (p *Provider) effectiveMinIntervalSeconds(ctx context.Context) float64 {
	interval := p.effectiveNativeConfig(ctx).AccountMinInterval
	if interval <= 0 {
		interval = account.DefaultAccountInterval
	}
	if interval > account.MaxPaceWait {
		interval = account.MaxPaceWait
	}
	return float64(int64(interval.Seconds()*100+0.5)) / 100
}

// applyNativeSettings 让账号最小调用间隔在不重启的情况下立即生效。
func (p *Provider) applyNativeSettings(ctx context.Context) {
	if p == nil || p.acctClient == nil {
		return
	}
	saved := p.loadNativeSettings(ctx)
	if saved.AccountMinInterval != nil {
		p.acctClient.SetAccountMinInterval(secondsToDuration(*saved.AccountMinInterval))
		return
	}
	p.acctClient.SetAccountMinInterval(secondsToDuration(p.effectiveMinIntervalSeconds(ctx)))
}

// nativeUpstreamPayload 返回设置页展示的原生上游信息（当前运行中的地址、候选来源与设备令牌状态）。
func (p *Provider) nativeUpstreamPayload() map[string]any {
	var cfg account.Config
	if p != nil && p.acctClient != nil {
		cfg = p.acctClient.Config()
	} else {
		cfg = accountConfigFromEnv().Normalize()
	}
	endpoints := append([]string(nil), cfg.Endpoints...)
	accountMinInterval := cfg.AccountMinInterval
	if p != nil && p.acctClient != nil {
		accountMinInterval = p.acctClient.AccountMinInterval()
	}
	if accountMinInterval <= 0 {
		accountMinInterval = account.DefaultAccountInterval
	}
	return map[string]any{
		"endpoint":                     cfg.Endpoint,
		"endpoints":                    endpoints,
		"prefix_path":                  cfg.PrefixPath,
		"platform":                     cfg.Platform,
		"platform_kind":                string(account.PlatformKindOf(cfg.Platform)),
		"auth_type":                    cfg.AuthType,
		"user_agent":                   cfg.UserAgent,
		"ide_version":                  cfg.IDEVersion,
		"ide_type":                     cfg.IDEType,
		"ide_name":                     cfg.IDEName,
		"product":                      cfg.Product,
		"product_version":              cfg.ProductVersion,
		"client_product":               cfg.ClientProduct,
		"client_version":               cfg.ClientVersion,
		"env_id":                       cfg.EnvID,
		"turing_channel_id":            cfg.TuringChannelID,
		"turing_oversea_channel_id":    cfg.TuringOverseaChannelID,
		"turing_server_url":            cfg.TuringServerURL,
		"fallback_ip":                  cfg.FallbackIP,
		"httpdns_bootstrap_ips":        cfg.HTTPDNSBootstrapIPs,
		"httpdns_token_set":            cfg.HTTPDNSToken != "",
		"qimei36_set":                  cfg.Qimei36 != "",
		"click_id":                     cfg.ClickID,
		"media_code":                   cfg.MediaCode,
		"device_name":                  cfg.DeviceName,
		"device_wait_scenario":         cfg.DeviceWaitScenario.Seconds(),
		"device_wait_default":          cfg.DeviceWaitDefault.Seconds(),
		"device_init_wait":             cfg.DeviceInitWait.Seconds(),
		"device_total_wait":            cfg.DeviceTotalWait.Seconds(),
		"enterprise_skip_device_token": enterpriseSkipDeviceToken(cfg),
		"account_min_interval":         accountMinInterval.Seconds(),
		"device_token_set":             cfg.DeviceToken != "" || cfg.DeviceTokenFile != "",
		"device_token_unavailable":     cfg.DeviceTokenUnavailable,
		"device_id":                    cfg.DeviceID,
		"device_id_file":               cfg.DeviceIDFile,
		"capabilities":                 p.capabilitiesPayload(cfg),
	}
}

// capabilitiesPayload 返回平台能力配置（模型/工具/agent 数量、设备令牌策略与错误码）。
func (p *Provider) capabilitiesPayload(cfg account.Config) map[string]any {
	c := account.NewClient(cfg, nil)
	caps := c.PlatformCapabilities()
	return map[string]any{
		"model_count":                  caps.ModelCount,
		"tool_count":                   caps.ToolCount,
		"agent_count":                  caps.AgentCount,
		"enterprise_skip_device_token": caps.EnterpriseSkipDeviceToken,
		"device_init_wait_seconds":     caps.DeviceInitWait.Seconds(),
		"device_total_wait_seconds":    caps.DeviceTotalWait.Seconds(),
		"device_token_error_codes":     caps.DeviceTokenErrorCodes,
	}
}
