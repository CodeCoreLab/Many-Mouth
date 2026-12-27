package maintenance

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

type maintTestCodec struct{}

func (maintTestCodec) Encrypt(plaintext string) (string, error) {
	return "enc:" + plaintext, nil
}

func (maintTestCodec) Decrypt(blob string) (string, error) {
	return strings.TrimPrefix(blob, "enc:"), nil
}

func newMaintTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func addMaintAccount(t *testing.T, db *store.DB, userID string) (*account.Store, *account.AccountRecord) {
	t.Helper()
	accounts := account.NewStore(db, maintTestCodec{}, 1)
	rec, _, err := accounts.AddManual(context.Background(), account.ManualAccount{
		UserID: userID, Token: "tok-" + userID, RefreshToken: "ref-" + userID,
	})
	if err != nil {
		t.Fatalf("add account: %v", err)
	}
	return accounts, rec
}

func TestRunCatalogsModelCountZeroFails(t *testing.T) {
	db := newMaintTestDB(t)
	accounts, rec := addMaintAccount(t, db, "user-1")
	m := &AccountMaintenance{
		DB: db, Accounts: accounts,
		CatalogRefresh: func(ctx context.Context, record *account.AccountRecord, force bool) (map[string]any, error) {
			return map[string]any{"model_count": 0}, nil
		},
	}
	summary := m.Run(context.Background(), "catalogs", "manual", nil)
	if summary["failed"] != 1 || summary["ok"] != 0 {
		t.Fatalf("summary = %#v, want failed=1 ok=0", summary)
	}
	order, _ := m.CatalogOrder(context.Background())
	if len(order) != 1 || order[0] != rec.ID {
		t.Fatalf("catalog order not persisted: %#v", order)
	}
	events, err := accounts.Events(context.Background(), rec.ID, 10, 0, "")
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	found := false
	for _, ev := range events {
		if ev.Event == "catalog_refresh_failed" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing catalog_refresh_failed event: %#v", events)
	}
}

func TestRunSharedRuntimeLockBusy(t *testing.T) {
	db := newMaintTestDB(t)
	accounts, _ := addMaintAccount(t, db, "user-lock")
	now := float64(time.Now().UnixNano()) / 1e9
	if _, err := db.Write().Exec(
		"INSERT INTO runtime_locks(name, owner, expires_at) VALUES(?,?,?)",
		"maintenance:token", "other-process", now+60,
	); err != nil {
		t.Fatalf("insert lock: %v", err)
	}
	m := &AccountMaintenance{DB: db, Accounts: accounts, Shared: true}
	summary := m.Run(context.Background(), "token", "manual", nil)
	if busy, _ := summary["busy"].(bool); !busy {
		t.Fatalf("summary = %#v, want busy", summary)
	}
	if summary["skipped"] != 1 || summary["total"] != 0 {
		t.Fatalf("busy summary = %#v", summary)
	}
	if _, err := db.Write().Exec("DELETE FROM runtime_locks WHERE name = ?", "maintenance:token"); err != nil {
		t.Fatalf("delete lock: %v", err)
	}
	summary = m.Run(context.Background(), "token", "manual", nil)
	if busy, _ := summary["busy"].(bool); busy {
		t.Fatalf("summary after release = %#v, should not be busy", summary)
	}
	var count int
	if err := db.Read().QueryRow("SELECT COUNT(*) FROM runtime_locks WHERE name = ?", "maintenance:token").Scan(&count); err != nil {
		t.Fatalf("count locks: %v", err)
	}
	if count != 0 {
		t.Fatalf("lock not released: count=%d", count)
	}
}

func TestAutoCheckinSharedRuntimeLockBusy(t *testing.T) {
	db := newMaintTestDB(t)
	accounts := account.NewStore(db, maintTestCodec{}, 1)
	service := &CheckinService{Config: &config.Config{Workers: 2}, DB: db, Accounts: accounts}
	auto := NewAutoCheckin(service)
	auto.Shared = true
	now := float64(time.Now().UnixNano()) / 1e9
	if _, err := db.Write().Exec(
		"INSERT INTO runtime_locks(name, owner, expires_at) VALUES(?,?,?)",
		"maintenance:checkin", "other-process", now+60,
	); err != nil {
		t.Fatalf("insert lock: %v", err)
	}
	summary := auto.RunPass(context.Background(), "auto", time.Now())
	if busy, _ := summary["busy"].(bool); !busy {
		t.Fatalf("summary = %#v, want busy", summary)
	}
	if _, err := db.Write().Exec("DELETE FROM runtime_locks WHERE name = ?", "maintenance:checkin"); err != nil {
		t.Fatalf("delete lock: %v", err)
	}
	summary = auto.RunPass(context.Background(), "auto", time.Now())
	if busy, _ := summary["busy"].(bool); busy {
		t.Fatalf("summary after release = %#v, should not be busy", summary)
	}
}
