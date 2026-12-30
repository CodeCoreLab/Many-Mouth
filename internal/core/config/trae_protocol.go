package config

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Trae 客户端协议默认值（版本、请求头与设备字段对齐官方客户端）。
// 升级 Trae 客户端或上游协议时，优先只改这一份 profile。
const (
	// 2026-12-29 动态观测（Trae CN 3.4.46）：模型/对话通道版本码 20261224，补全/RTC/get_detail_param 等 20260212。
	TraeDefaultAppVersion            = "3.4.46"
	TraeDefaultIDEVersion            = "3.4.46"
	TraeDefaultIDEVersionCode        = "20261224"
	TraeDefaultCompletionVersionCode = "20260212"
	TraeDefaultTronBuildVersion      = "2.3.127174"
	TraeDefaultClientID              = "ono9krqynydwx5"
	TraeDefaultAppID                 = "6eefa01c-1036-4c7e-9ca5-d891f63bfcd8"
	TraeDefaultDesktopUA             = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) TraeCN/1.107.1 Chrome/142.0.7444.235 Electron/39.2.7 Safari/537.36"
	TraeDefaultVSCodeUA              = "VSCode 1.107.1 (Trae CN)"
	TraeDefaultCloudUserAgent        = "TraeClient/TTNet"
	TraeDefaultCheckinDeviceBrand    = "LENOVO 82WM"
	TraeDefaultAuthHost              = "https://api.trae.cn"
	TraeDefaultModelGateway          = "https://trae-api-cn.mchost.guru"
	// 官方统一使用 bootConfig.agent.domain；本机日志观测为 trae-api-cn.mchost.guru。
	// api5-normal.mchost.guru 只是 TTNet final_domain，保留为旧域名回退。
	TraeDefaultUsageAPIHost = "https://trae-api-cn.mchost.guru"
	TraeLegacyUsageAPIHost  = "https://api5-normal.mchost.guru"
	TraeDefaultWebOrigin    = "https://solo.trae.cn"
	// TraeNeptuneValue 是官方客户端固定风控头 x-neptune 的值（3.4.46 抓包恒为该常量）。
	TraeNeptuneValue = "-11|50:51:59:00:09"
	// TraeBootConfigMasticateKey 是官方 boot-config 中 masticate 主密钥的键名。
	TraeBootConfigMasticateKey = "mics_sj3gy"
	// TraeNativeMasterKeyHex 是原生通道 masticate 请求体加密主密钥兜底值。
	TraeNativeMasterKeyHex = "6195f24ca4d430f8a4833de7db8dac37d148a084e7464a351ffa68585c16b955"
	// TraeEventEncryptionProtocolKeyB64 是官方内置 event_encryption 协议密钥。
	TraeEventEncryptionProtocolKeyB64 = "DCnGklhitiasNS18rRtsQ3xVp6bU6QXV+pJeQYIoK3Q="
)

var (
	traeBootConfigMu     sync.RWMutex
	traeBootConfig       = map[string]string{}
	traeBootConfigLoader func() map[string]string
)

