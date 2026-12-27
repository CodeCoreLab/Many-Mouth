package buddy

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
)

// TestNativeSettingsAdvancedFields 覆盖高级原生设置（客户端标识、设备/风控、等待预算）的保存、读取与重启后生效。
func TestNativeSettingsAdvancedFields(t *testing.T) {
	p, _, h := newCheckinProvider(t, "60")
	clearPlatformEnv(t)

	patch := `{"values":{` +
		`"endpoints":"https://a.example.invalid, https://b.example.invalid\nhttps://a.example.invalid",` +
		`"qimei36":"q-1","click_id":"click-1","media_code":"mc","device_name":"Host X","fallback_ip":"1.2.3.4",` +
		`"turing_channel_id":"111","turing_oversea_channel_id":"222","turing_server_url":"https://turing.example.invalid",` +
		`"httpdns_bootstrap_ips":"1.1.1.1, 2.2.2.2\n1.1.1.1","httpdns_token":"secret-token",` +
		`"enterprise_skip_device_token":true,` +
		`"device_wait_scenario":1.5,"device_wait_default":2.5,"device_init_wait":3.5,"device_total_wait":4.5,` +
		`"auth_type":"auth-x","ide_type":"IDET","ide_name":"IDEN","product":"Prod",` +
		`"product_version":"9.1","client_product":"cp","client_version":"8.2","env_id":"staging"}}`
	if code, body := adminJSON(t, h, "PATCH", "/settings", patch); code != 200 {
		t.Fatalf("PATCH advanced native settings: %d %v", code, body)
	}

	code, body := adminJSON(t, h, "GET", "/settings", "")
	if code != 200 {
		t.Fatalf("GET /settings: %d", code)
	}
	settings := body["settings"].(map[string]any)
	want := map[string]any{
		"endpoints":                    "https://a.example.invalid,https://b.example.invalid",
		"qimei36":                      "q-1",
		"click_id":                     "click-1",
		"media_code":                   "mc",
		"device_name":                  "Host X",
		"fallback_ip":                  "1.2.3.4",
		"turing_channel_id":            "111",
		"turing_oversea_channel_id":    "222",
		"turing_server_url":            "https://turing.example.invalid",
		"httpdns_bootstrap_ips":        "1.1.1.1,2.2.2.2",
		"httpdns_token":                "",
		"httpdns_token_set":            true,
		"enterprise_skip_device_token": true,
		"device_wait_scenario":         float64(1.5),
		"device_wait_default":          float64(2.5),
		"device_init_wait":             float64(3.5),
		"device_total_wait":            float64(4.5),
		"auth_type":                    "auth-x",
		"ide_type":                     "IDET",
		"ide_name":                     "IDEN",
		"product":                      "Prod",
		"product_version":              "9.1",
		"client_product":               "cp",
		"client_version":               "8.2",
		"env_id":                       "staging",
	}
	for key, expected := range want {
		if settings[key] != expected {
			t.Fatalf("settings[%q] = %#v, want %#v", key, settings[key], expected)
		}
	}

	// httpdns_token 只写不读：空串更新不会清掉已保存的令牌。
	if code, body := adminJSON(t, h, "PATCH", "/settings", `{"values":{"httpdns_token":""}}`); code != 200 {
		t.Fatalf("PATCH empty httpdns_token: %d %v", code, body)
	}
	if _, body := adminJSON(t, h, "GET", "/settings", ""); body["settings"].(map[string]any)["httpdns_token_set"] != true {
		t.Fatalf("empty httpdns_token must not clear stored token: %v", body["settings"])
	}

	// 非法值整次拒绝，已保存值保持不变。
	for _, bad := range []string{
		`{"values":{"device_wait_scenario":-1}}`,
		`{"values":{"device_wait_default":3601}}`,
		`{"values":{"device_init_wait":"2"}}`,
		`{"values":{"enterprise_skip_device_token":"yes"}}`,
		`{"values":{"qimei36":1}}`,
		`{"values":{"httpdns_bootstrap_ips":123}}`,
		`{"values":{"endpoints":123}}`,
	} {
		if code, body := adminJSON(t, h, "PATCH", "/settings", bad); code != 400 {
			t.Fatalf("PATCH %s should be 400, got %d (%v)", bad, code, body)
		}
	}

	// 重启后（重新构造 Provider）全部字段按保存值生效，且诊断载荷包含只读字段。
	restarted := New(p.cfg, p.db).(*Provider)
	cfg := restarted.acctClient.Config()
	if cfg.Endpoint != "https://a.example.invalid" ||
		!reflect.DeepEqual(cfg.Endpoints, []string{"https://a.example.invalid", "https://b.example.invalid"}) ||
		cfg.Qimei36 != "q-1" || cfg.ClickID != "click-1" || cfg.MediaCode != "mc" ||
		cfg.DeviceName != "Host X" || cfg.FallbackIP != "1.2.3.4" ||
		cfg.TuringChannelID != "111" || cfg.TuringOverseaChannelID != "222" ||
		cfg.TuringServerURL != "https://turing.example.invalid" ||
		cfg.HTTPDNSToken != "secret-token" ||
		!reflect.DeepEqual(cfg.HTTPDNSBootstrapIPs, []string{"1.1.1.1", "2.2.2.2"}) ||
		!cfg.EnterpriseSkipDeviceToken ||
		cfg.DeviceWaitScenario != 1500*time.Millisecond || cfg.DeviceWaitDefault != 2500*time.Millisecond ||
		cfg.DeviceInitWait != 3500*time.Millisecond || cfg.DeviceTotalWait != 4500*time.Millisecond ||
		cfg.AuthType != "auth-x" || cfg.IDEType != "IDET" || cfg.IDEName != "IDEN" ||
		cfg.Product != "Prod" || cfg.ProductVersion != "9.1" ||
		cfg.ClientProduct != "cp" || cfg.ClientVersion != "8.2" || cfg.EnvID != "staging" {
		t.Fatalf("restarted config = %+v", cfg)
	}
	native := restarted.nativeUpstreamPayload()
	if native["httpdns_token_set"] != true || native["qimei36_set"] != true ||
		native["click_id"] != "click-1" || native["media_code"] != "mc" || native["device_name"] != "Host X" ||
		native["enterprise_skip_device_token"] != true ||
		native["device_wait_scenario"] != 1.5 || native["device_wait_default"] != 2.5 ||
		native["device_init_wait"] != 3.5 || native["device_total_wait"] != 4.5 ||
		native["account_min_interval"] != 1.0 || native["auth_type"] != "auth-x" {
		t.Fatalf("native payload = %v", native)
	}

	// endpoints 留空表示清空覆盖，回到环境变量或平台默认来源。
	if code, body := adminJSON(t, h, "PATCH", "/settings", `{"values":{"endpoints":""}}`); code != 200 {
		t.Fatalf("PATCH clear endpoints: %d %v", code, body)
	}
	cleared := New(p.cfg, p.db).(*Provider).acctClient.Config()
	if !reflect.DeepEqual(cleared.Endpoints, account.DefaultEndpoints) || cleared.Endpoint != account.DefaultEndpoint {
		t.Fatalf("cleared endpoints = %+v", cleared)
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
