package buddy

import (
	"context"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/backends/buddy/migrations"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

func newLocalGapsDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// TestLocalGapsMigrationAddsNoteColumn 断言旧库（buddy_accounts 还没有 note 字段）升级时补上备注字段：
// 已有账号的备注为空、原有数据保持不变，迁移可以重复执行。
func TestLocalGapsMigrationAddsNoteColumn(t *testing.T) {
	ctx := context.Background()
	db := newLocalGapsDB(t)

	// 升级前的表结构：没有 note 字段。
	if _, err := db.Write().ExecContext(ctx, `CREATE TABLE buddy_accounts (
    id TEXT PRIMARY KEY,
    uid TEXT NOT NULL DEFAULT '',
    label TEXT NOT NULL DEFAULT '',
    nickname TEXT NOT NULL DEFAULT '',
    domain TEXT NOT NULL DEFAULT '',
    enterprise_id TEXT NOT NULL DEFAULT '',
    account_type TEXT NOT NULL DEFAULT '',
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
    created_at INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL DEFAULT 0
)`); err != nil {
		t.Fatalf("create legacy table: %v", err)
	}
	if _, err := db.Write().ExecContext(ctx,
		"INSERT INTO buddy_accounts(id, label, pool_id, last_login_at) VALUES('u-1', 'tester', 'pool_fake', 123)"); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}

	for i := 0; i < 2; i++ {
		if err := migrations.Apply(ctx, db); err != nil {
			t.Fatalf("apply migration (run %d): %v", i+1, err)
		}
	}

	var note, label, poolID string
	var lastLogin int64
	if err := db.Read().QueryRowContext(ctx,
		"SELECT note, label, pool_id, last_login_at FROM buddy_accounts WHERE id = 'u-1'").
		Scan(&note, &label, &poolID, &lastLogin); err != nil {
		t.Fatalf("read upgraded row: %v", err)
	}
	if note != "" || label != "tester" || poolID != "pool_fake" || lastLogin != 123 {
		t.Fatalf("upgrade must add an empty note and keep existing data: note=%q label=%q pool=%q last_login=%d",
			note, label, poolID, lastLogin)
	}
	// 身份资料字段（部门 / 身份来源 / 认证方式）在旧库升级后补上空默认值，并能经 Store 保存与读取。
	var dept, idSource, authMethod string
	if err := db.Read().QueryRowContext(ctx,
		"SELECT department_full_name, id_source, auth_method FROM buddy_accounts WHERE id = 'u-1'").
		Scan(&dept, &idSource, &authMethod); err != nil {
		t.Fatalf("read upgraded identity columns: %v", err)
	}
	if dept != "" || idSource != "" || authMethod != "" {
		t.Fatalf("identity columns must default to empty: %q %q %q", dept, idSource, authMethod)
	}
	st := account.NewStore(db, nil)
	if err := st.Upsert(ctx, account.Record{
		ID: "u-profile", UID: "u-profile", Label: "profile", DepartmentFullName: "Platform",
		IDSource: "sso", AuthMethod: "sso", Status: account.StatusActive, ModelRequestsEnabled: true,
	}); err != nil {
		t.Fatalf("upsert identity profile: %v", err)
	}
	profile, err := st.Get(ctx, "u-profile")
	if err != nil || profile == nil || profile.DepartmentFullName != "Platform" || profile.IDSource != "sso" || profile.AuthMethod != "sso" {
		t.Fatalf("identity profile round trip failed: %+v (%v)", profile, err)
	}

	// 新增字段带默认值：不写备注的插入得到空串，显式的 NULL 被拒绝。
	if _, err := db.Write().ExecContext(ctx, "INSERT INTO buddy_accounts(id) VALUES('u-2')"); err != nil {
		t.Fatalf("insert row without a note: %v", err)
	}
	if err := db.Read().QueryRowContext(ctx, "SELECT note FROM buddy_accounts WHERE id = 'u-2'").Scan(&note); err != nil || note != "" {
		t.Fatalf("note must default to an empty string, got %q (%v)", note, err)
	}
	if _, err := db.Write().ExecContext(ctx, "INSERT INTO buddy_accounts(id, note) VALUES('u-3', NULL)"); err == nil {
		t.Fatal("note must be NOT NULL")
	}
}

// TestLocalGapsMigrationFreshDatabase 断言新建的库同样带备注字段，且迁移重复执行不报错。
func TestLocalGapsMigrationFreshDatabase(t *testing.T) {
	ctx := context.Background()
	db := newLocalGapsDB(t)
	for i := 0; i < 2; i++ {
		if err := migrations.Apply(ctx, db); err != nil {
			t.Fatalf("apply migration (run %d): %v", i+1, err)
		}
	}
	st := account.NewStore(db, nil)
	if err := st.Upsert(ctx, account.Record{ID: "u-fresh", Label: "tester", Note: "  新库备注  "}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	rec, err := st.Get(ctx, "u-fresh")
	if err != nil || rec == nil || strings.TrimSpace(rec.Note) != "新库备注" {
		t.Fatalf("a fresh database must store the note, got %+v (%v)", rec, err)
	}
}