// SetTraeBootConfig 更新 boot-config 快照（例如 {"mics_sj3gy": "..."}）。
// 项目未内置客户端 boot-config 文件，由启动方或导入流程按需注入；传 nil 清空。
func SetTraeBootConfig(values map[string]string) {
	copyValues := make(map[string]string, len(values))
	for k, v := range values {
		copyValues[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	traeBootConfigMu.Lock()
	traeBootConfig = copyValues
	traeBootConfigMu.Unlock()
}

// SetTraeBootConfigLoader 设置动态 boot-config 读取函数；每次解析时实时调用。
func SetTraeBootConfigLoader(loader func() map[string]string) {
	traeBootConfigMu.Lock()
	traeBootConfigLoader = loader
	traeBootConfigMu.Unlock()
}

func envFlagEnabled(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func lookupBootConfigJSON(raw, key string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var data map[string]any
	if json.Unmarshal([]byte(raw), &data) != nil {
		return ""
	}
	if v, ok := data[key]; ok {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	// 兼容 boot-config 外层再包一层（如 config/appConfig）。
	var walk func(any) string
	walk = func(node any) string {
		switch m := node.(type) {
		case map[string]any:
			for k, v := range m {
				if k == key {
					if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
						return strings.TrimSpace(s)
					}
				}
			}
			for _, v := range m {
				if found := walk(v); found != "" {
					return found
				}
			}
		case []any:
			for _, v := range m {
				if found := walk(v); found != "" {
					return found
				}
			}
		}
		return ""
	}
	return walk(data)
}

func bootConfigFromEnv(key string) string {
	if raw := strings.TrimSpace(os.Getenv("TRAE_BOOT_CONFIG")); raw != "" {
		if v := lookupBootConfigJSON(raw, key); v != "" {
			return v
		}
	}
	for _, envName := range []string{"TRAE_BOOT_CONFIG_FILE", "TRAE_BOOT_CONFIG_PATH"} {
		if path := strings.TrimSpace(os.Getenv(envName)); path != "" {
			if raw, err := os.ReadFile(path); err == nil {
				if v := lookupBootConfigJSON(string(raw), key); v != "" {
					return v
				}
			}
		}
	}
	name := "TRAE_BOOT_CONFIG_" + strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(key))
	return strings.TrimSpace(os.Getenv(name))
}

func collectBootConfigStrings(node any, out map[string]string) {
	switch v := node.(type) {
	case map[string]any:
		for key, child := range v {
			if s, ok := child.(string); ok {
				key = strings.TrimSpace(key)
				s = strings.TrimSpace(s)
				if key != "" && s != "" {
					out[key] = s
				}
				continue
			}
			collectBootConfigStrings(child, out)
		}
	case []any:
		for _, child := range v {
			collectBootConfigStrings(child, out)
		}
	}
}

func loadTraeBootConfigFromEnv() map[string]string {
	values := map[string]string{}
	if raw := strings.TrimSpace(os.Getenv("TRAE_BOOT_CONFIG")); raw != "" {
		var data map[string]any
		if json.Unmarshal([]byte(raw), &data) == nil {
			collectBootConfigStrings(data, values)
		}
	}
	for _, envName := range []string{"TRAE_BOOT_CONFIG_FILE", "TRAE_BOOT_CONFIG_PATH"} {
		if path := strings.TrimSpace(os.Getenv(envName)); path != "" {
			if raw, err := os.ReadFile(path); err == nil {
				var data map[string]any
				if json.Unmarshal(raw, &data) == nil {
					collectBootConfigStrings(data, values)
				}
			}
		}
	}
	name := "TRAE_BOOT_CONFIG_" + strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(TraeBootConfigMasticateKey))
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		values[TraeBootConfigMasticateKey] = v
	}
	return values
}

func loadBootConfigFile(path string, out map[string]string) {
	path = strings.TrimSpace(path)
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var data map[string]any
	if json.Unmarshal(raw, &data) == nil {
		collectBootConfigStrings(data, out)
	}
}

func localTraeBootConfigPaths(dataDir string) []string {
	var paths []string
	add := func(path string) {
		path = strings.TrimSpace(path)
		if path == "" {
			return
		}
		for _, existing := range paths {
			if existing == path {
				return
			}
		}
		paths = append(paths, path)
	}
	if explicit := strings.TrimSpace(os.Getenv("TRAE_DESKTOP_PRODUCT_JSON")); explicit != "" {
		add(explicit)
	} else if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localAppData != "" {
		add(filepath.Join(localAppData, "Programs", "Trae CN", "resources", "app", "product.json"))
	}
	if dataDir = strings.TrimSpace(dataDir); dataDir != "" {
		add(filepath.Join(dataDir, "trae_boot_config.json"))
		add(filepath.Join(dataDir, "boot-config.json"))
	}
	return paths
}

func loadTraeBootConfigProduction(dataDir string) map[string]string {
	values := map[string]string{}
	for _, path := range localTraeBootConfigPaths(dataDir) {
		loadBootConfigFile(path, values)
	}
	for k, v := range loadTraeBootConfigFromEnv() {
		values[k] = v
	}
	return values
}

// configureTraeBootConfig 在启动加载配置时接入 boot-config 动态读取（mics_sj3gy 等）。
// 保留环境变量覆盖与 nativeMasterKey 的内置默认值兜底；读取失败时不阻断启动。
func configureTraeBootConfig(dataDir string) {
	loader := func() map[string]string { return loadTraeBootConfigProduction(dataDir) }
	SetTraeBootConfig(loader())
	SetTraeBootConfigLoader(loader)
}

