// Package upstream 协议层参数入口。
// 默认值与 TraeProfile 统一定义在 internal/core/config/trae_protocol.go，
// 这里只负责组装运行时 Endpoints 与兼容导出，避免各文件重复硬编码。
package upstream

import (
	"strings"

	"github.com/many-mouth/many-mouth/internal/core/config"
)

// 协议适配分布：
//   - 账号鉴权/OAuth/设备签名 -> account/oauth.go、account/models.go、account/login_check.go、account/refresher.go
//   - 模型鉴权/目录 -> upstream/catalog.go、upstream/model_catalog.go、upstream/ide_chat.go
//   - 对话鉴权/v3/v5/事件加密 -> upstream/native_agent.go、native_v5*.go、event_encryption.go、provider_native_*.go
//   - 原生工具 -> upstream/tools.go、native_agent.go、native_v5_adapt.go
//   - 活动奖励/签到 -> upstream/activity.go、maintenance/checkin.go
//   - 设备与风控/masticate -> account/models.go、account/aha_register.go、upstream/native_agent.go
//
// 有意偏离官方客户端的点（不要误改回）：
//   - Model/agent VersionCode defaults to 20261222; completion/RTC endpoints use 20260212 (2026-12-26 dynamic capture).
//   - 签到 x-device-id 使用 blake2s(identity, generation) 生成，用于限流后换设备号。
const (
	// 以下常量统一定义在 config/trae_protocol.go，这里仅保留兼容导出。
	DefaultModelGateway          = config.TraeDefaultModelGateway
	DefaultWebAPIBase            = config.TraeDefaultWebAPIBase
	DefaultAuthHost              = config.TraeDefaultAuthHost
	DefaultClientID              = config.TraeDefaultClientID
	DefaultIDEVersion            = config.TraeDefaultIDEVersion
	DefaultIDEVersionCode        = config.TraeDefaultIDEVersionCode
	DefaultSoloVersionCode       = config.TraeDefaultSoloVersionCode
	DefaultCompletionVersionCode = config.TraeDefaultCompletionVersionCode
	DefaultTronBuildVersion      = config.TraeDefaultTronBuildVersion
	DefaultRemoteVersionCode     = config.TraeDefaultRemoteVersionCode
	DefaultWorkVersionCode       = config.TraeDefaultWorkVersionCode
	DefaultAppID                 = config.TraeDefaultAppID
	DefaultWebOrigin             = config.TraeDefaultWebOrigin
	DefaultUsageAPIHost          = config.TraeDefaultUsageAPIHost
	LegacyUsageAPIHost           = config.TraeLegacyUsageAPIHost

	DesktopUA          = config.TraeDefaultDesktopUA
	DefaultVSCodeUA    = config.TraeDefaultVSCodeUA
	DefaultCloudUA     = config.TraeDefaultCloudUserAgent
	CheckinDeviceBrand = config.TraeDefaultCheckinDeviceBrand

	DefaultNativeMasterKeyHex     = config.TraeNativeMasterKeyHex
	EventEncryptionProtocolKeyB64 = config.TraeEventEncryptionProtocolKeyB64
)

// Endpoints 保存上游地址与通道版本码。
type Endpoints struct {
	ModelGateway          string
	WebAPIBase            string
	IDEVersion            string
	IDEVersionCode        string
	SoloVersionCode       string
	CompletionVersionCode string
	RemoteVersionCode     string
	WorkVersionCode       string
	AppID                 string
}

func DefaultEndpoints() Endpoints {
	p := config.DefaultTraeProfile()
	return Endpoints{
		ModelGateway:          p.ModelGateway,
		WebAPIBase:            p.WebAPIBase,
		IDEVersion:            p.IDEVersion,
		IDEVersionCode:        p.IDEVersionCode,
		SoloVersionCode:       p.SoloVersionCode,
		CompletionVersionCode: p.CompletionVersionCode,
		RemoteVersionCode:     p.RemoteVersionCode,
		WorkVersionCode:       p.WorkVersionCode,
		AppID:                 p.AppID,
	}
}

// EndpointsFromConfig 从 config.Config 解析生效的端点与版本码。
func EndpointsFromConfig(cfg *config.Config) Endpoints {
	p := cfg.TraeProfile()
	return Endpoints{
		ModelGateway:          strings.TrimRight(p.ModelGateway, "/"),
		WebAPIBase:            strings.TrimRight(p.WebAPIBase, "/"),
		IDEVersion:            p.IDEVersion,
		IDEVersionCode:        p.IDEVersionCode,
		SoloVersionCode:       p.SoloVersionCode,
		CompletionVersionCode: p.CompletionVersionCode,
		RemoteVersionCode:     p.RemoteVersionCode,
		WorkVersionCode:       p.WorkVersionCode,
		AppID:                 p.AppID,
	}
}

// ChannelVersionCode 返回通道应发的 VersionCode；空串表示不发该头。
// 上游把 VersionCode 当作模型配置分区键，按通道分别取值。
func (e Endpoints) profile() config.TraeProfile {
	return config.TraeProfile{
		IDEVersionCode:        e.IDEVersionCode,
		SoloVersionCode:       e.SoloVersionCode,
		CompletionVersionCode: e.CompletionVersionCode,
		RemoteVersionCode:     e.RemoteVersionCode,
		WorkVersionCode:       e.WorkVersionCode,
	}
}

func (e Endpoints) ChannelVersionCode(function, channel string) string {
	return e.profile().ChannelVersionCode(function, channel)
}

func (e Endpoints) EndpointVersionCode(endpoint, function, channel string) string {
	return e.profile().EndpointVersionCode(endpoint, function, channel)
}

func (e Endpoints) appID() string {
	if strings.TrimSpace(e.AppID) != "" {
		return e.AppID
	}
	return DefaultAppID
}
