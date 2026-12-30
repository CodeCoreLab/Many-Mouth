package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/config"
)

func TestNativeAvailableToolsSettingPersistAndReload(t *testing.T) {
	db := adminTestDB(t)
	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &Admin{cfg: cfg, db: db}

	patch := func(v any) map[string]any {
		body, _ := json.Marshal(map[string]any{"values": map[string]any{"native_available_tools": v}})
		req := httptest.NewRequest(http.MethodPatch, "/admin/api/common/settings", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		a.patchSettings(rec, req, "u1")
		if rec.Code != http.StatusOK {
			t.Fatalf("PATCH status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	out := patch([]string{"CustomOne", "CustomTwo"})
	settings := out["settings"].(map[string]any)
	if settings["native_available_tools"] != "CustomOne,CustomTwo" || cfg.NativeAvailableTools != "CustomOne,CustomTwo" {
		t.Fatalf("array setting not applied: %#v", settings["native_available_tools"])
	}

	fresh, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ApplyPersistedSettings(httptest.NewRequest(http.MethodGet, "/", nil).Context(), fresh, db)
	if fresh.NativeAvailableTools != "CustomOne,CustomTwo" {
		t.Fatalf("persisted value not reloaded: %q", fresh.NativeAvailableTools)
	}

	out = patch("")
	settings = out["settings"].(map[string]any)
	if settings["native_available_tools"] != "" || cfg.NativeAvailableTools != "" {
		t.Fatalf("empty setting should clear override: %#v", settings["native_available_tools"])
	}
}

func TestTraeVersionAndMasterKeySettingsPersist(t *testing.T) {
	db := adminTestDB(t)
	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &Admin{cfg: cfg, db: db}
	masterHex := strings.Repeat("ab", 32)

	patch := func(values map[string]any) (int, map[string]any) {
		body, _ := json.Marshal(map[string]any{"values": values})
		req := httptest.NewRequest(http.MethodPatch, "/admin/api/common/settings", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		a.patchSettings(rec, req, "u1")
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	code, out := patch(map[string]any{
		"login_app_version":       "3.5.1",
		"native_app_version":      "3.5.2",
		"completion_version_code": "20270101",
		"native_master_key":       masterHex,
	})
	if code != http.StatusOK {
		t.Fatalf("PATCH failed status=%d", code)
	}
	settings := out["settings"].(map[string]any)
	if settings["native_master_key"] != "***" || cfg.NativeMasterKey != masterHex {
		t.Fatalf("native_master_key must apply and be masked in response: %#v", settings["native_master_key"])
	}
	if cfg.LoginAppVersion != "3.5.1" || cfg.NativeAppVersion != "3.5.2" || cfg.CompletionVersionCode != "20270101" {
		t.Fatalf("version settings not applied: %+v", cfg)
	}
	if cfg.TraeProfile().CompletionVersionCode != "20270101" || cfg.TraeProfile().LoginAppVersion != "3.5.1" {
		t.Fatal("TraeProfile should pick up persisted version overrides")
	}

	fresh, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ApplyPersistedSettings(httptest.NewRequest(http.MethodGet, "/", nil).Context(), fresh, db)
	if fresh.NativeMasterKey != masterHex || fresh.LoginAppVersion != "3.5.1" || fresh.NativeAppVersion != "3.5.2" || fresh.CompletionVersionCode != "20270101" {
		t.Fatal("persisted version/master key settings not reloaded")
	}

	code, _ = patch(map[string]any{"native_master_key": "not-a-valid-key"})
	if code != http.StatusBadRequest || cfg.NativeMasterKey != masterHex {
		t.Fatalf("invalid master key must return 400 without changing cfg, code=%d", code)
	}
	code, _ = patch(map[string]any{"completion_version_code": "abc"})
	if code != http.StatusBadRequest {
		t.Fatalf("invalid completion_version_code must return 400, got %d", code)
	}
}
