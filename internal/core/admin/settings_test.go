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
		"conversation_affinity_ttl": 3600,
		"stream_heartbeat":          20,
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
	if cfg.ConversationAffinityTTL != 3600 || cfg.StreamHeartbeat != 20 {
		t.Fatalf("int settings not updated: %+v", cfg)
	}
	for key, want := range map[string]any{
		"conversation_affinity_ttl": float64(3600),
		"stream_heartbeat":          float64(20),
	} {
		if got := resp.Settings[key]; got != want {
			t.Fatalf("response settings[%s] = %#v, want %#v", key, got, want)
		}
	}
	for key, want := range map[string]string{
		"config:conversation_affinity_ttl": "3600",
		"config:stream_heartbeat":          "20",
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
		{"conversation_affinity_ttl", 30 * 86400, func() int { return cfg.ConversationAffinityTTL }},
		{"stream_heartbeat", 3600, func() int { return cfg.StreamHeartbeat }},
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

func TestApplyPersistedSettingsIgnoresFixedDefaults(t *testing.T) {
	db := adminTestDB(t)
	ctx := context.Background()
	for key, value := range map[string]string{
		"native_v5_followup_continue": "false",
		"stream_heartbeat":            "0",
		"native_tools":                "false",
		"strict_tool_args":            "false",
		"refresh_device_info":         "false",
		"text_history_ratio":          "0.5",
		"native_history_ratio":        "0.5",
		"native_history_chars":        "64000",
		"image_history_ttl":           "999",
	} {
		if err := db.SetSetting(ctx, "config:"+key, value); err != nil {
			t.Fatal(err)
		}
	}
	// native_history_ttl 是可写持久化设置（「会话续聊时长」），启动时必须应用。
	if err := db.SetSetting(ctx, "config:native_history_ttl", "7200"); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		StreamHeartbeat:    30,
		NativeTools:        true,
		StrictToolArgs:     true,
		RefreshDeviceInfo:  true,
		NativeHistoryRatio: 1,
		NativeHistoryChars: 0,
		NativeHistoryTTL:   config.SecondsPerDay,
		ImageHistoryTTL:    12 * 3600,
	}
	ApplyPersistedSettings(ctx, cfg, db)
	if cfg.StreamHeartbeat != 0 {
		t.Fatalf("persisted writable settings not applied: %+v", cfg)
	}
	if !cfg.NativeTools || !cfg.StrictToolArgs || !cfg.RefreshDeviceInfo ||
		cfg.NativeHistoryRatio != 1 || cfg.NativeHistoryChars != 0 ||
		cfg.ImageHistoryTTL != 12*3600 {
		t.Fatalf("fixed defaults overwritten by stale persisted values: %+v", cfg)
	}
	if cfg.NativeHistoryTTL != 7200 {
		t.Fatalf("persisted native_history_ttl not applied: %d, want 7200", cfg.NativeHistoryTTL)
	}
}

