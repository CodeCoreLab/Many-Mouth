package xhx

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/checkinslot"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

const (
	configSettingKey              = "backend:xhx:config"
	defaultOrigin                 = "https://www.xiaohuanxiong.com"
	defaultAccountRequestsPerHour = 45
)

// Config 是 xhx 后端可热更新的运行配置。
type Config struct {
	Origin         string  `json:"origin"`
	RefreshDays    float64 `json:"refresh_days"`
	Cooldown       float64 `json:"cooldown"`
	RequestTimeout float64 `json:"request_timeout"`
	RequestRetries int     `json:"request_retries"`
	AutoRenew      bool    `json:"auto_renew"`
	MaxInflight    int     `json:"max_inflight"`
	PreferExpiring bool    `json:"prefer_expiring"`
	// MinCredits 是最低积分闸值：可用积分低于它的账号不接新请求，0 表示不限制；未刷新过积分的账号不受限。
	MinCredits float64 `json:"min_account_credits"`
	// CreditShare 是单会话消耗占比（%）：一个对话吃掉账号余额的这么多后允许换号，0 表示不换。
	CreditShare           float64 `json:"session_credit_share"`
	DeviceHeartbeat       bool    `json:"device_heartbeat"`
	HeartbeatInterval     float64 `json:"heartbeat_interval"`
	RuntimeHeartbeat      bool    `json:"runtime_heartbeat"`
	CatalogRefreshHours   float64 `json:"catalog_refresh_hours"`
	CatalogRefreshTime    string  `json:"catalog_refresh_time"`
	PointsRefreshTime     string  `json:"points_refresh_time,omitempty"` // 旧字段，仅用于迁移到 CreditRefreshTimes
	CreditRefreshTimes    string  `json:"credit_refresh_times"`
	TokenRefreshTimes     string  `json:"token_refresh_times"`
	AccountStaggerSeconds int     `json:"account_stagger_seconds"`
	AccountJitterSeconds  int     `json:"account_jitter_seconds"`
	ScheduleJitterMinutes int     `json:"schedule_jitter_minutes"`
	// ForwardSamplingParams 为兼容旧网关保留的开关：默认关闭，不向官方模型请求转发
	// temperature/top_p/stop/tool_choice/parallel_tool_calls 等采样与工具选择参数。
	ForwardSamplingParams bool   `json:"forward_sampling_params"`
	RendererPlatform      string `json:"renderer_platform"`
	RendererClientVersion string `json:"renderer_client_version"`
	RendererLanguage      string `json:"renderer_language"`
	// AccountRequestsPerHour 是单账号每小时（滚动 60 分钟）请求上限；0 表示不限制，默认保守 45。
	AccountRequestsPerHour int `json:"account_requests_per_hour"`
	// V1FallbackOn200114 开启后 200114 才降级到 v1 非流式旁路；默认关闭，避免在模型服务被拒时继续打 v1。
	V1FallbackOn200114 bool `json:"v1_fallback_on_200114"`
	// QuietDefaultsV2 标记已完成降噪默认值迁移（心跳默认关、默认 www 域名），仅做一次性迁移用。
	QuietDefaultsV2 bool `json:"quiet_defaults_v2"`
}

func defaultConfig() Config {
	cfg := Config{
		Origin:                 defaultOrigin,
		RefreshDays:            3,
		Cooldown:               60,
		RequestTimeout:         180,
		RequestRetries:         0,
		AutoRenew:              true,
		MaxInflight:            1,
		PreferExpiring:         true,
		MinCredits:             0,
		CreditShare:            0,
		DeviceHeartbeat:        false,
		HeartbeatInterval:      60,
		RuntimeHeartbeat:       false,
		RendererPlatform:       clientPlatform,
		RendererClientVersion:  clientVersion,
		RendererLanguage:       "",
		AccountRequestsPerHour: defaultAccountRequestsPerHour,
		CatalogRefreshHours:    24,
		CatalogRefreshTime:     "10:00",
		CreditRefreshTimes:     "10:00",
		TokenRefreshTimes:      "09:00,21:00",
		AccountStaggerSeconds:  30,
		AccountJitterSeconds:   90,
		ScheduleJitterMinutes:  60,
		QuietDefaultsV2:        true,
	}
	if v := strings.TrimSpace(os.Getenv("XHX_ORIGIN")); v != "" {
		cfg.Origin = v
	}
	return normalizeConfig(cfg)
}

