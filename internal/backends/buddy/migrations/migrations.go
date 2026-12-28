// Package migrations 提供 buddy 原生账号池的数据库迁移。
//
// 账号、登录态临时会话与事件日志使用 buddy 独立表；
// 积分查询结果保存在 buddy_billing，余额同时写入 core 统一积分快照；
// 令牌密文仍写入 core 通用凭据表 account_credentials（provider = buddy）。
package migrations

import (
	"context"
	"errors"
	"fmt"

	"github.com/many-mouth/many-mouth/internal/core/store"
)

// ProviderID 是迁移所属的后端标识。
const ProviderID = "buddy"

// statements 按顺序执行，全部幂等，可重复调用。
var statements = []string{
	`CREATE TABLE IF NOT EXISTS buddy_accounts (
    id TEXT PRIMARY KEY,
    uid TEXT NOT NULL DEFAULT '',
    label TEXT NOT NULL DEFAULT '',
    nickname TEXT NOT NULL DEFAULT '',
    domain TEXT NOT NULL DEFAULT '',
    enterprise_id TEXT NOT NULL DEFAULT '',
    account_type TEXT NOT NULL DEFAULT '',
    department_full_name TEXT NOT NULL DEFAULT '',
    id_source TEXT NOT NULL DEFAULT '',
    auth_method TEXT NOT NULL DEFAULT '',
    pool_id TEXT NOT NULL DEFAULT '',
    endpoint TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'active',
    status_reason TEXT NOT NULL DEFAULT '',
    cooldown_until INTEGER NOT NULL DEFAULT 0,
    model_requests_enabled INTEGER NOT NULL DEFAULT 1,
    token_expires_at INTEGER NOT NULL DEFAULT 0,
    refresh_expires_at INTEGER NOT NULL DEFAULT 0,
    issued_at INTEGER NOT NULL DEFAULT 0,
    last_used_at INTEGER NOT NULL DEFAULT 0,
    last_refreshed_at INTEGER NOT NULL DEFAULT 0,
    last_login_at INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    note TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL DEFAULT 0
)`,
	`CREATE INDEX IF NOT EXISTS idx_buddy_accounts_uid ON buddy_accounts(uid)`,
	`CREATE TABLE IF NOT EXISTS buddy_login_sessions (
    state TEXT PRIMARY KEY,
    auth_url TEXT NOT NULL DEFAULT '',
    endpoint TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'pending',
    account_id TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    pool_id TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL DEFAULT 0,
    expires_at INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL DEFAULT 0
)`,
	`CREATE INDEX IF NOT EXISTS idx_buddy_login_sessions_created ON buddy_login_sessions(created_at DESC)`,
	`CREATE TABLE IF NOT EXISTS buddy_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL DEFAULT '',
    event TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL DEFAULT 0
)`,
	`CREATE INDEX IF NOT EXISTS idx_buddy_events_account ON buddy_events(account_id, id DESC)`,
	`CREATE TABLE IF NOT EXISTS buddy_billing (
    account_id TEXT PRIMARY KEY,
    snapshot_json TEXT NOT NULL DEFAULT '',
    updated_at INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE TABLE IF NOT EXISTS buddy_devices (
    account_id TEXT PRIMARY KEY,
    device_id TEXT NOT NULL DEFAULT '',
    device_name TEXT NOT NULL DEFAULT '',
    device_model TEXT NOT NULL DEFAULT '',
    device_manufacturer TEXT NOT NULL DEFAULT '',
    machine_id TEXT NOT NULL DEFAULT '',
    device_type TEXT NOT NULL DEFAULT 'windows',
    platform TEXT NOT NULL DEFAULT 'desktop-windows',
    platform_code TEXT NOT NULL DEFAULT 'desktop-windows',
    os_name TEXT NOT NULL DEFAULT 'Windows',
    os_version TEXT NOT NULL DEFAULT '',
    os_kernel TEXT NOT NULL DEFAULT '',
    cpu_brand TEXT NOT NULL DEFAULT '',
    cpu_count INTEGER NOT NULL DEFAULT 0,
    memory_gb INTEGER NOT NULL DEFAULT 0,
    screen_width INTEGER NOT NULL DEFAULT 0,
    screen_height INTEGER NOT NULL DEFAULT 0,
    language TEXT NOT NULL DEFAULT 'zh-CN',
    app_version TEXT NOT NULL DEFAULT '',
    public_key TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL DEFAULT 0
	)`,
}

// accountColumns 是建表之后新增的账号表字段，旧库在这里补齐。
var accountColumns = []struct{ name, decl string }{
	{"pool_id", "TEXT NOT NULL DEFAULT ''"},
	{"note", "TEXT NOT NULL DEFAULT ''"},
	{"department_full_name", "TEXT NOT NULL DEFAULT ''"},
	{"id_source", "TEXT NOT NULL DEFAULT ''"},
	{"auth_method", "TEXT NOT NULL DEFAULT ''"},
	{"sort_order", "INTEGER NOT NULL DEFAULT 0"},
	{"pool_sort_order", "INTEGER NOT NULL DEFAULT 0"},
}

// sessionColumns 是建表之后新增的登录会话表字段，旧库在这里补齐。
var sessionColumns = []struct{ name, decl string }{
	{"pool_id", "TEXT NOT NULL DEFAULT ''"},
}

// Apply 建表/升级 buddy 账号池表；数据库不可用时返回错误。
func Apply(ctx context.Context, db *store.DB) error {
	if db == nil || db.Write() == nil {
		return errors.New("buddy: database unavailable")
	}
	for _, stmt := range statements {
		if _, err := db.Write().ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("buddy: migrate: %w", err)
		}
	}
	if err := ensureColumns(ctx, db, "buddy_accounts", accountColumns); err != nil {
		return err
	}
	return ensureColumns(ctx, db, "buddy_login_sessions", sessionColumns)
}

// ensureColumns 给已有表补上缺少的字段，可重复调用。
func ensureColumns(ctx context.Context, db *store.DB, table string, columns []struct{ name, decl string }) error {
	rows, err := db.Read().QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return fmt.Errorf("buddy: migrate: %w", err)
	}
	present := map[string]bool{}
	for rows.Next() {
		var cid, notNull, pk int
		var name, colType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &colType, &notNull, &defaultValue, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("buddy: migrate: %w", err)
		}
		present[name] = true
	}
	rows.Close()
	for _, col := range columns {
		if present[col.name] {
			continue
		}
		if _, err := db.Write().ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN "+col.name+" "+col.decl); err != nil {
			return fmt.Errorf("buddy: migrate: %w", err)
		}
	}
	return nil
}
