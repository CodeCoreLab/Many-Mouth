package buddy

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/checkinslot"
)

// settingsHandler 提供 /settings：签到弹窗在这里读写三个签到设置，其余字段沿用中转后端的只读默认值。
func (p *Provider) settingsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			payload := p.settingsPayload(r.Context())
			adminapi.WriteJSON(w, http.StatusOK, map[string]any{
				"ok": true, "settings": payload, "raw": payload, "provider": p.ID(),
				"config": map[string]any{"base_url": p.ConfigSnapshot().BaseURL},
				"native": p.nativeUpstreamPayload(),
			})
		case http.MethodPatch, http.MethodPost, http.MethodPut:
			p.handleSettingsUpdate(w, r)
		default:
			adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
}

// relaySettingsDefaults 是中转后端 /settings 的只读默认值，与 adminapi.handleRelaySettingsCompat 返回的一致。
func relaySettingsDefaults() map[string]any {
	return map[string]any{
		"version": "0.1", "reasoning_as_content": true, "strict_tool_args": false,
		"native_early_tool_header": false, "global_ide": false, "prewarm_catalogs": false,
		"fingerprint_clean": true, "dialog_egress_sanitize": true, "native_tools": false, "native_v5": false,
		"prefer_expiring_credits": false, "refresh_device_info": false, "token_refresh_enabled": false,
		"models_list_ide": true, "models_list_solo": true, "models_list_remote": false, "models_list_work": false,
		"max_concurrency": 0, "billing_scan_seconds": 0, "model_catalog_ttl": 0, "refresh_interval": 0,
		"checkin_auto": false, "checkin_auto_time": "", "checkin_ungrouped": false,
	}
}

// settingsPayload 在只读默认值之上叠加已保存的签到设置与自动刷新设置。
func (p *Provider) settingsPayload(ctx context.Context) map[string]any {
	settings := relaySettingsDefaults()
	cfg := p.loadCheckinSettings(ctx)
	settings["checkin_auto"] = cfg.Auto
	settings["checkin_auto_time"] = cfg.timeText()
	settings["checkin_ungrouped"] = cfg.ungrouped()
	refresh := p.loadRefreshSettings(ctx)
	settings["credit_refresh_times"] = refresh.CreditRefreshTimes
	settings["token_refresh_times"] = refresh.TokenRefreshTimes
	settings["token_refresh_enabled"] = refresh.TokenRefreshEnabled
	settings["schedule_jitter_minutes"] = refresh.ScheduleJitterMinutes
	settings["account_stagger_seconds"] = refresh.AccountStaggerSeconds
	settings["account_jitter_seconds"] = refresh.AccountJitterSeconds
	preferExpiring := p.defaultPreferExpiring()
	if refresh.PreferExpiring != nil {
		preferExpiring = *refresh.PreferExpiring
	}
	settings["prefer_expiring"] = preferExpiring
	defaultConcurrency := p.defaultDefaultConcurrency()
	if refresh.DefaultConcurrency != nil {
		defaultConcurrency = *refresh.DefaultConcurrency
	}
	settings["default_concurrency"] = defaultConcurrency
	minCredits := p.defaultMinCredits()
	if refresh.MinCredits != nil {
		minCredits = *refresh.MinCredits
	}
	settings["min_account_credits"] = minCredits
	creditShare := p.defaultSessionCreditShare()
	if refresh.CreditShare != nil {
		creditShare = *refresh.CreditShare
	}
	settings["session_credit_share"] = creditShare
	// 原生上游：地址与客户端标识来自环境变量叠加已保存设置；估算系数三个后端共用。
	nativeCfg := p.effectiveNativeConfig(ctx)
	settings["endpoint"] = nativeCfg.Endpoint
	settings["prefix_path"] = nativeCfg.PrefixPath
	settings["platform"] = nativeCfg.Platform
	settings["user_agent"] = nativeCfg.UserAgent
	settings["ide_version"] = nativeCfg.IDEVersion
	settings["account_min_interval"] = p.effectiveMinIntervalSeconds(ctx)
	settings["endpoints"] = strings.Join(nativeCfg.Endpoints, ",")
	settings["auth_type"] = nativeCfg.AuthType
	settings["ide_type"] = nativeCfg.IDEType
	settings["ide_name"] = nativeCfg.IDEName
	settings["product"] = nativeCfg.Product
	settings["product_version"] = nativeCfg.ProductVersion
	settings["client_product"] = nativeCfg.ClientProduct
	settings["client_version"] = nativeCfg.ClientVersion
	settings["env_id"] = nativeCfg.EnvID
	settings["qimei36"] = nativeCfg.Qimei36
	settings["click_id"] = nativeCfg.ClickID
	settings["media_code"] = nativeCfg.MediaCode
	settings["device_name"] = nativeCfg.DeviceName
	settings["fallback_ip"] = nativeCfg.FallbackIP
	settings["turing_channel_id"] = nativeCfg.TuringChannelID
	settings["turing_oversea_channel_id"] = nativeCfg.TuringOverseaChannelID
	settings["turing_server_url"] = nativeCfg.TuringServerURL
	settings["httpdns_bootstrap_ips"] = strings.Join(nativeCfg.HTTPDNSBootstrapIPs, ",")
	// HTTPDNS 令牌只写不读：只暴露是否已设置。
	settings["httpdns_token"] = ""
	settings["httpdns_token_set"] = nativeCfg.HTTPDNSToken != ""
	settings["enterprise_skip_device_token"] = enterpriseSkipDeviceToken(nativeCfg)
	settings["device_wait_scenario"] = nativeCfg.DeviceWaitScenario.Seconds()
	settings["device_wait_default"] = nativeCfg.DeviceWaitDefault.Seconds()
	settings["device_init_wait"] = nativeCfg.DeviceInitWait.Seconds()
	settings["device_total_wait"] = nativeCfg.DeviceTotalWait.Seconds()
	coefs := p.estimateCoefficients(ctx)
	settings["estimate_coef_a"] = coefs["a"]
	settings["estimate_coef_b"] = coefs["b"]
	settings["estimate_coef_c"] = coefs["c"]
	return settings
}

