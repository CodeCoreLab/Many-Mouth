package store

import (
	"context"
	"testing"
	"time"
)

// TestUsageDailyProviderMigration 验证旧的按天合并 usage_daily 会迁移为按 (day, provider) 存储：
// 事件仍覆盖的日期按后端重算，未覆盖的旧日期保留为 trae 行。
func TestUsageDailyProviderMigration(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	now := time.Now()
	day := now.Format("2006-01-02")
	oldDay := now.AddDate(0, 0, -2).Format("2006-01-02")
	created := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, time.Local).Unix()

	legacy := []string{
		`CREATE TABLE usage_daily (
			day TEXT PRIMARY KEY,
			requests INTEGER NOT NULL DEFAULT 0,
			errors INTEGER NOT NULL DEFAULT 0,
			prompt_tokens INTEGER NOT NULL DEFAULT 0,
			completion_tokens INTEGER NOT NULL DEFAULT 0,
			total_tokens INTEGER NOT NULL DEFAULT 0,
			cached_tokens INTEGER NOT NULL DEFAULT 0,
			credits REAL NOT NULL DEFAULT 0,
			billed_cached INTEGER NOT NULL DEFAULT 0,
			billed_prompt INTEGER NOT NULL DEFAULT 0,
			billed_count INTEGER NOT NULL DEFAULT 0,
			first_token_total INTEGER NOT NULL DEFAULT 0,
			first_token_count INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL
		)`,
		`CREATE TABLE usage_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			request_id TEXT NOT NULL,
			api_key_id TEXT NOT NULL DEFAULT '',
			account_id TEXT NOT NULL DEFAULT '',
			provider TEXT NOT NULL DEFAULT 'trae',
			model TEXT NOT NULL DEFAULT '',
			endpoint TEXT NOT NULL DEFAULT '',
			status INTEGER NOT NULL DEFAULT 0,
			prompt_tokens INTEGER NOT NULL DEFAULT 0,
			completion_tokens INTEGER NOT NULL DEFAULT 0,
			total_tokens INTEGER NOT NULL DEFAULT 0,
			first_token_ms INTEGER NOT NULL DEFAULT 0,
			latency_ms INTEGER NOT NULL DEFAULT 0,
			cached_tokens INTEGER NOT NULL DEFAULT 0,
			credits REAL NOT NULL DEFAULT 0,
			billing_ok INTEGER NOT NULL DEFAULT 0,
			billing_type TEXT NOT NULL DEFAULT '',
			error TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL
		)`,
	}
	for _, stmt := range legacy {
		if _, err := db.Write().Exec(stmt); err != nil {
			t.Fatalf("create legacy table: %v", err)
		}
	}
	if _, err := db.Write().Exec(`INSERT INTO usage_daily(day, requests, credits, updated_at) VALUES(?,?,?,?)`, day, 2, 10, created); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Write().Exec(`INSERT INTO usage_daily(day, requests, credits, updated_at) VALUES(?,?,?,?)`, oldDay, 1, 5, created); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct {
		id, provider                      string
		prompt, completion, total, cached int
		credits                           float64
		billingOK                         int
		firstToken, latency               int
	}{
		{"req-t", "trae", 100, 50, 150, 20, 4, 1, 100, 500},
		{"req-x", "xhx", 120, 80, 200, 0, 6, 0, 0, 300},
		{"req-b", "buddy", 50, 0, 50, 0, 2, 0, 0, 0},
	} {
		if _, err := db.Write().Exec(`INSERT INTO usage_events(request_id, provider, status, prompt_tokens, completion_tokens, total_tokens, first_token_ms, latency_ms, cached_tokens, credits, billing_ok, created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
			spec.id, spec.provider, 200, spec.prompt, spec.completion, spec.total, spec.firstToken, spec.latency, spec.cached, spec.credits, spec.billingOK, created); err != nil {
			t.Fatal(err)
		}
	}

	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	type row struct {
		provider                         string
		requests                         int
		credits                          float64
		totalTokens, cached, billedCount int
		generationTokens, generationMs   int
	}
	rows, err := db.Read().Query(`SELECT provider, requests, credits, total_tokens, cached_tokens, billed_count, generation_tokens, generation_ms FROM usage_daily WHERE day = ? ORDER BY provider`, day)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]row{}
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.provider, &r.requests, &r.credits, &r.totalTokens, &r.cached, &r.billedCount, &r.generationTokens, &r.generationMs); err != nil {
			t.Fatal(err)
		}
		got[r.provider] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("today rows = %v, want trae/xhx/buddy", got)
	}
	if tr := got["trae"]; tr.credits != 4 || tr.requests != 1 || tr.totalTokens != 150 || tr.cached != 20 || tr.billedCount != 1 || tr.generationTokens != 50 || tr.generationMs != 400 {
		t.Fatalf("trae row = %+v", tr)
	}
	if xh := got["xhx"]; xh.credits != 6 || xh.requests != 1 || xh.totalTokens != 200 || xh.generationTokens != 80 || xh.generationMs != 300 {
		t.Fatalf("xhx row = %+v", xh)
	}
	if bd := got["buddy"]; bd.credits != 2 || bd.requests != 1 || bd.totalTokens != 50 {
		t.Fatalf("buddy row = %+v", bd)
	}

	var oldCredits float64
	if err := db.Read().QueryRow(`SELECT credits FROM usage_daily WHERE day = ? AND provider = 'trae'`, oldDay).Scan(&oldCredits); err != nil {
		t.Fatalf("legacy day row: %v", err)
	}
	if oldCredits != 5 {
		t.Fatalf("legacy day trae credits = %v, want 5", oldCredits)
	}
}
