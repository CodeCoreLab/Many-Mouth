package buddy

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
)

// TestNativeSettingsHiddenFieldsRejected 覆盖已从前端移除的高级原生设置：接口不再接收这些键，
// 后端固定使用平台内置默认值。
func TestNativeSettingsHiddenFieldsRejected(t *testing.T) {
	p, _, h := newCheckinProvider(t, "60")
	clearPlatformEnv(t)

	for _, key := range []string{
		"qimei36", "click_id", "media_code", "device_name", "fallback_ip",
		"turing_channel_id", "turing_oversea_channel_id", "turing_server_url",
		"httpdns_bootstrap_ips", "httpdns_token",
		"device_wait_scenario", "device_wait_default", "device_init_wait", "device_total_wait",
		"auth_type", "ide_type", "ide_name", "product", "product_version",
		"client_product", "client_version", "env_id",
		"estimate_coef_a", "estimate_coef_b", "estimate_coef_c", "credits_refresh_times",
	} {
		code, body := adminJSON(t, h, "PATCH", "/settings", `{"values":{"`+key+`":"x"}}`)
		errBody, _ := body["error"].(map[string]any)
		if code != 400 || !strings.Contains(fmt.Sprint(errBody["message"]), "settings_not_writable") {
			t.Fatalf("PATCH %s should be 400 settings_not_writable, got %d (%v)", key, code, body)
		}
	}
	cfg := New(p.cfg, p.db).(*Provider).acctClient.Config()
	if cfg.AuthType != account.DefaultWorkBuddyAuthType || cfg.Qimei36 != "" || cfg.ClickID != "" ||
		cfg.FallbackIP != account.DefaultFallbackIP ||
		cfg.DeviceWaitScenario != 2*time.Second || cfg.DeviceWaitDefault != 3*time.Second {
		t.Fatalf("hidden settings must fall back to built-in defaults: %+v", cfg)
	}
}

// TestNativeSettingsPlatformAndEndpointsPrecedence 断言平台切换仍使用新平台默认来源，显式 endpoints 优先于默认来源。
func TestNativeSettingsPlatformAndEndpointsPrecedence(t *testing.T) {
	p, _, h := newCheckinProvider(t, "60")
	clearPlatformEnv(t)

	if code, body := adminJSON(t, h, "PATCH", "/settings", `{"values":{"platform":"codebuddy"}}`); code != 200 {
		t.Fatalf("PATCH platform: %d %v", code, body)
	}
	cfg := New(p.cfg, p.db).(*Provider).acctClient.Config()
	if cfg.Platform != account.DefaultCodeBuddyPlatform || cfg.Endpoint != account.DefaultCodeBuddyEndpoint ||
		!reflect.DeepEqual(cfg.Endpoints, account.DefaultCodeBuddyEndpoints) {
		t.Fatalf("codebuddy defaults = %+v", cfg)
	}

	// 显式保存 endpoints 后覆盖平台默认来源，第一项成为首选地址。
	if code, body := adminJSON(t, h, "PATCH", "/settings", `{"values":{"endpoints":"https://x.example.invalid\nhttps://y.example.invalid"}}`); code != 200 {
		t.Fatalf("PATCH endpoints: %d %v", code, body)
	}
	cfg = New(p.cfg, p.db).(*Provider).acctClient.Config()
	if cfg.Endpoint != "https://x.example.invalid" ||
		!reflect.DeepEqual(cfg.Endpoints, []string{"https://x.example.invalid", "https://y.example.invalid"}) {
		t.Fatalf("explicit endpoints = %+v", cfg)
	}

	// 同时保存 endpoint 与 endpoints 时，endpoint 仍是首选，endpoints 作为候选来源。
	if code, body := adminJSON(t, h, "PATCH", "/settings", `{"values":{"endpoint":"https://mirror.example.invalid"}}`); code != 200 {
		t.Fatalf("PATCH endpoint: %d %v", code, body)
	}
	cfg = New(p.cfg, p.db).(*Provider).acctClient.Config()
	if cfg.Endpoint != "https://mirror.example.invalid" ||
		!reflect.DeepEqual(cfg.Endpoints, []string{"https://mirror.example.invalid", "https://x.example.invalid", "https://y.example.invalid"}) {
		t.Fatalf("endpoint plus endpoints = %+v", cfg)
	}
	if got := strings.Join(cfg.Endpoints, ","); !strings.Contains(got, "mirror.example.invalid") {
		t.Fatalf("endpoints = %v", cfg.Endpoints)
	}
}
