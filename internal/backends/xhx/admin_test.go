package xhx

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

func adminTestStore(t *testing.T) (*store.DB, *config.Config) {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	master := make([]byte, 32)
	for i := range master {
		master[i] = byte(i + 1)
	}
	return db, &config.Config{MasterKey: master}
}

func TestAdminHandlerConfigAndModels(t *testing.T) {
	db, cfg := adminTestStore(t)
	cfg.ReasoningMapping = true
	box, err := security.NewSecretBox(cfg.MasterKey)
	if err != nil {
		t.Fatal(err)
	}
	p := New(cfg, db).(*Provider)
	h := p.AdminHandler(adminapi.Deps{DB: db, Box: box})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/config", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /config status=%d body=%s", rec.Code, rec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["provider"] != "xhx" || got["configured"] != true {
		t.Fatalf("unexpected config response: %+v", got)
	}
	cfgPayload := got["config"].(map[string]any)
	if cfgPayload["origin"] != "https://xiaohuanxiong.com" {
		t.Fatalf("unexpected origin: %+v", cfgPayload)
	}
	// 响应统一 {settings, raw, config} 形状。
	for _, key := range []string{"settings", "raw", "config"} {
		if _, ok := got[key].(map[string]any); !ok {
			t.Fatalf("missing %s map in config response: %+v", key, got)
		}
	}
	if got["display_name"] != "Xhx" {
		t.Fatalf("display_name = %v, want Xhx", got["display_name"])
	}

	req := httptest.NewRequest(http.MethodPatch, "/config", strings.NewReader(`{"origin":"https://x.example/","max_inflight":3}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /config status=%d body=%s", rec.Code, rec.Body.String())
	}
	snap := p.configSnapshot()
	if snap.Origin != "https://x.example" || snap.MaxInflight != 3 {
		t.Fatalf("provider config not updated: %+v", snap)
	}
	rawSetting, ok, err := db.GetSetting(context.Background(), configSettingKey)
	if err != nil || !ok || !strings.Contains(rawSetting, "https://x.example") {
		t.Fatalf("config not persisted: ok=%v err=%v raw=%s", ok, err, rawSetting)
	}

	// 接受 {values:{...}} 包装；未知键返回 400 settings_not_writable。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/config", strings.NewReader(`{"values":{"cooldown":45}}`)))
	if rec.Code != http.StatusOK || p.configSnapshot().Cooldown != 45 {
		t.Fatalf("PATCH values wrapper status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/config", strings.NewReader(`{"values":{"not_a_setting":1}}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "settings_not_writable: not_a_setting") {
		t.Fatalf("unknown key status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/config", strings.NewReader(`{"cooldown":5}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "冷却时长") {
		t.Fatalf("cooldown below 30 status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 签到设置统一走 /settings 的 checkin_* 键。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/settings", strings.NewReader(`{"values":{"checkin_auto":true,"checkin_auto_time":"08:30","checkin_ungrouped":false}}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH checkin settings status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/settings", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /settings status=%d", rec.Code)
	}
	var settingsResp struct {
		Settings map[string]any `json:"settings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &settingsResp); err != nil {
		t.Fatal(err)
	}
	if settingsResp.Settings["checkin_auto"] != true || settingsResp.Settings["checkin_auto_time"] != "08:30,21:00" || settingsResp.Settings["checkin_ungrouped"] != false {
		t.Fatalf("checkin settings not reflected: %+v", settingsResp.Settings)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/config", strings.NewReader(`{"origin":"ftp://bad"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid origin status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 目录缓存落库后可被全新实例读取，并映射思考档位。
	items := []catalogModel{{
		Name: "m1", Visible: true, Description: "M1", Category: "chat",
		ContextWindow: 100000, MaxTokens: 8192, Multiplier: 1.5, Vision: true,
		Thinking: &thinkingCap{Managed: true, Supported: true, CanDisable: true, DefaultLevel: "level_4", Levels: []string{"level_1", "level_4", "level_5"}, Labels: map[string]string{"level_1": "Low", "level_4": "High", "level_5": "Max"}},
	}}
	rawCatalog, _ := json.Marshal(items)
	if err := p.store.saveCatalog(context.Background(), rawCatalog, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	p2 := New(cfg, db).(*Provider)
	h2 := p2.AdminHandler(adminapi.Deps{DB: db})
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /models status=%d body=%s", rec.Code, rec.Body.String())
	}
	var list struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Models) != 1 || list.Models[0]["name"] != "m1" || list.Models[0]["vision"] != true {
		t.Fatalf("unexpected models payload: %+v", list)
	}
	if list.Models[0]["id"] != "xhx/m1" || list.Models[0]["raw_id"] != "m1" {
		t.Fatalf("admin models id should be prefixed with xhx/: %+v", list.Models[0])
	}
	if list.Models[0]["prompt_max_tokens"] != float64(91808) || list.Models[0]["usage_cost"] != float64(1.5) || list.Models[0]["max_mode"] != false {
		t.Fatalf("model derived fields = prompt_max=%v usage_cost=%v max_mode=%v", list.Models[0]["prompt_max_tokens"], list.Models[0]["usage_cost"], list.Models[0]["max_mode"])
	}
	levels, _ := list.Models[0]["reasoning_levels"].([]any)
	if len(levels) != 3 || levels[0] != "low" || levels[1] != "high" || levels[2] != "max" {
		t.Fatalf("mapped reasoning levels = %v", levels)
	}
	if list.Models[0]["is_default"] != false {
		t.Fatalf("is_default should be false: %+v", list.Models[0])
	}
	if list.Models[0]["default_reasoning_level"] != "high" {
		t.Fatalf("mapped default reasoning = %v", list.Models[0]["default_reasoning_level"])
	}

	// 关闭思考映射后应返回小浣熊原生档位。
	rawCfg := *cfg
	rawCfg.ReasoningMapping = false
	p2.ApplyConfig(&rawCfg)
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /models raw status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	levels, _ = list.Models[0]["reasoning_levels"].([]any)
	if len(levels) != 3 || levels[0] != "level_1" || levels[1] != "level_4" || levels[2] != "level_5" {
		t.Fatalf("raw reasoning levels = %v", levels)
	}
	if list.Models[0]["default_reasoning_level"] != "level_4" {
		t.Fatalf("raw default reasoning = %v", list.Models[0]["default_reasoning_level"])
	}
}

func TestAdminHandlerUsageAndLogs(t *testing.T) {
	db, cfg := adminTestStore(t)
	now := time.Now().Unix()
	if _, err := db.Write().Exec(`INSERT INTO api_keys(id,name,key_hash,provider,created_at,updated_at) VALUES(?,?,?,?,?,?)`, "kx", "xhx-key", "hash-xhx", "xhx", now, now); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct {
		provider, key, model string
		tokens               int
	}{
		{"xhx", "kx", "m1", 100},
		{"xhx", "kx", "m2", 50},
		{"trae", "kt", "other", 999},
	} {
		if _, err := db.Write().Exec(`INSERT INTO usage_events(request_id,api_key_id,provider,model,endpoint,status,total_tokens,credits,created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
			"req-"+spec.model, spec.key, spec.provider, spec.model, "/v1/chat/completions", 200, spec.tokens, 0.25, now); err != nil {
			t.Fatal(err)
		}
	}
	p := New(cfg, db).(*Provider)
	h := p.AdminHandler(adminapi.Deps{DB: db})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage?range=all", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET usage status=%d body=%s", rec.Code, rec.Body.String())
	}
	var overview struct {
		Summary map[string]any   `json:"summary"`
		ByModel []map[string]any `json:"by_model"`
		ByKey   []map[string]any `json:"by_key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &overview); err != nil {
		t.Fatal(err)
	}
	if int(overview.Summary["requests"].(float64)) != 2 || overview.ByModel[0]["name"] != "m1" {
		t.Fatalf("unexpected xhx overview: %+v", overview)
	}
	if len(overview.ByModel) != 2 || len(overview.ByKey) != 1 || overview.ByKey[0]["name"] != "xhx-key" {
		t.Fatalf("unexpected xhx breakdown: %+v", overview)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/logs?range=1d&limit=10", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET logs status=%d body=%s", rec.Code, rec.Body.String())
	}
	var logs struct {
		Items []map[string]any `json:"items"`
		Total int              `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &logs); err != nil {
		t.Fatal(err)
	}
	if logs.Total != 2 || len(logs.Items) != 2 {
		t.Fatalf("xhx logs should only include xhx rows: %+v", logs)
	}
	for _, item := range logs.Items {
		if item["provider"] != "xhx" {
			t.Fatalf("xhx logs leaked other provider: %+v", item)
		}
	}

	// 日志里的账号列显示昵称而不是 UID。
	ctx := context.Background()
	if err := p.store.saveAccount(ctx, &Account{AccountID: "u-log", Nickname: "日志昵称", AccessToken: "tok-log"}); err != nil {
		t.Fatalf("save account: %v", err)
	}
	if _, err := db.Write().Exec(`INSERT INTO usage_events(request_id,api_key_id,provider,model,endpoint,status,total_tokens,credits,account_id,created_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		"req-log", "kx", "xhx", "m1", "/v1/chat/completions", 200, 10, 0.25, "u-log", now); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/logs?range=1d&limit=10", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET logs after account event status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &logs); err != nil {
		t.Fatal(err)
	}
	foundLabel := false
	for _, item := range logs.Items {
		if item["account_id"] == "u-log" {
			if item["account_label"] != "日志昵称" {
				t.Fatalf("account_label = %v, want 日志昵称", item["account_label"])
			}
			foundLabel = true
		}
	}
	if !foundLabel {
		t.Fatalf("log row for u-log missing: %+v", logs.Items)
	}
}

func TestAdminCreditsRefresh(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	h := p.AdminHandler(adminapi.Deps{DB: db})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/credits/refresh", strings.NewReader(`{}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("POST /credits/refresh status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAdminLogsFilterByIPAndChargeType(t *testing.T) {
	db, cfg := adminTestStore(t)
	now := time.Now().Unix()
	for _, spec := range []struct {
		id, endpoint, ip string
	}{
		{"t1", "/v1/chat/completions", "10.0.0.1"},
		{"t2", "/v1/responses", "10.0.0.10"},
		{"i1", "/v1/images/generations", "10.0.0.1"},
		{"v1", "/v1/videos/generations", "10.0.0.2"},
	} {
		if _, err := db.Write().Exec(`INSERT INTO usage_events(request_id,api_key_id,provider,model,endpoint,status,total_tokens,credits,source_ip,created_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
			spec.id, "kx", "xhx", "m1", spec.endpoint, 200, 10, 0.25, spec.ip, now); err != nil {
			t.Fatal(err)
		}
	}
	p := New(cfg, db).(*Provider)
	h := p.AdminHandler(adminapi.Deps{DB: db})
	for _, tc := range []struct {
		query string
		want  string
	}{
		{"charge_type=text", "t2,t1"},
		{"charge_type=image", "i1"},
		{"charge_type=video", "v1"},
		{"ip=10.0.0.1", "i1,t2,t1"},
		{"ip=10.0.0.1&charge_type=text", "t2,t1"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/logs?range=1d&limit=10&"+tc.query, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET logs?%s status=%d body=%s", tc.query, rec.Code, rec.Body.String())
		}
		var logs struct {
			Items []map[string]any `json:"items"`
			Total int              `json:"total"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &logs); err != nil {
			t.Fatal(err)
		}
		ids := make([]string, 0, len(logs.Items))
		for _, item := range logs.Items {
			ids = append(ids, item["request_id"].(string))
		}
		if strings.Join(ids, ",") != tc.want || logs.Total != len(logs.Items) {
			t.Fatalf("/logs?%s ids=%v total=%d, want %s", tc.query, ids, logs.Total, tc.want)
		}
	}
}

func TestAdminAccountsAndDevice(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	ctx := context.Background()
	acc := &Account{AccountID: "u1", Nickname: "测试号", AccessToken: "tok-1", RefreshToken: "ref-1", ExpiresAt: time.Now().Add(48*time.Hour).Unix() * 1000, NationCode: "86"}
	if err := p.store.saveAccount(ctx, acc); err != nil {
		t.Fatalf("save account: %v", err)
	}
	if _, err := p.store.ensureDevice(ctx, "u1"); err != nil {
		t.Fatalf("ensure device: %v", err)
	}
	h := p.AdminHandler(adminapi.Deps{DB: db})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/accounts", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET accounts status=%d body=%s", rec.Code, rec.Body.String())
	}
	var accounts struct {
		Accounts []map[string]any `json:"accounts"`
		Counts   map[string]any   `json:"counts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &accounts); err != nil {
		t.Fatal(err)
	}
	if len(accounts.Accounts) != 1 || accounts.Accounts[0]["uid"] != "u1" || accounts.Accounts[0]["renew"] != true {
		t.Fatalf("unexpected accounts: %+v", accounts)
	}
	if accounts.Counts["total"].(float64) != 1 || accounts.Counts["ready"].(float64) != 1 {
		t.Fatalf("unexpected counts: %+v", accounts.Counts)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/device", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "client_device_id") {
		t.Fatalf("GET device status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/accounts/u1", strings.NewReader(`{"model_requests_enabled":false}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH model requests status=%d body=%s", rec.Code, rec.Body.String())
	}
	modelGot, _ := p.store.getAccount(ctx, "u1")
	if modelGot == nil || modelGot.Disabled || !modelGot.ModelDisabled {
		t.Fatalf("model requests should be disabled without full disable: %+v", modelGot)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/accounts", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"model_requests_enabled":false`) {
		t.Fatalf("GET accounts should report model_requests_enabled=false: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/accounts/u1", strings.NewReader(`{"model_requests_enabled":true}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH model requests enable status=%d body=%s", rec.Code, rec.Body.String())
	}
	if modelGot, _ = p.store.getAccount(ctx, "u1"); modelGot == nil || modelGot.ModelDisabled {
		t.Fatalf("model requests should be re-enabled: %+v", modelGot)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/accounts/u1", strings.NewReader(`{"disabled":true}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH account status=%d body=%s", rec.Code, rec.Body.String())
	}
	got, _ := p.store.getAccount(ctx, "u1")
	if got == nil || !got.Disabled {
		t.Fatalf("account not disabled: %+v", got)
	}
	// 编辑备注：PATCH 接受 note，列表与详情回填。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/accounts/u1", strings.NewReader(`{"note":"  备用号  "}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"note":"备用号"`) {
		t.Fatalf("PATCH note status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/accounts", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"note":"备用号"`) {
		t.Fatalf("GET accounts should include note: %d %s", rec.Code, rec.Body.String())
	}
}

func TestAdminLoginImportWithMockUpstream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/web/auth/v1/user_info":
			_, _ = w.Write([]byte(`{"code":0,"data":{"id":"9001","name":"导入测试","trusted_device":{"trusted":false,"needs_bind":true,"needsBind":true}}}`))
		case "/api/web/auth/v1/devices_current_bind":
			_, _ = w.Write([]byte(`{"code":0,"data":{"device_id":"dev-upstream-1"}}`))
		case "/api/web/desktop/v1/login/points/grant":
			_, _ = w.Write([]byte(`{"code":0,"data":{"granted":false}}`))
		case "/api/web/points/v1/tasks":
			_, _ = w.Write([]byte(`{"code":0,"data":{"new_user_task_states":[{"key":"register_pack","status":"completed"},{"key":"desktop_login","status":"completed"}]}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		}
	}))
	defer srv.Close()
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	if _, _, err := p.updateConfig(context.Background(), map[string]any{"origin": srv.URL}); err != nil {
		t.Fatal(err)
	}
	h := p.AdminHandler(adminapi.Deps{DB: db})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/login/import", strings.NewReader(`{"access_token":"tok-import"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	acc, err := p.store.getAccount(context.Background(), "9001")
	if err != nil || acc == nil {
		t.Fatalf("imported account missing: %v", err)
	}
	if acc.DeviceBound != "bound" || acc.DeviceID != "dev-upstream-1" || acc.ClientDeviceID == "" {
		t.Fatalf("auto device bind not applied: %+v", acc)
	}
}

func TestAdminExportAndImportRaccoonJSON(t *testing.T) {
	userInfoCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/web/auth/v1/user_info":
			userInfoCalls++
			_, _ = w.Write([]byte(`{"code":0,"data":{"id":"9002","name":"导出测试","phone":"13800000000","trusted_device":{"trusted":true,"needs_bind":false}}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		}
	}))
	defer srv.Close()
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	if _, _, err := p.updateConfig(context.Background(), map[string]any{"origin": srv.URL}); err != nil {
		t.Fatal(err)
	}
	h := p.AdminHandler(adminapi.Deps{DB: db})
	ctx := context.Background()

	// 导入：识别小浣熊 JSON 的 at/rt/login_account/session_id/device_id 别名。
	importBody := `{"access_token":"tok-at","refresh_token":"tok-rt","office_identity":"personal","login_account":"13800000000","session_id":"ses-1","device_id":"dev-1"}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/login/import", strings.NewReader(importBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	acc, err := p.store.getAccount(ctx, "9002")
	if err != nil || acc == nil {
		t.Fatalf("imported account missing: %v", err)
	}
	if acc.Phone != "13800000000" || acc.RefreshToken != "tok-rt" || acc.OfficeIdentity != "personal" || acc.DeviceSessionID != "ses-1" || acc.DeviceID != "dev-1" {
		t.Fatalf("raccoon aliases not applied: %+v", acc)
	}
	// 模拟密码登录保存过密码的账号，导出应带解密后的密码。
	acc.Password = "pw-secret"
	acc.LoginMethod = "password"
	if err := p.store.saveAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/accounts/export", strings.NewReader(`{"account_ids":["9002"],"disable":false}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("export status=%d body=%s", rec.Code, rec.Body.String())
	}
	var exported struct {
		OK       bool             `json:"ok"`
		Exported int              `json:"exported"`
		Disabled int              `json:"disabled"`
		Accounts []map[string]any `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &exported); err != nil {
		t.Fatal(err)
	}
	if !exported.OK || exported.Exported != 1 || len(exported.Accounts) != 1 {
		t.Fatalf("unexpected export response: %+v", exported)
	}
	item := exported.Accounts[0]
	if item["phone"] != "13800000000" || item["login_account"] != "13800000000" || item["password"] != "pw-secret" {
		t.Fatalf("unexpected export identity fields: %+v", item)
	}
	if item["at"] != "tok-at" || item["token"] != "tok-at" || item["access_token"] != "tok-at" || item["xhx_token"] != "tok-at" {
		t.Fatalf("unexpected export token fields: %+v", item)
	}
	if item["rt"] != "tok-rt" || item["refresh_token"] != "tok-rt" || item["uid"] != "9002" || item["user_id"] != "9002" {
		t.Fatalf("unexpected export account fields: %+v", item)
	}
	if item["session_id"] != "ses-1" || item["device_id"] != "dev-1" {
		t.Fatalf("device fields not exported: %+v", item)
	}
	nested, _ := item["account"].(map[string]any)
	if nested == nil || nested["uid"] != "9002" || nested["at"] != "tok-at" || nested["rt"] != "tok-rt" {
		t.Fatalf("unexpected nested account: %+v", nested)
	}

	// 批量导入导出文件：按 uid 已存在记为更新，带密码的账号保留密码用于后续续期；支持指定 pool_id。
	if _, err := db.Write().Exec("INSERT INTO account_pools(id,name,sort_order,created_at,updated_at,provider) VALUES(?,?,?,?,?,?)", "pool-imp", "导入池", 0, 1, 1, "xhx"); err != nil {
		t.Fatal(err)
	}
	rawExport, _ := json.Marshal(map[string]any{"accounts": exported.Accounts, "pool_id": "pool-imp"})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/accounts/import/json", strings.NewReader(string(rawExport))))
	if rec.Code != http.StatusOK {
		t.Fatalf("batch import status=%d body=%s", rec.Code, rec.Body.String())
	}
	var batch struct {
		OK      bool  `json:"ok"`
		Created int   `json:"created"`
		Updated int   `json:"updated"`
		Failed  []any `json:"failed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &batch); err != nil {
		t.Fatal(err)
	}
	if !batch.OK || batch.Updated != 1 || batch.Created != 0 || len(batch.Failed) != 0 {
		t.Fatalf("unexpected batch import response: %+v", batch)
	}
	again, _ := p.store.getAccount(ctx, "9002")
	if again == nil || again.Password != "pw-secret" || again.LoginMethod != "import" || !again.CanRelogin() {
		t.Fatalf("imported password should be saved for renewal: %+v", again)
	}
	if again.PoolID != "pool-imp" {
		t.Fatalf("imported account should join pool: %+v", again)
	}
	if userInfoCalls == 0 {
		t.Fatal("upstream user_info was not consulted on import")
	}

	// 导出后停用。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/accounts/export", strings.NewReader(`{"account_ids":["9002"],"disable":true}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("export disable status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &exported); err != nil {
		t.Fatal(err)
	}
	if exported.Disabled != 1 {
		t.Fatalf("export disable count=%d", exported.Disabled)
	}
	if final, _ := p.store.getAccount(ctx, "9002"); final == nil || !final.Disabled {
		t.Fatalf("account should be disabled after export: %+v", final)
	}
}

func TestAdminAccountEventsAndDeviceDetail(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	ctx := context.Background()
	acc := &Account{AccountID: "u-evt", Nickname: "日志号", AccessToken: "tok", ExpiresAt: time.Now().Add(24*time.Hour).Unix() * 1000}
	if err := p.store.saveAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	if _, err := p.store.ensureDevice(ctx, acc.AccountID); err != nil {
		t.Fatal(err)
	}
	p.store.addEvent(ctx, "account", acc.AccountID, "import", "导入账号成功（导入）")
	p.store.addEvent(ctx, "token", acc.AccountID, "ok", "令牌续期成功")
	p.store.addEvent(ctx, "checkin", acc.AccountID, "ok", "领取今日积分成功，到账 300 积分")
	p.store.addEvent(ctx, "risk", acc.AccountID, "200109", "触发受限")
	h := p.AdminHandler(adminapi.Deps{DB: db})

	type eventPage struct {
		OK      bool             `json:"ok"`
		Events  []map[string]any `json:"events"`
		Counts  map[string]int   `json:"counts"`
		HasMore bool             `json:"has_more"`
	}
	getEvents := func(query string) eventPage {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/accounts/"+acc.AccountID+"/events"+query, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("events status=%d body=%s", rec.Code, rec.Body.String())
		}
		var page eventPage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		return page
	}

	all := getEvents("")
	if !all.OK || len(all.Events) != 4 || all.HasMore {
		t.Fatalf("unexpected events page: %+v", all)
	}
	if all.Counts["account"] != 1 || all.Counts["token"] != 1 || all.Counts["checkin"] != 1 || all.Counts["status"] != 1 {
		t.Fatalf("unexpected counts: %+v", all.Counts)
	}
	if all.Events[0]["event"] != "status_cooldown" || all.Events[1]["event"] != "checkin_ok" || all.Events[2]["event"] != "token_refresh_ok" || all.Events[3]["event"] != "account_imported" {
		t.Fatalf("unexpected event order/names: %+v", all.Events)
	}

	tokenPage := getEvents("?category=token")
	if len(tokenPage.Events) != 1 || tokenPage.Events[0]["event"] != "token_refresh_ok" || tokenPage.Counts["account"] != 1 {
		t.Fatalf("unexpected category filter result: %+v", tokenPage)
	}

	limited := getEvents("?limit=1")
	if len(limited.Events) != 1 || !limited.HasMore {
		t.Fatalf("unexpected limit result: %+v", limited)
	}
	firstID := int64(limited.Events[0]["id"].(float64))
	older := getEvents(fmt.Sprintf("?limit=50&before=%d", firstID))
	if len(older.Events) != 3 || older.HasMore {
		t.Fatalf("unexpected before pagination: %+v", older)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/accounts/"+acc.AccountID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	var detail struct {
		OK      bool           `json:"ok"`
		Account map[string]any `json:"account"`
		Device  map[string]any `json:"device"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if !detail.OK || detail.Account["edition"] != "xhx" || detail.Account["uid"] != acc.AccountID {
		t.Fatalf("unexpected detail account: %+v", detail.Account)
	}
	if detail.Account["last_refreshed_at"] == nil {
		t.Fatalf("last_refreshed_at should come from token event: %+v", detail.Account)
	}
	if detail.Device["device_name"] == "" || detail.Device["cpu_brand"] == "" || detail.Device["machine_id"] == "" || detail.Device["os_version"] == "" {
		t.Fatalf("device fields not mapped: %+v", detail.Device)
	}
	if memory, _ := detail.Device["memory"].(float64); memory <= 0 {
		t.Fatalf("device memory not mapped: %+v", detail.Device)
	}
	if width, _ := detail.Device["screen_width"].(float64); width <= 0 {
		t.Fatalf("device screen not mapped: %+v", detail.Device)
	}
}

func TestAdminCheckinPoolsAndAutoScope(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	ctx := context.Background()
	for _, a := range []*Account{
		{AccountID: "u1", AccessToken: "tok1"},
		{AccountID: "u2", AccessToken: "tok2"},
		{AccountID: "u3", AccessToken: "tok3"},
		{AccountID: "u4", AccessToken: "tok4", Disabled: true},
	} {
		if err := p.store.saveAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	h := p.AdminHandler(adminapi.Deps{DB: db})

	// 创建账号池 A
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/pools", strings.NewReader(`{"name":"A组"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("create pool status=%d body=%s", rec.Code, rec.Body.String())
	}
	var createOut struct {
		Pool struct {
			ID string `json:"id"`
		} `json:"pool"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createOut); err != nil || createOut.Pool.ID == "" {
		t.Fatalf("bad pool create body: %v", err)
	}
	poolA := createOut.Pool.ID

	// 把 u2 分配到池 A，u3 分配到池 B（直接落库后校验 pool_id 读写）
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/accounts/u2", strings.NewReader(`{"pool_id":"`+poolA+`"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("assign pool status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := p.store.setPoolID(ctx, "u3", "pool_b"); err != nil {
		t.Fatal(err)
	}
	gotU2, _ := p.store.getAccount(ctx, "u2")
	if gotU2 == nil || gotU2.PoolID != poolA {
		t.Fatalf("pool_id not persisted: %+v", gotU2)
	}

	// 快照账号视图带 pool_id
	views, _ := p.snapshotAccounts(ctx)
	foundPoolID := ""
	for _, v := range views {
		if asStringValue(v["uid"]) == "u2" {
			foundPoolID = asStringValue(v["pool_id"])
		}
	}
	if foundPoolID != poolA {
		t.Fatalf("snapshot pool_id=%q want %q", foundPoolID, poolA)
	}

	// 池 A 关闭自动签到：只有 u2 被排除，未分组 u1 与池 B u3 仍参与
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/pools/"+poolA, strings.NewReader(`{"checkin_enabled":false}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("patch pool checkin status=%d body=%s", rec.Code, rec.Body.String())
	}
	settings := p.loadCheckinSettings(ctx)
	accounts, _ := p.store.listAccounts(ctx)
	eligible, skipped := p.checkinEligible(accounts, settings)
	if len(eligible) != 2 || skipped != 1 {
		t.Fatalf("pool scope eligible=%d skipped=%d want 2/1", len(eligible), skipped)
	}

	// 关闭未分组：池 B 的 u3 仍参与，未分组 u1 被排除
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/checkin/auto", strings.NewReader(`{"ungrouped":false}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("patch ungrouped status=%d", rec.Code)
	}
	settings = p.loadCheckinSettings(ctx)
	eligible, skipped = p.checkinEligible(accounts, settings)
	if len(eligible) != 1 || eligible[0].AccountID != "u3" || skipped != 2 {
		t.Fatalf("ungrouped scope eligible=%v skipped=%d", eligible, skipped)
	}

	// 已签口径由领取完成记录驱动
	p.markCheckinDone(ctx, "u3")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/checkin/today", nil))
	var todayOut struct {
		Signed []string `json:"signed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &todayOut); err != nil || len(todayOut.Signed) != 1 || todayOut.Signed[0] != "u3" {
		t.Fatalf("today signed mismatch: %v %s", err, rec.Body.String())
	}
}

func TestDailyClaimPrepareAndClaimFlow(t *testing.T) {
	var mu sync.Mutex
	mode := "ok"
	claimedFlag := false
	var gotBody map[string]any
	var grantOrg, claimOrg string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/web/points/v2/daily-claim/prepare":
			grantOrg = r.Header.Get("X-Org-Code")
			if mode == "already_prepare" {
				_, _ = w.Write([]byte(`{"code":1000204,"message":"already claimed"}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"claim_token":"ct-1","points":300}}`))
		case "/api/web/points/v2/daily-claim":
			claimOrg = r.Header.Get("X-Org-Code")
			gotBody = nil
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			if mode == "bad_ticket" {
				_, _ = w.Write([]byte(`{"code":1000201,"message":"invalid captcha"}`))
				return
			}
			if mode == "processing" {
				_, _ = w.Write([]byte(`{"code":1000205,"message":"processing"}`))
				return
			}
			claimedFlag = true
			_, _ = w.Write([]byte(`{"code":0,"data":{"status":"claimed","granted_points":300,"available_points":1500}}`))
		case "/api/web/office/v3/setting_info", "/api/web/org/user/office/v1/setting_info":
			st := "claimable"
			if claimedFlag {
				st = "claimed"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"daily_point_claim": map[string]any{"enabled": true, "status": st, "points": 300}},
			})
		case "/api/web/points/v1/balance":
			_, _ = w.Write([]byte(`{"code":0,"data":{"available_points":1500}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{"items":[]}}`))
		}
	}))
	defer srv.Close()

	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	ctx := context.Background()
	if _, _, err := p.updateConfig(ctx, map[string]any{"origin": srv.URL}); err != nil {
		t.Fatal(err)
	}
	if err := p.store.saveAccount(ctx, &Account{AccountID: "u-dc", AccessToken: "tok", OfficeIdentity: "org-abc"}); err != nil {
		t.Fatal(err)
	}
	h := p.AdminHandler(adminapi.Deps{DB: db})
	doPost := func(path, body string) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		out := map[string]any{}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("bad json %s: %v", rec.Body.String(), err)
		}
		return out
	}

	// 1. 已领取分支：prepare 返回 1000204 映射 already
	mu.Lock()
	mode = "already_prepare"
	mu.Unlock()
	if out := doPost("/accounts/u-dc/daily-claim-prepare", `{}`); out["status"] != "already" {
		t.Fatalf("prepare already got %v", out)
	}

	// 2. 正常流程：prepare 拿 token -> claim 成功，captcha_param 原样传输 + 组织头正确
	mu.Lock()
	mode = "ok"
	mu.Unlock()
	prep := doPost("/accounts/u-dc/daily-claim-prepare", `{}`)
	if prep["ok"] != true || prep["claim_token"] != "ct-1" {
		t.Fatalf("prepare failed: %v", prep)
	}
	ticket := "eyJ0ZXN0K2Zvci90ZXN0"
	res := doPost("/accounts/u-dc/daily-claim", `{"claim_token":"ct-1","captcha_param":"`+ticket+`"}`)
	if res["ok"] != true || res["status"] != "claimed" {
		t.Fatalf("claim failed: %v", res)
	}
	if gotBody["captcha_param"] != ticket || gotBody["claim_token"] != "ct-1" {
		t.Fatalf("claim body mismatch: %v", gotBody)
	}
	if grantOrg != "org-abc" || claimOrg != "org-abc" {
		t.Fatalf("org header missing: grant=%s claim=%s", grantOrg, claimOrg)
	}

	// 3. 票据无效：1000201 映射 retry_ticket
	mu.Lock()
	mode = "bad_ticket"
	mu.Unlock()
	if out := doPost("/accounts/u-dc/daily-claim", `{"claim_token":"ct-1","captcha_param":"x"}`); out["action"] != "retry_ticket" {
		t.Fatalf("bad ticket action got %v", out)
	}

	// 4. 处理中 1000205 后通过对账发现已入账 -> claimed verified
	mu.Lock()
	mode = "processing"
	claimedFlag = true
	mu.Unlock()
	if out := doPost("/accounts/u-dc/daily-claim", `{"claim_token":"ct-1","captcha_param":"x"}`); out["status"] != "claimed" || out["verified"] != true {
		t.Fatalf("unconfirmed reconcile got %v", out)
	}

	// 5. 批量资格状态接口
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/daily-claim/status?uid=u-dc", nil))
	if !strings.Contains(rec.Body.String(), `"status":"claimed"`) || !strings.Contains(rec.Body.String(), `"points":300`) {
		t.Fatalf("daily-claim status body: %s", rec.Body.String())
	}
	var statusResp struct {
		OK    bool `json:"ok"`
		Items []struct {
			UID    string `json:"uid"`
			Status string `json:"status"`
			Points int    `json:"points"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &statusResp); err != nil {
		t.Fatalf("daily-claim status is not a single JSON document: %v body=%s", err, rec.Body.String())
	}
	if !statusResp.OK || len(statusResp.Items) != 1 || statusResp.Items[0].UID != "u-dc" {
		t.Fatalf("unexpected daily-claim status response: %+v", statusResp)
	}
}

