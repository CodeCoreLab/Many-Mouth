package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTraeBootConfigValuePriority(t *testing.T) {
	t.Setenv("TRAE_BOOT_CONFIG", "")
	t.Setenv("TRAE_BOOT_CONFIG_FILE", "")
	t.Setenv("TRAE_BOOT_CONFIG_PATH", "")
	t.Setenv("TRAE_BOOT_CONFIG_MICS_SJ3GY", "")
	SetTraeBootConfig(nil)
	SetTraeBootConfigLoader(nil)
	t.Cleanup(func() {
		SetTraeBootConfig(nil)
		SetTraeBootConfigLoader(nil)
	})

	if got := TraeBootConfigValue(TraeBootConfigMasticateKey); got != "" {
		t.Fatalf("empty boot config = %q", got)
	}
	SetTraeBootConfig(map[string]string{TraeBootConfigMasticateKey: "snapshot"})
	if got := TraeBootConfigValue(TraeBootConfigMasticateKey); got != "snapshot" {
		t.Fatalf("snapshot = %q", got)
	}
	t.Setenv("TRAE_BOOT_CONFIG_MICS_SJ3GY", "direct")
	if got := TraeBootConfigValue(TraeBootConfigMasticateKey); got != "direct" {
		t.Fatalf("direct env = %q", got)
	}
	t.Setenv("TRAE_BOOT_CONFIG", `{"app":{"mics_sj3gy":"json"}}`)
	if got := TraeBootConfigValue(TraeBootConfigMasticateKey); got != "json" {
		t.Fatalf("json env = %q", got)
	}
	SetTraeBootConfigLoader(func() map[string]string {
		return map[string]string{TraeBootConfigMasticateKey: "dynamic"}
	})
	if got := TraeBootConfigValue(TraeBootConfigMasticateKey); got != "dynamic" {
		t.Fatalf("dynamic loader = %q", got)
	}
}

func TestTraeProtocolHelpers(t *testing.T) {
	t.Setenv("TRAE_CLOUD_USER_AGENT", "")
	t.Setenv("TRAE_AUTHORIZED_SERVICES", "")
	t.Setenv("TRAE_EXEC_REVIEW_CAPABILITY", "")
	t.Setenv("TRAE_IDE_LEGACY_TOKEN_HEADERS", "")
	t.Setenv("TRAE_ACTIVITY_RUST_TIMEOUT", "")
	if got := TraeCloudUserAgent(); got != TraeDefaultCloudUserAgent {
		t.Fatalf("default cloud UA = %q", got)
	}
	if TraeAuthorizedServices() != "" || TraeExecReviewCapability() != "" || TraeLegacyTokenHeadersEnabled() || TraeActivityRustTimeout() != "" {
		t.Fatal("optional env helpers should default empty/false")
	}
	t.Setenv("TRAE_CLOUD_USER_AGENT", "UA/1")
	t.Setenv("TRAE_AUTHORIZED_SERVICES", "svc")
	t.Setenv("TRAE_EXEC_REVIEW_CAPABILITY", "cap")
	t.Setenv("TRAE_IDE_LEGACY_TOKEN_HEADERS", "true")
	t.Setenv("TRAE_ACTIVITY_RUST_TIMEOUT", "30000")
	if TraeCloudUserAgent() != "UA/1" || TraeAuthorizedServices() != "svc" || TraeExecReviewCapability() != "cap" || !TraeLegacyTokenHeadersEnabled() || TraeActivityRustTimeout() != "30000" {
		t.Fatal("optional env overrides not applied")
	}
}

func TestTraeProtocolV3Defaults(t *testing.T) {
	if TraeDefaultAppVersion != "3.4.44" || TraeDefaultIDEVersion != "3.4.44" {
		t.Fatalf("versions = %q/%q, want 3.4.44", TraeDefaultAppVersion, TraeDefaultIDEVersion)
	}
	if TraeDefaultIDEVersionCode != "20261222" || TraeDefaultSoloVersionCode != "20261222" {
		t.Fatalf("version codes = %q/%q, want 20261222", TraeDefaultIDEVersionCode, TraeDefaultSoloVersionCode)
	}
	if TraeDefaultCompletionVersionCode != "20260212" || TraeDefaultTronBuildVersion != "2.3.124243" {
		t.Fatalf("completion/tron = %q/%q", TraeDefaultCompletionVersionCode, TraeDefaultTronBuildVersion)
	}
	p := DefaultTraeProfile()
	if p.CompletionVersionCode != "20260212" || p.IDEVersionCode != "20261222" {
		t.Fatalf("profile codes = %+v", p)
	}
	if !strings.Contains(p.DesktopUA, "TraeCN/1.107.1") || !strings.Contains(p.DesktopUA, "Electron/39.2.7") {
		t.Fatalf("desktop UA = %q", p.DesktopUA)
	}
	t.Setenv("TRAE_EXEC_REVIEW_CAPABILITY", "")
	if got := TraeV3ExecReviewCapability(); got != "exec_review_v1" {
		t.Fatalf("default V3 exec review = %q", got)
	}
	t.Setenv("TRAE_EXEC_REVIEW_CAPABILITY", "custom_review")
	if got := TraeV3ExecReviewCapability(); got != "custom_review" {
		t.Fatalf("override V3 exec review = %q", got)
	}
}

func TestTraeEndpointVersionCode(t *testing.T) {
	p := DefaultTraeProfile()
	cases := map[string]string{
		"get_detail_param":              "20260212",
		"code_completion/model_configs": "20260212",
		"get_client_config":             "20260212",
		"startvoicechat":                "20260212",
		"rtc":                           "20260212",
		"get_mode_info":                 "20261222",
		"batch_get_detail_param":        "20261222",
		"get_skill_detail":              "20261222",
		"super_completion_query":        "20261222",
		"solo_hub":                      "20261222",
		"agent_v3":                      "20261222",
	}
	for endpoint, want := range cases {
		if got := p.EndpointVersionCode(endpoint, "chat_v3", "solo_agent"); got != want {
			t.Fatalf("EndpointVersionCode(%q) = %q, want %q", endpoint, got, want)
		}
	}
	p.CompletionVersionCode = "20270101"
	if got := p.EndpointVersionCode("get_detail_param", "", ""); got != "20270101" {
		t.Fatalf("completion override = %q, want 20270101", got)
	}
}

func TestConfigureTraeBootConfigLoadsLocalFile(t *testing.T) {
	for _, key := range []string{
		"TRAE_BOOT_CONFIG", "TRAE_BOOT_CONFIG_FILE", "TRAE_BOOT_CONFIG_PATH",
		"TRAE_BOOT_CONFIG_MICS_SJ3GY", "TRAE_DESKTOP_PRODUCT_JSON",
	} {
		t.Setenv(key, "")
	}
	SetTraeBootConfig(nil)
	SetTraeBootConfigLoader(nil)
	t.Cleanup(func() {
		SetTraeBootConfig(nil)
		SetTraeBootConfigLoader(nil)
	})
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "trae_boot_config.json"), []byte(`{"app":{"mics_sj3gy":"file-secret"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	configureTraeBootConfig(dir)
	if got := TraeBootConfigValue(TraeBootConfigMasticateKey); got != "file-secret" {
		t.Fatalf("boot config from local file = %q", got)
	}
}
