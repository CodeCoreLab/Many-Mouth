package account

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"strconv"
	"time"
)

// OwnerID 生成跨进程唯一的租约持有者标识。
func OwnerID(prefix string) string {
	host, _ := os.Hostname()
	buf := make([]byte, 4)
	_, _ = rand.Read(buf)
	return host + ":" + strconv.Itoa(os.Getpid()) + ":" + prefix + hex.EncodeToString(buf)
}

// AcquireLease 在 timeout 内反复尝试获取跨进程租约（runtime_locks 表）。
func (s *Store) AcquireLease(ctx context.Context, name, owner string, ttl, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if s.tryLease(ctx, name, owner, ttl) {
			return true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (s *Store) tryLease(ctx context.Context, name, owner string, ttl time.Duration) bool {
	if !s.Ready() {
		return false
	}
	now := float64(time.Now().UnixNano()) / 1e9
	expires := now + ttl.Seconds()
	acquired := false
	err := s.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM runtime_locks WHERE expires_at <= ?", now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT OR IGNORE INTO runtime_locks(name, owner, expires_at) VALUES(?,?,?)",
			name, owner, expires); err != nil {
			return err
		}
		var current string
		err := tx.QueryRowContext(ctx, "SELECT owner FROM runtime_locks WHERE name = ?", name).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if current != owner {
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE runtime_locks SET expires_at = ? WHERE name = ? AND owner = ?",
			expires, name, owner); err != nil {
			return err
		}
		acquired = true
		return nil
	})
	return err == nil && acquired
}

// ReleaseLease 释放租约，只有持有者本人能释放。
func (s *Store) ReleaseLease(ctx context.Context, name, owner string) {
	if !s.Ready() {
		return
	}
	_, _ = s.db.Write().ExecContext(ctx, "DELETE FROM runtime_locks WHERE name = ? AND owner = ?", name, owner)
}