func TestAdminRefreshAllRenewsTokens(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/web/auth/v1/refresh":
			_, _ = w.Write([]byte(`{"code":0,"data":{"access_token":"tok-new","refresh_token":"ref-new"}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		}
	}))
	defer srv.Close()
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	if _, _, err := p.updateConfig(context.Background(), map[string]any{"origin": srv.URL}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := p.store.saveAccount(ctx, &Account{AccountID: "u1", AccessToken: "tok-old", RefreshToken: "ref-old", ExpiresAt: time.Now().Add(time.Hour).Unix() * 1000}); err != nil {
		t.Fatal(err)
	}
	h := p.AdminHandler(adminapi.Deps{DB: db})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/accounts/refresh-all", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh-all status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK      bool `json:"ok"`
		Started bool `json:"started"`
		Total   int  `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || !resp.Started || resp.Total != 1 {
		t.Fatalf("unexpected refresh-all response: %+v", resp)
	}
	deadline := time.Now().Add(3 * time.Second)
	var got *Account
	for time.Now().Before(deadline) {
		got, _ = p.store.getAccount(ctx, "u1")
		if got != nil && got.AccessToken == "tok-new" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got == nil || got.AccessToken != "tok-new" || got.RefreshToken != "ref-new" {
		t.Fatalf("token not renewed: %+v", got)
	}
}

func TestPoolPickAndFailureCooldown(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	ctx := context.Background()
	for _, accountID := range []string{"a1", "a2", "a3"} {
		if err := p.store.saveAccount(ctx, &Account{AccountID: accountID, AccessToken: "tok-" + accountID}); err != nil {
			t.Fatal(err)
		}
	}
	p.updateBalance("a1", 100, nil, nil)
	p.updateBalance("a2", 500, nil, nil)
	p.updateBalance("a3", 50, nil, nil)
	ref, err := p.PickAccount(ctx, &model.ChatRequest{Model: "m"}, model.PickPolicy{ExcludeAccounts: []string{"a2"}})
	if err != nil {
		t.Fatal(err)
	}
	if ref.ID != "a1" {
		t.Fatalf("should pick highest balance among allowed: %+v", ref)
	}
	p.ReleaseAccount(ref.ID)
	ref, err = p.PickAccount(ctx, &model.ChatRequest{Model: "m"}, model.PickPolicy{})
	if err != nil || ref.ID != "a2" {
		t.Fatalf("should pick a2 with highest balance: %+v err=%v", ref, err)
	}
	p.ReleaseAccount(ref.ID)
	p.ReportFailure("a2", &apiError{Status: http.StatusTooManyRequests, Code: "200109", Message: "非官方客户端"})
	p.statsMu.Lock()
	st := p.stats["a2"]
	left := st.cooldownLeft(float64(time.Now().UnixNano()) / 1e9)
	hard := st.hard
	p.statsMu.Unlock()
	if !hard || left < 2*3600 {
		t.Fatalf("200109 should hard cooldown 3h: hard=%v left=%d", hard, left)
	}
	ref, err = p.PickAccount(ctx, &model.ChatRequest{Model: "m"}, model.PickPolicy{})
	if err != nil || ref.ID == "a2" {
		t.Fatalf("cooled account should be skipped: %+v err=%v", ref, err)
	}
}

func TestOpenChatWithMockUpstream(t *testing.T) {
	var gotPath, gotAuth, gotModel, gotThinking string
	var gotStream bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotModel, _ = body["model"].(string)
			gotThinking, _ = body["raccoon_thinking_level"].(string)
			gotStream, _ = body["stream"].(bool)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`{"choices":[{"delta":{"reasoning_content":"think"}}]}`,
			`{"choices":[{"delta":{"content":"Hel"}}]}`,
			`{"choices":[{"delta":{"content":"lo"}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"BJ\"}"}}]},"finish_reason":"tool_calls"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
		}
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", c)
			if flusher != nil {
				flusher.Flush()
			}
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	p.api = newAPIClient(srv.URL, 10*time.Second)
	p.mu.Lock()
	p.conf.Origin = srv.URL
	p.mu.Unlock()
	ctx := context.Background()
	if err := p.store.saveAccount(ctx, &Account{AccountID: "u1", Nickname: "号1", AccessToken: "tok-1"}); err != nil {
		t.Fatal(err)
	}
	ref, err := p.PickAccount(ctx, &model.ChatRequest{Model: "m1"}, model.PickPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	req := &model.ChatRequest{
		Model: "m1", Stream: true, ReasoningEffort: "high",
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
		Tools:    []model.Tool{{Type: "function", Function: model.ToolFunctionDefinition{Name: "get_weather"}}},
	}
	stream, err := p.OpenChat(ctx, req, ref)
	if err != nil {
		t.Fatalf("OpenChat error: %v", err)
	}
	defer stream.Close()
	var text, reasoning, toolArgs, finish string
	var toolDone bool
	var usage *model.Usage
	for {
		ev, err := stream.Next(ctx)
		if err != nil {
			break
		}
		switch ev.Type {
		case model.EventTextDelta:
			text += ev.Text
		case model.EventReasoningDelta:
			reasoning += ev.Reasoning
		case model.EventToolCallDelta:
			toolArgs += ev.ToolCall.Arguments
		case model.EventToolCallDone:
			toolDone = true
		case model.EventUsage:
			usage = ev.Usage
		case model.EventFinish:
			finish = ev.FinishReason
		}
	}
	if gotPath != llmPrefix+"/chat/completions" || gotAuth != "Bearer tok-1" || gotModel != "m1" || !gotStream {
		t.Fatalf("upstream request mismatch: path=%q auth=%q model=%q stream=%v", gotPath, gotAuth, gotModel, gotStream)
	}
	if gotThinking != "level_4" {
		t.Fatalf("thinking level = %q, want level_4", gotThinking)
	}
	if reasoning != "think" || text != "Hello" || toolArgs != `{"city":"BJ"}` || !toolDone || usage == nil || usage.TotalTokens != 15 || finish != "tool_calls" {
		t.Fatalf("stream mismatch: reasoning=%q text=%q tool=%q done=%v usage=%+v finish=%q", reasoning, text, toolArgs, toolDone, usage, finish)
	}
}
