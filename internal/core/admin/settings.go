package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/checkinslot"
	"github.com/many-mouth/many-mouth/internal/core/config"
	coreruntime "github.com/many-mouth/many-mouth/internal/core/runtime"
	"github.com/many-mouth/many-mouth/internal/core/store"
	"github.com/many-mouth/many-mouth/internal/core/update"
)

var (
	timeHHMMRe = regexp.MustCompile(`^([01]\d|2[0-3]):([0-5]\d)$`)
	versionRe  = regexp.MustCompile(`^\d+(?:\.\d+)+$`)
)

// Python PERSISTED_SETTING_KEYS 对应的持久化键。
var persistedSettingKeys = []string{
	"global_ide", "models_list_ide", "models_list_solo", "models_list_remote", "models_list_work",
	"native_tools", "native_v5", "auto_update", "auto_update_scope", "default_concurrency",
	"account_cooldown", "account_failover_limit", "min_account_credits", "prefer_expiring_credits",
	"refresh_device_info", "token_refresh_enabled", "native_interval", "native_retries",
	"account_rotation_credit_share", "first_token_timeout", "billing_window_seconds",
	"billing_scan_seconds", "model_catalog_ttl", "refresh_interval", "reasoning_as_content",
	"reasoning_mapping", "strict_tool_args", "native_early_tool_header", "prewarm_catalogs", "fingerprint_clean",
	"dialog_egress_sanitize",
	"max_request_bytes", "tool_result_max_chars", "history_max_chars", "history_max_messages",
	"native_history_ratio", "text_history_ratio", "model_gateway", "web_api_base",
	"checkin_auto", "checkin_auto_time", "checkin_ungrouped", "account_stagger_seconds",
	"account_jitter_seconds", "schedule_jitter_minutes", "token_refresh_margin_hours", "keepalive_time",
	"credit_refresh_times", "catalog_refresh_time", "ide_version", "ide_version_code",
	"solo_version_code", "remote_version_code", "work_version_code",
	"native_v5_stream_args", "native_v5_followup_continue", "native_v5_carry_history", "native_v5_skip_compaction",
	"native_history_chars", "native_history_ttl", "account_rotation_idle_seconds", "conversation_affinity_ttl",
	"stream_heartbeat", "image_history_ttl", "media_retention_days",
}

var settingsAllowed = map[string]bool{
	"default_concurrency": true, "account_max_concurrency": true,
	"account_cooldown": true, "account_cooldown_seconds": true, "account_failover_limit": true,
	"min_account_credits": true, "prefer_expiring_credits": true, "refresh_device_info": true,
	"token_refresh_enabled": true, "session_credit_share": true, "native_interval": true,
	"native_retries": true, "first_token_timeout": true, "billing_window_seconds": true,
	"billing_scan_seconds": true, "model_catalog_ttl": true, "refresh_interval": true,
	"reasoning_as_content": true, "reasoning_mapping": true, "strict_tool_args": true, "native_early_tool_header": true,
	"global_ide": true, "models_list_ide": true, "models_list_solo": true,
	"models_list_remote": true, "models_list_work": true, "native_tools": true, "native_v5": true,
	"native_v5_stream_args": true, "native_v5_followup_continue": true,
	"native_v5_carry_history": true, "native_v5_skip_compaction": true,
	"auto_update": true, "auto_update_scope": true, "prewarm_catalogs": true,
	"fingerprint_clean": true, "dialog_egress_sanitize": true, "egress_sanitize": true, "max_request_bytes": true, "tool_result_max_chars": true,
	"history_max_chars": true, "history_max_messages": true, "native_history_ratio": true,
	"text_history_ratio": true, "model_gateway": true, "web_api_base": true,
	"checkin_auto": true, "checkin_auto_time": true, "checkin_ungrouped": true,
	"account_stagger_seconds": true, "account_jitter_seconds": true, "schedule_jitter_minutes": true,
	"token_refresh_margin_hours": true, "keepalive_time": true, "credit_refresh_times": true,
	"catalog_refresh_time": true, "ide_version": true, "ide_version_code": true,
	"solo_version_code": true, "remote_version_code": true, "work_version_code": true,
	"native_history_chars": true, "native_history_ttl": true,
	"account_rotation_idle_seconds": true, "conversation_affinity_ttl": true,
	"stream_heartbeat": true, "image_history_ttl": true, "media_retention_days": true,
}

var settingsIntKeys = map[string]bool{
	"default_concurrency": true, "account_max_concurrency": true, "account_cooldown": true,
	"account_cooldown_seconds": true, "account_failover_limit": true, "first_token_timeout": true,
	"billing_window_seconds": true, "billing_scan_seconds": true, "model_catalog_ttl": true,
	"refresh_interval": true, "max_request_bytes": true, "tool_result_max_chars": true,
	"history_max_chars": true, "history_max_messages": true, "account_stagger_seconds": true,
	"account_jitter_seconds": true, "schedule_jitter_minutes": true, "token_refresh_margin_hours": true, "native_retries": true,
	"native_history_chars": true, "native_history_ttl": true, "account_rotation_idle_seconds": true,
	"conversation_affinity_ttl": true, "stream_heartbeat": true, "image_history_ttl": true,
	"media_retention_days": true,
}

var settingsFloatKeys = map[string]bool{
	"min_account_credits": true, "session_credit_share": true, "native_interval": true,
	"native_history_ratio": true, "text_history_ratio": true,
}

