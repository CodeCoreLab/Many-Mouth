package xhx

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/adminapi"
)

func TestAdminLogsRealBillAndCacheHitRate(t *testing.T) {
	db, cfg := adminTestStore(t)
	now := time.Now().Unix()
	p := New(cfg, db).(*Provider)
	ctx := context.Background()
	acc := &Account{AccountID: "u1", Nickname: "测试号", AccessToken: "tok-1", RefreshToken: "ref-1", ExpiresAt: time.Now().Add(48*time.Hour).Unix() * 1000, NationCode: "86"}
	if err := p.store.saveAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	snap := map[string]any{
		"uid": "u1", "source": "upstream", "bills_fetched_at": float64(now),
		"bills": []any{
			map[string]any{"bill_id": "b1", "biz_id": "sess-1:" + xhxTurnID("req-1"), "points": -9, "estimated": false, "event_name": "任务消耗 · 标题"},
			map[string]any{"bill_id": "b2", "biz_id": "sess-1:" + xhxTurnID("req-2"), "points": -7, "estimated": true},
		},
	}
	if err := p.store.savePoints(ctx, "u1", snap); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Write().Exec(`INSERT INTO usage_events(request_id,provider,account_id,model,endpoint,status,prompt_tokens,completion_tokens,total_tokens,cached_tokens,credits,billing_type,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"req-1", "xhx", "u1", "m1", "/v1/chat/completions", 200, 1000, 50, 1050, 900, 0.03, "estimated", now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Write().Exec(`INSERT INTO usage_events(request_id,provider,account_id,model,endpoint,status,prompt_tokens,completion_tokens,total_tokens,cached_tokens,credits,billing_type,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"req-2", "xhx", "u1", "m1", "/v1/chat/completions", 200, 100, 10, 110, 0, 0.01, "estimated", now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Write().Exec(`INSERT INTO usage_events(request_id,provider,account_id,model,endpoint,status,prompt_tokens,completion_tokens,total_tokens,cached_tokens,credits,billing_type,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"req-3", "xhx", "u1", "m1", "/v1/chat/completions", 200, 50, 5, 55, 0, 0, "unknown", now); err != nil {
		t.Fatal(err)
	}

	h := p.AdminHandler(adminapi.Deps{DB: db})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/logs?range=1d&limit=10", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET logs status=%d body=%s", rec.Code, rec.Body.String())
	}
	var logs struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &logs); err != nil {
		t.Fatal(err)
	}
	byReq := map[string]map[string]any{}
	for _, item := range logs.Items {
		byReq[asStringValue(item["request_id"])] = item
	}
	first := byReq["req-1"]
	if first["billing_type"] != "bill" || first["credits"] != float64(9) {
		t.Fatalf("matched bill row = %+v", first)
	}
	if first["cache_hit_rate"] != float64(90) {
		t.Fatalf("cache_hit_rate = %v, want 90", first["cache_hit_rate"])
	}
	second := byReq["req-2"]
	if second["billing_type"] != "estimated" || second["credits"] != 0.01 {
		t.Fatalf("estimated row should show estimate: %+v", second)
	}
	third := byReq["req-3"]
	if third["billing_type"] != "unknown" || third["credits"] != nil {
		t.Fatalf("unsettled row should stay blank: %+v", third)
	}
}

func TestEstimateBillJobFallbackWithinWindow(t *testing.T) {
	db, cfg := adminTestStore(t)
	ctx := context.Background()
	p := New(cfg, db).(*Provider)
	if err := p.store.saveCatalog(ctx, []byte(`[{"name":"m1","billing_multiplier":1.0}]`), time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	if _, err := db.Write().Exec(`INSERT INTO usage_events(request_id,provider,account_id,model,endpoint,status,prompt_tokens,completion_tokens,total_tokens,cached_tokens,credits,billing_type,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"req-est", "xhx", "u1", "m1", "/v1/chat/completions", 200, 1000, 100, 1100, 500, 0, "unknown", now); err != nil {
		t.Fatal(err)
	}
	p.estimateBillJob(ctx, &billJob{requestID: "req-est", accountID: "u1", model: "m1"})
	rows, err := queryAdminRows(p.db.Read(), "SELECT credits, billing_type, billing_ok FROM usage_events WHERE request_id = ?", "req-est")
	if err != nil || len(rows) == 0 {
		t.Fatalf("query usage row: %v", err)
	}
	row := rows[0]
	if asStringValue(row["billing_type"]) != "estimated" {
		t.Fatalf("billing_type = %v, want estimated", row["billing_type"])
	}
	if asInt64Value(row["billing_ok"]) != 0 {
		t.Fatalf("billing_ok = %v, want 0", row["billing_ok"])
	}
	if got := floatValue(row["credits"]); got < 0.45 || got > 0.46 {
		t.Fatalf("credits = %v, want ~0.452", got)
	}
}

func TestApplyUsageBillingRealBill(t *testing.T) {
	db, cfg := adminTestStore(t)
	ctx := context.Background()
	p := New(cfg, db).(*Provider)
	now := time.Now().Unix()
	if _, err := db.Write().Exec(`INSERT INTO usage_events(request_id,provider,account_id,model,endpoint,status,prompt_tokens,completion_tokens,total_tokens,cached_tokens,credits,billing_type,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"req-bill", "xhx", "u1", "m1", "/v1/chat/completions", 200, 1000, 100, 1100, 900, 0, "unknown", now); err != nil {
		t.Fatal(err)
	}
	if !p.applyUsageBilling(ctx, "req-bill", 9, false) {
		t.Fatal("applyUsageBilling returned false")
	}
	rows, err := queryAdminRows(p.db.Read(), "SELECT credits, billing_type, billing_ok FROM usage_events WHERE request_id = ?", "req-bill")
	if err != nil || len(rows) == 0 {
		t.Fatalf("query usage row: %v", err)
	}
	row := rows[0]
	if asStringValue(row["billing_type"]) != "bill" || asInt64Value(row["billing_ok"]) != 1 || floatValue(row["credits"]) != 9 {
		t.Fatalf("real bill row = %+v", row)
	}
}

func TestParseUsageMapCacheHitTokensFallback(t *testing.T) {
	u := parseUsageMap(map[string]any{
		"prompt_tokens":            100,
		"completion_tokens":        20,
		"prompt_cache_hit_tokens":  75,
		"prompt_cache_miss_tokens": 25,
	})
	if u == nil || u.CachedTokens != 75 {
		t.Fatalf("cached tokens = %+v, want 75", u)
	}
}
