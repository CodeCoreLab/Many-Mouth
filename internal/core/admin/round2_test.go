package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/provider"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

func adminTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func TestPoolScopeDistinguishesEmptyAndUnrestricted(t *testing.T) {
	db := adminTestDB(t)
	a := &Admin{cfg: &config.Config{}, db: db}
	scope, status, detail := a.poolScope(context.Background(), "")
	if status != 0 || detail != "" || scope.Restricted {
		t.Fatalf("empty pool id should be unrestricted: %+v %d %s", scope, status, detail)
	}
	if only, run := maintenanceOnly(scope); !run || only != nil {
		t.Fatalf("unrestricted should pass nil only: %v %v", only, run)
	}
	now := time.Now().Unix()
	if _, err := db.Write().Exec("INSERT INTO account_pools(id,name,created_at,updated_at) VALUES(?,?,?,?)", "p1", "empty", now, now); err != nil {
		t.Fatal(err)
	}
	scope, status, _ = a.poolScope(context.Background(), "p1")
	if status != 0 || !scope.Restricted || scope.IDs == nil || len(scope.IDs) != 0 {
		t.Fatalf("empty pool should be restricted non-nil empty slice: %+v status=%d", scope, status)
	}
	if only, run := maintenanceOnly(scope); !run || only == nil || len(only) != 0 {
		t.Fatalf("empty pool should start an empty task with non-nil empty only: %v %v", only, run)
	}
}

func TestApplyPersistedSettingsBeforeProvider(t *testing.T) {
	db := adminTestDB(t)
	if err := db.SetSetting(context.Background(), "config:first_token_timeout", "321"); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	ApplyPersistedSettings(context.Background(), cfg, db)
	if cfg.FirstTokenTimeout != 321 {
		t.Fatalf("persisted setting not applied: %d", cfg.FirstTokenTimeout)
	}
}

type configAwareProvider struct {
	id      string
	applied *config.Config
	models  []model.Model
}

func (p *configAwareProvider) ID() string          { return p.id }
func (p *configAwareProvider) DisplayName() string { return p.id }
func (p *configAwareProvider) Capabilities() model.ProviderCapabilities {
	return model.ProviderCapabilities{}
}
func (p *configAwareProvider) Models(ctx context.Context) ([]model.Model, error) {
	return p.models, nil
}
func (p *configAwareProvider) ReleaseAccount(accountID string)           {}
func (p *configAwareProvider) ReportFailure(accountID string, err error) {}
func (p *configAwareProvider) ApplyConfig(cfg *config.Config)            { p.applied = cfg }
func (p *configAwareProvider) PickAccount(ctx context.Context, req *model.ChatRequest, policy model.PickPolicy) (*model.AccountRef, error) {
	return nil, nil
}
func (p *configAwareProvider) OpenChat(ctx context.Context, req *model.ChatRequest, acct *model.AccountRef) (model.ChatStream, error) {
	return nil, nil
}

func TestNotifyProvidersConfigCallsOptionalApplyConfig(t *testing.T) {
	cfg := &config.Config{}
	reg := provider.NewRegistry()
	p := &configAwareProvider{id: "fake"}
	if err := reg.Register(p); err != nil {
		t.Fatal(err)
	}
	a := &Admin{cfg: cfg, reg: reg}
	a.notifyProvidersConfig()
	if p.applied != cfg {
		t.Fatal("ApplyConfig was not called")
	}
}

func TestTraeCheckinAutoPendingUsesSignedToday(t *testing.T) {
	db := adminTestDB(t)
	cfg := &config.Config{MasterKey: make([]byte, 32)}
	cfg.CheckinAuto = true
	cfg.CheckinAutoTime = "09:00,21:00"
	cfg.CheckinUngrouped = true
	p := trae.NewProvider(cfg, db)
	a := &Admin{cfg: cfg, db: db, trae: p}
	ctx := context.Background()
	now := time.Now()
	if _, err := db.Write().Exec(
		"INSERT INTO accounts(id,user_id,label,status,concurrency_limit,model_requests_enabled,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)",
		"acc1", "u1", "A", "active", 2, 1, now.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, "checkin_auto_state", `{"day":"`+now.Format("2006-01-02")+`","done":false,"last":{"items":[{"account_id":"acc1","status":"failed"}]}}`); err != nil {
		t.Fatal(err)
	}
	get := func() map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		a.handleCheckinAuto(rec, httptest.NewRequest(http.MethodGet, "/checkin/auto", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	body := get()
	if pending, _ := body["pending"].([]any); len(pending) != 1 || pending[0] != "acc1" {
		t.Fatalf("pending before check-in = %v, want [acc1]", body["pending"])
	}
	if _, err := db.Write().Exec(
		"INSERT INTO account_events(account_id,event,detail,created_at) VALUES(?,?,?,?)",
		"acc1", "checkin_ok", "签到成功", now.Unix()); err != nil {
		t.Fatal(err)
	}
	body = get()
	if pending, _ := body["pending"].([]any); len(pending) != 0 {
		t.Fatalf("pending after check-in = %v, want empty", body["pending"])
	}
	if body["enabled"] != true {
		t.Fatalf("enabled = %v, want true", body["enabled"])
	}
}
