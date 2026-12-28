package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/config"
)

func TestSettingsPatchNewWritableFields(t *testing.T) {
	db := adminTestDB(t)
	cfg := &config.Config{}
	a := &Admin{cfg: cfg, db: db}
	values := map[string]any{
		"native_v5_followup_continue":   false,
		"native_history_chars":          64000,
		"native_history_ttl":            7200,
		"account_rotation_idle_seconds": 900,
		"conversation_affinity_ttl":     3600,
		"stream_heartbeat":              20,
		"image_history_ttl":             43200,
	}
	body, err := json.Marshal(map[string]any{"values": values})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPatch, "/admin/api/trae/settings", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	a.patchSettings(rec, req, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK       bool           `json:"ok"`
		Settings map[string]any `json:"settings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK {
		t.Fatalf("patch response not ok: %s", rec.Body.String())
	}
	if cfg.NativeV5FollowupContinue {
		t.Fatalf("v5 flags not updated: %+v", cfg)
	}
	if cfg.NativeHistoryChars != 64000 || cfg.NativeHistoryTTL != 7200 ||
		cfg.AccountRotationIdleSeconds != 900 || cfg.ConversationAffinityTTL != 3600 ||
		cfg.StreamHeartbeat != 20 || cfg.ImageHistoryTTL != 43200 {
		t.Fatalf("int settings not updated: %+v", cfg)
	}
	for key, want := range map[string]any{
		"native_v5_followup_continue":   false,
		"native_history_chars":          float64(64000),
		"native_history_ttl":            float64(7200),
		"account_rotation_idle_seconds": float64(900),
		"conversation_affinity_ttl":     float64(3600),
		"stream_heartbeat":              float64(20),
		"image_history_ttl":             float64(43200),
	} {
		if got := resp.Settings[key]; got != want {
			t.Fatalf("response settings[%s] = %#v, want %#v", key, got, want)
		}
	}
	for key, want := range map[string]string{
		"config:native_v5_followup_continue":   "false",
		"config:native_history_chars":          "64000",
		"config:native_history_ttl":            "7200",
		"config:account_rotation_idle_seconds": "900",
		"config:conversation_affinity_ttl":     "3600",
		"config:stream_heartbeat":              "20",
		"config:image_history_ttl":             "43200",
	} {
		raw, ok, err := db.GetSetting(context.Background(), key)
		if err != nil || !ok || raw != want {
			t.Fatalf("persisted %s = %q ok=%v err=%v, want %q", key, raw, ok, err, want)
		}
	}
}

func TestSettingsPatchClampsNewIntFields(t *testing.T) {
	cfg := &config.Config{}
	a := &Admin{cfg: cfg}
	cases := []struct {
		key   string
		limit int
		got   func() int
	}{
		{"native_history_chars", 10000000, func() int { return cfg.NativeHistoryChars }},
		{"native_history_ttl", 30 * 86400, func() int { return cfg.NativeHistoryTTL }},
		{"account_rotation_idle_seconds", 30 * 86400, func() int { return cfg.AccountRotationIdleSeconds }},
		{"conversation_affinity_ttl", 30 * 86400, func() int { return cfg.ConversationAffinityTTL }},
		{"stream_heartbeat", 3600, func() int { return cfg.StreamHeartbeat }},
		{"image_history_ttl", 30 * 86400, func() int { return cfg.ImageHistoryTTL }},
	}
	for _, tc := range cases {
		got, err := a.applySettingValue(tc.key, -5, false)
		if err != nil {
			t.Fatalf("%s negative: %v", tc.key, err)
		}
		if n, ok := got.(int); !ok || n != 0 || tc.got() != 0 {
			t.Fatalf("%s negative not clamped to 0: normalized=%#v cfg=%d", tc.key, got, tc.got())
		}
		got, err = a.applySettingValue(tc.key, tc.limit+1, false)
		if err != nil {
			t.Fatalf("%s upper: %v", tc.key, err)
		}
		if n, ok := got.(int); !ok || n != tc.limit || tc.got() != tc.limit {
			t.Fatalf("%s upper not clamped to %d: normalized=%#v cfg=%d", tc.key, tc.limit, got, tc.got())
		}
	}
}

func TestApplyPersistedSettingsNewFields(t *testing.T) {
	db := adminTestDB(t)
	ctx := context.Background()
	for key, value := range map[string]string{
		"native_v5_followup_continue":   "false",
		"native_history_chars":          "64000",
		"native_history_ttl":            "7200",
		"account_rotation_idle_seconds": "900",
		"conversation_affinity_ttl":     "3600",
		"stream_heartbeat":              "0",
		"image_history_ttl":             "43200",
	} {
		if err := db.SetSetting(ctx, "config:"+key, value); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{
		NativeV5FollowupContinue: true,
		StreamHeartbeat:          30,
	}
	ApplyPersistedSettings(ctx, cfg, db)
	if cfg.NativeV5FollowupContinue {
		t.Fatalf("persisted v5 flags not applied: %+v", cfg)
	}
	if cfg.NativeHistoryChars != 64000 || cfg.NativeHistoryTTL != 7200 ||
		cfg.AccountRotationIdleSeconds != 900 || cfg.ConversationAffinityTTL != 3600 ||
		cfg.StreamHeartbeat != 0 || cfg.ImageHistoryTTL != 43200 {
		t.Fatalf("persisted int settings not applied: %+v", cfg)
	}
}

func TestSettingsResponseNewFieldsAndDiagnostics(t *testing.T) {
	cfg := &config.Config{
		NativeV5FollowupContinue:   false,
		NativeHistoryChars:         64000,
		NativeHistoryTTL:           7200,
		AccountRotationIdleSeconds: 900,
		ConversationAffinityTTL:    3600,
		StreamHeartbeat:            20,
		ImageHistoryTTL:            43200,
	}
	a := &Admin{cfg: cfg}
	t.Setenv("TRAE_CLOUD_USER_AGENT", "TraeTest/1.0")
	t.Setenv("TRAE_AUTHORIZED_SERVICES", "chat,agent")
	t.Setenv("TRAE_EXEC_REVIEW_CAPABILITY", "review-v1")
	t.Setenv("TRAE_IDE_LEGACY_TOKEN_HEADERS", "true")
	t.Setenv("TRAE_ACTIVITY_RUST_TIMEOUT", "15s")
	t.Setenv("TRAE_BRIDGE_TRANSPORT", "")
	t.Setenv("TRAE_FRONTIER", "1")
	t.Setenv("TRAE_NATIVE_FRONTIER", "")
	t.Setenv("TRAE_V5_ZSTD_THRESHOLD", "2048")

	resp := a.settingsResponse(httptest.NewRequest(http.MethodGet, "/admin/api/trae/settings", nil))
	settings, ok := resp["settings"].(map[string]any)
	if !ok {
		t.Fatalf("missing settings map: %#v", resp)
	}
	wantFields := map[string]any{
		"native_v5_followup_continue":   false,
		"native_history_chars":          64000,
		"native_history_ttl":            7200,
		"account_rotation_idle_seconds": 900,
		"conversation_affinity_ttl":     3600,
		"stream_heartbeat":              20,
		"image_history_ttl":             43200,
		"cloud_user_agent":              "TraeTest/1.0",
		"authorized_services":           "chat,agent",
		"exec_review_capability":        "review-v1",
		"legacy_token_headers":          true,
		"activity_rust_timeout":         "15s",
		"bridge_transport":              "aha",
		"v5_zstd_threshold":             2048,
	}
	for key, want := range wantFields {
		if got := settings[key]; got != want {
			t.Fatalf("settings[%s] = %#v, want %#v", key, got, want)
		}
	}
	for key, want := range map[string]any{
		"cloud_user_agent":       "TraeTest/1.0",
		"authorized_services":    "chat,agent",
		"exec_review_capability": "review-v1",
		"legacy_token_headers":   true,
		"activity_rust_timeout":  "15s",
		"bridge_transport":       "aha",
		"v5_zstd_threshold":      2048,
	} {
		if got := resp[key]; got != want {
			t.Fatalf("top-level %s = %#v, want %#v", key, got, want)
		}
	}

	t.Setenv("TRAE_BRIDGE_TRANSPORT", "")
	t.Setenv("TRAE_FRONTIER", "")
	t.Setenv("TRAE_NATIVE_FRONTIER", "false")
	t.Setenv("TRAE_V5_ZSTD_THRESHOLD", "")
	resp = a.settingsResponse(httptest.NewRequest(http.MethodGet, "/admin/api/trae/settings", nil))
	settings = resp["settings"].(map[string]any)
	if settings["bridge_transport"] != "http" {
		t.Fatalf("default bridge_transport = %#v, want http", settings["bridge_transport"])
	}
	if settings["v5_zstd_threshold"] != 1024 {
		t.Fatalf("default v5_zstd_threshold = %#v, want 1024", settings["v5_zstd_threshold"])
	}
}

func TestSettingsPatchRejectsOutOfRange(t *testing.T) {
	db := adminTestDB(t)
	cfg := &config.Config{}
	a := &Admin{cfg: cfg, db: db}
	patch := func(values map[string]any) *httptest.ResponseRecorder {
		body, err := json.Marshal(map[string]any{"values": values})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPatch, "/admin/api/common/settings", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		a.patchSettings(rec, req, "")
		return rec
	}
	// 冷却时长下限统一 30s，越界返回 400 而不是静默 clamp。
	if rec := patch(map[string]any{"account_cooldown": 10}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "冷却时长") {
		t.Fatalf("account_cooldown=10 status=%d body=%s", rec.Code, rec.Body.String())
	}
	if cfg.AccountCooldown == 10 {
		t.Fatal("out-of-range cooldown must not be applied")
	}
	if rec := patch(map[string]any{"account_cooldown": 30}); rec.Code != http.StatusOK || cfg.AccountCooldown != 30 {
		t.Fatalf("account_cooldown=30 status=%d body=%s cfg=%d", rec.Code, rec.Body.String(), cfg.AccountCooldown)
	}
	// 其他数值字段越界同样拒绝。
	for _, tc := range []struct {
		key   string
		value any
	}{
		{"first_token_timeout", 5},
		{"billing_window_seconds", 10},
		{"default_concurrency", 0},
		{"min_account_credits", -1},
	} {
		if rec := patch(map[string]any{tc.key: tc.value}); rec.Code != http.StatusBadRequest {
			t.Fatalf("PATCH %s=%v should be 400, got %d body=%s", tc.key, tc.value, rec.Code, rec.Body.String())
		}
	}
}
