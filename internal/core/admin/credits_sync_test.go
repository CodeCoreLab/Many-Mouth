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
)

func TestCreditsUsedTodayMatchesUsage(t *testing.T) {
	db := adminTestDB(t)
	cfg := &config.Config{MasterKey: make([]byte, 32)}
	p := trae.NewProvider(cfg, db)
	a := &Admin{cfg: cfg, db: db, trae: p}
	ctx := context.Background()
	now := time.Now()
	if _, err := db.Write().Exec(
		"INSERT INTO accounts(id,user_id,label,status,concurrency_limit,model_requests_enabled,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)",
		"acc1", "u1", "A", "active", 2, 1, now.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Write().Exec(
		"INSERT INTO credit_balance(account_id,balance,spent,updated_at) VALUES(?,?,?,?)",
		"acc1", 99.16, 0, now.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Write().Exec(
		"INSERT INTO credit_daily(account_id,day,baseline,latest,updated_at) VALUES(?,?,?,?,?)",
		"acc1", now.Format("2006-01-02"), 4550.63, 4550.84, now.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Write().Exec(
		"INSERT INTO usage_events(request_id,account_id,credits,created_at) VALUES(?,?,?,?)",
		"req-1", "acc1", 2.8192, now.Unix()); err != nil {
		t.Fatal(err)
	}
	payload, status, detail := a.allCredits(ctx, false, "", "")
	if status != 0 {
		t.Fatalf("allCredits status=%d detail=%s", status, detail)
	}
	if got := asFloat(payload["used_today"]); got != 2.82 {
		t.Fatalf("used_today = %v, want 2.82", got)
	}
	items, _ := payload["accounts"].([]map[string]any)
	if len(items) != 1 || asFloat(items[0]["used_today"]) != 2.8192 {
		t.Fatalf("account used_today mismatch: %+v", items)
	}

	// 即使 usage_daily 因清空日志/历史保留而高于事件汇总，仪表盘与用量页仍应与账号页一致。
	if _, err := db.Write().Exec(
		"INSERT INTO usage_daily(day, requests, credits, updated_at) VALUES(?,?,?,?)",
		now.Format("2006-01-02"), 10, 20.0, now.Unix()); err != nil {
		t.Fatal(err)
	}
	metricsReq := httptest.NewRequest(http.MethodGet, "/admin/api/metrics?range=1d", nil)
	metricsRec := httptest.NewRecorder()
	a.handleMetrics(metricsRec, metricsReq)
	if metricsRec.Code != http.StatusOK {
		t.Fatalf("metrics status=%d body=%s", metricsRec.Code, metricsRec.Body.String())
	}
	var metrics struct {
		Today   map[string]any `json:"today"`
		Credits map[string]any `json:"credits"`
	}
	if err := json.Unmarshal(metricsRec.Body.Bytes(), &metrics); err != nil {
		t.Fatal(err)
	}
	if got := asFloat(metrics.Today["credits"]); got != 2.8192 {
		t.Fatalf("metrics today credits = %v, want 2.8192", got)
	}
	if got := asFloat(metrics.Credits["used_today"]); got != 2.8192 {
		t.Fatalf("metrics credits.used_today = %v, want 2.8192", got)
	}
	overviewReq := httptest.NewRequest(http.MethodGet, "/admin/api/usage/overview?period=day", nil)
	overviewRec := httptest.NewRecorder()
	a.handleUsageOverview(overviewRec, overviewReq)
	if overviewRec.Code != http.StatusOK {
		t.Fatalf("usage overview status=%d body=%s", overviewRec.Code, overviewRec.Body.String())
	}
	var overview struct {
		Summary map[string]any `json:"summary"`
	}
	if err := json.Unmarshal(overviewRec.Body.Bytes(), &overview); err != nil {
		t.Fatal(err)
	}
	if got := asFloat(overview.Summary["credits"]); got != 2.8192 {
		t.Fatalf("usage overview summary credits = %v, want 2.8192", got)
	}
}