// TraeBootConfigValue 按动态 loader > 环境变量/文件 > 快照顺序读取 boot-config 键值。
func TraeBootConfigValue(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	traeBootConfigMu.RLock()
	loader := traeBootConfigLoader
	snapshot := traeBootConfig
	traeBootConfigMu.RUnlock()
	if loader != nil {
		if values := loader(); values != nil {
			if v := strings.TrimSpace(values[key]); v != "" {
				return v
			}
		}
	}
	if v := bootConfigFromEnv(key); v != "" {
		return v
	}
	if snapshot != nil {
		return strings.TrimSpace(snapshot[key])
	}
	return ""
}

// DecodeNativeMasterKey 解析 32 字节原生主密钥：支持 64 位 hex（可带 hex: 前缀）、base64（可带 base64: 前缀）或原始 32 字节字符串。
func DecodeNativeMasterKey(raw string) ([]byte, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "hex:") {
		raw = strings.TrimSpace(raw[4:])
		if key, err := hex.DecodeString(raw); err == nil && len(key) == 32 {
			return key, true
		}
		return nil, false
	}
	if strings.HasPrefix(lower, "base64:") {
		raw = strings.TrimSpace(raw[7:])
	}
	if len(raw) == 64 {
		if key, err := hex.DecodeString(raw); err == nil && len(key) == 32 {
			return key, true
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if key, err := enc.DecodeString(raw); err == nil && len(key) == 32 {
			return key, true
		}
	}
	if len(raw) == 32 {
		return []byte(raw), true
	}
	return nil, false
}

// ValidNativeMasterKey 判断字符串是否能解析为合法的 32 字节主密钥。
func ValidNativeMasterKey(raw string) bool {
	_, ok := DecodeNativeMasterKey(raw)
	return ok
}

// TraeCloudUserAgent 返回官方云端通道 User-Agent（TraeClient/TTNet），支持环境变量覆盖。
func TraeCloudUserAgent() string {
	if v := strings.TrimSpace(os.Getenv("TRAE_CLOUD_USER_AGENT")); v != "" {
		return v
	}
	return TraeDefaultCloudUserAgent
}

// TraeAuthorizedServices 返回 X-Trae-Authorized-Services / connect.authorized_services 的可配置值。
// 官方取值格式未证实；为空时不发送/不携带，保持兼容路径。
func TraeAuthorizedServices() string {
	return strings.TrimSpace(os.Getenv("TRAE_AUTHORIZED_SERVICES"))
}

// TraeExecReviewCapability 返回 X-Trae-Exec-Review-Capability 的可配置值；为空时不发送。
func TraeExecReviewCapability() string {
	return strings.TrimSpace(os.Getenv("TRAE_EXEC_REVIEW_CAPABILITY"))
}

func TraeV3ExecReviewCapability() string {
	if v := strings.TrimSpace(os.Getenv("TRAE_EXEC_REVIEW_CAPABILITY")); v != "" {
		return v
	}
	return "exec_review_v1"
}

func TraeDesktopUserAgent() string {
	if v := strings.TrimSpace(os.Getenv("TRAE_DESKTOP_USER_AGENT")); v != "" {
		return v
	}
	return TraeDefaultDesktopUA
}

func TraeVSCodeUserAgent() string {
	if v := strings.TrimSpace(os.Getenv("TRAE_VSCODE_USER_AGENT")); v != "" {
		return v
	}
	return TraeDefaultVSCodeUA
}

// TraeLegacyTokenHeadersEnabled 控制是否恢复同时投递多份 token 头的旧兼容路径。
func TraeLegacyTokenHeadersEnabled() bool {
	return envFlagEnabled("TRAE_IDE_LEGACY_TOKEN_HEADERS")
}

// TraeActivityRustTimeout 返回可选 x-rust-request-timeout 值；为空时默认不发送。
func TraeActivityRustTimeout() string {
	return strings.TrimSpace(os.Getenv("TRAE_ACTIVITY_RUST_TIMEOUT"))
}

// TraeProfile 是运行时生效的 Trae 协议参数（配置覆盖 + 默认值）。
type TraeProfile struct {
	LoginAppVersion       string
	NativeAppVersion      string
	IDEVersion            string
	IDEVersionCode        string
	CompletionVersionCode string
	ClientID              string
	AppID                 string
	DesktopUA             string
	CheckinDeviceBrand    string
	AuthHost              string
	ModelGateway          string
	UsageAPIHost          string
	WebOrigin             string
}

