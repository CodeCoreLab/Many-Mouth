package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

var creditCST = time.FixedZone("CST", 8*3600)

// backfillUnifiedCredit 首次升级时把旧的 Trae/Xhx 积分数据迁移到统一快照与流水。
// 只建快照基线，不把旧账户当前余额重复算作新收入；历史收入/支出从旧表回填。
func backfillUnifiedCredit(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return nil
	}
	var exists int
	err := db.QueryRowContext(ctx, "SELECT 1 FROM settings WHERE key = 'credit_unified_backfill_v1'").Scan(&exists)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	now := time.Now().Unix()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// 1. Trae 旧 credit_balance -> 统一快照。
	if _, err := tx.ExecContext(ctx,
		"INSERT OR IGNORE INTO credit_snapshots(provider, account_id, balance, spent, available, last_reason, synced_at, updated_at) "+
			"SELECT 'trae', account_id, balance, COALESCE(spent, 0), balance - COALESCE(spent, 0), 'migrated', updated_at, updated_at FROM credit_balance"); err != nil {
		return err
	}

	// 2. Xhx 旧 xhx_points -> 统一快照，并回填历史正向账单为收入。
	rows, err := tx.QueryContext(ctx, "SELECT uid, snapshot_json, updated_at FROM xhx_points")
	if err != nil {
		return err
	}
	type xhxSnap struct {
		uid       string
		snapshot  map[string]any
		updatedAt int64
	}
	var snaps []xhxSnap
	for rows.Next() {
		var uid, raw string
		var updatedAt int64
		if err := rows.Scan(&uid, &raw, &updatedAt); err != nil {
			continue
		}
		var snap map[string]any
		if json.Unmarshal([]byte(raw), &snap) != nil || snap == nil {
			continue
		}
		snaps = append(snaps, xhxSnap{uid: uid, snapshot: snap, updatedAt: updatedAt})
	}
	_ = rows.Close()
	for _, item := range snaps {
		available := xhxAvailablePoints(item.snapshot)
		synced := item.updatedAt
		if synced <= 0 {
			synced = now
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT OR IGNORE INTO credit_snapshots(provider, account_id, balance, spent, available, last_reason, synced_at, updated_at) VALUES('xhx',?,?,0,?,'migrated',?,?)",
			item.uid, available, available, synced, synced); err != nil {
			return err
		}
		bills, _ := item.snapshot["bills"].([]any)
		for idx, rawBill := range bills {
			bill, ok := rawBill.(map[string]any)
			if !ok {
				continue
			}
			points := floatFromJSON(bill["points"])
			if points <= 0 {
				continue
			}
			billID := strings.TrimSpace(toStringJSON(bill["bill_id"]))
			if billID == "" {
				billID = strconv.Itoa(idx)
			}
			ref := "legacy:xbs:" + item.uid + ":" + billID
			createdAt := timeFromJSON(bill["created_at"], synced)
			day := time.Unix(createdAt, 0).In(creditCST).Format("2006-01-02")
			reason := strings.TrimSpace(toStringJSON(bill["biz_type"]))
			if reason == "" {
				reason = "bills"
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO credit_ledger(provider, account_id, day, kind, amount, reason, ref, created_at) "+
					"SELECT 'xhx', ?, ?, 'income', ?, ?, ?, ? "+
					"WHERE NOT EXISTS (SELECT 1 FROM credit_ledger WHERE ref = ? AND kind = 'income')",
				item.uid, day, round4JSON(points), reason, ref, createdAt, ref); err != nil {
				return err
			}
		}
	}

	// 3. Trae 旧收入表 credit_events -> 流水收入。
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO credit_ledger(provider, account_id, day, kind, amount, reason, ref, created_at) "+
			"SELECT 'trae', account_id, date(created_at, 'unixepoch', 'localtime'), 'income', amount, reason, "+
			"'legacy:ce:' || id, created_at FROM credit_events WHERE amount > 0 "+
			"AND NOT EXISTS (SELECT 1 FROM credit_ledger l WHERE l.ref = 'legacy:ce:' || credit_events.id AND l.kind = 'income')"); err != nil {
		return err
	}

	// 4. 旧调用日志中的积分消耗 -> 流水支出。
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO credit_ledger(provider, account_id, day, kind, amount, reason, ref, created_at) "+
			"SELECT COALESCE(NULLIF(provider, ''), 'trae'), account_id, date(created_at, 'unixepoch', 'localtime'), "+
			"'expense', credits, 'usage', 'legacy:ue:' || id, created_at FROM usage_events WHERE credits > 0 "+
			"AND NOT EXISTS (SELECT 1 FROM credit_ledger l WHERE l.ref = 'legacy:ue:' || usage_events.id AND l.kind = 'expense')"); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx,
		"INSERT INTO settings(key, value, updated_at) VALUES('credit_unified_backfill_v1', '1', ?) "+
			"ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at", now); err != nil {
		return err
	}
	return tx.Commit()
}

func xhxAvailablePoints(snap map[string]any) float64 {
	balance, _ := snap["balance"].(map[string]any)
	if balance == nil {
		return 0
	}
	if v, ok := balance["available_points"]; ok && v != nil {
		return round4JSON(floatFromJSON(v))
	}
	if v, ok := balance["available"]; ok && v != nil {
		return round4JSON(floatFromJSON(v))
	}
	return 0
}

func floatFromJSON(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case json.Number:
		if f, err := n.Float64(); err == nil {
			return f
		}
	case string:
		var f float64
		if _, err := fmt.Sscanf(strings.TrimSpace(n), "%f", &f); err == nil {
			return f
		}
	}
	return 0
}

func round4JSON(v float64) float64 {
	return float64(int64(v*10000+0.5)) / 10000
}

func toStringJSON(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func timeFromJSON(v any, fallback int64) int64 {
	s := strings.TrimSpace(toStringJSON(v))
	if s == "" {
		return fallback
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Unix()
	}
	if len(s) >= 10 {
		if t, err := time.ParseInLocation("2006-01-02", s[:10], creditCST); err == nil {
			return t.Unix()
		}
	}
	return fallback
}
