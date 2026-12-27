// Package storage 提供跨后端通用的存储能力：凭据、会话粘性、模型目录缓存。
// 敏感内容统一由调用方传入的 Cipher 加密后落库，表内不保存明文。
package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/store"
)

// Cipher 负责凭据加解密，通常由 security.SecretBox 实现。
type Cipher interface {
	Encrypt(plaintext string) (string, error)
	Decrypt(blob string) (string, error)
}

// 统一凭据类型；后端鉴权方式变化时优先扩展 kind，而不是改表结构。
const (
	CredentialAccessToken      = "access_token"
	CredentialRefreshToken     = "refresh_token"
	CredentialPassword         = "password"
	CredentialDevicePrivateKey = "device_private_key"
)

// CredentialValue 是一条解密后的凭据。
type CredentialValue struct {
	Secret    string
	ExpiresAt int64
	UpdatedAt int64
}

// CredentialStore 按 (provider, account_id, kind) 存取加密凭据。
type CredentialStore struct {
	db     *store.DB
	cipher Cipher
}

func NewCredentialStore(db *store.DB, cipher Cipher) *CredentialStore {
	return &CredentialStore{db: db, cipher: cipher}
}

func (s *CredentialStore) ready() bool {
	return s != nil && s.db != nil && s.db.Write() != nil && s.db.Read() != nil
}

// Save 加密并写入凭据；secret 为空时视为删除该条凭据。
func (s *CredentialStore) Save(ctx context.Context, provider, accountID, kind, secret string, expiresAt int64) error {
	if !s.ready() {
		return errors.New("storage: database unavailable")
	}
	if provider == "" || accountID == "" || kind == "" {
		return errors.New("storage: provider, account_id and kind are required")
	}
	if secret == "" {
		return s.Delete(ctx, provider, accountID, kind)
	}
	if s.cipher == nil {
		return errors.New("storage: cipher unavailable")
	}
	enc, err := s.cipher.Encrypt(secret)
	if err != nil {
		return err
	}
	return s.SaveEncrypted(ctx, provider, accountID, kind, enc, expiresAt)
}

// SaveEncrypted 直接写入已加密的密文（与旧表同格式时可用于兼容迁移）。
func (s *CredentialStore) SaveEncrypted(ctx context.Context, provider, accountID, kind, secretEnc string, expiresAt int64) error {
	if !s.ready() {
		return errors.New("storage: database unavailable")
	}
	if provider == "" || accountID == "" || kind == "" {
		return errors.New("storage: provider, account_id and kind are required")
	}
	if secretEnc == "" {
		return s.Delete(ctx, provider, accountID, kind)
	}
	now := time.Now().Unix()
	_, err := s.db.Write().ExecContext(ctx, `
INSERT INTO account_credentials(provider, account_id, kind, secret_enc, expires_at, updated_at)
VALUES(?,?,?,?,?,?)
ON CONFLICT(provider, account_id, kind) DO UPDATE SET
  secret_enc=excluded.secret_enc, expires_at=excluded.expires_at, updated_at=excluded.updated_at`,
		provider, accountID, kind, secretEnc, expiresAt, now)
	return err
}

// Load 读取并解密单条凭据；不存在返回 ok=false。
func (s *CredentialStore) Load(ctx context.Context, provider, accountID, kind string) (string, int64, bool, error) {
	enc, expiresAt, ok, err := s.LoadEncrypted(ctx, provider, accountID, kind)
	if err != nil || !ok || enc == "" {
		return "", expiresAt, ok && err == nil, err
	}
	if s.cipher == nil {
		return "", expiresAt, false, errors.New("storage: cipher unavailable")
	}
	plain, err := s.cipher.Decrypt(enc)
	if err != nil {
		return "", expiresAt, false, err
	}
	return plain, expiresAt, true, nil
}

// LoadEncrypted 读取密文，不要求 cipher。
func (s *CredentialStore) LoadEncrypted(ctx context.Context, provider, accountID, kind string) (string, int64, bool, error) {
	if !s.ready() {
		return "", 0, false, errors.New("storage: database unavailable")
	}
	var enc string
	var expiresAt int64
	err := s.db.Read().QueryRowContext(ctx,
		"SELECT secret_enc, expires_at FROM account_credentials WHERE provider = ? AND account_id = ? AND kind = ?",
		provider, accountID, kind).Scan(&enc, &expiresAt)
	if err != nil {
		if isNoRows(err) {
			return "", 0, false, nil
		}
		return "", 0, false, err
	}
	return enc, expiresAt, true, nil
}

// LoadAll 读取某账号全部凭据并解密。
func (s *CredentialStore) LoadAll(ctx context.Context, provider, accountID string) (map[string]CredentialValue, error) {
	out := map[string]CredentialValue{}
	if !s.ready() {
		return out, errors.New("storage: database unavailable")
	}
	rows, err := s.db.Read().QueryContext(ctx,
		"SELECT kind, secret_enc, expires_at, updated_at FROM account_credentials WHERE provider = ? AND account_id = ?",
		provider, accountID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var kind, enc string
		var expiresAt, updatedAt int64
		if err := rows.Scan(&kind, &enc, &expiresAt, &updatedAt); err != nil {
			return out, err
		}
		if enc == "" || s.cipher == nil {
			continue
		}
		plain, err := s.cipher.Decrypt(enc)
		if err != nil {
			return out, err
		}
		out[kind] = CredentialValue{Secret: plain, ExpiresAt: expiresAt, UpdatedAt: updatedAt}
	}
	return out, rows.Err()
}

