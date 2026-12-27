package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
)

func TestGlobalUsageProviderFilterAndTrend(t *testing.T) {
	db := adminTestDB(t)
	a := &Admin{cfg: &config.Config{}, db: db}
	now := time.Now().Unix()
	for _, spec := range []struct {
		provider, model string
		tokens          int64
	}{
		{"trae", "ide-m1", 100},
		{"xhx", "xhx-m1", 300},
	} {
		if _, err := db.Write().Exec(`INSERT INTO usage_events(request_id,api_key_id,provider,model,endpoint,status,prompt_tokens,completion_tokens,total_tokens,cached_tokens,credits,billing_ok,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			"req-"+spec.provider, "k1", spec.provider, spec.model, "/v1/chat/completions", 200, spec.tokens, 0, spec.tokens, 0, 1.0, 1, now); err != nil {
			t.Fatal(err)
		}
	}

	day := time.Now().Format("2006-01-02")
	if _, err := db.Write().Exec(`INSERT INTO usage_daily(day, requests, errors, prompt_tokens, completion_tokens, total_tokens, cached_tokens, credits, billed_count, updated_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		day, 2, 0, 400, 0, 400, 0, 2.0, 2, now); err != nil {
		t.Fatal(err)
	}

	getOverview := func(query string) (models map[string]float64, tokens float64, summary, month map[string]any) {
		req := httptest.NewRequest(http.MethodGet, "/admin/api/usage/overview"+query, nil)
		rec := httptest.NewRecorder()
		a.handleUsageOverview(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("overview status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			ByModel []map[string]any `json:"by_model"`
			Totals  map[string]any   `json:"breakdown_totals"`
			Summary map[string]any   `json:"summary"`
			Month   map[string]any   `json:"month"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		models = map[string]float64{}
		for _, row := range out.ByModel {
			models[asString(row["id"])] = asFloat(row["tokens"])
		}
		return models, asFloat(out.Totals["tokens"]), out.Summary, out.Month
	}
	allModels, allTokens, allSummary, allMonth := getOverview("?range=day")
	if allModels["ide-m1"] != 100 || allModels["xhx-m1"] != 300 || allTokens != 400 {
		t.Fatalf("global models=%v tokens=%v, want both providers", allModels, allTokens)
	}
	if asFloat(allSummary["requests"]) != 2 || asFloat(allSummary["tokens"]) != 400 || asFloat(allMonth["tokens"]) != 400 {
		t.Fatalf("global summary=%v month=%v", allSummary, allMonth)
	}
	xhxModels, xhxTokens, xhxSummary, xhxMonth := getOverview("?range=day&provider=xhx")
	if len(xhxModels) != 1 || xhxModels["xhx-m1"] != 300 || xhxTokens != 300 {
		t.Fatalf("xhx models=%v tokens=%v", xhxModels, xhxTokens)
	}
	// 指定后端时汇总与本月数据也必须只统计该后端。
	if asFloat(xhxSummary["requests"]) != 1 || asFloat(xhxSummary["tokens"]) != 300 ||
		asFloat(xhxSummary["credits"]) != 1.0 || asFloat(xhxSummary["models"]) != 1 ||
		asFloat(xhxMonth["tokens"]) != 300 || asFloat(xhxMonth["credits"]) != 1.0 {
		t.Fatalf("xhx summary=%v month=%v", xhxSummary, xhxMonth)
	}

	trend := func(provider string) map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/admin/api/usage/trend?range=month&provider="+provider, nil)
		rec := httptest.NewRecorder()
		a.handleUsageTrend(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("trend status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			Totals map[string]any `json:"totals"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Totals
	}
	if got := asFloat(trend("all")["tokens"]); got != 400 {
		t.Fatalf("global trend tokens=%v, want 400", got)
	}
	if got := asFloat(trend("trae")["tokens"]); got != 100 {
		t.Fatalf("trae trend tokens=%v, want 100", got)
	}
	if got := asFloat(trend("xhx")["tokens"]); got != 300 {
		t.Fatalf("xhx trend tokens=%v, want 300", got)
	}
}
