package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUsageMinutesTriggerAndBackfill(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Now().Unix()
	for i := 0; i < 3; i++ {
		if _, err := db.Write().Exec("INSERT INTO usage_events(request_id, created_at) VALUES(?,?)", "r"+string(rune('a'+i)), now); err != nil {
			t.Fatal(err)
		}
	}
	minute := now / 60
	var requests int
	if err := db.Read().QueryRow("SELECT requests FROM usage_minutes WHERE minute = ?", minute).Scan(&requests); err != nil || requests != 3 {
		t.Fatalf("trigger count = %d, err=%v", requests, err)
	}
	// 模拟旧库首次回填：清空分钟表与标记后重新迁移。
	if _, err := db.Write().Exec("DELETE FROM usage_minutes"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Write().Exec("DELETE FROM settings WHERE key = 'usage_minutes_backfill_v1'"); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("re-migrate: %v", err)
	}
	if err := db.Read().QueryRow("SELECT requests FROM usage_minutes WHERE minute = ?", minute).Scan(&requests); err != nil || requests != 3 {
		t.Fatalf("backfill count = %d, err=%v", requests, err)
	}
}

func tableNames(t *testing.T, db *DB) map[string]bool {
	t.Helper()
	rows, err := db.Read().Query("SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'")
	if err != nil {
		t.Fatalf("query tables: %v", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table: %v", err)
		}
		out[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

func columnNames(t *testing.T, db *DB, table string) map[string]bool {
	t.Helper()
	info, err := tableInfo(context.Background(), db.Write(), table)
	if err != nil {
		t.Fatalf("table_info %s: %v", table, err)
	}
	out := map[string]bool{}
	for _, col := range info {
		out[col.name] = true
	}
	return out
}

func TestOpenMigrateIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "trae_mouth.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := db.Migrate(ctx); err != nil {
			t.Fatalf("Migrate #%d: %v", i+1, err)
		}
	}

	var journal string
	if err := db.Write().QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil || strings.ToLower(journal) != "wal" {
		t.Fatalf("journal_mode = %q, %v", journal, err)
	}
	var foreignKeys int
	if err := db.Write().QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, %v", foreignKeys, err)
	}

	tables := tableNames(t, db)
	for _, name := range []string{
		"settings", "model_health", "conversation_images", "admin_users", "admin_sessions",
		"admin_audit", "accounts", "account_secrets", "account_devices", "account_device_keys",
		"account_events", "model_detached", "import_codes", "account_pools", "conversation_accounts", "api_keys",
		"usage_events", "usage_daily", "usage_minutes", "credit_daily", "credit_events", "credit_balance",
		"credit_packs", "model_catalog_snapshot", "native_sessions", "billing_state",
		"response_history", "media_jobs", "admin_tokens", "api_key_panel_ids", "account_inflight",
		"runtime_locks", "login_failures", "bus_events",
		"account_credentials", "conversation_affinity", "provider_catalog",
	} {
		if !tables[name] {
			t.Errorf("缺少表 %s", name)
		}
	}

	for table, cols := range map[string][]string{
		"accounts":         {"sort_order", "pool_sort_order", "model_requests_enabled", "pool_id"},
		"account_pools":    {"checkin_enabled"},
		"api_keys":         {"allowed_accounts", "pool_id", "key_secret"},
		"usage_events":     {"cached_tokens", "credits", "billing_ok", "billing_type", "transport", "provider"},
		"usage_daily":      {"generation_ms", "generation_tokens"},
		"media_jobs":       {"api_key_id", "idempotency_key"},
		"import_codes":     {"pool_id"},
		"credit_balance":   {"spent"},
		"response_history": {"api_key_id"},
		"native_sessions":  {"protocol", "family", "model", "after_compaction"},
		"account_devices":  {"device_name", "public_key", "screen_width"},
	} {
		present := columnNames(t, db, table)
		for _, col := range cols {
			if !present[col] {
				t.Errorf("表 %s 缺少列 %s", table, col)
			}
		}
	}

	var indexCount int
	if err := db.Read().QueryRow(
		"SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name IN ('idx_accounts_pool','idx_media_idempotency','idx_sessions_family')",
	).Scan(&indexCount); err != nil || indexCount != 3 {
		t.Fatalf("补充索引数量 = %d, %v", indexCount, err)
	}

	// 设置读写
	if _, ok, err := db.GetSetting(ctx, "missing"); err != nil || ok {
		t.Fatalf("缺失 setting: ok=%v err=%v", ok, err)
	}
	if err := db.SetSetting(ctx, "k", "v1"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if v, ok, err := db.GetSetting(ctx, "k"); err != nil || !ok || v != "v1" {
		t.Fatalf("GetSetting = %q, %v, %v", v, ok, err)
	}
	if err := db.SetSetting(ctx, "k", "v2"); err != nil {
		t.Fatalf("SetSetting update: %v", err)
	}
	if v, _, _ := db.GetSetting(ctx, "k"); v != "v2" {
		t.Fatalf("更新后 setting = %q", v)
	}

	// 事务回滚与提交
	boom := errors.New("boom")
	err = db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO settings(key, value, updated_at) VALUES(?,?,?)", "rollback", "x", 1); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Tx 回滚错误 = %v", err)
	}
	if _, ok, _ := db.GetSetting(ctx, "rollback"); ok {
		t.Fatal("回滚后不应有数据")
	}
	if err := db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO settings(key, value, updated_at) VALUES(?,?,?)", "committed", "y", 1)
		return err
	}); err != nil {
		t.Fatalf("Tx 提交: %v", err)
	}
	if v, ok, _ := db.GetSetting(ctx, "committed"); !ok || v != "y" {
		t.Fatalf("提交后 setting = %q, %v", v, ok)
	}
}