// buddySettingsWritableKeys 是 /buddy/settings 允许写入的键；白名单外的键返回 400，与 Trae 一致。
var buddySettingsWritableKeys = map[string]bool{
	"checkin_auto": true, "checkin_auto_time": true, "checkin_ungrouped": true,
	"credit_refresh_times": true, "credits_refresh_times": true, "token_refresh_times": true,
	"token_refresh_enabled": true, "schedule_jitter_minutes": true, "account_stagger_seconds": true,
	"account_jitter_seconds": true, "prefer_expiring": true, "default_concurrency": true,
	"min_account_credits": true, "session_credit_share": true,
	"endpoint": true, "prefix_path": true, "platform": true, "user_agent": true, "ide_version": true,
	"account_min_interval": true, "endpoints": true, "auth_type": true, "ide_type": true, "ide_name": true,
	"product": true, "product_version": true, "client_product": true, "client_version": true, "env_id": true,
	"qimei36": true, "click_id": true, "media_code": true, "device_name": true, "fallback_ip": true,
	"turing_channel_id": true, "turing_oversea_channel_id": true, "turing_server_url": true,
	"httpdns_bootstrap_ips": true, "httpdns_token": true, "enterprise_skip_device_token": true,
	"device_wait_scenario": true, "device_wait_default": true, "device_init_wait": true, "device_total_wait": true,
	"estimate_coef_a": true, "estimate_coef_b": true, "estimate_coef_c": true,
}

