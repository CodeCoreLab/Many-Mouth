package account

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/storage"
)

// ErrStaleSnapshot 表示待写入的令牌比库里的更旧，拒绝覆盖。
var ErrStaleSnapshot = errors.New("buddy: stale credential snapshot")

// SaveRefreshed 原子写入刷新结果：账号行与两条凭据在同一事务内落库（刷新即落盘）。
// 库里 issued_at 更新时拒绝覆盖，防止旧快照回写已轮换的 refresh token。
func (s *Store) SaveRefreshed(ctx context.Context, accountID string, tokens Tokens, issuedAt int64) error {
	if !s.Ready() {
		return ErrNoDB
	}
	if accountID == "" {
		return errors.New("buddy: account id is required")
	}
	if tokens.AccessToken == "" {
		return errors.New("buddy: access token is empty")
	}
	if s.cipher == nil {
		return errors.New("buddy: secret box unavailable")
	}
	accessEnc, err := s.cipher.Encrypt(tokens.AccessToken)
	if err != nil {
		return fmt.Errorf("buddy: encrypt access token: %w", err)
	}
	refreshEnc := ""
	if tokens.RefreshToken != "" {
		if refreshEnc, err = s.cipher.Encrypt(tokens.RefreshToken); err != nil {
			return fmt.Errorf("buddy: encrypt refresh token: %w", err)
		}
	}
	now := time.Now().Unix()
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		var current int64
		err := tx.QueryRowContext(ctx, "SELECT issued_at FROM buddy_accounts WHERE id = ?", accountID).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("buddy: account %q not found", accountID)
		}
		if err != nil {
			return err
		}
		if current > issuedAt {
			return ErrStaleSnapshot
		}
		if _, err := tx.ExecContext(ctx, `UPDATE buddy_accounts SET
  token_expires_at = ?, refresh_expires_at = ?, issued_at = ?, last_refreshed_at = ?,
  status = ?, status_reason = '', cooldown_until = 0, last_error = '', updated_at = ?
WHERE id = ?`,
			tokens.AccessExpiresAt, tokens.RefreshExpiresAt, issuedAt, now, StatusActive, now, accountID); err != nil {
			return err
		}
		if err := upsertCredential(ctx, tx, accountID, storage.CredentialAccessToken, accessEnc, tokens.AccessExpiresAt, now); err != nil {
			return err
		}
		if refreshEnc == "" {
			return nil
		}
		return upsertCredential(ctx, tx, accountID, storage.CredentialRefreshToken, refreshEnc, tokens.RefreshExpiresAt, now)
	})
	if err != nil {
		return fmt.Errorf("buddy: save refreshed tokens: %w", err)
	}
	return nil
}

func upsertCredential(ctx context.Context, tx *sql.Tx, accountID, kind, secretEnc string, expiresAt, now int64) error {
	_, err := tx.ExecContext(ctx, `
INSERT INTO account_credentials(provider, account_id, kind, secret_enc, expires_at, updated_at)
VALUES(?,?,?,?,?,?)
ON CONFLICT(provider, account_id, kind) DO UPDATE SET
  secret_enc=excluded.secret_enc, expires_at=excluded.expires_at, updated_at=excluded.updated_at`,
		ProviderID, accountID, kind, secretEnc, expiresAt, now)
	return err
}
