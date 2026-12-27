package maintenance

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/store"
)

// 与 Python runtime.py 相同的 SQLite 跨进程租约锁实现。
func tryRuntimeLock(ctx context.Context, db *store.DB, name, owner string, ttl float64) bool {
	if db == nil || db.Write() == nil || name == "" || owner == "" {
		return false
	}
	if ttl < 1 {
		ttl = 1
	}
	now := float64(time.Now().UnixNano()) / 1e9
	expires := now + ttl
	acquired := false
	err := db.Tx(ctx, func(tx *sql.Tx) error {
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

func acquireRuntimeLock(ctx context.Context, db *store.DB, name, owner string, ttl, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if tryRuntimeLock(ctx, db, name, owner, ttl.Seconds()) {
			return true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func releaseRuntimeLock(ctx context.Context, db *store.DB, name, owner string) {
	if db == nil || db.Write() == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, _ = db.Write().ExecContext(ctx, "DELETE FROM runtime_locks WHERE name = ? AND owner = ?", name, owner)
}

func intValueAny(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	}
	return 0
}

func int64ValueAny(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case float64:
		return int64(n), true
	}
	return 0, false
}

func mapSliceAny(v any) []map[string]any {
	switch list := v.(type) {
	case []map[string]any:
		return list
	case []any:
		out := make([]map[string]any, 0, len(list))
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return []map[string]any{}
}

func strAny(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
