package buddy

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSettingsDefaultsMatchRelayCompat(t *testing.T) {
	p, _, h := newCheckinProvider(t, "60")
	code, body := adminJSON(t, h, "GET", "/settings", "")
	if code != 200 || body["ok"] != true || body["provider"] != "buddy" {
		t.Fatalf("GET /settings: code=%d body=%v", code, body)
	}
	cfg := p.acctClient.Config()
	// 只读字段与中转后端的 /settings 兜底一致，三个签到设置取默认值（未分组账号默认参与自动签到）；
	// 原生上游地址与客户端标识、账号调用间隔与积分估算系数一并返回设置页。
	want := map[string]any{
		"version": "0.1", "reasoning_as_content": true, "strict_tool_args": false,
		"native_early_tool_header": false, "global_ide": false, "prewarm_catalogs": false,
		"fingerprint_clean": true, "dialog_egress_sanitize": true, "native_tools": false, "native_v5": false,
		"prefer_expiring_credits": false, "prefer_expiring": false, "default_concurrency": float64(3), "refresh_device_info": false, "token_refresh_enabled": true,
		"min_account_credits": float64(0), "session_credit_share": float64(0),
		"models_list_ide": true, "models_list_solo": true, "models_list_remote": false, "models_list_work": false,
		"max_concurrency": float64(0), "billing_scan_seconds": float64(0), "model_catalog_ttl": float64(0), "refresh_interval": float64(0),
		"checkin_auto": false, "checkin_auto_time": "09:00,21:00", "checkin_ungrouped": true,
		"credit_refresh_times": "10:00", "token_refresh_times": "10:30",
		"schedule_jitter_minutes": float64(60), "account_stagger_seconds": float64(30), "account_jitter_seconds": float64(90),
		"endpoint": cfg.Endpoint, "prefix_path": cfg.PrefixPath, "platform": cfg.Platform,
		"user_agent": cfg.UserAgent, "ide_version": cfg.IDEVersion,
		"account_min_interval": float64(1), "estimate_coef_a": float64(570),
		"estimate_coef_b": float64(14), "estimate_coef_c": float64(1600),
		"endpoints": strings.Join(cfg.Endpoints, ","),
		"auth_type": cfg.AuthType, "ide_type": cfg.IDEType, "ide_name": cfg.IDEName,
		"product": cfg.Product, "product_version": cfg.ProductVersion,
		"client_product": cfg.ClientProduct, "client_version": cfg.ClientVersion,
		"env_id": cfg.EnvID, "qimei36": cfg.Qimei36, "click_id": cfg.ClickID,
		"media_code": cfg.MediaCode, "device_name": cfg.DeviceName, "fallback_ip": cfg.FallbackIP,
		"turing_channel_id": cfg.TuringChannelID, "turing_oversea_channel_id": cfg.TuringOverseaChannelID,
		"turing_server_url":     cfg.TuringServerURL,
		"httpdns_bootstrap_ips": strings.Join(cfg.HTTPDNSBootstrapIPs, ","),
		"httpdns_token":         "", "httpdns_token_set": false,
		"enterprise_skip_device_token": false,
		"device_wait_scenario":         cfg.DeviceWaitScenario.Seconds(),
		"device_wait_default":          cfg.DeviceWaitDefault.Seconds(),
		"device_init_wait":             cfg.DeviceInitWait.Seconds(),
		"device_total_wait":            cfg.DeviceTotalWait.Seconds(),
	}
	settings, _ := body["settings"].(map[string]any)
	if len(settings) != len(want) {
		t.Fatalf("settings has %d keys, want %d: %v", len(settings), len(want), settings)
	}
	for key, value := range want {
		if settings[key] != value {
			t.Fatalf("settings[%q] = %#v, want %#v", key, settings[key], value)
		}
	}
	if !reflect.DeepEqual(body["raw"], settings) {
		t.Fatalf("raw should mirror settings: %v", body["raw"])
	}
	if config, _ := body["config"].(map[string]any); config["base_url"] != "" {
		t.Fatalf("unexpected config: %v", config)
	}
	if code, _ := adminJSON(t, h, "DELETE", "/settings", ""); code != 405 {
		t.Fatalf("DELETE /settings should be 405, got %d", code)
	}
}