var settingsPersistKeys = map[string]bool{
	"global_ide": true, "models_list_ide": true, "models_list_solo": true,
	"models_list_remote": true, "models_list_work": true, "ide_version": true,
	"ide_version_code": true, "solo_version_code": true, "remote_version_code": true,
	"work_version_code": true, "native_tools": true, "native_v5": true, "auto_update": true,
	"auto_update_scope": true, "default_concurrency": true, "account_cooldown": true,
	"account_failover_limit": true, "min_account_credits": true, "prefer_expiring_credits": true,
	"refresh_device_info": true, "token_refresh_enabled": true, "native_interval": true,
	"native_retries": true, "account_rotation_credit_share": true, "first_token_timeout": true,
	"billing_window_seconds": true, "billing_scan_seconds": true, "model_catalog_ttl": true,
	"refresh_interval": true, "reasoning_as_content": true, "reasoning_mapping": true, "strict_tool_args": true,
	"native_early_tool_header": true, "prewarm_catalogs": true, "fingerprint_clean": true, "dialog_egress_sanitize": true,
	"max_request_bytes": true, "tool_result_max_chars": true, "history_max_chars": true,
	"history_max_messages": true, "native_history_ratio": true, "text_history_ratio": true,
	"model_gateway": true, "web_api_base": true, "checkin_auto": true, "checkin_auto_time": true,
	"checkin_ungrouped": true, "account_stagger_seconds": true, "account_jitter_seconds": true,
	"schedule_jitter_minutes":    true,
	"token_refresh_margin_hours": true, "keepalive_time": true, "credit_refresh_times": true,
	"catalog_refresh_time":  true,
	"native_v5_stream_args": true, "native_v5_followup_continue": true,
	"native_v5_carry_history": true, "native_v5_skip_compaction": true,
	"native_history_chars": true, "native_history_ttl": true,
	"account_rotation_idle_seconds": true, "conversation_affinity_ttl": true,
	"stream_heartbeat": true, "image_history_ttl": true, "media_retention_days": true,
}

var settingsPersistMap = map[string]string{
	"account_max_concurrency":  "default_concurrency",
	"account_cooldown_seconds": "account_cooldown",
	"session_credit_share":     "account_rotation_credit_share",
	"egress_sanitize":          "dialog_egress_sanitize",
}

type settingRangeRule struct {
	min, max    float64
	label, unit string
}

// settingsRangeRules 是 /settings PATCH 的范围校验表：越界返回 400，不再静默 clamp。
var settingsRangeRules = map[string]settingRangeRule{
	"default_concurrency":           {1, 0, "单账号并发数", ""},
	"account_max_concurrency":       {1, 0, "单账号并发数", ""},
	"account_cooldown":              {30, config.SecondsPerDay, "冷却时长", "秒"},
	"account_cooldown_seconds":      {30, config.SecondsPerDay, "冷却时长", "秒"},
	"account_failover_limit":        {0, 0, "最多换号次数", ""},
	"first_token_timeout":           {10, 600, "首字超时", "秒"},
	"min_account_credits":           {0, 1e9, "最低积分阈值", ""},
	"session_credit_share":          {0, 100, "单会话消耗占比", "%"},
	"billing_window_seconds":        {30, 900, "结算窗口", "秒"},
	"billing_scan_seconds":          {1, 600, "轮询间隔", "秒"},
	"model_catalog_ttl":             {10, 0, "模型目录缓存", "秒"},
	"refresh_interval":              {30, 0, "刷新间隔", "秒"},
	"max_request_bytes":             {1024, 0, "请求体上限", "字节"},
	"tool_result_max_chars":         {1000, 1000000, "工具结果最大字符", ""},
	"history_max_messages":          {0, 1000, "历史最大消息数", ""},
	"native_interval":               {0, 120, "原生通道最小间隔", "秒"},
	"native_retries":                {0, 10, "原生通道重试次数", ""},
	"stream_heartbeat":              {0, 3600, "流式心跳间隔", "秒"},
	"conversation_affinity_ttl":     {0, 30 * config.SecondsPerDay, "会话粘性时长", "秒"},
	"account_rotation_idle_seconds": {0, 30 * config.SecondsPerDay, "账号轮换空闲时长", "秒"},
	"account_stagger_seconds":       {0, 600, "账号间隔", "秒"},
	"account_jitter_seconds":        {0, 3600, "随机抖动上限", "秒"},
	"schedule_jitter_minutes":       {0, 180, "定时抖动", "分钟"},
	"token_refresh_margin_hours":    {1, 336, "令牌刷新提前量", "小时"},
	"native_history_chars":          {0, 10000000, "原生通道历史字符上限", ""},
	"native_history_ttl":            {0, 30 * config.SecondsPerDay, "原生历史缓存时长", "秒"},
	"image_history_ttl":             {0, 30 * config.SecondsPerDay, "图片历史保留时长", "秒"},
	"media_retention_days":          {0, 3650, "媒体保留天数", "天"},
	"native_history_ratio":          {0, 1, "原生通道历史占比", ""},
	"text_history_ratio":            {0, 1, "文本通道历史占比", ""},
}