func TestSettingsResponseNewFieldsAndDiagnostics(t *testing.T) {
	cfg := &config.Config{
		ConversationAffinityTTL: 3600,
		StreamHeartbeat:         20,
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
		"conversation_affinity_ttl": 3600,
		"stream_heartbeat":          20,
		"native_tools":              true,
		"strict_tool_args":          true,
		"refresh_device_info":       true,
		"cloud_user_agent":          "TraeTest/1.0",
		"authorized_services":       "chat,agent",
		"exec_review_capability":    "review-v1",
		"legacy_token_headers":      true,
		"activity_rust_timeout":     "15s",
		"bridge_transport":          "aha",
		"v5_zstd_threshold":         2048,
	}
	for key, want := range wantFields {
		if got := settings[key]; got != want {
			t.Fatalf("settings[%s] = %#v, want %#v", key, got, want)
		}
	}
	for _, removed := range []string{"text_history_ratio", "native_history_ratio", "native_history_chars", "image_history_ttl"} {
		if _, exists := settings[removed]; exists {
			t.Fatalf("removed setting %s should not appear in settingsResponse", removed)
		}
	}
	// account_rotation_idle_seconds 为可读写设置（Buddy / Xhx 始终使用；Trae 仅在续聊关闭时使用），需在 settingsResponse 中回显。
	if got := settings["account_rotation_idle_seconds"]; got != 0 {
		t.Fatalf("settings[account_rotation_idle_seconds] = %#v, want 0", got)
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
	if rec := patch(map[string]any{"account_cooldown": 10}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "冷却时长") {
		t.Fatalf("account_cooldown=10 status=%d body=%s", rec.Code, rec.Body.String())
	}
	if cfg.AccountCooldown == 10 {
		t.Fatal("out-of-range cooldown must not be applied")
	}
	if rec := patch(map[string]any{"account_cooldown": 30}); rec.Code != http.StatusOK || cfg.AccountCooldown != 30 {
		t.Fatalf("account_cooldown=30 status=%d body=%s cfg=%d", rec.Code, rec.Body.String(), cfg.AccountCooldown)
	}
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
	for _, key := range []string{
		"native_tools", "strict_tool_args", "refresh_device_info", "text_history_ratio",
		"native_history_ratio", "native_history_chars", "image_history_ttl",
	} {
		if rec := patch(map[string]any{key: false}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "settings_not_writable") {
			t.Fatalf("fixed setting %s must not be writable: status=%d body=%s", key, rec.Code, rec.Body.String())
		}
	}
	if rec := patch(map[string]any{"native_v5": false}); rec.Code != http.StatusOK || cfg.NativeV5 {
		t.Fatalf("native_v5 should remain toggleable: status=%d cfg.NativeV5=%v", rec.Code, cfg.NativeV5)
	}
	if rec := patch(map[string]any{"native_continuation": true}); rec.Code != http.StatusOK || !cfg.NativeContinuation {
		t.Fatalf("native_continuation should be toggleable: status=%d cfg.NativeContinuation=%v", rec.Code, cfg.NativeContinuation)
	}
	if rec := patch(map[string]any{"native_continuation": false}); rec.Code != http.StatusOK || cfg.NativeContinuation {
		t.Fatalf("native_continuation should be toggleable back off: status=%d cfg.NativeContinuation=%v", rec.Code, cfg.NativeContinuation)
	}
	// account_rotation_credit_share 不直接可写：面板写的是 session_credit_share，后端经 settingsPersistMap 映射到该键。
	for _, key := range []string{"account_rotation_credit_share"} {
		if rec := patch(map[string]any{key: 1}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "settings_not_writable") {
			t.Fatalf("mapped setting %s must not be directly writable: status=%d body=%s", key, rec.Code, rec.Body.String())
		}
	}
}

// account_rotation_idle_seconds 为可写设置：Buddy / Xhx 始终按空闲换号；Trae 仅在「服务端续聊」关闭时按空闲换号。
func TestSettingsPatchAccountRotationIdleSeconds(t *testing.T) {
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
	rec := patch(map[string]any{"account_rotation_idle_seconds": 900})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH account_rotation_idle_seconds=900 status=%d body=%s", rec.Code, rec.Body.String())
	}
	if cfg.AccountRotationIdleSeconds != 900 {
		t.Fatalf("cfg.AccountRotationIdleSeconds = %d, want 900", cfg.AccountRotationIdleSeconds)
	}
	var resp struct {
		Changed  []string       `json:"changed"`
		Settings map[string]any `json:"settings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Changed) != 1 || resp.Changed[0] != "account_rotation_idle_seconds" {
		t.Fatalf("changed = %#v, want [account_rotation_idle_seconds]", resp.Changed)
	}
	if got := resp.Settings["account_rotation_idle_seconds"]; got != float64(900) {
		t.Fatalf("response settings[account_rotation_idle_seconds] = %#v, want 900", got)
	}
	raw, ok, err := db.GetSetting(context.Background(), "config:account_rotation_idle_seconds")
	if err != nil || !ok || raw != "900" {
		t.Fatalf("persisted config:account_rotation_idle_seconds = %q ok=%v err=%v, want %q", raw, ok, err, "900")
	}
	// GET 回显当前值，供面板回填。
	settings := a.settingsResponse(httptest.NewRequest(http.MethodGet, "/admin/api/common/settings", nil))["settings"].(map[string]any)
	if got := settings["account_rotation_idle_seconds"]; got != 900 {
		t.Fatalf("GET settings[account_rotation_idle_seconds] = %#v, want 900", got)
	}
	// 0 表示不按空闲换号，必须允许写入。
	if rec := patch(map[string]any{"account_rotation_idle_seconds": 0}); rec.Code != http.StatusOK || cfg.AccountRotationIdleSeconds != 0 {
		t.Fatalf("PATCH account_rotation_idle_seconds=0 status=%d body=%s cfg=%d", rec.Code, rec.Body.String(), cfg.AccountRotationIdleSeconds)
	}
	// 超过 30 天上限返回 400，不再静默 clamp。
	if rec := patch(map[string]any{"account_rotation_idle_seconds": 30*86400 + 1}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "账号轮换空闲时长") {
		t.Fatalf("out-of-range account_rotation_idle_seconds status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// account_rotation_idle_seconds 与 account_rotation_credit_share 均为有效持久化设置，启动时应正常应用。
func TestApplyPersistedSettingsRotationKeys(t *testing.T) {
	db := adminTestDB(t)
	ctx := context.Background()
	for key, value := range map[string]string{"account_rotation_idle_seconds": "900", "account_rotation_credit_share": "0.5"} {
		if err := db.SetSetting(ctx, "config:"+key, value); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{}
	ApplyPersistedSettings(ctx, cfg, db)
	if cfg.AccountRotationIdleSeconds != 900 {
		t.Fatalf("persisted account_rotation_idle_seconds not applied: %+v", cfg)
	}
	if cfg.AccountRotationCreditShare != 0.5 {
		t.Fatalf("persisted account_rotation_credit_share not applied: %+v", cfg)
	}
}

// native_history_ttl（会话续聊时长）为可写持久化设置：PATCH 落库、GET 回显，范围 1 小时 ~ 30 天。
func TestSettingsPatchNativeHistoryTTL(t *testing.T) {
	db := adminTestDB(t)
	cfg := &config.Config{NativeHistoryTTL: 2 * config.SecondsPerDay}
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

	rec := patch(map[string]any{"native_history_ttl": 7200})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH native_history_ttl=7200 status=%d body=%s", rec.Code, rec.Body.String())
	}
	if cfg.NativeHistoryTTL != 7200 {
		t.Fatalf("cfg.NativeHistoryTTL = %d, want 7200", cfg.NativeHistoryTTL)
	}
	var resp struct {
		Changed  []string       `json:"changed"`
		Settings map[string]any `json:"settings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Changed) != 1 || resp.Changed[0] != "native_history_ttl" {
		t.Fatalf("changed = %#v, want [native_history_ttl]", resp.Changed)
	}
	if got := resp.Settings["native_history_ttl"]; got != float64(7200) {
		t.Fatalf("response settings[native_history_ttl] = %#v, want 7200", got)
	}
	raw, ok, err := db.GetSetting(context.Background(), "config:native_history_ttl")
	if err != nil || !ok || raw != "7200" {
		t.Fatalf("persisted config:native_history_ttl = %q ok=%v err=%v, want %q", raw, ok, err, "7200")
	}
	// GET 回显当前值，供面板回填。
	settings := a.settingsResponse(httptest.NewRequest(http.MethodGet, "/admin/api/trae/settings", nil))["settings"].(map[string]any)
	if got := settings["native_history_ttl"]; got != 7200 {
		t.Fatalf("GET settings[native_history_ttl] = %#v, want 7200", got)
	}

	// 低于 1 小时或高于 30 天均返回 400，不再静默 clamp。
	for _, tc := range []struct {
		value int
	}{
		{3599},
		{30*86400 + 1},
	} {
		if rec := patch(map[string]any{"native_history_ttl": tc.value}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "会话续聊时长") {
			t.Fatalf("out-of-range native_history_ttl=%d status=%d body=%s", tc.value, rec.Code, rec.Body.String())
		}
	}
	if cfg.NativeHistoryTTL != 7200 {
		t.Fatalf("out-of-range patch must not be applied, cfg.NativeHistoryTTL = %d", cfg.NativeHistoryTTL)
	}
}