// DefaultTraeProfile 返回内置协议默认值。
func DefaultTraeProfile() TraeProfile {
	return TraeProfile{
		LoginAppVersion:       TraeDefaultAppVersion,
		NativeAppVersion:      TraeDefaultAppVersion,
		IDEVersion:            TraeDefaultIDEVersion,
		IDEVersionCode:        TraeDefaultIDEVersionCode,
		CompletionVersionCode: TraeDefaultCompletionVersionCode,
		ClientID:              TraeDefaultClientID,
		AppID:                 TraeDefaultAppID,
		DesktopUA:             TraeDefaultDesktopUA,
		CheckinDeviceBrand:    TraeDefaultCheckinDeviceBrand,
		AuthHost:              TraeDefaultAuthHost,
		ModelGateway:          TraeDefaultModelGateway,
		UsageAPIHost:          TraeDefaultUsageAPIHost,
		WebOrigin:             TraeDefaultWebOrigin,
	}
}

func pickProfileValue(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

// TraeProfile 从配置解析生效的协议参数；空字段回退到默认值。
func (c *Config) TraeProfile() TraeProfile {
	p := DefaultTraeProfile()
	if c == nil {
		return p
	}
	p.LoginAppVersion = pickProfileValue(c.LoginAppVersion, p.LoginAppVersion)
	p.NativeAppVersion = pickProfileValue(c.NativeAppVersion, p.NativeAppVersion)
	p.IDEVersion = pickProfileValue(c.IDEVersion, p.IDEVersion)
	p.IDEVersionCode = pickProfileValue(c.IDEVersionCode, p.IDEVersionCode)
	p.CompletionVersionCode = pickProfileValue(c.CompletionVersionCode, p.CompletionVersionCode)
	p.ClientID = pickProfileValue(c.TraeClientID, p.ClientID)
	p.AuthHost = pickProfileValue(c.TraeAuthHost, p.AuthHost)
	p.ModelGateway = pickProfileValue(c.ModelGateway, p.ModelGateway)
	p.UsageAPIHost = pickProfileValue(c.UsageAPIHost, p.UsageAPIHost)
	p.WebOrigin = pickProfileValue(c.TraeWebOrigin, p.WebOrigin)
	return p
}

// ChannelVersionCode 返回通道应发的 VersionCode；空串表示不发该头。
// 上游把 VersionCode 当作模型配置分区键，按通道分别取值。
// ChannelVersionCode 返回通道版本码：IDE / SOLO / AGENT 统一共用 IDEVersionCode。
func (p TraeProfile) ChannelVersionCode(function, channel string) string {
	value := strings.TrimSpace(p.IDEVersionCode)
	if value == "" || value == "0" {
		return ""
	}
	return value
}

// completionVersionCode 返回补全/RTC 等端点的版本码（20260212）；空串表示不发。
func (p TraeProfile) completionVersionCode() string {
	value := strings.TrimSpace(p.CompletionVersionCode)
	if value == "" {
		value = TraeDefaultCompletionVersionCode
	}
	if value == "0" {
		return ""
	}
	return value
}

// EndpointVersionCode 返回指定模型端点应发的 X-App-Version-Code / X-Ide-Version-Code。
// 动态观测（2026-12-26）：get_detail_param、补全/RTC 等用 20260212；
// get_mode_info、batch_get_detail_param、get_skill_detail、super_completion_query、
// solo_hub 与 agent v3 对话用 20261224。未知端点回退通道版本码。
func (p TraeProfile) EndpointVersionCode(endpoint, function, channel string) string {
	switch strings.ToLower(strings.TrimSpace(endpoint)) {
	case "get_detail_param", "code_completion/model_configs", "get_client_config", "startvoicechat", "rtc":
		return p.completionVersionCode()
	case "get_mode_info", "batch_get_detail_param", "get_skill_detail", "super_completion_query", "solo_hub":
		value := strings.TrimSpace(p.IDEVersionCode)
		if value == "" || value == "0" {
		}
		if value == "" || value == "0" {
			return TraeDefaultIDEVersionCode
		}
		return value
	case "agent_v3":
		value := p.ChannelVersionCode(function, channel)
		if value == "" {
			value = strings.TrimSpace(p.IDEVersionCode)
		}
		if value == "" || value == "0" {
			return TraeDefaultIDEVersionCode
		}
		return value
	default:
		return p.ChannelVersionCode(function, channel)
	}
}
