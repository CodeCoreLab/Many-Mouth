package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae"
	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/backends/trae/maintenance"
	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/provider"
)

func TestAPIKeyNegativeQuotaRejected(t *testing.T) {
	db := adminTestDB(t)
	a := &Admin{cfg: &config.Config{}, db: db}
	_, _, status, _ := a.createAPIKey(context.Background(), createKeyBody{Name: "bad", QuotaTokens: -1}, "u1")
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("negative quota_tokens should return 422, got %d", status)
	}
	_, _, status, _ = a.createAPIKey(context.Background(), createKeyBody{Name: "bad", QuotaRequests: -2}, "u1")
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("negative quota_requests should return 422, got %d", status)
	}
	key, _, status, _ := a.createAPIKey(context.Background(), createKeyBody{Name: "ok", QuotaTokens: 10, QuotaRequests: 2}, "u1")
	if status != 0 || key == nil {
		t.Fatalf("valid create failed: status=%d key=%v", status, key)
	}
	keyID := asString(key["id"])
	req := httptest.NewRequest("PATCH", "/admin/api/keys/"+keyID, strings.NewReader(`{"quota_tokens":-5}`))
	rec := httptest.NewRecorder()
	a.handleKeyPatch(rec, req, "u1", keyID)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("patch negative quota_tokens should return 422, got %d %s", rec.Code, rec.Body.String())
	}
	req2 := httptest.NewRequest("PATCH", "/admin/api/keys/"+keyID, strings.NewReader(`{"quota_requests":-1}`))
	rec2 := httptest.NewRecorder()
	a.handleKeyPatch(rec2, req2, "u1", keyID)
	if rec2.Code != http.StatusUnprocessableEntity {
		t.Fatalf("patch negative quota_requests should return 422, got %d %s", rec2.Code, rec2.Body.String())
	}
}

func TestKeyPatchScopesAcceptsArrayAndString(t *testing.T) {
	db := adminTestDB(t)
	a := &Admin{cfg: &config.Config{}, db: db}
	key, _, status, _ := a.createAPIKey(context.Background(), createKeyBody{Name: "scope-key"}, "u1")
	if status != 0 {
		t.Fatalf("create key status=%d", status)
	}
	keyID := asString(key["id"])
	rec := httptest.NewRecorder()
	a.handleKeyPatch(rec, httptest.NewRequest("PATCH", "/admin/api/keys/"+keyID, strings.NewReader(`{"scopes":["chat","models"]}`)), "u1", keyID)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch scopes array status=%d body=%s", rec.Code, rec.Body.String())
	}
	row, err := queryRowMap(db.Read(), "SELECT scopes FROM api_keys WHERE id = ?", keyID)
	if err != nil || asString(row["scopes"]) != "chat,models" {
		t.Fatalf("scopes after array patch = %v (%v)", row, err)
	}
	rec = httptest.NewRecorder()
	a.handleKeyPatch(rec, httptest.NewRequest("PATCH", "/admin/api/keys/"+keyID, strings.NewReader(`{"scopes":"models,chat"}`)), "u1", keyID)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch scopes string status=%d body=%s", rec.Code, rec.Body.String())
	}
	row, err = queryRowMap(db.Read(), "SELECT scopes FROM api_keys WHERE id = ?", keyID)
	if err != nil || asString(row["scopes"]) != "models,chat" {
		t.Fatalf("scopes after string patch = %v (%v)", row, err)
	}
}

