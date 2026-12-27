package account

import (
	"context"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/store"
)

func TestRouterSharedRenewsInflightLease(t *testing.T) {
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st := NewStore(db, nil, 1)
	router := NewRouter(st, RouterOptions{Shared: true})
	defer router.Close()
	ctx := context.Background()
	router.Acquire(ctx, "acct-1")
	var rowID int64
	if err := db.Read().QueryRow("SELECT id FROM account_inflight WHERE account_id = ?", "acct-1").Scan(&rowID); err != nil {
		t.Fatalf("read inflight row: %v", err)
	}
	if _, err := db.Write().Exec("UPDATE account_inflight SET expires_at = 1 WHERE id = ?", rowID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	touched := false
	for time.Now().Before(deadline) {
		var expires int64
		if err := db.Read().QueryRow("SELECT expires_at FROM account_inflight WHERE id = ?", rowID).Scan(&expires); err == nil && expires > time.Now().Unix()+100 {
			touched = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !touched {
		t.Fatal("shared inflight lease was not renewed by router ticker")
	}
	router.Release(ctx, "acct-1")
}

func TestRouterCloseStopsLeaseRenewal(t *testing.T) {
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st := NewStore(db, nil, 1)
	router := NewRouter(st, RouterOptions{Shared: true})
	ctx := context.Background()
	router.Acquire(ctx, "acct-1")
	var rowID int64
	if err := db.Read().QueryRow("SELECT id FROM account_inflight WHERE account_id = ?", "acct-1").Scan(&rowID); err != nil {
		t.Fatalf("read inflight row: %v", err)
	}
	router.Close()
	router.Close()
	if _, err := db.Write().Exec("UPDATE account_inflight SET expires_at = 1 WHERE id = ?", rowID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	time.Sleep(1200 * time.Millisecond)
	var expires int64
	if err := db.Read().QueryRow("SELECT expires_at FROM account_inflight WHERE id = ?", rowID).Scan(&expires); err != nil {
		t.Fatalf("read expired lease: %v", err)
	}
	if expires != 1 {
		t.Fatalf("expires_at = %d after Close, want renewal stopped", expires)
	}
	router.Release(ctx, "acct-1")
}