func TestSettingsPatchCheckin(t *testing.T) {
	p, _, h := newCheckinProvider(t, "60")
	ctx := context.Background()
	settings := func() map[string]any {
		t.Helper()
		code, body := adminJSON(t, h, "GET", "/settings", "")
		if code != 200 {
			t.Fatalf("GET /settings: %d", code)
		}
		return body["settings"].(map[string]any)
	}

	// 三个签到设置分别保存，响应里带上保存后的完整设置。
	for _, tc := range []struct {
		patch string
		key   string
		value any
	}{
		{`{"values":{"checkin_auto":true}}`, "checkin_auto", true},
		{`{"values":{"checkin_auto_time":"08:30"}}`, "checkin_auto_time", "08:30,21:00"},
		{`{"values":{"checkin_auto_time":"08:30, 22:15"}}`, "checkin_auto_time", "08:30,22:15"},
		{`{"values":{"checkin_auto_time":"08:30"}}`, "checkin_auto_time", "08:30,21:00"},
		{`{"values":{"checkin_ungrouped":false}}`, "checkin_ungrouped", false},
	} {
		code, body := adminJSON(t, h, "PATCH", "/settings", tc.patch)
		if code != 200 || body["ok"] != true || body["settings"].(map[string]any)[tc.key] != tc.value {
			t.Fatalf("PATCH %s: code=%d body=%v", tc.patch, code, body)
		}
	}
	if stored, ok, _ := p.db.GetSetting(ctx, checkinSettingsKey); !ok || stored != `{"auto":true,"auto_time":"08:30,21:00","ungrouped":false}` {
		t.Fatalf("stored settings = %q (found=%v)", stored, ok)
	}
	if got := settings(); got["checkin_auto"] != true || got["checkin_auto_time"] != "08:30,21:00" || got["checkin_ungrouped"] != false {
		t.Fatalf("settings after patch: %v", got)
	}

	// 非法值被拒绝，已保存的设置保持不变；同一次提交里有非法值时整次都不生效。
	for _, patch := range []string{
		`{"values":{"checkin_auto_time":"9:00"}}`,
		`{"values":{"checkin_auto_time":"24:00"}}`,
		`{"values":{"checkin_auto_time":"08:5"}}`,
		`{"values":{"checkin_auto_time":"08:30:00"}}`,
		`{"values":{"checkin_auto_time":830}}`,
		`{"values":{"checkin_auto_time":null}}`,
		`{"values":{"checkin_auto":"yes"}}`,
		`{"values":{"checkin_auto":1}}`,
		`{"values":{"checkin_ungrouped":1}}`,
		`{"values":{"checkin_ungrouped":null}}`,
		`{"values":{"checkin_auto_time":"09:45","checkin_ungrouped":true,"checkin_auto":"yes"}}`,
		`{"values":{"checkin_auto_time":"09:00,12:00,21:00"}}`,
		`{"values":{"checkin_auto_time":"09:00,abc"}}`,
	} {
		if code, body := adminJSON(t, h, "PATCH", "/settings", patch); code != 400 {
			t.Fatalf("PATCH %s should be 400, got %d (%v)", patch, code, body)
		}
	}
	if got := settings(); got["checkin_auto"] != true || got["checkin_auto_time"] != "08:30,21:00" || got["checkin_ungrouped"] != false {
		t.Fatalf("rejected patches must not change settings: %v", got)
	}

	// 未知键或只读键返回 400 settings_not_writable，且不保存。
	for _, patch := range []string{
		`{"values":{"reasoning_as_content":false}}`,
		`{"values":{"max_concurrency":9}}`,
		`{"values":{"unknown_key":1}}`,
	} {
		code, body := adminJSON(t, h, "PATCH", "/settings", patch)
		errBody, _ := body["error"].(map[string]any)
		if code != 400 || !strings.Contains(fmt.Sprint(errBody["message"]), "settings_not_writable") {
			t.Fatalf("PATCH %s should be 400 settings_not_writable, got %d (%v)", patch, code, body)
		}
	}
	if got := settings(); got["reasoning_as_content"] != true || got["max_concurrency"] != float64(0) {
		t.Fatalf("rejected keys must keep their defaults: %v", got)
	}
	// 没有 values 或 values 为空时照常返回当前设置；请求体不是 JSON 时返回 400。
	for _, patch := range []string{`{}`, `{"values":{}}`, `{"values":null}`} {
		if code, _ := adminJSON(t, h, "PATCH", "/settings", patch); code != 200 {
			t.Fatalf("PATCH %s should be 200, got %d", patch, code)
		}
	}
	if code, _ := adminJSON(t, h, "PATCH", "/settings", `not json`); code != 400 {
		t.Fatalf("invalid JSON should be 400, got %d", code)
	}
	if got := settings(); got["checkin_auto"] != true || got["checkin_auto_time"] != "08:30,21:00" || got["checkin_ungrouped"] != false {
		t.Fatalf("settings changed unexpectedly: %v", got)
	}

	// 关闭自动签到。
	if code, body := adminJSON(t, h, "PATCH", "/settings", `{"values":{"checkin_auto":false}}`); code != 200 ||
		body["settings"].(map[string]any)["checkin_auto"] != false {
		t.Fatalf("disable auto: code=%d body=%v", code, body)
	}

	// 自动刷新设置：时刻列表与间隔/抖动可保存，非法值被拒绝。
	if code, body := adminJSON(t, h, "PATCH", "/settings",
		`{"values":{"credit_refresh_times":"08:30, 20:30","token_refresh_times":"","schedule_jitter_minutes":90,"account_stagger_seconds":15,"account_jitter_seconds":45}}`); code != 200 {
		t.Fatalf("patch refresh settings: code=%d body=%v", code, body)
	}
	got := settings()
	if got["credit_refresh_times"] != "08:30,20:30" || got["token_refresh_times"] != "" ||
		got["schedule_jitter_minutes"] != float64(90) || got["account_stagger_seconds"] != float64(15) ||
		got["account_jitter_seconds"] != float64(45) {
		t.Fatalf("refresh settings after patch: %v", got)
	}
	for _, patch := range []string{
		`{"values":{"credit_refresh_times":"25:00"}}`,
		`{"values":{"token_refresh_times":"9:00"}}`,
		`{"values":{"schedule_jitter_minutes":-1}}`,
		`{"values":{"account_stagger_seconds":601}}`,
		`{"values":{"account_jitter_seconds":"10"}}`,
	} {
		if code, body := adminJSON(t, h, "PATCH", "/settings", patch); code != 400 {
			t.Fatalf("PATCH %s should be 400, got %d (%v)", patch, code, body)
		}
	}
	// 旧键 credits_refresh_times 仍可写入，统一落到 credit_refresh_times。
	if code, body := adminJSON(t, h, "PATCH", "/settings", `{"values":{"credits_refresh_times":"07:30"}}`); code != 200 ||
		body["settings"].(map[string]any)["credit_refresh_times"] != "07:30" {
		t.Fatalf("legacy key patch: code=%d body=%v", code, body)
	}
}

