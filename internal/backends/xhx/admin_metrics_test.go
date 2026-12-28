package xhx

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/security"
)

func TestAdminMetricsRangeTrendAndCreditsHistory(t *testing.T) {
	db, cfg := adminTestStore(t)
	box, err := security.NewSecretBox(cfg.MasterKey)
	if err != nil {
		t.Fatal(err)
	}
	p := New(cfg, db).(*Provider)
	h := p.AdminHandler(adminapi.Deps{DB: db, Box: box})
	loc := time.FixedZone("CST", 8*3600)
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 10, 0, 0, 0, loc).Unix()
	yesterday := today - 86400
	ctx := context.Background()
	rows := []struct {
		id                 string
		status             int
		prompt, comp, tot  int
		firstToken, cached int
		credits            float64
		billed             int
		created            int64
	}{
		{"m1", 200, 100, 50, 150, 1000, 40, 1.5, 1, today},
		{"m2", 500, 10, 0, 10, 0, 0, 0, 0, today},
		{"m3", 200, 200, 100, 300, 2000, 100, 2.0, 1, yesterday},
	}
	for _, row := range rows {
		if _, err := db.Write().ExecContext(ctx, `INSERT INTO usage_events(request_id, provider, model, status, prompt_tokens, completion_tokens, total_tokens, first_token_ms, latency_ms, cached_tokens, credits, billing_ok, created_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, row.id, "xhx", "m", row.status, row.prompt, row.comp, row.tot, row.firstToken, 1000, row.cached, row.credits, row.billed, row.created); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics?range=7d", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status=%d body=%s", rec.Code, rec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	trend, _ := got["trend"].([]any)
	if len(trend) != 7 {
		t.Fatalf("trend len=%d want 7", len(trend))
	}
	usage := got["usage"].(map[string]any)
	if usage["requests"] != float64(3) || usage["errors"] != float64(1) || usage["total_tokens"] != float64(460) {
		t.Fatalf("usage=%+v", usage)
	}
	if usage["prompt_tokens"] != float64(310) || usage["completion_tokens"] != float64(150) || usage["cached_tokens"] != float64(140) {
		t.Fatalf("usage tokens=%+v", usage)
	}
	if usage["billed_requests"] != float64(2) || math.Abs(usage["avg_first_token_ms"].(float64)-1500) > 0.01 {
		t.Fatalf("usage billing/first=%+v", usage)
	}
	if math.Abs(usage["cache_hit_rate"].(float64)-46.67) > 0.01 || math.Abs(usage["success_rate"].(float64)-66.67) > 0.01 {
		t.Fatalf("usage rates=%+v", usage)
	}
	todayMap := got["today"].(map[string]any)
	if todayMap["requests"] != float64(2) || todayMap["errors"] != float64(1) || todayMap["tokens"] != float64(160) {
		t.Fatalf("today=%+v", todayMap)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/credits/history?range=week", nil))
	var credits map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &credits); err != nil {
		t.Fatal(err)
	}
	// /credits/history?range=week 按自然周（周一起）统计；周一运行时昨天属于上周，不计入。
	weekStart, _ := xhxCalendarRange("week")
	wantExpense := 1.5
	if yesterday >= weekStart.Unix() {
		wantExpense += 2.0
	}
	totals := credits["totals"].(map[string]any)
	if math.Abs(totals["expense"].(float64)-wantExpense) > 0.01 || totals["income"] != float64(0) {
		t.Fatalf("credits totals=%+v want expense=%v", totals, wantExpense)
	}
}

func TestAdminHistoryCalendarWeekAndMonth(t *testing.T) {
	db, cfg := adminTestStore(t)
	box, err := security.NewSecretBox(cfg.MasterKey)
	if err != nil {
		t.Fatal(err)
	}
	p := New(cfg, db).(*Provider)
	h := p.AdminHandler(adminapi.Deps{DB: db, Box: box})
	loc := time.FixedZone("CST", 8*3600)
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 10, 0, 0, 0, loc).Unix()
	if _, err := db.Write().Exec(`INSERT INTO usage_events(request_id, provider, model, status, prompt_tokens, completion_tokens, total_tokens, cached_tokens, credits, billing_ok, created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`, "cal-1", "xhx", "m", 200, 100, 10, 110, 0, 1.25, 1, today); err != nil {
		t.Fatal(err)
	}
	weekday := int(now.Weekday())
	if weekday == 0 {
		weekday = 7
	}
	weekStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -(weekday - 1))
	weekEnd := weekStart.AddDate(0, 0, 6)
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc)
	monthEnd := monthStart.AddDate(0, 1, -1)
	monthDays := monthEnd.Day()

	check := func(path, wantStart, wantEnd string, wantDays int) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		var out struct {
			RangeDays int              `json:"range_days"`
			Start     string           `json:"start"`
			End       string           `json:"end"`
			Series    []map[string]any `json:"series"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.Start != wantStart || out.End != wantEnd || out.RangeDays != wantDays || len(out.Series) != wantDays {
			t.Fatalf("%s range=%s~%s days=%d want %s~%s days=%d", path, out.Start, out.End, len(out.Series), wantStart, wantEnd, wantDays)
		}
		if len(out.Series) > 0 {
			if first, last := asStringValue(out.Series[0]["date"]), asStringValue(out.Series[len(out.Series)-1]["date"]); first != wantStart || last != wantEnd {
				t.Fatalf("%s series=%s~%s want %s~%s", path, first, last, wantStart, wantEnd)
			}
		}
	}
	check("/usage/history?range=week", weekStart.Format("2006-01-02"), weekEnd.Format("2006-01-02"), 7)
	check("/usage/history?range=month", monthStart.Format("2006-01-02"), monthEnd.Format("2006-01-02"), monthDays)
	check("/credits/history?range=week", weekStart.Format("2006-01-02"), weekEnd.Format("2006-01-02"), 7)
	check("/credits/history?range=month", monthStart.Format("2006-01-02"), monthEnd.Format("2006-01-02"), monthDays)
}