func (s *CredentialStore) Delete(ctx context.Context, provider, accountID, kind string) error {
	if !s.ready() {
		return errors.New("storage: database unavailable")
	}
	_, err := s.db.Write().ExecContext(ctx,
		"DELETE FROM account_credentials WHERE provider = ? AND account_id = ? AND kind = ?",
		provider, accountID, kind)
	return err
}

func (s *CredentialStore) DeleteAccount(ctx context.Context, provider, accountID string) error {
	if !s.ready() {
		return errors.New("storage: database unavailable")
	}
	_, err := s.db.Write().ExecContext(ctx,
		"DELETE FROM account_credentials WHERE provider = ? AND account_id = ?", provider, accountID)
	return err
}

// AffinityStore 按 (provider, conversation_key) 存取会话粘性绑定。
type AffinityStore struct {
	db *store.DB
}

func NewAffinityStore(db *store.DB) *AffinityStore {
	return &AffinityStore{db: db}
}

func (s *AffinityStore) ready() bool {
	return s != nil && s.db != nil && s.db.Write() != nil && s.db.Read() != nil
}

func (s *AffinityStore) Get(ctx context.Context, provider, key string) (string, int64, bool) {
	if !s.ready() || provider == "" || key == "" {
		return "", 0, false
	}
	var accountID string
	var updatedAt int64
	err := s.db.Read().QueryRowContext(ctx,
		"SELECT account_id, updated_at FROM conversation_affinity WHERE provider = ? AND conversation_key = ?",
		provider, key).Scan(&accountID, &updatedAt)
	if err != nil {
		return "", 0, false
	}
	return accountID, updatedAt, true
}

func (s *AffinityStore) Bind(ctx context.Context, provider, key, accountID string, purgeBefore int64) error {
	if !s.ready() {
		return errors.New("storage: database unavailable")
	}
	if provider == "" || key == "" || accountID == "" {
		return nil
	}
	now := time.Now().Unix()
	if _, err := s.db.Write().ExecContext(ctx, `
INSERT INTO conversation_affinity(provider, conversation_key, account_id, updated_at)
VALUES(?,?,?,?) ON CONFLICT(provider, conversation_key) DO UPDATE SET
  account_id=excluded.account_id, updated_at=excluded.updated_at`,
		provider, key, accountID, now); err != nil {
		return err
	}
	if purgeBefore > 0 {
		_, _ = s.db.Write().ExecContext(ctx,
			"DELETE FROM conversation_affinity WHERE provider = ? AND updated_at < ?", provider, purgeBefore)
	}
	return nil
}

func (s *AffinityStore) Unbind(ctx context.Context, provider, key string) error {
	if !s.ready() {
		return errors.New("storage: database unavailable")
	}
	if provider == "" || key == "" {
		return nil
	}
	_, err := s.db.Write().ExecContext(ctx,
		"DELETE FROM conversation_affinity WHERE provider = ? AND conversation_key = ?", provider, key)
	return err
}

func (s *AffinityStore) Count(ctx context.Context, provider string, updatedAfter int64) int {
	if !s.ready() {
		return 0
	}
	query := "SELECT COUNT(*) FROM conversation_affinity WHERE updated_at >= ?"
	args := []any{updatedAfter}
	if provider != "" {
		query = "SELECT COUNT(*) FROM conversation_affinity WHERE provider = ? AND updated_at >= ?"
		args = []any{provider, updatedAfter}
	}
	var n int
	if err := s.db.Read().QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return 0
	}
	return n
}

// CatalogStore 按 provider 存取原始模型目录 JSON 快照。
type CatalogStore struct {
	db *store.DB
}

func NewCatalogStore(db *store.DB) *CatalogStore {
	return &CatalogStore{db: db}
}

func (s *CatalogStore) Load(ctx context.Context, provider string) (string, int64, bool, error) {
	if s == nil || s.db == nil || s.db.Read() == nil || provider == "" {
		return "", 0, false, nil
	}
	var payload string
	var fetchedAt int64
	err := s.db.Read().QueryRowContext(ctx,
		"SELECT payload, fetched_at FROM provider_catalog WHERE provider = ?", provider).Scan(&payload, &fetchedAt)
	if err != nil {
		if isNoRows(err) {
			return "", 0, false, nil
		}
		return "", 0, false, err
	}
	return payload, fetchedAt, true, nil
}

func (s *CatalogStore) Save(ctx context.Context, provider, payload string, fetchedAt int64) error {
	if s == nil || s.db == nil || s.db.Write() == nil {
		return errors.New("storage: database unavailable")
	}
	if provider == "" {
		return errors.New("storage: provider is required")
	}
	_, err := s.db.Write().ExecContext(ctx, `
INSERT INTO provider_catalog(provider, payload, fetched_at) VALUES(?,?,?)
ON CONFLICT(provider) DO UPDATE SET payload=excluded.payload, fetched_at=excluded.fetched_at`,
		provider, payload, fetchedAt)
	return err
}

func isNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}