func normalizeConfig(cfg Config) Config {
	def := Config{
		Origin: defaultOrigin, RefreshDays: 3,
		Cooldown: 60, RequestTimeout: 180, RequestRetries: 0, AutoRenew: true, MaxInflight: 1,
		PreferExpiring: true, MinCredits: 0, CreditShare: 0, DeviceHeartbeat: false,
		HeartbeatInterval: 60, RuntimeHeartbeat: false, CatalogRefreshHours: 24, CatalogRefreshTime: "10:00",
		CreditRefreshTimes: "10:00",
		TokenRefreshTimes:  "09:00,21:00", AccountStaggerSeconds: 30, AccountJitterSeconds: 90, ScheduleJitterMinutes: 60,
		RendererPlatform: clientPlatform, RendererClientVersion: clientVersion, RendererLanguage: "",
		AccountRequestsPerHour: defaultAccountRequestsPerHour,
	}
	cfg.Origin = strings.TrimRight(strings.TrimSpace(cfg.Origin), "/")
	if cfg.Origin == "" || (!strings.HasPrefix(cfg.Origin, "http://") && !strings.HasPrefix(cfg.Origin, "https://")) {
		cfg.Origin = def.Origin
	}
	if cfg.RefreshDays <= 0 {
		cfg.RefreshDays = def.RefreshDays
	}
	if cfg.Cooldown < 30 {
		cfg.Cooldown = def.Cooldown
	}
	if cfg.RequestTimeout < 10 {
		cfg.RequestTimeout = def.RequestTimeout
	}
	if cfg.RequestRetries < 0 || cfg.RequestRetries > 5 {
		cfg.RequestRetries = def.RequestRetries
	}
	if cfg.MaxInflight < 0 {
		cfg.MaxInflight = def.MaxInflight
	}
	if cfg.HeartbeatInterval < 30 || cfg.HeartbeatInterval > 300 {
		cfg.HeartbeatInterval = def.HeartbeatInterval
	}
	if cfg.CatalogRefreshHours < 1 || cfg.CatalogRefreshHours > 168 {
		cfg.CatalogRefreshHours = def.CatalogRefreshHours
	}
	// 模型目录每日刷新时刻：留空表示关闭定时刷新。
	cfg.CatalogRefreshTime = strings.TrimSpace(cfg.CatalogRefreshTime)
	if cfg.CatalogRefreshTime != "" {
		if _, err := time.Parse("15:04", cfg.CatalogRefreshTime); err != nil {
			cfg.CatalogRefreshTime = def.CatalogRefreshTime
		}
	}
	cfg.CreditRefreshTimes = checkinslot.NormalizeScheduleTimes(cfg.CreditRefreshTimes)
	cfg.TokenRefreshTimes = checkinslot.NormalizeScheduleTimes(cfg.TokenRefreshTimes)
	cfg.AccountStaggerSeconds = min(max(cfg.AccountStaggerSeconds, 0), 600)
	cfg.AccountJitterSeconds = min(max(cfg.AccountJitterSeconds, 0), 3600)
	cfg.ScheduleJitterMinutes = min(max(cfg.ScheduleJitterMinutes, 0), 180)
	cfg.RendererPlatform = strings.TrimSpace(cfg.RendererPlatform)
	if cfg.RendererPlatform == "" {
		cfg.RendererPlatform = def.RendererPlatform
	}
	cfg.RendererClientVersion = strings.TrimSpace(cfg.RendererClientVersion)
	cfg.RendererLanguage = strings.TrimSpace(cfg.RendererLanguage)
	if cfg.AccountRequestsPerHour < 0 || cfg.AccountRequestsPerHour > 50 {
		cfg.AccountRequestsPerHour = def.AccountRequestsPerHour
	}
	cfg.MinCredits = min(max(cfg.MinCredits, 0), 1e9)
	cfg.CreditShare = min(max(cfg.CreditShare, 0), 100)
	return cfg
}