func TestCreditsRefreshReturnsRefreshedForSingleAccount(t *testing.T) {
	db := adminTestDB(t)
	cfg := &config.Config{MasterKey: make([]byte, 32)}
	now := time.Now().Unix()
	if _, err := db.Write().Exec("INSERT INTO accounts(id,user_id,status,created_at,updated_at) VALUES(?,?,?,?,?)",
		"a1", "u1", "active", now, now); err != nil {
		t.Fatal(err)
	}
	a := &Admin{cfg: cfg, db: db, trae: trae.NewProvider(cfg, db)}
	rec := httptest.NewRecorder()
	a.handleCreditsRefresh(rec, httptest.NewRequest(http.MethodPost, "/credits/refresh", strings.NewReader(`{"account_id":"a1"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Refreshed []struct {
			UID   string `json:"uid"`
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		} `json:"refreshed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Refreshed) != 1 || out.Refreshed[0].UID != "a1" || out.Refreshed[0].OK || out.Refreshed[0].Error == "" {
		t.Fatalf("unexpected refreshed payload: %s", rec.Body.String())
	}
}

func TestLogsClearOnlyDelete(t *testing.T) {
	db := adminTestDB(t)
	a := &Admin{cfg: &config.Config{}, db: db}
	req := httptest.NewRequest("POST", "/admin/api/logs/clear", nil)
	rec := httptest.NewRecorder()
	a.handleLogsClear(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST logs clear should be rejected, got %d", rec.Code)
	}
	now := time.Now().Unix()
	for _, provider := range []string{"trae", "xhx", "buddy"} {
		if _, err := db.Write().Exec("INSERT INTO usage_events(request_id, provider, status, created_at) VALUES(?,?,?,?)", "req-"+provider, provider, 200, now); err != nil {
			t.Fatal(err)
		}
	}
	dreq := httptest.NewRequest("DELETE", "/admin/api/logs", nil)
	drec := httptest.NewRecorder()
	a.handleLogsClear(drec, dreq)
	if drec.Code != http.StatusOK {
		t.Fatalf("DELETE logs should succeed, got %d %s", drec.Code, drec.Body.String())
	}
	// 清 trae 日志不能顺带删掉其他后端的日志。
	row, err := queryRowMap(db.Read(), "SELECT COUNT(*) AS n FROM usage_events")
	if err != nil || asInt64(row["n"]) != 2 {
		t.Fatalf("other providers' logs should remain: row=%v err=%v", row, err)
	}
	row, err = queryRowMap(db.Read(), "SELECT COUNT(*) AS n FROM usage_events WHERE COALESCE(NULLIF(provider,''),'trae') = 'trae'")
	if err != nil || asInt64(row["n"]) != 0 {
		t.Fatalf("trae logs should be cleared: row=%v err=%v", row, err)
	}
}

func TestAccountRefreshChecksDisabledBeforeGlobalSwitch(t *testing.T) {
	db := adminTestDB(t)
	now := time.Now().Unix()
	if _, err := db.Write().Exec("INSERT INTO accounts(id,user_id,status,status_reason,created_at,updated_at) VALUES(?,?,?,?,?,?)",
		"a1", "u1", "disabled", "disabled by admin", now, now); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{TokenRefreshEnabled: false}
	a := &Admin{cfg: cfg, db: db, trae: trae.NewProvider(cfg, db)}
	req := httptest.NewRequest("POST", "/admin/api/accounts/a1/refresh", nil)
	rec := httptest.NewRecorder()
	a.handleAccountRefresh(rec, req, "u1", "a1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if asString(body["message"]) != "disabled" {
		t.Fatalf("disabled should take precedence over token_refresh_enabled: %+v", body)
	}
}

func TestAdminModelsProviderFilter(t *testing.T) {
	db := adminTestDB(t)
	cfg := &config.Config{GlobalIDE: true}
	now := time.Now().Unix()
	payload := map[string]any{
		"groups": map[string]any{"ide": map[string]any{"models": []any{map[string]any{"config_name": "m1", "display_name": "M1"}}}},
	}
	raw, _ := json.Marshal(payload)
	if _, err := db.Write().Exec("INSERT INTO model_catalog_snapshot(scope,payload,fetched_at,account_id) VALUES(?,?,?,?)", "ide", string(raw), now, "a1"); err != nil {
		t.Fatal(err)
	}
	a := &Admin{cfg: cfg, db: db, trae: trae.NewProvider(cfg, db)}
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"?provider=trae", 1},
		{"?provider=other", 0},
		{"", 1},
	} {
		req := httptest.NewRequest("GET", "/admin/api/models"+tc.query, nil)
		rec := httptest.NewRecorder()
		a.handleModels(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("query=%s status=%d body=%s", tc.query, rec.Code, rec.Body.String())
		}
		var body struct {
			Models []map[string]any `json:"models"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if len(body.Models) != tc.want {
			t.Fatalf("query=%s models=%d want=%d", tc.query, len(body.Models), tc.want)
		}
	}
}

func TestAdminModelsAggregateProviders(t *testing.T) {
	db := adminTestDB(t)
	cfg := &config.Config{GlobalIDE: true, MasterKey: make([]byte, 32)}
	now := time.Now().Unix()
	payload := map[string]any{
		"groups": map[string]any{"ide": map[string]any{"models": []any{map[string]any{"config_name": "trae-m", "display_name": "Trae M"}}}},
	}
	raw, _ := json.Marshal(payload)
	if _, err := db.Write().Exec("INSERT INTO model_catalog_snapshot(scope,payload,fetched_at,account_id) VALUES(?,?,?,?)", "ide", string(raw), now, "a1"); err != nil {
		t.Fatal(err)
	}
	tp := trae.NewProvider(cfg, db)
	reg := provider.NewRegistry()
	if err := reg.Register(tp); err != nil {
		t.Fatal(err)
	}
	xp := &configAwareProvider{
		id: "xhx",
		models: []model.Model{{
			ID: "x-model", Name: "X Model", Provider: "xhx",
			ContextWindow: 64000, MaxOutput: 4096, Multimodal: true, ToolsSupported: true,
			ReasoningLevels: []string{"low", "high"}, DefaultReasoningLevel: "low",
		}},
	}
	if err := reg.Register(xp); err != nil {
		t.Fatal(err)
	}
	a := &Admin{cfg: cfg, db: db, trae: tp, reg: reg}
	getModels := func(query string) []map[string]any {
		req := httptest.NewRequest("GET", "/admin/api/models"+query, nil)
		rec := httptest.NewRecorder()
		a.handleModels(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("query=%s status=%d body=%s", query, rec.Code, rec.Body.String())
		}
		var body struct {
			Models []map[string]any `json:"models"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return body.Models
	}
	index := func(list []map[string]any) map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, item := range list {
			out[asString(item["id"])] = item
		}
		return out
	}
	all := index(getModels(""))
	if _, ok := all["ide-trae-m"]; !ok {
		t.Fatalf("missing trae model: %+v", all)
	}
	xm, ok := all["xhx/x-model"]
	if !ok {
		t.Fatalf("missing prefixed xhx model: %+v", all)
	}
	if asString(xm["provider"]) != "xhx" || asString(xm["name"]) != "X Model" {
		t.Fatalf("xhx admin model mismatch: %+v", xm)
	}
	if asString(xm["series"]) != "xhx" {
		t.Fatalf("empty series should default to provider name: %+v", xm)
	}
	if len(getModels("?provider=all")) != len(all) {
		t.Fatal("provider=all should return all models")
	}
	if got := index(getModels("?provider=xhx")); len(got) != 1 || got["xhx/x-model"] == nil {
		t.Fatalf("provider=xhx filter mismatch: %+v", got)
	}
	if got := index(getModels("?provider=trae")); len(got) != 1 || got["ide-trae-m"] == nil {
		t.Fatalf("provider=trae filter mismatch: %+v", got)
	}
	if got := getModels("?provider=other"); len(got) != 0 {
		t.Fatalf("provider=other should be empty: %+v", got)
	}
}