// TestSettingsPatchNativeUpstream 断言设置页「上游配置」的原生字段可保存、校验，
// 账号最小调用间隔保存后立即作用于客户端，地址类字段在重新构造 Provider 后生效。
func TestSettingsPatchNativeUpstream(t *testing.T) {
	p, _, h := newCheckinProvider(t, "60")
	code, body := adminJSON(t, h, "GET", "/settings", "")
	if code != 200 {
		t.Fatalf("GET /settings: %d %v", code, body)
	}
	native, _ := body["native"].(map[string]any)
	if native["endpoint"] == nil || native["prefix_path"] != "/plugin" || native["platform"] != "workbuddy" {
		t.Fatalf("native payload = %v", native)
	}
	if _, ok := native["endpoints"].([]any); !ok {
		t.Fatalf("native endpoints = %v", native["endpoints"])
	}

	code, body = adminJSON(t, h, "PATCH", "/settings", `{"values":{`+
		`"endpoint":"https://mirror.example.invalid/","prefix_path":"custom","platform":"cli",`+
		`"user_agent":"WorkBuddy/test","ide_version":"9.9.9","account_min_interval":1.5,`+
		`"estimate_coef_a":600,"estimate_coef_b":20,"estimate_coef_c":1800}}`)
	if code != 200 {
		t.Fatalf("PATCH native settings: %d %v", code, body)
	}
	settings := body["settings"].(map[string]any)
	if settings["endpoint"] != "https://mirror.example.invalid" || settings["prefix_path"] != "/custom" ||
		settings["platform"] != "cli" || settings["user_agent"] != "WorkBuddy/test" ||
		settings["ide_version"] != "9.9.9" || settings["account_min_interval"] != 1.5 ||
		settings["estimate_coef_a"] != float64(600) || settings["estimate_coef_b"] != float64(20) ||
		settings["estimate_coef_c"] != float64(1800) {
		t.Fatalf("settings after native patch = %v", settings)
	}
	if got := p.acctClient.AccountMinInterval(); got != 1500*time.Millisecond {
		t.Fatalf("account min interval = %v, want 1.5s", got)
	}
	if got := p.estimateCoefficients(context.Background()); got["a"] != 600 || got["b"] != 20 || got["c"] != 1800 {
		t.Fatalf("estimate coefficients = %v", got)
	}

	// 非法值整次拒绝，已保存值保持不变。
	for _, patch := range []string{
		`{"values":{"endpoint":"ftp://example.invalid"}}`,
		`{"values":{"endpoint":123}}`,
		`{"values":{"account_min_interval":3.5}}`,
		`{"values":{"account_min_interval":-0.1}}`,
		`{"values":{"account_min_interval":"1"}}`,
		`{"values":{"estimate_coef_a":-1}}`,
		`{"values":{"estimate_coef_b":1000001}}`,
		`{"values":{"estimate_coef_c":"10"}}`,
		`{"values":{"prefix_path":1}}`,
	} {
		if code, body := adminJSON(t, h, "PATCH", "/settings", patch); code != 400 {
			t.Fatalf("PATCH %s should be 400, got %d (%v)", patch, code, body)
		}
	}
	if got := p.estimateCoefficients(context.Background()); got["a"] != 600 {
		t.Fatalf("rejected patches changed coefficients: %v", got)
	}

	// 重启后（重新构造 Provider）地址与客户端标识按保存值生效，且自定义地址单独使用。
	restarted := New(p.cfg, p.db).(*Provider)
	cfg := restarted.acctClient.Config()
	if cfg.Endpoint != "https://mirror.example.invalid" || !reflect.DeepEqual(cfg.Endpoints, []string{"https://mirror.example.invalid"}) ||
		cfg.PrefixPath != "/custom" || cfg.Platform != "cli" || cfg.UserAgent != "WorkBuddy/test" || cfg.IDEVersion != "9.9.9" ||
		restarted.acctClient.AccountMinInterval() != 1500*time.Millisecond {
		t.Fatalf("restarted config = %+v interval=%v", cfg, restarted.acctClient.AccountMinInterval())
	}
}

