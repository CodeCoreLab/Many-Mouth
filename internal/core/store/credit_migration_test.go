package store

import (
	"context"
	"testing"
)

func TestBackfillUnifiedCreditFromLegacyTables(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	// 预先构造旧版本已有数据的表，模拟升级。
	stmts := []string{
		"CREATE TABLE credit_balance (account_id TEXT PRIMARY KEY, balance REAL NOT NULL, spent REAL NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL)",
		"CREATE TABLE credit_events (id INTEGER PRIMARY KEY AUTOINCREMENT, account_id TEXT NOT NULL, amount REAL NOT NULL, reason TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL)",
		"CREATE TABLE xhx_points (uid TEXT PRIMARY KEY, snapshot_json TEXT NOT NULL DEFAULT '{}', updated_at INTEGER NOT NULL DEFAULT 0)",
		"CREATE TABLE usage_events (id INTEGER PRIMARY KEY AUTOINCREMENT, request_id TEXT NOT NULL, api_key_id TEXT NOT NULL DEFAULT '', account_id TEXT NOT NULL DEFAULT '', provider TEXT NOT NULL DEFAULT 'trae', model TEXT NOT NULL DEFAULT '', endpoint TEXT NOT NULL DEFAULT '', status INTEGER NOT NULL DEFAULT 0, prompt_tokens INTEGER NOT NULL DEFAULT 0, completion_tokens INTEGER NOT NULL DEFAULT 0, total_tokens INTEGER NOT NULL DEFAULT 0, first_token_ms INTEGER NOT NULL DEFAULT 0, latency_ms INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '', source_ip TEXT NOT NULL DEFAULT '', client TEXT NOT NULL DEFAULT '', reasoning_effort TEXT NOT NULL DEFAULT '', context_window INTEGER NOT NULL DEFAULT 0, cached_tokens INTEGER NOT NULL DEFAULT 0, credits REAL NOT NULL DEFAULT 0, billing_ok INTEGER NOT NULL DEFAULT 0, billing_type TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL)",
		"INSERT INTO credit_balance(account_id, balance, spent, updated_at) VALUES('acc-1', 100, 5, 1700000000)",
		"INSERT INTO credit_events(account_id, amount, reason, created_at) VALUES('acc-1', 300, 'daily_grant', 1700000000)",
		"INSERT INTO xhx_points(uid, snapshot_json, updated_at) VALUES('u-1', '{\"balance\":{\"available_points\":42.5},\"bills\":[{\"bill_id\":\"b1\",\"biz_type\":\"daily_grant\",\"points\":300,\"created_at\":\"2026-12-22T18:34:20+08:00\"},{\"bill_id\":\"b2\",\"biz_type\":\"desktop\",\"points\":-2,\"created_at\":\"2026-12-22T19:00:00+08:00\"}]}', 1700000001)",
		"INSERT INTO usage_events(request_id, provider, account_id, credits, created_at) VALUES('r1', 'xhx', 'u-1', 2, 1700000000)",
	}
	for _, stmt := range stmts {
		if _, err := db.Write().ExecContext(ctx, stmt); err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var balance, spent, available float64
	if err := db.Read().QueryRowContext(ctx, "SELECT balance, spent, available FROM credit_snapshots WHERE provider='trae' AND account_id='acc-1'").Scan(&balance, &spent, &available); err != nil {
		t.Fatal(err)
	}
	if balance != 100 || spent != 5 || available != 95 {
		t.Fatalf("trae snapshot = %v/%v/%v", balance, spent, available)
	}
	if err := db.Read().QueryRowContext(ctx, "SELECT balance, available FROM credit_snapshots WHERE provider='xhx' AND account_id='u-1'").Scan(&balance, &available); err != nil {
		t.Fatal(err)
	}
	if balance != 42.5 || available != 42.5 {
		t.Fatalf("xhx snapshot = %v/%v", balance, available)
	}
	var income, expense float64
	if err := db.Read().QueryRowContext(ctx, "SELECT COALESCE(SUM(CASE WHEN kind='income' THEN amount ELSE 0 END),0), COALESCE(SUM(CASE WHEN kind='expense' THEN amount ELSE 0 END),0) FROM credit_ledger").Scan(&income, &expense); err != nil {
		t.Fatal(err)
	}
	if income != 600 || expense != 2 {
		t.Fatalf("ledger income=%v expense=%v", income, expense)
	}
}