// handleSettingsUpdate 保存签到、刷新与原生上游设置。请求体形如 {"values":{"checkin_auto":true}}；
// 未知键返回 400 settings_not_writable，签到时刻必须是 HH:MM。
func (p *Provider) handleSettingsUpdate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Values map[string]json.RawMessage `json:"values"`
	}
	if err := adminapi.DecodeJSON(r, &body); err != nil {
		adminapi.WriteError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	unknown := []string{}
	for key := range body.Values {
		if !buddySettingsWritableKeys[key] {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		adminapi.WriteError(w, http.StatusBadRequest, "settings_not_writable: "+unknown[0])
		return
	}
	settings := p.loadCheckinSettings(r.Context())
	changed := false
	if raw, ok := body.Values["checkin_auto"]; ok {
		value, err := checkinSettingBool(raw)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "签到自动开关需要布尔值")
			return
		}
		settings.Auto, changed = value, true
	}
	if raw, ok := body.Values["checkin_auto_time"]; ok {
		value, err := checkinSettingTimes(raw)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "签到时间段格式无效，请使用 HH:MM，多个用逗号隔开（最多两个）")
			return
		}
		settings.AutoTime, changed = value, true
	}
	if raw, ok := body.Values["checkin_ungrouped"]; ok {
		value, err := checkinSettingBool(raw)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "未分组参与签到需要布尔值")
			return
		}
		settings.Ungrouped, changed = &value, true
	}
	refresh := p.loadRefreshSettings(r.Context())
	refreshChanged := false
	if raw, ok := body.Values["credit_refresh_times"]; ok {
		value, err := refreshSettingTimes(raw)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "积分刷新时刻需写成 HH:MM，多个用逗号隔开；留空表示关闭")
			return
		}
		refresh.CreditRefreshTimes, refreshChanged = value, true
	} else if raw, ok := body.Values["credits_refresh_times"]; ok {
		value, err := refreshSettingTimes(raw)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "积分刷新时刻需写成 HH:MM，多个用逗号隔开；留空表示关闭")
			return
		}
		refresh.CreditRefreshTimes, refreshChanged = value, true
	}
	if raw, ok := body.Values["token_refresh_times"]; ok {
		value, err := refreshSettingTimes(raw)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "令牌刷新时刻需写成 HH:MM，多个用逗号隔开；留空表示关闭")
			return
		}
		refresh.TokenRefreshTimes, refreshChanged = value, true
	}
	if raw, ok := body.Values["token_refresh_enabled"]; ok {
		value, err := checkinSettingBool(raw)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "令牌自动刷新开关需要布尔值")
			return
		}
		refresh.TokenRefreshEnabled, refreshChanged = value, true
	}
	if raw, ok := body.Values["schedule_jitter_minutes"]; ok {
		value, err := refreshSettingInt(raw, 0, 180)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "定时抖动需在 0 到 180 分钟之间")
			return
		}
		refresh.ScheduleJitterMinutes, refreshChanged = value, true
	}
	if raw, ok := body.Values["account_stagger_seconds"]; ok {
		value, err := refreshSettingInt(raw, 0, 600)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "账号间隔需在 0 到 600 秒之间")
			return
		}
		refresh.AccountStaggerSeconds, refreshChanged = value, true
	}
	if raw, ok := body.Values["account_jitter_seconds"]; ok {
		value, err := refreshSettingInt(raw, 0, 3600)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "随机抖动需在 0 到 3600 秒之间")
			return
		}
		refresh.AccountJitterSeconds, refreshChanged = value, true
	}
	if raw, ok := body.Values["prefer_expiring"]; ok {
		value, err := checkinSettingBool(raw)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "临期积分优先需要布尔值")
			return
		}
		refresh.PreferExpiring, refreshChanged = &value, true
	}
	if raw, ok := body.Values["default_concurrency"]; ok {
		value, err := refreshSettingInt(raw, 1, 1000)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "单账号并发数需在 1 到 1000 之间")
			return
		}
		refresh.DefaultConcurrency, refreshChanged = &value, true
	}
	if raw, ok := body.Values["min_account_credits"]; ok {
		value, err := refreshSettingFloat(raw, 0, 1e9)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "最低积分闸值需在 0 到 1000000000 之间")
			return
		}
		refresh.MinCredits, refreshChanged = &value, true
	}
	if raw, ok := body.Values["session_credit_share"]; ok {
		value, err := refreshSettingFloat(raw, 0, 100)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "单会话消耗占比需在 0 到 100 之间")
			return
		}
		refresh.CreditShare, refreshChanged = &value, true
	}
	// 原生上游设置：地址与客户端标识保存后重启生效，账号最小调用间隔保存后立即生效。
	native := p.loadNativeSettings(r.Context())
	nativeChanged := false
	if raw, ok := body.Values["endpoint"]; ok {
		value, err := refreshSettingString(raw)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "接口地址必须是字符串")
			return
		}
		value = strings.TrimRight(strings.TrimSpace(value), "/")
		if value != "" && !strings.HasPrefix(value, "http://") && !strings.HasPrefix(value, "https://") {
			adminapi.WriteError(w, http.StatusBadRequest, "接口地址必须以 http:// 或 https:// 开头")
			return
		}
		native.Endpoint, nativeChanged = &value, true
	}
	if raw, ok := body.Values["prefix_path"]; ok {
		value, err := refreshSettingString(raw)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "路径前缀必须是字符串")
			return
		}
		value = strings.TrimSpace(value)
		if value != "" && !strings.HasPrefix(value, "/") {
			value = "/" + value
		}
		native.PrefixPath, nativeChanged = &value, true
	}
	if raw, ok := body.Values["platform"]; ok {
		value, err := refreshSettingString(raw)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "平台标识必须是字符串")
			return
		}
		native.Platform, nativeChanged = stringPtr(strings.TrimSpace(value)), true
	}
	if raw, ok := body.Values["user_agent"]; ok {
		value, err := refreshSettingString(raw)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "User-Agent 必须是字符串")
			return
		}
		native.UserAgent, nativeChanged = stringPtr(strings.TrimSpace(value)), true
	}
	if raw, ok := body.Values["ide_version"]; ok {
		value, err := refreshSettingString(raw)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "IDE 版本必须是字符串")
			return
		}
		native.IDEVersion, nativeChanged = stringPtr(strings.TrimSpace(value)), true
	}
	if raw, ok := body.Values["account_min_interval"]; ok {
		value, err := refreshSettingFloat(raw, 0, 3)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "账号最小调用间隔需在 0 到 3 秒之间")
			return
		}
		native.AccountMinInterval, nativeChanged = &value, true
	}
	if raw, ok := body.Values["endpoints"]; ok {
		value, err := refreshSettingString(raw)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "候选来源必须是字符串")
			return
		}
		list := splitListText(value)
		if len(list) == 0 {
			// 空字符串表示清空覆盖，回到环境变量或平台默认来源。
			native.Endpoints = nil
		} else {
			native.Endpoints = &list
		}
		nativeChanged = true
	}
	for _, item := range []struct {
		key    string
		target **string
		label  string
	}{
		{"auth_type", &native.AuthType, "认证类型"},
		{"ide_type", &native.IDEType, "IDE 类型"},
		{"ide_name", &native.IDEName, "IDE 名称"},
		{"product", &native.Product, "产品标识"},
		{"product_version", &native.ProductVersion, "产品版本"},
		{"client_product", &native.ClientProduct, "客户端产品"},
		{"client_version", &native.ClientVersion, "客户端版本"},
		{"env_id", &native.EnvID, "环境标识"},
		{"qimei36", &native.Qimei36, "Qimei36"},
		{"click_id", &native.ClickID, "Click ID"},
		{"media_code", &native.MediaCode, "媒体渠道"},
		{"device_name", &native.DeviceName, "设备名"},
		{"fallback_ip", &native.FallbackIP, "兜底 IP"},
		{"turing_channel_id", &native.TuringChannelID, "Turing 渠道号"},
		{"turing_oversea_channel_id", &native.TuringOverseaChannelID, "Turing 海外渠道号"},
		{"turing_server_url", &native.TuringServerURL, "Turing 服务地址"},
	} {
		raw, ok := body.Values[item.key]
		if !ok {
			continue
		}
		value, err := refreshSettingString(raw)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, item.label+"必须是字符串")
			return
		}
		*item.target, nativeChanged = stringPtr(strings.TrimSpace(value)), true
	}
	if raw, ok := body.Values["httpdns_bootstrap_ips"]; ok {
		value, err := refreshSettingString(raw)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "HTTPDNS 引导 IP 必须是字符串")
			return
		}
		native.HTTPDNSBootstrapIPs, nativeChanged = stringPtr(strings.Join(splitListText(value), ",")), true
	}
	if raw, ok := body.Values["httpdns_token"]; ok {
		value, err := refreshSettingString(raw)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "HTTPDNS 令牌必须是字符串")
			return
		}
		// 只写不读：非空才覆盖，空串保留原值。
		if value = strings.TrimSpace(value); value != "" {
			native.HTTPDNSToken, nativeChanged = stringPtr(value), true
		}
	}
	if raw, ok := body.Values["enterprise_skip_device_token"]; ok {
		value, err := checkinSettingBool(raw)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "企业账号跳过设备令牌需要布尔值")
			return
		}
		native.EnterpriseSkipDeviceToken, nativeChanged = &value, true
	}
	for _, item := range []struct {
		key    string
		target **float64
		label  string
	}{
		{"device_wait_scenario", &native.DeviceWaitScenario, "场景等待预算"},
		{"device_wait_default", &native.DeviceWaitDefault, "默认等待预算"},
		{"device_init_wait", &native.DeviceInitWait, "初始化等待预算"},
		{"device_total_wait", &native.DeviceTotalWait, "总等待预算"},
	} {
		raw, ok := body.Values[item.key]
		if !ok {
			continue
		}
		value, err := refreshSettingFloat(raw, 0, 3600)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, item.label+"需在 0 到 3600 秒之间")
			return
		}
		*item.target, nativeChanged = &value, true
	}
	coefs := p.estimateCoefficients(r.Context())
	coefsChanged := false
	for _, item := range []struct{ key, name string }{
		{"estimate_coef_a", "a"}, {"estimate_coef_b", "b"}, {"estimate_coef_c", "c"},
	} {
		raw, ok := body.Values[item.key]
		if !ok {
			continue
		}
		value, err := refreshSettingFloat(raw, 0, 1000000)
		if err != nil {
			adminapi.WriteError(w, http.StatusBadRequest, "积分估算系数需在 0 到 1000000 之间")
			return
		}
		coefs[item.name] = value
		coefsChanged = true
	}
	if changed {
		if err := p.saveCheckinSettings(r.Context(), settings); err != nil {
			adminapi.WriteError(w, http.StatusInternalServerError, "failed to save settings")
			return
		}
		// 自动签到要有调度循环才会到点执行：启动时没有调用 startCheckinLoop 的话，在这里补启动。
		p.startCheckinLoop()
	}
	if refreshChanged {
		if err := p.saveRefreshSettings(r.Context(), refresh); err != nil {
			adminapi.WriteError(w, http.StatusInternalServerError, "failed to save settings")
			return
		}
		p.applyRefreshSpacing(r.Context())
		p.startCreditsLoop()
	}
	if coefsChanged {
		raw, err := json.Marshal(coefs)
		if err != nil || p.db == nil || p.db.Write() == nil {
			adminapi.WriteError(w, http.StatusInternalServerError, "failed to save settings")
			return
		}
		if err := p.db.SetSetting(r.Context(), buddyBillingCoefKey, string(raw)); err != nil {
			adminapi.WriteError(w, http.StatusInternalServerError, "failed to save settings")
			return
		}
	}
	if nativeChanged {
		if err := p.saveNativeSettings(r.Context(), native); err != nil {
			adminapi.WriteError(w, http.StatusInternalServerError, "failed to save settings")
			return
		}
		p.applyNativeSettings(r.Context())
	}
	payload := p.settingsPayload(r.Context())
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "settings": payload, "raw": payload, "native": p.nativeUpstreamPayload(),
	})
}