func TestCloseImportCodeRevokesActiveCode(t *testing.T) {
	db := adminTestDB(t)
	cfg := &config.Config{MasterKey: make([]byte, 32)}
	p := trae.NewProvider(cfg, db)
	a := &Admin{cfg: cfg, db: db, trae: p}
	code, _, err := p.CreateImportCode(context.Background(), "admin", 600, "")
	if err != nil {
		t.Fatal(err)
	}
	if !p.ValidateImportCode(context.Background(), code) {
		t.Fatal("import code should be valid before close")
	}
	rec := httptest.NewRecorder()
	a.handleCloseImportCode(rec, httptest.NewRequest(http.MethodPost, "/accounts/import/code/close", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if p.ValidateImportCode(context.Background(), code) {
		t.Fatal("import code should be revoked after close")
	}
}

func TestPublicOAuthImportPreservesProviderDeviceMarkers(t *testing.T) {
	db := adminTestDB(t)
	cfg := &config.Config{MasterKey: make([]byte, 32), TraeClientID: "cid", TraeAuthHost: "https://auth.example"}
	p := trae.NewProvider(cfg, db)
	a := &Admin{cfg: cfg, db: db, trae: p}
	code, _, err := p.CreateImportCode(context.Background(), "admin", 600, "")
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{
		"import_code": code,
		"callback": map[string]any{
			"userJwt":      map[string]any{"Token": "tok", "RefreshToken": "ref", "TokenExpireAt": time.Now().Unix() + 3600},
			"userInfo":     map[string]any{"UserID": "uid-oauth"},
			"authCodeInfo": map[string]any{"AuthCode": "dummy"},
		},
		"device": map[string]any{
			"machine_id":          strings.Repeat("a", 64),
			"device_id":           "1234567890",
			"device_name":         "PC",
			"device_model":        "Model",
			"device_manufacturer": "Maker",
			"cpu_brand":           "CPU",
			"public_key":          "pub-key",
			"private_key_pem":     "priv-key",
		},
	}
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", "/public/accounts/import/oauth", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	a.handlePublicImportOAuth(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	acct, _ := resp["account"].(map[string]any)
	id := asString(acct["id"])
	if id == "" {
		t.Fatalf("missing account id: %s", rec.Body.String())
	}
	mode, _, _ := db.GetSetting(context.Background(), "device:mode:"+id)
	registered, _, _ := db.GetSetting(context.Background(), "device:registered:"+id)
	if mode != "imported" || registered != "1" {
		t.Fatalf("provider device markers overwritten: mode=%q registered=%q", mode, registered)
	}
}

func TestPublicOAuthImportWithClientIDPreservesRealDevice(t *testing.T) {
	db := adminTestDB(t)
	cfg := &config.Config{MasterKey: make([]byte, 32), TraeClientID: "cfg-cid", TraeAuthHost: "https://auth.example"}
	p := trae.NewProvider(cfg, db)
	a := &Admin{cfg: cfg, db: db, trae: p}
	code, _, err := p.CreateImportCode(context.Background(), "admin", 600, "")
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{
		"import_code": code,
		"client_id":   "override-cid",
		"callback": map[string]any{
			"userJwt":      map[string]any{"Token": "tok", "RefreshToken": "ref", "TokenExpireAt": time.Now().Unix() + 3600},
			"userInfo":     map[string]any{"UserID": "uid-oauth-client"},
			"authCodeInfo": map[string]any{"AuthCode": "dummy"},
		},
		"device": map[string]any{
			"machine_id":          strings.Repeat("b", 64),
			"device_id":           "1234567890",
			"device_name":         "PC",
			"device_model":        "Model",
			"device_manufacturer": "Maker",
			"cpu_brand":           "CPU",
			"public_key":          "pub-key",
			"private_key_pem":     "priv-key",
		},
	}
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", "/public/accounts/import/oauth", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	a.handlePublicImportOAuth(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	acct, _ := resp["account"].(map[string]any)
	id := asString(acct["id"])
	if id == "" {
		t.Fatalf("missing account id: %s", rec.Body.String())
	}
	mode, _, _ := db.GetSetting(context.Background(), "device:mode:"+id)
	registered, _, _ := db.GetSetting(context.Background(), "device:registered:"+id)
	if mode != "imported" || registered != "1" {
		t.Fatalf("auth-code import should keep real device markers: mode=%q registered=%q", mode, registered)
	}
	var deviceID string
	if err := db.Read().QueryRow("SELECT device_id FROM account_devices WHERE account_id = ?", id).Scan(&deviceID); err != nil {
		t.Fatal(err)
	}
	if deviceID != "1234567890" {
		t.Fatalf("real device_id overwritten: %q", deviceID)
	}
	updated, err := p.GetAccount(context.Background(), id)
	if err != nil || updated == nil {
		t.Fatalf("get account: %v", err)
	}
	if updated.ClientID != "override-cid" {
		t.Fatalf("client_id override not applied: %q", updated.ClientID)
	}
}

func TestRelayBaseRejectsInvalidHost(t *testing.T) {
	a := &Admin{cfg: &config.Config{}}
	req := httptest.NewRequest("GET", "/", nil)
	req.Host = "evil.example & calc.exe"
	if got := a.relayBase(req); got != "http://127.0.0.1" {
		t.Fatalf("invalid host should fallback to loopback, got %q", got)
	}
	valid := httptest.NewRequest("GET", "/", nil)
	valid.Host = "example.com:8080"
	if got := a.relayBase(valid); got != "http://example.com:8080" {
		t.Fatalf("valid host mismatch: %q", got)
	}
	public := &Admin{cfg: &config.Config{PublicBaseURL: "https://public.example/"}}
	if got := public.relayBase(req); got != "https://public.example" {
		t.Fatalf("public base url should take precedence: %q", got)
	}
	proxy := &Admin{cfg: &config.Config{TrustProxy: true}}
	proxyReq := httptest.NewRequest("GET", "/", nil)
	proxyReq.Host = "good.example"
	proxyReq.Header.Set("X-Forwarded-Proto", "https")
	proxyReq.Header.Set("X-Forwarded-Host", "bad host;calc")
	if got := proxy.relayBase(proxyReq); got != "https://127.0.0.1" {
		t.Fatalf("invalid forwarded host must not fallback to r.Host: %q", got)
	}
}

func TestMaintenanceStateMapUsesSnapshot(t *testing.T) {
	st := map[string]any{"state": maintenance.MaintState{
		Day:  "2026-12-21",
		Last: map[string]any{"keepalive": map[string]any{"ok": true}},
	}}
	state := maintenanceStateMap(st)
	if asString(state["day"]) != "2026-12-21" {
		t.Fatalf("day mismatch: %+v", state)
	}
	last, _ := state["last"].(map[string]any)
	if last["keepalive"] == nil {
		t.Fatalf("last snapshot missing: %+v", state)
	}
}

func TestAdminPublicProviderAndMediaJobFields(t *testing.T) {
	pub := recordPublic(account.AccountRecord{ID: "a1"})
	if asString(pub["provider"]) != "trae" {
		t.Fatalf("recordPublic provider = %v", pub["provider"])
	}
	a := &Admin{cfg: &config.Config{}}
	key := a.keyPublic(map[string]any{"id": "k1"})
	if asString(key["provider"]) != "trae" {
		t.Fatalf("keyPublic provider = %v", key["provider"])
	}
	job := map[string]any{
		"id": "j1", "kind": "image", "status": "succeeded",
		"file_path": "/tmp/a.png", "poster_path": "/tmp/p.png",
		"upstream_uri": "u", "api_key_id": "k1",
		"created_at": int64(100), "finished_at": int64(103),
	}
	out := publicJob(job)
	if asString(out["file_url"]) != "/admin/api/trae/features/media/j1" ||
		asString(out["poster_url"]) != "/admin/api/trae/features/media/j1/poster" ||
		asInt64(out["latency_ms"]) != 3000 {
		t.Fatalf("publicJob fields mismatch: %+v", out)
	}
	for _, hidden := range []string{"file_path", "poster_path", "upstream_uri", "api_key_id"} {
		if _, ok := out[hidden]; ok {
			t.Fatalf("publicJob leaked %s: %+v", hidden, out)
		}
	}
	// 已经是 public 结构时再次处理应保留 URL。
	again := publicJob(out)
	if asString(again["file_url"]) != "/admin/api/trae/features/media/j1" ||
		asString(again["poster_url"]) != "/admin/api/trae/features/media/j1/poster" {
		t.Fatalf("publicJob should be idempotent: %+v", again)
	}
}

func TestBackendNamespacedRoutesAndKeys(t *testing.T) {
	db := adminTestDB(t)
	backendCalled := false
	a := &Admin{
		cfg: &config.Config{}, db: db,
		backends: map[string]http.Handler{
			"xhx": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				backendCalled = true
				if r.URL.Path != "/config" || providerFromRequest(r) != "xhx" {
					t.Errorf("backend handler got path=%q provider=%q", r.URL.Path, providerFromRequest(r))
				}
				adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "path": r.URL.Path})
			}),
		},
	}

	// xhx 命名空间创建密钥，归属 xhx
	req := httptest.NewRequest("POST", "/admin/api/xhx/keys", strings.NewReader(`{"name":"xhx-key"}`))
	rec := httptest.NewRecorder()
	a.dispatchRequest(rec, req, "/admin/api/xhx/keys", "u1")
	if rec.Code != http.StatusOK {
		t.Fatalf("create xhx key status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		Key map[string]any `json:"key"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if asString(created.Key["provider"]) != "xhx" {
		t.Fatalf("created key provider mismatch: %+v", created.Key)
	}
	keyID := asString(created.Key["id"])

	// trae 命名空间看不到 xhx 的 key
	reqT := httptest.NewRequest("GET", "/admin/api/trae/keys", nil)
	recT := httptest.NewRecorder()
	a.dispatchRequest(recT, reqT, "/admin/api/trae/keys", "u1")
	var traeKeys struct {
		Keys []map[string]any `json:"keys"`
	}
	_ = json.Unmarshal(recT.Body.Bytes(), &traeKeys)
	if len(traeKeys.Keys) != 0 {
		t.Fatalf("trae keys should not include xhx key: %+v", traeKeys.Keys)
	}

	// xhx 命名空间只看到自己的 key
	reqX := httptest.NewRequest("GET", "/admin/api/xhx/keys", nil)
	recX := httptest.NewRecorder()
	a.dispatchRequest(recX, reqX, "/admin/api/xhx/keys", "u1")
	var xhxKeys struct {
		Keys []map[string]any `json:"keys"`
	}
	_ = json.Unmarshal(recX.Body.Bytes(), &xhxKeys)
	if len(xhxKeys.Keys) != 1 || asString(xhxKeys.Keys[0]["provider"]) != "xhx" {
		t.Fatalf("xhx keys mismatch: %+v", xhxKeys.Keys)
	}

	// 跨后端按 id 修改应 404
	reqP := httptest.NewRequest("PATCH", "/admin/api/trae/keys/"+keyID, strings.NewReader(`{"name":"hacked"}`))
	recP := httptest.NewRecorder()
	a.dispatchRequest(recP, reqP, "/admin/api/trae/keys/"+keyID, "u1")
	if recP.Code != http.StatusNotFound {
		t.Fatalf("cross-provider patch should 404, got %d", recP.Code)
	}

	// 后端自有接口命中对应 handler，且路径已去掉前缀
	reqC := httptest.NewRequest("GET", "/admin/api/xhx/config", nil)
	recC := httptest.NewRecorder()
	a.dispatchRequest(recC, reqC, "/admin/api/xhx/config", "u1")
	if recC.Code != http.StatusOK || !backendCalled {
		t.Fatalf("backend handler not reached: code=%d body=%s", recC.Code, recC.Body.String())
	}

	// 未带后端前缀的业务接口不再可用；系统接口保留
	reqU := httptest.NewRequest("GET", "/admin/api/accounts", nil)
	recU := httptest.NewRecorder()
	a.dispatchRequest(recU, reqU, "/admin/api/accounts", "u1")
	if recU.Code != http.StatusNotFound {
		t.Fatalf("unprefixed business route should 404, got %d", recU.Code)
	}
	reqS := httptest.NewRequest("GET", "/admin/api/status", nil)
	recS := httptest.NewRecorder()
	a.dispatchRequest(recS, reqS, "/admin/api/status", "u1")
	if recS.Code != http.StatusOK {
		t.Fatalf("system status should stay available, got %d", recS.Code)
	}
	reqTStatus := httptest.NewRequest("GET", "/admin/api/trae/status", nil)
	recTStatus := httptest.NewRecorder()
	a.dispatchRequest(recTStatus, reqTStatus, "/admin/api/trae/status", "u1")
	if recTStatus.Code != http.StatusNotFound {
		t.Fatalf("system route under trae namespace should 404, got %d", recTStatus.Code)
	}

	// trae 命名空间的模型接口可用
	reqM := httptest.NewRequest("GET", "/admin/api/trae/models", nil)
	recM := httptest.NewRecorder()
	a.dispatchRequest(recM, reqM, "/admin/api/trae/models", "u1")
	if recM.Code != http.StatusOK {
		t.Fatalf("trae models route failed: %d %s", recM.Code, recM.Body.String())
	}

	// 数据库行也写入 provider
	row, err := queryRowMap(db.Read(), "SELECT provider FROM api_keys WHERE id = ?", keyID)
	if err != nil || asString(row["provider"]) != "xhx" {
		t.Fatalf("stored key provider mismatch: row=%v err=%v", row, err)
	}
}

