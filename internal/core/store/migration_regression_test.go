package store

import (
	"context"
	"testing"
	"time"
)

// TestLegacySchemaMigrationBackfill 用旧版表结构建库并写入数据，验证迁移会补齐新列与预聚合数据。
func TestLegacySchemaMigrationBackfill(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	now := time.Now().Unix()
	legacy := []string{
		`CREATE TABLE api_keys (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL DEFAULT '',
			note TEXT NOT NULL DEFAULT '',
			key_hash TEXT NOT NULL UNIQUE,
			prefix TEXT NOT NULL DEFAULT '',
			scopes TEXT NOT NULL DEFAULT 'chat,models',
			allowed_ips TEXT NOT NULL DEFAULT '',
			quota_tokens INTEGER NOT NULL DEFAULT 0,
			quota_requests INTEGER NOT NULL DEFAULT 0,
			used_tokens INTEGER NOT NULL DEFAULT 0,
			used_requests INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			last_used_at INTEGER,
			expires_at INTEGER,
			disabled INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE admin_tokens (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL,
			token_hash TEXT NOT NULL,
			prefix TEXT NOT NULL,
			scope TEXT NOT NULL,
			enabled INTEGER NOT NULL DEFAULT 1,
			expires_at INTEGER,
			created_at INTEGER NOT NULL,
			created_by TEXT NOT NULL DEFAULT '',
			last_used_at INTEGER,
			last_used_ip TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE usage_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			request_id TEXT NOT NULL,
			api_key_id TEXT NOT NULL DEFAULT '',
			account_id TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			endpoint TEXT NOT NULL DEFAULT '',
			status INTEGER NOT NULL DEFAULT 0,
			prompt_tokens INTEGER NOT NULL DEFAULT 0,
			completion_tokens INTEGER NOT NULL DEFAULT 0,
			total_tokens INTEGER NOT NULL DEFAULT 0,
			first_token_ms INTEGER NOT NULL DEFAULT 0,
			latency_ms INTEGER NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL
		)`,
	}
	for _, stmt := range legacy {
		if _, err := db.Write().Exec(stmt); err != nil {
			t.Fatalf("create legacy table: %v", err)
		}
	}
	if _, err := db.Write().Exec(`INSERT INTO api_keys(id,name,key_hash,created_at,updated_at) VALUES(?,?,?,?,?)`, "k-legacy", "legacy", "hash-legacy", now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Write().Exec(`INSERT INTO admin_tokens(name,token_hash,prefix,scope,created_at) VALUES(?,?,?,?,?)`, "tok-legacy", "h", "tma_legacy", "readonly", now); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := db.Write().Exec(`INSERT INTO usage_events(request_id,api_key_id,model,total_tokens,created_at) VALUES(?,?,?,?,?)`,
			"r-legacy", "k-legacy", "m", 10, now); err != nil {
			t.Fatalf("insert legacy usage: %v", err)
		}
	}

	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate legacy schema: %v", err)
	}

	keyCols := columnNames(t, db, "api_keys")
	for _, col := range []string{"provider", "service_backend", "key_secret", "allowed_accounts", "pool_id"} {
		if !keyCols[col] {
			t.Fatalf("api_keys missing migrated column %s", col)
		}
	}
	var provider, serviceBackend string
	if err := db.Read().QueryRow(`SELECT provider, service_backend FROM api_keys WHERE id = 'k-legacy'`).Scan(&provider, &serviceBackend); err != nil {
		t.Fatal(err)
	}
	if provider != "trae" || serviceBackend != "" {
		t.Fatalf("legacy key defaults = (%q,%q)", provider, serviceBackend)
	}

	tokenCols := columnNames(t, db, "admin_tokens")
	if !tokenCols["service_backend"] {
		t.Fatal("admin_tokens missing service_backend")
	}
	var tokenBackend string
	if err := db.Read().QueryRow(`SELECT service_backend FROM admin_tokens WHERE name = 'tok-legacy'`).Scan(&tokenBackend); err != nil {
		t.Fatal(err)
	}
	if tokenBackend != "" {
		t.Fatalf("legacy token service_backend = %q, want empty", tokenBackend)
	}

	usageCols := columnNames(t, db, "usage_events")
	for _, col := range []string{"provider", "credits", "billing_type", "transport"} {
		if !usageCols[col] {
			t.Fatalf("usage_events missing migrated column %s", col)
		}
	}
	var eventProvider string
	if err := db.Read().QueryRow(`SELECT provider FROM usage_events LIMIT 1`).Scan(&eventProvider); err != nil {
		t.Fatal(err)
	}
	if eventProvider != "trae" {
		t.Fatalf("legacy usage provider = %q, want trae", eventProvider)
	}
	var requests int
	if err := db.Read().QueryRow(`SELECT requests FROM usage_minutes WHERE minute = ?`, now/60).Scan(&requests); err != nil {
		t.Fatalf("usage_minutes backfill: %v", err)
	}
	if requests != 3 {
		t.Fatalf("usage_minutes backfill requests = %d, want 3", requests)
	}
	dailyCols := columnNames(t, db, "usage_daily")
	for _, col := range []string{"generation_ms", "generation_tokens"} {
		if !dailyCols[col] {
			t.Fatalf("usage_daily missing migrated column %s", col)
		}
	}
}