func TestSettingsPatchTokenRefreshEnabled(t *testing.T) {
	p, _, h := newCheckinProvider(t, "60")
	if !p.refresher.Enabled() {
		t.Fatal("token refresh should be enabled by default")
	}
	code, body := adminJSON(t, h, "PATCH", "/settings", `{"values":{"token_refresh_enabled":false}}`)
	if code != 200 || body["settings"].(map[string]any)["token_refresh_enabled"] != false {
		t.Fatalf("disable token refresh: code=%d body=%v", code, body)
	}
	if p.refresher.Enabled() || p.loadRefreshSettings(context.Background()).TokenRefreshEnabled {
		t.Fatal("token refresh switch should be disabled immediately")
	}
	if code, body := adminJSON(t, h, "PATCH", "/settings", `{"values":{"token_refresh_enabled":"yes"}}`); code != 400 {
		t.Fatalf("non-boolean token_refresh_enabled should be rejected, got %d (%v)", code, body)
	}
	code, body = adminJSON(t, h, "PATCH", "/settings", `{"values":{"token_refresh_enabled":true}}`)
	if code != 200 || body["settings"].(map[string]any)["token_refresh_enabled"] != true || !p.refresher.Enabled() {
		t.Fatalf("enable token refresh: code=%d body=%v", code, body)
	}
}

func TestSettingsPatchStartsCheckinLoop(t *testing.T) {
	// 没有显式调用 startCheckinLoop 时，打开自动签到的请求会让调度循环启动。
	p, up, h := newCheckinProvider(t, "60")
	ctx := context.Background()
	disableCheckinScheduleJitter(t, p)
	clock := newCheckinClock(t)
	s := p.checkinRunner()
	s.setClock(clock.Now)
	s.setSpacing(20*time.Millisecond, time.Millisecond, time.Millisecond)
	seedCheckinAccount(t, p, "u-start", "tok-start", "http://example.invalid")
	up.claim("tok-start", 0, checkinTestClaimOK)

	if code, body := adminJSON(t, h, "PATCH", "/settings", `{"values":{"checkin_auto":true}}`); code != 200 {
		t.Fatalf("enable auto: code=%d body=%v", code, body)
	}
	waitFor(t, func() bool { return p.loadCheckinState(ctx).Done })
	waitFor(t, func() bool { return !p.creditsRefreshing.Load() })
	if state := p.loadCheckinState(ctx); state.Last == nil || state.Last.Signed != 1 {
		t.Fatalf("unexpected state: %+v", state)
	}
}

func TestSettingsWithoutDatabase(t *testing.T) {
	p, _, h := newCheckinProvider(t, "60")
	p.db = nil
	code, body := adminJSON(t, h, "GET", "/settings", "")
	if code != 200 || body["settings"].(map[string]any)["checkin_auto_time"] != "09:00,21:00" {
		t.Fatalf("GET /settings without database: code=%d body=%v", code, body)
	}
	if code, _ := adminJSON(t, h, "PATCH", "/settings", `{"values":{"checkin_auto":true}}`); code != 500 {
		t.Fatalf("saving without a database should fail with 500, got %d", code)
	}
}