func TestUsageOverviewUsesMinuteAggregates(t *testing.T) {
	db := adminTestDB(t)
	now := time.Now().Unix()
	today := time.Now().Format("2006-01-02")
	if _, err := db.Write().Exec(
		"INSERT INTO usage_daily(day, requests, errors, prompt_tokens, completion_tokens, total_tokens, cached_tokens, credits, billed_cached, billed_prompt, billed_count, first_token_total, first_token_count, generation_ms, generation_tokens, updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		today, 3, 0, 100, 50, 150, 0, 1.5, 0, 0, 0, 0, 0, 2000, 50, now); err != nil {
		t.Fatal(err)
	}
	base := now - now%60
	insert := "INSERT INTO usage_events(request_id, api_key_id, account_id, model, status, total_tokens, credits, created_at) VALUES(?,?,?,?,?,?,?,?)"
	for i, spec := range []struct {
		createdAt        int64
		key, acct, model string
		tokens           int64
		credits          float64
	}{
		{base, "k1", "a1", "m1", 10, 0.5},
		{base, "k1", "a1", "m1", 20, 0.5},
		{base - 60 + 5, "k2", "a2", "m2", 30, 0.5},
	} {
		if _, err := db.Write().Exec(insert, "r"+string(rune('a'+i)), spec.key, spec.acct, spec.model, 200, spec.tokens, spec.credits, spec.createdAt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Write().Exec(insert, "r-old", "k1", "a1", "m3", 200, 10, 0.5, now-40*86400); err != nil {
		t.Fatal(err)
	}
	minute := base / 60
	row, err := queryRowMap(db.Read(), "SELECT requests FROM usage_minutes WHERE minute = ?", minute)
	if err != nil || asInt64(row["requests"]) != 2 {
		t.Fatalf("current minute trigger count mismatch: row=%v err=%v", row, err)
	}
	row, err = queryRowMap(db.Read(), "SELECT requests FROM usage_minutes WHERE minute = ?", minute-1)
	if err != nil || asInt64(row["requests"]) != 1 {
		t.Fatalf("previous minute trigger count mismatch: row=%v err=%v", row, err)
	}

	a := &Admin{cfg: &config.Config{}, db: db}
	req := httptest.NewRequest("GET", "/admin/api/usage/overview?period=day", nil)
	rec := httptest.NewRecorder()
	a.handleUsageOverview(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("overview status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Summary map[string]any `json:"summary"`
		Live    struct {
			AvgTokensPerSecond float64 `json:"avg_tokens_per_second"`
			RequestRate        struct {
				PerMinute []int `json:"per_minute"`
				TodayPeak int   `json:"today_peak"`
				MaxPeak   int   `json:"max_peak"`
			} `json:"request_rate"`
		} `json:"live"`
		ByKey   []map[string]any `json:"by_key"`
		ByModel []map[string]any `json:"by_model"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	perMinute := out.Live.RequestRate.PerMinute
	if len(perMinute) != 24 || perMinute[23] != 2 || perMinute[22] != 1 {
		t.Fatalf("per_minute mismatch: %v", perMinute)
	}
	if out.Live.RequestRate.TodayPeak != 2 || out.Live.RequestRate.MaxPeak < 2 {
		t.Fatalf("peak mismatch: %+v", out.Live.RequestRate)
	}
	if out.Live.AvgTokensPerSecond != 25 {
		t.Fatalf("avg_tokens_per_second = %v, want 25", out.Live.AvgTokensPerSecond)
	}
	if asInt64(out.Summary["models"]) != 2 {
		t.Fatalf("summary models=%v", out.Summary["models"])
	}
	if len(out.ByKey) != 2 || len(out.ByModel) != 2 {
		t.Fatalf("breakdown mismatch: key=%v model=%v", out.ByKey, out.ByModel)
	}

	// range=all 时包含历史事件，但 summary.models 仍按 period=day 统计。
	allReq := httptest.NewRequest("GET", "/admin/api/usage/overview?period=day&range=all", nil)
	allRec := httptest.NewRecorder()
	a.handleUsageOverview(allRec, allReq)
	if allRec.Code != http.StatusOK {
		t.Fatalf("overview range=all status=%d body=%s", allRec.Code, allRec.Body.String())
	}
	var allOut struct {
		Summary map[string]any   `json:"summary"`
		ByModel []map[string]any `json:"by_model"`
	}
	if err := json.Unmarshal(allRec.Body.Bytes(), &allOut); err != nil {
		t.Fatal(err)
	}
	if len(allOut.ByModel) != 3 {
		t.Fatalf("range=all by_model should include history: %+v", allOut.ByModel)
	}
	if asInt64(allOut.Summary["models"]) != 2 {
		t.Fatalf("summary models should stay period-scoped: %v", allOut.Summary["models"])
	}
}

func TestVideoGenerationDefaults(t *testing.T) {
	db := adminTestDB(t)
	cfg := &config.Config{MasterKey: make([]byte, 32)}
	now := time.Now().Unix()
	if _, err := db.Write().Exec("INSERT INTO accounts(id,user_id,label,status,concurrency_limit,model_requests_enabled,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)", "a1", "u1", "A", "active", 2, 1, now, now); err != nil {
		t.Fatal(err)
	}
	p := trae.NewProvider(cfg, db)
	a := &Admin{cfg: cfg, db: db, trae: p}
	req := httptest.NewRequest("POST", "/admin/api/features/video-generation", strings.NewReader(`{"prompt":"hello"}`))
	rec := httptest.NewRecorder()
	a.handleMediaGeneration(rec, req, "u1", "video")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	job, _ := resp["job"].(map[string]any)
	id := asString(job["id"])
	if id == "" {
		t.Fatalf("missing job id: %s", rec.Body.String())
	}
	var paramsRaw string
	if err := db.Read().QueryRow("SELECT params FROM media_jobs WHERE id = ?", id).Scan(&paramsRaw); err != nil {
		t.Fatal(err)
	}
	var params map[string]any
	if err := json.Unmarshal([]byte(paramsRaw), &params); err != nil {
		t.Fatal(err)
	}
	if asString(params["resolution"]) != "720p" || asString(params["ratio"]) != "adaptive" || asInt64(params["duration"]) != 5 {
		t.Fatalf("video defaults mismatch: %+v", params)
	}
	// 等后台任务因账号无令牌失败，避免 goroutine 跨测试清理运行。
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		var status string
		if err := db.Read().QueryRow("SELECT status FROM media_jobs WHERE id = ?", id).Scan(&status); err == nil && status == "failed" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAdminCatalogStripRawDoesNotPolluteProviderCache(t *testing.T) {
	db := adminTestDB(t)
	ctx := context.Background()
	payload := `{"groups":{"ide":{"models":[{"config_name":"m1","display_name":"M1","raw":{"nested":{"secret":"keep"}}}],"model_count":1}},"errors":{}}`
	if _, err := db.Write().ExecContext(ctx,
		"INSERT INTO model_catalog_snapshot(scope,payload,fetched_at,account_id) VALUES(?,?,?,?)",
		"ide", payload, int64(100), "a1"); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	p := trae.NewProvider(cfg, db)
	t.Cleanup(p.Close)
	a := &Admin{cfg: cfg, db: db, trae: p}

	adminCatalog := a.catalogWithMeta(ctx, p)
	stripRawFromCatalog(adminCatalog)
	groups, _ := adminCatalog["groups"].(map[string]any)
	ideGroup, _ := groups["ide"].(map[string]any)
	models, _ := ideGroup["models"].([]any)
	if len(models) != 1 {
		t.Fatalf("admin models = %#v, want 1", models)
	}
	if model, _ := models[0].(map[string]any); model != nil {
		if _, ok := model["raw"]; ok {
			t.Fatal("admin response copy should strip raw")
		}
	}

	fresh, err := p.GetModelCatalog(ctx, "")
	if err != nil {
		t.Fatalf("provider GetModelCatalog: %v", err)
	}
	freshGroups, _ := fresh["groups"].(map[string]any)
	freshGroup, _ := freshGroups["ide"].(map[string]any)
	freshModels, _ := freshGroup["models"].([]any)
	if len(freshModels) != 1 {
		t.Fatalf("provider models = %#v, want 1", freshModels)
	}
	model, _ := freshModels[0].(map[string]any)
	raw, ok := model["raw"].(map[string]any)
	if !ok {
		t.Fatalf("provider cache raw was mutated: %#v", model)
	}
	if nested, _ := raw["nested"].(map[string]any); nested["secret"] != "keep" {
		t.Fatalf("provider cache nested raw changed: %#v", raw)
	}
}

func TestImportJSONAllowsLargeBody(t *testing.T) {
	db := adminTestDB(t)
	cfg := &config.Config{MasterKey: make([]byte, 32)}
	p := trae.NewProvider(cfg, db)
	t.Cleanup(p.Close)
	a := &Admin{cfg: cfg, db: db, trae: p}
	large := `{"accounts":[{"padding":"` + strings.Repeat("x", (1<<20)+1024) + `"}]}`
	rec := httptest.NewRecorder()
	a.handleImportJSON(rec, httptest.NewRequest(http.MethodPost, "/accounts/import/json", strings.NewReader(large)))
	if rec.Code != http.StatusOK {
		t.Fatalf("large import body should be accepted, status=%d body=%s", rec.Code, rec.Body.String())
	}
	// 默认 1MiB 上限保持不变：同一请求体走普通管理路由仍被拒绝。
	rec = httptest.NewRecorder()
	a.handleImportCode(rec, httptest.NewRequest(http.MethodPost, "/accounts/import/code", strings.NewReader(large)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("default route should still reject body over 1MiB, status=%d body=%s", rec.Code, rec.Body.String())
	}
}
