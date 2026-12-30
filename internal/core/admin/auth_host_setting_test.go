package admin

import (
	"slices"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/config"
)

func TestAuthHostSettingReplacesWebAPIBase(t *testing.T) {
	if !settingsAllowed["auth_host"] || !settingsPersistKeys["auth_host"] || !slices.Contains(persistedSettingKeys, "auth_host") {
		t.Fatalf("auth_host must be allowed and persisted")
	}
	if settingsAllowed["web_api_base"] || settingsPersistKeys["web_api_base"] || slices.Contains(persistedSettingKeys, "web_api_base") {
		t.Fatalf("web_api_base must be removed from settings keys")
	}
	cfg := &config.Config{TraeAuthHost: config.TraeDefaultAuthHost}
	a := &Admin{cfg: cfg}
	if _, err := a.applySettingValue("auth_host", "https://auth.example.test/", true); err != nil {
		t.Fatalf("auth_host valid: %v", err)
	}
	if cfg.TraeAuthHost != "https://auth.example.test" {
		t.Fatalf("TraeAuthHost = %q", cfg.TraeAuthHost)
	}
	if _, err := a.applySettingValue("auth_host", "ftp://bad", true); err == nil {
		t.Fatal("expected scheme validation error")
	}
	if _, err := a.applySettingValue("auth_host", "", true); err != nil || cfg.TraeProfile().AuthHost != config.TraeDefaultAuthHost {
		t.Fatalf("empty auth_host should fall back to default: cfg=%q profile=%q err=%v", cfg.TraeAuthHost, cfg.TraeProfile().AuthHost, err)
	}
}