func TestMemoryOpenIsolation(t *testing.T) {
	ctx := context.Background()
	db1, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open db1: %v", err)
	}
	defer db1.Close()
	db2, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open db2: %v", err)
	}
	defer db2.Close()
	for _, db := range []*DB{db1, db2} {
		if err := db.Migrate(ctx); err != nil {
			t.Fatalf("migrate: %v", err)
		}
	}
	if err := db1.SetSetting(ctx, "iso", "one"); err != nil {
		t.Fatalf("db1 set: %v", err)
	}
	if _, ok, err := db2.GetSetting(ctx, "iso"); err != nil || ok {
		t.Fatalf("db2 must not see db1 data: ok=%v err=%v", ok, err)
	}
	if err := db2.SetSetting(ctx, "iso", "two"); err != nil {
		t.Fatalf("db2 set: %v", err)
	}
	if v, _, _ := db1.GetSetting(ctx, "iso"); v != "one" {
		t.Fatalf("db1 setting changed: %q", v)
	}
}

func TestMigrateRebuildNativeSlots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// 模拟旧版单槽 native_sessions（主键只有 conversation_key）
	_, err = db.Write().Exec(`CREATE TABLE native_sessions (
		conversation_key TEXT PRIMARY KEY,
		conversation_id TEXT NOT NULL,
		task_id TEXT NOT NULL,
		agent_run_id TEXT NOT NULL DEFAULT '',
		account_id TEXT NOT NULL DEFAULT '',
		request_seq INTEGER NOT NULL DEFAULT 1,
		pending TEXT NOT NULL DEFAULT '[]',
		updated_at INTEGER NOT NULL
	)`)
	if err != nil {
		t.Fatalf("create legacy: %v", err)
	}
	_, err = db.Write().Exec(`INSERT INTO native_sessions(
		conversation_key, conversation_id, task_id, agent_run_id, account_id, request_seq, pending, updated_at
	) VALUES('ck', 'cid', 'task1', 'run1', 'acct1', 2, '[]', 123)`)
	if err != nil {
		t.Fatalf("insert legacy: %v", err)
	}

	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("Migrate 第二次: %v", err)
	}

	info, err := tableInfo(ctx, db.Write(), "native_sessions")
	if err != nil {
		t.Fatalf("table_info: %v", err)
	}
	var pk []string
	for _, col := range info {
		if col.pk != 0 {
			pk = append(pk, col.name)
		}
	}
	if len(pk) != 2 || pk[0] != "conversation_key" || pk[1] != "conversation_id" {
		t.Fatalf("重建后主键 = %v", pk)
	}
	var taskID string
	var requestSeq int
	if err := db.Read().QueryRow(
		"SELECT task_id, request_seq FROM native_sessions WHERE conversation_key='ck' AND conversation_id='cid'",
	).Scan(&taskID, &requestSeq); err != nil {
		t.Fatalf("旧数据丢失: %v", err)
	}
	if taskID != "task1" || requestSeq != 2 {
		t.Fatalf("旧数据 = %q, %d", taskID, requestSeq)
	}
	var leftover int
	if err := db.Read().QueryRow(
		"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='native_sessions_single'",
	).Scan(&leftover); err != nil || leftover != 0 {
		t.Fatalf("旧表未清理: %d, %v", leftover, err)
	}
}