func formatRangeNumber(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func validateSettingRange(key string, value any) error {
	rule, ok := settingsRangeRules[key]
	if !ok {
		return nil
	}
	n, ok := toFloatValue(value)
	if !ok {
		return nil
	}
	if n < rule.min || (rule.max > 0 && n > rule.max) {
		if rule.max > 0 {
			return fmt.Errorf("%s需在 %s 到 %s %s之间", rule.label, formatRangeNumber(rule.min), formatRangeNumber(rule.max), rule.unit)
		}
		return fmt.Errorf("%s不能小于 %s %s", rule.label, formatRangeNumber(rule.min), rule.unit)
	}
	return nil
}

// settingsPayload 对应 admin_console.py 的 settings_payload()。
func (a *Admin) settingsPayload() map[string]any {
	cfg := a.cfg
	if cfg == nil {
		cfg = &config.Config{}
	}
	return map[string]any{
		"upstream_mode": "ide", "upstream_base_url": cfg.ModelGateway, "web_api_base": cfg.WebAPIBase,
		"upstream_timeout": 600, "upstream_connect_timeout": 30,
		"ide_version": cfg.IDEVersion, "ide_version_code": cfg.IDEVersionCode,
		"solo_version_code": cfg.SoloVersionCode, "remote_version_code": cfg.RemoteVersionCode,
		"work_version_code": cfg.WorkVersionCode, "catalog_function": "chat_v3",
		"allow_unknown_models": false, "native_tools": cfg.NativeTools, "native_v5": cfg.NativeV5,
		"native_v5_stream_args": cfg.NativeV5StreamArgs, "native_v5_followup_continue": cfg.NativeV5FollowupContinue,
		"native_v5_carry_history": cfg.NativeV5CarryHistory, "native_v5_skip_compaction": cfg.NativeV5SkipCompaction,
		"auto_update": cfg.AutoUpdate, "auto_update_scope": cfg.AutoUpdateScope,
		"send_max_tokens": false, "send_reasoning_effort": true, "sse_heartbeat": 0,
		"model_cache_ttl": cfg.ModelCatalogTTL, "default_concurrency": cfg.DefaultConcurrency,
		"account_max_concurrency": cfg.DefaultConcurrency, "account_cooldown_seconds": cfg.AccountCooldown,
		"account_failover_limit": cfg.AccountFailoverLimit, "min_account_credits": cfg.MinAccountCredits,
		"prefer_expiring_credits": cfg.PreferExpiringCredits, "refresh_device_info": cfg.RefreshDeviceInfo,
		"session_credit_share": round1(cfg.AccountRotationCreditShare * 100),
		"native_interval":      cfg.NativeInterval, "native_retries": cfg.NativeRetries,
		"first_token_timeout": cfg.FirstTokenTimeout, "billing_window_seconds": cfg.BillingWindowSeconds,
		"billing_scan_seconds": cfg.BillingScanSeconds, "session_sticky_ttl": cfg.ConversationAffinityTTL,
		"conversation_affinity_ttl":     cfg.ConversationAffinityTTL,
		"account_rotation_idle_seconds": cfg.AccountRotationIdleSeconds,
		"native_history_chars":          cfg.NativeHistoryChars, "native_history_ttl": cfg.NativeHistoryTTL,
		"stream_heartbeat": cfg.StreamHeartbeat, "image_history_ttl": cfg.ImageHistoryTTL,
		"media_retention_days":  cfg.MediaRetentionDays,
		"token_refresh_enabled": cfg.TokenRefreshEnabled, "token_refresh_margin": cfg.RefreshWindow,
		"telemetry_retention_days": 30, "refresh_interval": cfg.RefreshInterval,
		"reasoning_as_content": cfg.ReasoningAsContent, "reasoning_mapping": cfg.ReasoningMapping,
		"strict_tool_args":         cfg.StrictToolArgs,
		"native_early_tool_header": cfg.NativeEarlyToolHeader, "global_ide": cfg.GlobalIDE,
		"models_list_ide": cfg.ModelsListIDE, "models_list_solo": cfg.ModelsListSolo,
		"models_list_remote": cfg.ModelsListRemote, "models_list_work": cfg.ModelsListWork,
		"prewarm_catalogs": cfg.PrewarmCatalogs, "fingerprint_clean": cfg.FingerprintClean,
		"dialog_egress_sanitize": cfg.DialogEgressSanitize,
		"max_request_bytes":      cfg.MaxRequestBytes, "tool_result_max_chars": cfg.ToolResultMaxChars,
		"history_max_chars": cfg.HistoryMaxChars, "history_max_messages": cfg.HistoryMaxMessages,
		"native_history_ratio": cfg.NativeHistoryRatio, "text_history_ratio": cfg.TextHistoryRatio,
		"model_gateway": cfg.ModelGateway, "auth_host": cfg.TraeAuthHost, "client_id": cfg.TraeClientID,
		"allow_local_import": cfg.AllowLocalImport, "checkin_auto": cfg.CheckinAuto,
		"checkin_auto_time": cfg.CheckinAutoTime, "checkin_ungrouped": cfg.CheckinUngrouped,
		"account_stagger_seconds": cfg.AccountStaggerSeconds, "account_jitter_seconds": cfg.AccountJitterSeconds,
		"schedule_jitter_minutes":    cfg.ScheduleJitterMinutes,
		"token_refresh_margin_hours": cfg.TokenRefreshMarginHours, "keepalive_time": cfg.KeepaliveTime,
		"credit_refresh_times": cfg.CreditRefreshTimes, "catalog_refresh_time": cfg.CatalogRefreshTime,
		"version": a.version(),
	}
}

func (a *Admin) version() string {
	if a.info != nil && a.info.Version != "" {
		return a.info.Version
	}
	return coreruntime.Version
}

func (a *Admin) settingsResponse(r *http.Request) map[string]any {
	cfg := a.cfg
	if cfg == nil {
		cfg = &config.Config{}
	}
	maxSchema := int64(48000)
	if raw := strings.TrimSpace(os.Getenv("TRAE_MOUTH_MAX_TOOL_SCHEMA_CHARS")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			maxSchema = n
		}
	}
	nativeMaster := ""
	if strings.TrimSpace(os.Getenv("TRAE_MOUTH_NATIVE_MASTER_KEY")) != "" {
		nativeMaster = "***"
	}
	bridgeTransport := strings.TrimSpace(os.Getenv("TRAE_BRIDGE_TRANSPORT"))
	if bridgeTransport == "" {
		bridgeTransport = "http"
		for _, name := range []string{"TRAE_FRONTIER", "TRAE_NATIVE_FRONTIER"} {
			switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
			case "1", "true", "yes", "on":
				bridgeTransport = "aha"
			}
		}
	}
	v5ZstdThreshold := 1024
	if raw := strings.TrimSpace(os.Getenv("TRAE_V5_ZSTD_THRESHOLD")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			v5ZstdThreshold = n
		}
	}
	diagnostics := map[string]any{
		"cloud_user_agent":       config.TraeCloudUserAgent(),
		"authorized_services":    config.TraeAuthorizedServices(),
		"exec_review_capability": config.TraeExecReviewCapability(),
		"legacy_token_headers":   config.TraeLegacyTokenHeadersEnabled(),
		"activity_rust_timeout":  config.TraeActivityRustTimeout(),
		"bridge_transport":       bridgeTransport,
		"v5_zstd_threshold":      v5ZstdThreshold,
	}
	payload := map[string]any{
		"upstream_mode": "ide", "upstream_base_url": cfg.ModelGateway,
		"model_gateway": cfg.ModelGateway, "web_api_base": cfg.WebAPIBase, "auth_host": cfg.TraeAuthHost,
		"refresh_window": cfg.RefreshWindow, "refresh_interval": cfg.RefreshInterval,
		"default_concurrency": cfg.DefaultConcurrency, "account_cooldown": cfg.AccountCooldown,
		"account_failover_limit": cfg.AccountFailoverLimit, "min_account_credits": cfg.MinAccountCredits,
		"prefer_expiring_credits": cfg.PreferExpiringCredits, "refresh_device_info": cfg.RefreshDeviceInfo,
		"token_refresh_enabled": cfg.TokenRefreshEnabled,
		"session_credit_share":  round1(cfg.AccountRotationCreditShare * 100),
		"native_interval":       cfg.NativeInterval, "native_retries": cfg.NativeRetries,
		"first_token_timeout": cfg.FirstTokenTimeout, "billing_window_seconds": cfg.BillingWindowSeconds,
		"billing_scan_seconds": cfg.BillingScanSeconds, "model_catalog_ttl": cfg.ModelCatalogTTL,
		"reasoning_as_content": cfg.ReasoningAsContent, "reasoning_mapping": cfg.ReasoningMapping,
		"strict_tool_args":         cfg.StrictToolArgs,
		"native_early_tool_header": cfg.NativeEarlyToolHeader, "global_ide": cfg.GlobalIDE,
		"native_tools": cfg.NativeTools, "native_v5": cfg.NativeV5, "auto_update": cfg.AutoUpdate,
		"native_v5_stream_args": cfg.NativeV5StreamArgs, "native_v5_followup_continue": cfg.NativeV5FollowupContinue,
		"native_v5_carry_history": cfg.NativeV5CarryHistory, "native_v5_skip_compaction": cfg.NativeV5SkipCompaction,
		"auto_update_scope": cfg.AutoUpdateScope, "prewarm_catalogs": cfg.PrewarmCatalogs,
		"fingerprint_clean": cfg.FingerprintClean, "dialog_egress_sanitize": cfg.DialogEgressSanitize,
		"max_request_bytes":     cfg.MaxRequestBytes,
		"tool_result_max_chars": cfg.ToolResultMaxChars, "history_max_chars": cfg.HistoryMaxChars,
		"history_max_messages": cfg.HistoryMaxMessages, "native_history_ratio": cfg.NativeHistoryRatio,
		"text_history_ratio": cfg.TextHistoryRatio, "models_list_ide": cfg.ModelsListIDE,
		"models_list_solo": cfg.ModelsListSolo, "models_list_remote": cfg.ModelsListRemote,
		"models_list_work": cfg.ModelsListWork, "ide_version": cfg.IDEVersion,
		"ide_version_code": cfg.IDEVersionCode, "solo_version_code": cfg.SoloVersionCode,
		"remote_version_code": cfg.RemoteVersionCode, "work_version_code": cfg.WorkVersionCode,
		"allow_local_import": cfg.AllowLocalImport, "client_id": cfg.TraeClientID,
		"checkin_auto": cfg.CheckinAuto, "checkin_auto_time": cfg.CheckinAutoTime,
		"checkin_ungrouped": cfg.CheckinUngrouped, "account_stagger_seconds": cfg.AccountStaggerSeconds,
		"account_jitter_seconds":     cfg.AccountJitterSeconds,
		"schedule_jitter_minutes":    cfg.ScheduleJitterMinutes,
		"token_refresh_margin_hours": cfg.TokenRefreshMarginHours, "keepalive_time": cfg.KeepaliveTime,
		"credit_refresh_times": cfg.CreditRefreshTimes, "catalog_refresh_time": cfg.CatalogRefreshTime,
		"host": cfg.Host, "port": cfg.Port, "workers": cfg.Workers, "session_ttl": cfg.SessionTTL,
		"import_code_ttl": cfg.ImportCodeTTL, "stream_heartbeat": cfg.StreamHeartbeat,
		"conversation_affinity_ttl":     cfg.ConversationAffinityTTL,
		"account_rotation_idle_seconds": cfg.AccountRotationIdleSeconds,
		"account_rotation_credit_share": cfg.AccountRotationCreditShare,
		"native_history_chars":          cfg.NativeHistoryChars, "native_history_ttl": cfg.NativeHistoryTTL,
		"image_history_ttl":    cfg.ImageHistoryTTL,
		"media_retention_days": cfg.MediaRetentionDays, "trae_web_origin": cfg.TraeWebOrigin,
		"usage_api_host": cfg.UsageAPIHost, "login_app_version": cfg.LoginAppVersion,
		"native_app_version": cfg.NativeAppVersion, "public_base_url": cfg.PublicBaseURL,
		"cookie_secure": cfg.CookieSecure, "trust_proxy": cfg.TrustProxy,
		"disable_self_update": cfg.DisableSelfUpdate, "log_level": cfg.LogLevel,
		"admin_username": cfg.AdminUsername, "admin_password": masked(cfg.AdminPassword),
		"api_key": masked(cfg.APIKey), "master_key": "***", "native_master_key": nativeMaster,
		"update_repo": update.Repo(), "max_tool_schema_chars": maxSchema,
		"data_dir": cfg.DataDir, "db_path": cfg.DBPath, "version": a.version(),
	}
	for k, v := range diagnostics {
		payload[k] = v
	}
	resp := map[string]any{
		"ok": true, "version": a.version(), "relay": a.relayBase(r),
		"auth_host": cfg.TraeAuthHost, "model_gateway": cfg.ModelGateway,
		"web_api_base": cfg.WebAPIBase, "refresh_window": cfg.RefreshWindow,
		"refresh_interval": cfg.RefreshInterval, "default_concurrency": cfg.DefaultConcurrency,
		"allow_local_import": cfg.AllowLocalImport, "client_id": cfg.TraeClientID,
		"settings": payload, "raw": payload,
	}
	for k, v := range diagnostics {
		resp[k] = v
	}
	return resp
}