// defaultPreferExpiring 返回未单独设置 buddy 选号临期优先时的全局默认值。
func (p *Provider) defaultPreferExpiring() bool {
	if p == nil {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cfg != nil && p.cfg.PreferExpiringCredits
}

// defaultDefaultConcurrency 返回未单独设置 buddy 单账号并发数时的默认值（默认 3）。
func (p *Provider) defaultDefaultConcurrency() int {
	if p != nil {
		p.mu.RLock()
		cfg := p.cfg
		p.mu.RUnlock()
		if cfg != nil && cfg.DefaultConcurrency > 0 {
			return cfg.DefaultConcurrency
		}
	}
	return 3
}

// defaultMinCredits 返回未单独设置 buddy 最低积分闸值时的全局默认值。
func (p *Provider) defaultMinCredits() float64 {
	if p == nil {
		return 0
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.cfg != nil && p.cfg.MinAccountCredits > 0 {
		return p.cfg.MinAccountCredits
	}
	return 0
}

// defaultSessionCreditShare 返回未单独设置 buddy 单会话消耗占比（%）时的全局默认值。
func (p *Provider) defaultSessionCreditShare() float64 {
	if p == nil {
		return 0
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.cfg != nil && p.cfg.AccountRotationCreditShare > 0 {
		return math.Round(p.cfg.AccountRotationCreditShare*1000) / 10
	}
	return 0
}

// handleMaintenance 返回设置页「账号设置」卡片底部维护状态所需的定时刷新信息，
// 字段结构与 trae 的 /maintenance 保持一致。
func (p *Provider) handleMaintenance(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	settings := p.loadRefreshSettings(r.Context())
	local := time.Now().In(creditsLoc)
	creditSlots := checkinslot.ScheduleTimeSlots(settings.CreditRefreshTimes)
	if creditSlots == nil {
		creditSlots = []string{}
	}
	tokenSlots := checkinslot.ScheduleTimeSlots(settings.TokenRefreshTimes)
	if tokenSlots == nil {
		tokenSlots = []string{}
	}
	tokenRunning := p.refresher != nil && p.refresher.Running()
	var tokenNextRun any
	if settings.TokenRefreshEnabled {
		tokenNextRun = checkinslot.NextSlotRun(local, "token", tokenSlots, settings.ScheduleJitterMinutes)
	}
	jobs := map[string]any{
		"token": map[string]any{
			"label": "令牌刷新", "slots": tokenSlots,
			"next_run": tokenNextRun,
			"running":  tokenRunning, "progress": nil, "last": nil,
		},
		"credits": map[string]any{
			"label": "积分刷新", "slots": creditSlots,
			"next_run": checkinslot.NextSlotRun(local, "credits", creditSlots, settings.ScheduleJitterMinutes),
			"running":  p.creditsRefreshing.Load(), "progress": nil, "last": nil,
		},
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":                         true,
		"stagger_seconds":            settings.AccountStaggerSeconds,
		"jitter_seconds":             settings.AccountJitterSeconds,
		"token_refresh_margin_hours": 24,
		"keepalive_time":             "",
		"credit_refresh_times":       creditSlots,
		"catalog_refresh_time":       "",
		"catalog_account":            nil,
		"invalid_times":              map[string]bool{},
		"safety":                     map[string]any{"next_run": nil, "last": nil},
		"jobs":                       jobs,
		"endpoints":                  map[string]any{"native": 0, "legacy": 0, "unknown": 0},
	})
}

// checkinSettingBool 读取布尔设置，只接受 JSON 布尔值。
func checkinSettingBool(raw json.RawMessage) (bool, error) {
	var value *bool
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return false, errors.New("not a boolean")
	}
	return *value, nil
}

// checkinSettingTime 读取签到时刻，只接受 HH:MM 的字符串。
func checkinSettingTime(raw json.RawMessage) (string, error) {
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return "", errors.New("not a string")
	}
	text := normalizeCheckinTime(*value)
	if text == "" {
		return "", errors.New("invalid time")
	}
	return text, nil
}

