package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
)

// TestTraeDashboardScopedToTraeProvider 固定 Trae 仪表盘与全局用量接口在存在其他后端数据时的口径：
// Trae 仪表盘只统计 trae，全局用量不传 provider 时统计全部后端。
func TestTraeDashboardScopedToTraeProvider(t *testing.T) {
	db := adminTestDB(t)
	a := &Admin{cfg: &config.Config{}, db: db}
	now := time.Now().Unix()
	day := time.Now().Format("2006-01-02")
	for _, spec := range []struct {
		provider string
		tokens   int64
		credits  float64
	}{
		{"trae", 100, 1.5},
		{"xhx", 200, 2.5},
		{"buddy", 300, 3.5},
	} {
		if _, err := db.Write().Exec(`INSERT INTO usage_daily(day, provider, requests, prompt_tokens, completion_tokens, total_tokens, credits, billed_count, updated_at) VALUES(?,?,?,?,?,?,?,?,?)`,
			day, spec.provider, 1, spec.tokens, 0, spec.tokens, spec.credits, 1, now); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Write().Exec(`INSERT INTO usage_events(request_id, api_key_id, account_id, provider, model, endpoint, status, prompt_tokens, completion_tokens, total_tokens, cached_tokens, credits, billing_ok, created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			"req-"+spec.provider, "k-fake", "acc-"+spec.provider, spec.provider, spec.provider+"-m", "/v1/chat/completions", 200, spec.tokens, 0, spec.tokens, 0, spec.credits, 1, now); err != nil {
			t.Fatal(err)
		}
	}

	// Trae 仪表盘：今日已用、今日 Token、总消耗与趋势都只包含 trae。
	rec := httptest.NewRecorder()
	a.handleMetrics(rec, httptest.NewRequest(http.MethodGet, "/admin/api/trae/metrics?range=14d", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status=%d body=%s", rec.Code, rec.Body.String())
	}
	var metrics struct {
		Usage map[string]any   `json:"usage"`
		Today map[string]any   `json:"today"`
		Trend []map[string]any `json:"trend"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &metrics); err != nil {
		t.Fatal(err)
	}
	if asFloat(metrics.Today["credits"]) != 1.5 || asFloat(metrics.Today["tokens"]) != 100 {
		t.Fatalf("trae today = %v, want credits=1.5 tokens=100", metrics.Today)
	}
	if asFloat(metrics.Usage["credits"]) != 1.5 || asFloat(metrics.Usage["total_tokens"]) != 100 || asFloat(metrics.Usage["requests"]) != 1 {
		t.Fatalf("trae usage = %v, want only trae", metrics.Usage)
	}
	if last := metrics.Trend[len(metrics.Trend)-1]; asFloat(last["credits"]) != 1.5 || asFloat(last["total_tokens"]) != 100 {
		t.Fatalf("trae trend today = %v, want only trae", last)
	}

	// Trae 使用趋势只包含 trae。
	rec = httptest.NewRecorder()
	a.handleUsageHistory(rec, httptest.NewRequest(http.MethodGet, "/admin/api/trae/usage/history?range=week", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("usage history status=%d body=%s", rec.Code, rec.Body.String())
	}
	var history struct {
		Totals map[string]any `json:"totals"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	if asFloat(history.Totals["credits"]) != 1.5 || asFloat(history.Totals["tokens"]) != 100 || asFloat(history.Totals["requests"]) != 1 {
		t.Fatalf("trae usage history totals = %v, want only trae", history.Totals)
	}

	// 积分收支无账本时走 usage_daily 兜底，也必须只统计 trae。
	rec = httptest.NewRecorder()
	a.handleCreditHistory(rec, httptest.NewRequest(http.MethodGet, "/admin/api/trae/credits/history?range=week", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("credit history status=%d body=%s", rec.Code, rec.Body.String())
	}
	var creditHistory struct {
		Totals map[string]any `json:"totals"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &creditHistory); err != nil {
		t.Fatal(err)
	}
	if asFloat(creditHistory.Totals["expense"]) != 1.5 {
		t.Fatalf("trae credit history expense = %v, want 1.5", creditHistory.Totals)
	}

	// 全局用量：不传 provider 时仍统计全部后端，传 provider=trae 时只统计 trae。
	rec = httptest.NewRecorder()
	a.handleUsageOverview(rec, httptest.NewRequest(http.MethodGet, "/admin/api/usage/overview?range=day", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("global overview status=%d body=%s", rec.Code, rec.Body.String())
	}
	var overview struct {
		Summary map[string]any `json:"summary"`
		Month   map[string]any `json:"month"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &overview); err != nil {
		t.Fatal(err)
	}
	if asFloat(overview.Summary["tokens"]) != 600 || asFloat(overview.Summary["credits"]) != 7.5 || asFloat(overview.Month["tokens"]) != 600 {
		t.Fatalf("global overview summary=%v month=%v, want all providers", overview.Summary, overview.Month)
	}

	rec = httptest.NewRecorder()
	a.handleUsageTrend(rec, httptest.NewRequest(http.MethodGet, "/admin/api/usage/trend?range=month", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("global trend status=%d body=%s", rec.Code, rec.Body.String())
	}
	var trend struct {
		Totals map[string]any `json:"totals"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &trend); err != nil {
		t.Fatal(err)
	}
	if asFloat(trend.Totals["tokens"]) != 600 || asFloat(trend.Totals["credits"]) != 7.5 {
		t.Fatalf("global trend totals = %v, want all providers", trend.Totals)
	}
}