func (a *Admin) handleSettings(w http.ResponseWriter, r *http.Request, userID string) {
	switch r.Method {
	case http.MethodGet:
		adminapi.WriteJSON(w, http.StatusOK, a.settingsResponse(r))
	case http.MethodPatch:
		a.patchSettings(w, r, userID)
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (a *Admin) patchSettings(w http.ResponseWriter, r *http.Request, userID string) {
	var body struct {
		Values map[string]any `json:"values"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	values := body.Values
	if values == nil {
		values = map[string]any{}
	}
	unknown := []string{}
	for key := range values {
		if !settingsAllowed[key] {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		writeAdminError(w, http.StatusBadRequest, "settings_not_writable: "+unknown[0])
		return
	}
	for key, value := range values {
		if settingsIntKeys[key] {
			n, ok := toIntValue(value)
			if !ok {
				writeAdminError(w, http.StatusBadRequest, key+" 需要数值")
				return
			}
			values[key] = n
		} else if settingsFloatKeys[key] {
			f, ok := toFloatValue(value)
			if !ok {
				writeAdminError(w, http.StatusBadRequest, key+" 需要数值")
				return
			}
			values[key] = f
		}
	}
	for key, value := range values {
		if err := validateSettingRange(key, value); err != nil {
			writeAdminError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	for key, value := range values {
		switch key {
		case "checkin_auto_time":
			slots, ok := checkinslot.NormalizeTimes(asString(value))
			if !ok {
				writeAdminError(w, http.StatusBadRequest, "签到时间段需写成 HH:MM，最多两个，用逗号隔开，例如 09:00,21:00")
				return
			}
			values[key] = strings.Join(slots, ",")
		case "keepalive_time", "catalog_refresh_time":
			if value == nil || asString(value) == "" {
				values[key] = ""
			} else {
				text := normalizeTimeValue(asString(value))
				if text == "" {
					writeAdminError(w, http.StatusBadRequest, "时刻需写成 HH:MM，留空表示关闭")
					return
				}
				values[key] = text
			}
		case "credit_refresh_times":
			slots := normalizeTimesValue(asString(value))
			if value != nil && asString(value) != "" && len(slots) == 0 {
				writeAdminError(w, http.StatusBadRequest, "积分刷新时刻需写成 HH:MM，多个用逗号隔开")
				return
			}
			values[key] = strings.Join(slots, ",")
		}
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	changed := []string{}
	for _, key := range keys {
		normalized, err := a.applySettingValue(key, values[key], true)
		if err != nil {
			writeAdminError(w, http.StatusBadRequest, err.Error())
			return
		}
		values[key] = normalized
		changed = append(changed, key)
	}
	if len(changed) > 0 {
		a.notifyProvidersConfig()
	}
	if a.db != nil {
		for _, key := range changed {
			target := key
			if mapped, ok := settingsPersistMap[key]; ok {
				target = mapped
			}
			if settingsPersistKeys[target] {
				raw, err := json.Marshal(values[key])
				if err == nil {
					_ = a.db.SetSetting(r.Context(), "config:"+target, string(raw))
				}
			}
		}
		if len(changed) > 0 {
			rev := randomID()
			_ = a.db.SetSetting(r.Context(), "config:__revision", rev)
			a.settingsMu.Lock()
			a.settingsRevision = rev
			a.settingsMu.Unlock()
			a.audit(userID, "settings_update", strings.Join(changed, ","))
		}
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "success": true, "changed": changed, "persisted": true,
		"settings": a.settingsPayload(),
	})
}

func (a *Admin) applySettingValue(key string, value any, sideEffects bool) (any, error) {
	cfg := a.cfg
	if cfg == nil {
		return value, nil
	}
	intOf := func() (int, error) {
		n, ok := toIntValue(value)
		if !ok {
			return 0, fmt.Errorf("%s 需要数值", key)
		}
		return n, nil
	}
	floatOf := func() (float64, error) {
		f, ok := toFloatValue(value)
		if !ok {
			return 0, fmt.Errorf("%s 需要数值", key)
		}
		return f, nil
	}
	clampInt := func(v, lo, hi int) int {
		if v < lo {
			return lo
		}
		if hi >= 0 && v > hi {
			return hi
		}
		return v
	}
	clampFloat := func(v, lo, hi float64) float64 {
		if v < lo {
			return lo
		}
		if hi >= 0 && v > hi {
			return hi
		}
		return v
	}
	switch key {
	case "default_concurrency", "account_max_concurrency":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		n = clampInt(n, 1, -1)
		cfg.DefaultConcurrency = n
		if sideEffects && a.db != nil && a.db.Write() != nil {
			_, _ = a.db.Write().ExecContext(context.Background(), "UPDATE accounts SET concurrency_limit = ?, updated_at = ?", n, time.Now().Unix())
		}
		return n, nil
	case "account_cooldown", "account_cooldown_seconds":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		n = clampInt(n, 30, -1)
		cfg.AccountCooldown = n
		return n, nil
	case "account_failover_limit":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		maxFailover := 0
		if a.db != nil && a.db.Read() != nil {
			var count int
			_ = a.db.Read().QueryRow("SELECT COUNT(*) FROM accounts").Scan(&count)
			maxFailover = count - 1
			if maxFailover < 0 {
				maxFailover = 0
			}
		}
		n = clampInt(n, 0, maxFailover)
		cfg.AccountFailoverLimit = n
		return n, nil
	case "min_account_credits":
		f, err := floatOf()
		if err != nil {
			return value, err
		}
		f = clampFloat(f, 0, 1e9)
		cfg.MinAccountCredits = f
		return f, nil
	case "prefer_expiring_credits":
		cfg.PreferExpiringCredits = asBool(value)
		return cfg.PreferExpiringCredits, nil
	case "refresh_device_info":
		cfg.RefreshDeviceInfo = asBool(value)
		return cfg.RefreshDeviceInfo, nil
	case "token_refresh_enabled":
		cfg.TokenRefreshEnabled = asBool(value)
		return cfg.TokenRefreshEnabled, nil
	case "session_credit_share":
		f, err := floatOf()
		if err != nil {
			return value, err
		}
		percent := clampFloat(f, 0, 100)
		share := round4(percent / 100.0)
		cfg.AccountRotationCreditShare = share
		return share, nil
	case "account_rotation_credit_share":
		f, err := floatOf()
		if err != nil {
			return value, err
		}
		cfg.AccountRotationCreditShare = round4(clampFloat(f, 0, 1))
		return cfg.AccountRotationCreditShare, nil
	case "native_interval":
		f, err := floatOf()
		if err != nil {
			return value, err
		}
		cfg.NativeInterval = clampFloat(f, 0, 120)
		return cfg.NativeInterval, nil
	case "native_retries":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		cfg.NativeRetries = clampInt(n, 0, 10)
		return cfg.NativeRetries, nil
	case "first_token_timeout":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		cfg.FirstTokenTimeout = clampInt(n, 10, 600)
		return cfg.FirstTokenTimeout, nil
	case "billing_window_seconds":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		cfg.BillingWindowSeconds = clampInt(n, 30, 900)
		return cfg.BillingWindowSeconds, nil
	case "billing_scan_seconds":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		cfg.BillingScanSeconds = clampInt(n, 1, 600)
		return cfg.BillingScanSeconds, nil
	case "model_catalog_ttl":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		cfg.ModelCatalogTTL = clampInt(n, 10, -1)
		return cfg.ModelCatalogTTL, nil
	case "refresh_interval":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		cfg.RefreshInterval = clampInt(n, 30, -1)
		return cfg.RefreshInterval, nil
	case "max_request_bytes":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		cfg.MaxRequestBytes = int64(clampInt(n, 1024, -1))
		return cfg.MaxRequestBytes, nil
	case "tool_result_max_chars":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		cfg.ToolResultMaxChars = clampInt(n, 1000, 1000000)
		return cfg.ToolResultMaxChars, nil
	case "history_max_chars":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		n = clampInt(n, 0, -1)
		if n != 0 {
			n = clampInt(n, 10000, 10000000)
		}
		cfg.HistoryMaxChars = n
		return n, nil
	case "history_max_messages":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		cfg.HistoryMaxMessages = clampInt(n, 0, 1000)
		return cfg.HistoryMaxMessages, nil
	case "native_history_chars":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		cfg.NativeHistoryChars = clampInt(n, 0, 10000000)
		return cfg.NativeHistoryChars, nil
	case "native_history_ttl":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		cfg.NativeHistoryTTL = clampInt(n, 0, 30*config.SecondsPerDay)
		return cfg.NativeHistoryTTL, nil
	case "account_rotation_idle_seconds":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		cfg.AccountRotationIdleSeconds = clampInt(n, 0, 30*config.SecondsPerDay)
		return cfg.AccountRotationIdleSeconds, nil
	case "conversation_affinity_ttl":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		cfg.ConversationAffinityTTL = clampInt(n, 0, 30*config.SecondsPerDay)
		return cfg.ConversationAffinityTTL, nil
	case "stream_heartbeat":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		cfg.StreamHeartbeat = clampInt(n, 0, 3600)
		return cfg.StreamHeartbeat, nil
	case "image_history_ttl":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		cfg.ImageHistoryTTL = clampInt(n, 0, 30*config.SecondsPerDay)
		return cfg.ImageHistoryTTL, nil
	case "media_retention_days":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		cfg.MediaRetentionDays = clampInt(n, 0, 3650)
		return cfg.MediaRetentionDays, nil
	case "native_history_ratio", "text_history_ratio":
		f, err := floatOf()
		if err != nil {
			return value, err
		}
		f = round4(clampFloat(f, 0, 1))
		if key == "native_history_ratio" {
			cfg.NativeHistoryRatio = f
		} else {
			cfg.TextHistoryRatio = f
		}
		return f, nil
	case "global_ide":
		cfg.GlobalIDE = asBool(value)
		return cfg.GlobalIDE, nil
	case "native_tools":
		cfg.NativeTools = asBool(value)
		return cfg.NativeTools, nil
	case "native_v5":
		cfg.NativeV5 = asBool(value)
		return cfg.NativeV5, nil
	case "native_v5_stream_args":
		cfg.NativeV5StreamArgs = asBool(value)
		return cfg.NativeV5StreamArgs, nil
	case "native_v5_followup_continue":
		cfg.NativeV5FollowupContinue = asBool(value)
		return cfg.NativeV5FollowupContinue, nil
	case "native_v5_carry_history":
		cfg.NativeV5CarryHistory = asBool(value)
		return cfg.NativeV5CarryHistory, nil
	case "native_v5_skip_compaction":
		cfg.NativeV5SkipCompaction = asBool(value)
		return cfg.NativeV5SkipCompaction, nil
	case "reasoning_as_content":
		cfg.ReasoningAsContent = asBool(value)
		return cfg.ReasoningAsContent, nil
	case "reasoning_mapping":
		cfg.ReasoningMapping = asBool(value)
		return cfg.ReasoningMapping, nil
	case "strict_tool_args":
		cfg.StrictToolArgs = asBool(value)
		return cfg.StrictToolArgs, nil
	case "native_early_tool_header":
		cfg.NativeEarlyToolHeader = asBool(value)
		return cfg.NativeEarlyToolHeader, nil
	case "models_list_ide":
		cfg.ModelsListIDE = asBool(value)
		return cfg.ModelsListIDE, nil
	case "models_list_solo":
		cfg.ModelsListSolo = asBool(value)
		return cfg.ModelsListSolo, nil
	case "models_list_remote":
		cfg.ModelsListRemote = asBool(value)
		return cfg.ModelsListRemote, nil
	case "models_list_work":
		cfg.ModelsListWork = asBool(value)
		return cfg.ModelsListWork, nil
	case "prewarm_catalogs":
		cfg.PrewarmCatalogs = asBool(value)
		return cfg.PrewarmCatalogs, nil
	case "fingerprint_clean":
		cfg.FingerprintClean = asBool(value)
		return cfg.FingerprintClean, nil
	case "dialog_egress_sanitize", "egress_sanitize":
		cfg.DialogEgressSanitize = asBool(value)
		return cfg.DialogEgressSanitize, nil
	case "model_gateway":
		cfg.ModelGateway = strings.TrimRight(asString(value), "/")
		return cfg.ModelGateway, nil
	case "web_api_base":
		cfg.WebAPIBase = strings.TrimRight(asString(value), "/")
		return cfg.WebAPIBase, nil
	case "checkin_auto":
		cfg.CheckinAuto = asBool(value)
		return cfg.CheckinAuto, nil
	case "checkin_auto_time":
		cfg.CheckinAutoTime = strings.Join(checkinslot.ParseTimes(asString(value)), ",")
		return cfg.CheckinAutoTime, nil
	case "checkin_ungrouped":
		cfg.CheckinUngrouped = asBool(value)
		return cfg.CheckinUngrouped, nil
	case "auto_update":
		cfg.AutoUpdate = asBool(value)
		return cfg.AutoUpdate, nil
	case "auto_update_scope":
		text := strings.ToLower(strings.TrimSpace(asString(value)))
		if text != update.UpdateScopePatch && text != update.UpdateScopeMinor {
			return value, errors.New("自动更新的范围只能是 patch 或 minor")
		}
		cfg.AutoUpdateScope = text
		return text, nil
	case "account_stagger_seconds", "account_jitter_seconds":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		upper := 3600
		if key == "account_stagger_seconds" {
			upper = 600
		}
		n = clampInt(n, 0, upper)
		if key == "account_stagger_seconds" {
			cfg.AccountStaggerSeconds = n
		} else {
			cfg.AccountJitterSeconds = n
		}
		return n, nil
	case "schedule_jitter_minutes":
		n, err := intOf()
		if err != nil {
			return value, err
		}
		cfg.ScheduleJitterMinutes = clampInt(n, 0, 180)
		return cfg.ScheduleJitterMinutes, nil
	case "token_refresh_margin_hours":
		hours, err := intOf()
		if err != nil {
			return value, err
		}
		if hours < 1 || hours > 336 {
			return value, errors.New("令牌刷新提前量需在 1 到 336 小时之间")
		}
		cfg.TokenRefreshMarginHours = hours
		cfg.RefreshWindow = hours * 3600
		return hours, nil
	case "keepalive_time":
		text := ""
		if value != nil && asString(value) != "" {
			text = normalizeTimeValue(asString(value))
			if text == "" {
				return value, errors.New("时刻需写成 HH:MM，留空表示关闭")
			}
		}
		cfg.KeepaliveTime = text
		return text, nil
	case "credit_refresh_times":
		slots := normalizeTimesValue(asString(value))
		if value != nil && asString(value) != "" && len(slots) == 0 {
			return value, errors.New("积分刷新时刻需写成 HH:MM，多个用逗号隔开")
		}
		cfg.CreditRefreshTimes = strings.Join(slots, ",")
		return cfg.CreditRefreshTimes, nil
	case "catalog_refresh_time":
		text := ""
		if value != nil && asString(value) != "" {
			text = normalizeTimeValue(asString(value))
			if text == "" {
				return value, errors.New("时刻需写成 HH:MM，留空表示关闭")
			}
		}
		cfg.CatalogRefreshTime = text
		return text, nil
	case "ide_version":
		text := strings.TrimSpace(asString(value))
		if text != "" && !versionRe.MatchString(text) {
			return value, errors.New("版本号需写成 3.4.42 这种格式")
		}
		cfg.IDEVersion = text
		return text, nil
	case "ide_version_code", "solo_version_code", "remote_version_code", "work_version_code":
		text := strings.TrimSpace(asString(value))
		if text != "" {
			for _, ch := range text {
				if ch < '0' || ch > '9' {
					return value, errors.New("版本码只能填数字；0 或留空表示该通道不发版本码头")
				}
			}
		}
		switch key {
		case "ide_version_code":
			cfg.IDEVersionCode = text
		case "solo_version_code":
			cfg.SoloVersionCode = text
		case "remote_version_code":
			cfg.RemoteVersionCode = text
		case "work_version_code":
			cfg.WorkVersionCode = text
		}
		if sideEffects {
			if a.db != nil && a.db.Write() != nil {
				_, _ = a.db.Write().ExecContext(context.Background(), "DELETE FROM model_catalog_snapshot")
			}
			if a.trae != nil {
				a.trae.StartMaintenance(context.Background(), "catalogs", false, nil)
			}
		}
		return text, nil
	default:
		return value, nil
	}
}

// ApplyPersistedSettings 在构造 provider 之前把数据库里的持久化设置应用到 cfg。
// 参考 main.py 启动顺序：先 _apply_persisted_settings，再创建 provider/账号存储。
func ApplyPersistedSettings(ctx context.Context, cfg *config.Config, db *store.DB) {
	if cfg == nil || db == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	a := &Admin{cfg: cfg, db: db}
	a.applyPersistedSettings(ctx)
}

// configApplier 是 provider 可选能力：配置热更新（不强制依赖具体后端）。
type configApplier interface {
	ApplyConfig(cfg *config.Config)
}

// notifyProvidersConfig 在设置变更后通知实现了 ApplyConfig 的 provider。
func (a *Admin) notifyProvidersConfig() {
	if a == nil || a.reg == nil || a.cfg == nil {
		return
	}
	for _, p := range a.reg.List() {
		if applier, ok := p.(configApplier); ok {
			applier.ApplyConfig(a.cfg)
		}
	}
}

func (a *Admin) applyPersistedSettings(ctx context.Context) {
	if a.cfg == nil || a.db == nil || a.db.Read() == nil {
		return
	}
	for _, key := range persistedSettingKeys {
		raw, ok, err := a.db.GetSetting(ctx, "config:"+key)
		if err != nil || !ok || strings.TrimSpace(raw) == "" {
			continue
		}
		var value any
		if json.Unmarshal([]byte(raw), &value) != nil {
			continue
		}
		_, _ = a.applySettingValue(key, value, false)
	}
	// 兼容旧配置键：新键缺失时读取旧的 config:egress_sanitize 并迁移到新键。
	if _, ok, _ := a.db.GetSetting(ctx, "config:dialog_egress_sanitize"); !ok {
		if raw, legacyOK, err := a.db.GetSetting(ctx, "config:egress_sanitize"); err == nil && legacyOK && strings.TrimSpace(raw) != "" {
			var value any
			if json.Unmarshal([]byte(raw), &value) == nil {
				_, _ = a.applySettingValue("dialog_egress_sanitize", value, false)
				if encoded, merr := json.Marshal(a.cfg.DialogEgressSanitize); merr == nil {
					_ = a.db.SetSetting(ctx, "config:dialog_egress_sanitize", string(encoded))
				}
			}
		}
	}
	if a.cfg.HistoryMaxChars == 1200000 {
		a.cfg.HistoryMaxChars = 0
		_ = a.db.SetSetting(ctx, "config:history_max_chars", "0")
	}
	_, marginSaved, _ := a.db.GetSetting(ctx, "config:token_refresh_margin_hours")
	if marginSaved || os.Getenv("TRAE_MOUTH_REFRESH_WINDOW") == "" {
		hours := a.cfg.TokenRefreshMarginHours
		if hours <= 0 {
			hours = 24
		}
		if hours > 24*14 {
			hours = 24 * 14
		}
		if hours < 1 {
			hours = 1
		}
		a.cfg.RefreshWindow = hours * 3600
	}
}

// --- 通用转换/时间 ---

func toIntValue(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n), true
		}
		if f, err := v.Float64(); err == nil {
			return int(f), true
		}
		return 0, false
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		return n, err == nil
	default:
		return 0, false
	}
}

func toFloatValue(value any) (float64, bool) {
	switch v := value.(type) {
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case float64:
		return v, true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func normalizeTimeValue(value string) string {
	text := strings.TrimSpace(value)
	if timeHHMMRe.MatchString(text) {
		return text
	}
	return ""
}

func normalizeTimesValue(value string) []string {
	replacer := strings.NewReplacer(";", ",", "，", ",")
	text := replacer.Replace(value)
	slots := []string{}
	for _, part := range strings.Split(text, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		normalized := normalizeTimeValue(part)
		if normalized == "" {
			return []string{}
		}
		found := false
		for _, s := range slots {
			if s == normalized {
				found = true
				break
			}
		}
		if !found {
			slots = append(slots, normalized)
		}
	}
	sort.Strings(slots)
	if len(slots) > 12 {
		slots = slots[:12]
	}
	return slots
}

func parseRangeDays(value string, def int) int {
	raw := strings.ToLower(strings.TrimSpace(value))
	raw = strings.TrimSuffix(raw, "d")
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	if n < 1 {
		return 1
	}
	if n > 90 {
		return 90
	}
	return n
}

func calendarRange(value string) (time.Time, time.Time) {
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	raw := strings.ToLower(strings.TrimSpace(value))
	if raw == "" {
		raw = "week"
	}
	switch raw {
	case "today", "1d":
		return today, today
	case "month", "30d":
		start := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, today.Location())
		end := start.AddDate(0, 1, -1)
		return start, end
	case "week", "7d":
		weekday := int(today.Weekday())
		if weekday == 0 {
			weekday = 7
		}
		start := today.AddDate(0, 0, -(weekday - 1))
		return start, start.AddDate(0, 0, 6)
	}
	days := parseRangeDays(raw, 7)
	return today.AddDate(0, 0, -(days - 1)), today
}

func (a *Admin) relayBase(r *http.Request) string {
	cfg := a.cfg
	if cfg != nil && strings.TrimSpace(cfg.PublicBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/")
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	if cfg != nil && cfg.TrustProxy {
		if proto := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])); proto == "http" || proto == "https" {
			scheme = proto
		}
		if fhost := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0]); fhost != "" {
			host = fhost
		}
	}
	if host != "" && !relayHostRe.MatchString(host) {
		// Host 校验失败绝不回退到未校验的 r.Host，避免拼接进 .bat 命令时被注入。
		host = ""
	}
	if strings.HasPrefix(host, "0.0.0.0") {
		host = "127.0.0.1" + strings.TrimPrefix(host, "0.0.0.0")
	} else if host == "[::]" || host == "::" {
		host = "127.0.0.1"
	}
	if host == "" {
		return scheme + "://127.0.0.1"
	}
	return scheme + "://" + host
}