// checkinSettingTimes 读取签到时间段：逗号分隔的 1 到 2 个 HH:MM，只给一段时补上默认的另一段。
func checkinSettingTimes(raw json.RawMessage) (string, error) {
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return "", errors.New("not a string")
	}
	slots, ok := checkinslot.NormalizeTimes(*value)
	if !ok {
		return "", errors.New("invalid checkin times")
	}
	return strings.Join(slots, ","), nil
}

// refreshSettingTimes 读取刷新时刻列表：空串表示关闭，多个用逗号隔开。
func refreshSettingTimes(raw json.RawMessage) (string, error) {
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return "", errors.New("not a string")
	}
	text := strings.TrimSpace(*value)
	if text == "" {
		return "", nil
	}
	normalized := checkinslot.NormalizeScheduleTimes(text)
	if normalized == "" {
		return "", errors.New("invalid time list")
	}
	return normalized, nil
}

// refreshSettingInt 读取整数设置并校验范围。
func refreshSettingInt(raw json.RawMessage, low, high int) (int, error) {
	var value *float64
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return 0, errors.New("not a number")
	}
	n := int(*value)
	if n < low || n > high {
		return 0, errors.New("out of range")
	}
	return n, nil
}

// refreshSettingFloat 读取浮点设置并校验范围（拒绝 NaN / Inf）。
func refreshSettingFloat(raw json.RawMessage, low, high float64) (float64, error) {
	var value *float64
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return 0, errors.New("not a number")
	}
	n := *value
	if math.IsNaN(n) || math.IsInf(n, 0) || n < low || n > high {
		return 0, errors.New("out of range")
	}
	return n, nil
}

// refreshSettingString 读取字符串设置，只接受 JSON 字符串。
func refreshSettingString(raw json.RawMessage) (string, error) {
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return "", errors.New("not a string")
	}
	return *value, nil
}

// stringPtr 返回字符串指针，便于直接写入 nativeSettings 的可选字段。
func stringPtr(value string) *string { return &value }
