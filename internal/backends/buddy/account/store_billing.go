package account

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// BillingSnapshot 是账号最近一次积分查询的结果及其时间，供管理接口展示临期积分。
type BillingSnapshot struct {
	Available float64       `json:"available"`
	Total     float64       `json:"total"`
	Unlimited bool          `json:"unlimited"`
	Expiring  []BillingPack `json:"expiring"`
	SyncedAt  int64         `json:"synced_at"`
}

// SaveBilling 写入账号最近一次积分查询结果。
func (s *Store) SaveBilling(ctx context.Context, accountID string, snap BillingSnapshot) error {
	if !s.Ready() {
		return ErrNoDB
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("buddy: encode billing snapshot: %w", err)
	}
	_, err = s.db.Write().ExecContext(ctx,
		`INSERT INTO buddy_billing(account_id, snapshot_json, updated_at) VALUES(?,?,?)
		 ON CONFLICT(account_id) DO UPDATE SET snapshot_json = excluded.snapshot_json, updated_at = excluded.updated_at`,
		accountID, string(raw), time.Now().Unix())
	if err != nil {
		return fmt.Errorf("buddy: save billing snapshot: %w", err)
	}
	return nil
}

// LoadBilling 读取账号最近一次积分查询结果；没有记录或内容无法解析时返回 nil。
func (s *Store) LoadBilling(ctx context.Context, accountID string) (*BillingSnapshot, error) {
	if !s.Ready() {
		return nil, ErrNoDB
	}
	var raw string
	err := s.db.Read().QueryRowContext(ctx,
		"SELECT snapshot_json FROM buddy_billing WHERE account_id = ?", accountID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("buddy: load billing snapshot: %w", err)
	}
	var snap BillingSnapshot
	if json.Unmarshal([]byte(raw), &snap) != nil {
		return nil, nil
	}
	return &snap, nil
}