func loadConfig(ctx context.Context, db *store.DB) Config {
	cfg := defaultConfig()
	if db == nil || db.Read() == nil {
		return cfg
	}
	raw, ok, err := db.GetSetting(ctx, configSettingKey)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return cfg
	}
	var stored Config
	if json.Unmarshal([]byte(raw), &stored) != nil {
		return cfg
	}
	// 先以默认值兜底，再用已保存字段覆盖，兼容旧版本缺失字段。
	base := defaultConfig()
	base.Origin = stored.Origin
	if stored.RefreshDays > 0 {
		base.RefreshDays = stored.RefreshDays
	}
	if stored.Cooldown >= 1 {
		base.Cooldown = stored.Cooldown
	}
	if stored.RequestTimeout >= 10 {
		base.RequestTimeout = stored.RequestTimeout
	}
	if stored.RequestRetries >= 0 && stored.RequestRetries <= 5 {
		base.RequestRetries = stored.RequestRetries
	}
	base.AutoRenew = stored.AutoRenew
	base.PreferExpiring = stored.PreferExpiring
	base.DeviceHeartbeat = stored.DeviceHeartbeat
	if stored.HeartbeatInterval >= 30 && stored.HeartbeatInterval <= 300 {
		base.HeartbeatInterval = stored.HeartbeatInterval
	}
	if stored.CatalogRefreshHours >= 1 && stored.CatalogRefreshHours <= 168 {
		base.CatalogRefreshHours = stored.CatalogRefreshHours
	}
	// 区分旧版本缺失字段与用户主动清空（关闭定时刷新）；同时兼容旧键 points_refresh_times / auto_renew_times / points_refresh_time。
	var probe struct {
		CatalogRefreshTime       *string  `json:"catalog_refresh_time"`
		CreditRefreshTimes       *string  `json:"credit_refresh_times"`
		LegacyPointsRefreshTimes *string  `json:"points_refresh_times"`
		TokenRefreshTimes        *string  `json:"token_refresh_times"`
		LegacyAutoRenewTimes     *string  `json:"auto_renew_times"`
		AccountStaggerSecs       *int     `json:"account_stagger_seconds"`
		AccountJitterSecs        *int     `json:"account_jitter_seconds"`
		ScheduleJitterMins       *int     `json:"schedule_jitter_minutes"`
		MaxInflight              *int     `json:"max_inflight"`
		MinCredits               *float64 `json:"min_account_credits"`
		CreditShare              *float64 `json:"session_credit_share"`
		RuntimeHeartbeat         *bool    `json:"runtime_heartbeat"`
		RendererPlatform         *string  `json:"renderer_platform"`
		RendererClientVersion    *string  `json:"renderer_client_version"`
		RendererLanguage         *string  `json:"renderer_language"`
		AccountRequestsPerHour   *int     `json:"account_requests_per_hour"`
		V1FallbackOn200114       *bool    `json:"v1_fallback_on_200114"`
	}
	if json.Unmarshal([]byte(raw), &probe) == nil {
		if probe.CatalogRefreshTime != nil {
			base.CatalogRefreshTime = strings.TrimSpace(*probe.CatalogRefreshTime)
		}
		switch {
		case probe.CreditRefreshTimes != nil:
			base.CreditRefreshTimes = checkinslot.NormalizeScheduleTimes(*probe.CreditRefreshTimes)
		case probe.LegacyPointsRefreshTimes != nil:
			base.CreditRefreshTimes = checkinslot.NormalizeScheduleTimes(*probe.LegacyPointsRefreshTimes)
		case strings.TrimSpace(stored.PointsRefreshTime) != "" && stored.PointsRefreshTime != "04:00":
			// 旧版本默认值是 04:00，未显式改过的统一迁移到新默认值 10:00。
			base.CreditRefreshTimes = checkinslot.NormalizeScheduleTimes(stored.PointsRefreshTime)
		}
		switch {
		case probe.TokenRefreshTimes != nil:
			base.TokenRefreshTimes = checkinslot.NormalizeScheduleTimes(*probe.TokenRefreshTimes)
		case probe.LegacyAutoRenewTimes != nil:
			base.TokenRefreshTimes = checkinslot.NormalizeScheduleTimes(*probe.LegacyAutoRenewTimes)
		}
		if probe.AccountStaggerSecs != nil {
			base.AccountStaggerSeconds = *probe.AccountStaggerSecs
		}
		if probe.AccountJitterSecs != nil {
			base.AccountJitterSeconds = *probe.AccountJitterSecs
		}
		if probe.ScheduleJitterMins != nil {
			base.ScheduleJitterMinutes = *probe.ScheduleJitterMins
		}
		if probe.MaxInflight != nil {
			base.MaxInflight = *probe.MaxInflight
		}
		if probe.MinCredits != nil {
			base.MinCredits = *probe.MinCredits
		}
		if probe.CreditShare != nil {
			base.CreditShare = *probe.CreditShare
		}
		if probe.RuntimeHeartbeat != nil {
			base.RuntimeHeartbeat = *probe.RuntimeHeartbeat
		}
		if probe.RendererPlatform != nil {
			base.RendererPlatform = strings.TrimSpace(*probe.RendererPlatform)
		}
		if probe.RendererClientVersion != nil {
			base.RendererClientVersion = strings.TrimSpace(*probe.RendererClientVersion)
		}
		if probe.RendererLanguage != nil {
			base.RendererLanguage = strings.TrimSpace(*probe.RendererLanguage)
		}
		if probe.AccountRequestsPerHour != nil {
			base.AccountRequestsPerHour = *probe.AccountRequestsPerHour
		}
	}
	if probe.V1FallbackOn200114 != nil {
		base.V1FallbackOn200114 = *probe.V1FallbackOn200114
	}
	base.ForwardSamplingParams = stored.ForwardSamplingParams
	if !stored.QuietDefaultsV2 {
		// 旧版本保存的默认 true 心跳与裸域 origin 一次性迁移到降噪默认值；
		// 迁移完成后用户在设置里显式开启的心跳或填写的 origin 原样保留。
		base.QuietDefaultsV2 = true
		base.DeviceHeartbeat = false
		base.RuntimeHeartbeat = false
		storedOrigin := strings.TrimSpace(stored.Origin)
		if strings.TrimSpace(os.Getenv("XHX_ORIGIN")) == "" && (storedOrigin == "" || storedOrigin == "https://xiaohuanxiong.com") {
			base.Origin = defaultOrigin
		}
	}
	return normalizeConfig(base)
}

func saveConfig(ctx context.Context, db *store.DB, cfg Config) error {
	cfg = normalizeConfig(cfg)
	if db == nil || db.Write() == nil {
		return nil
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return db.SetSetting(ctx, configSettingKey, string(raw))
}
