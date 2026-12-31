// Package account 负责 Trae 账号的持久化、凭据解密与选号路由。
package account

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/egress"
	"github.com/many-mouth/many-mouth/internal/core/storage"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

const (
	StatusActive   = "active"
	StatusDisabled = "disabled"
	StatusCooldown = "cooldown"
	StatusRelogin  = "relogin_required"
	StatusInvalid  = "invalid"

	// 共享模式在途租约 TTL（秒），与 Python 版 INFLIGHT_TTL 一致。
	inflightTTL = 300
)

// Codec 负责凭据加解密，通常由 security.SecretBox 实现。
type Codec interface {
	Encrypt(plaintext string) (string, error)
	Decrypt(blob string) (string, error)
}

// ErrNoDB 表示底层数据库尚未就绪。
var ErrNoDB = errors.New("trae: database unavailable")

// TokenBundle 是解密后的账号令牌。
type TokenBundle struct {
	Token            string
	RefreshToken     string
	TokenExpiresAt   int64
	RefreshExpiresAt int64
}

// AccountRecord 对应 accounts 表一行及其关联的令牌元信息。
type AccountRecord struct {
	ID                   string
	UserID               string
	Label                string
	Username             string
	AvatarURL            string
	Edition              string
	Host                 string
	ClientID             string
	Plan                 string
	UserTag              string
	StoreRegion          string
	StoreCountry         string
	Status               string
	StatusReason         string
	CooldownUntil        int64
	ConcurrencyLimit     int
	ModelRequestsEnabled bool
	PoolID               string
	PoolSortOrder        int
	LastUsedAt           int64
	LastRefreshedAt      int64
	LastError            string
	Source               string
	Note                 string
	CreatedAt            int64
	UpdatedAt            int64
	TokenExpiresAt       int64
	RefreshExpiresAt     int64
	HasRefreshToken      bool
}

// DeviceProfile 对应 account_devices 表，供上游请求头使用。
type DeviceProfile struct {
	MachineID          string
	DeviceID           string
	Brand              string
	CPU                string
	DeviceType         string
	OSVersion          string
	AppVersion         string
	IDEVersion         string
	IDEVersionCode     string
	WebID              string
	DeviceName         string
	DeviceModel        string
	DeviceManufacturer string
	CPUManufacturer    string
	CPUBrand           string
	CPUModel           string
	CPUFamily          string
	CPUStepping        string
	CPUSpeed           float64
	CPUCount           int
	Memory             int64
	OSName             string
	OSRelease          string
	OSKernel           string
	Platform           string
	PlatformCode       string
	DeviceClass        string
	ScreenWidth        int
	ScreenHeight       int
	Language           string
	PublicKey          string
	PrivateKeyPEM      string
}

// Store 封装 accounts / account_secrets / account_devices / account_pools 的 SQL 访问。
type Store struct {
	db                 *store.DB
	codec              Codec
	cred               *storage.CredentialStore
	aff                *storage.AffinityStore
	mu                 sync.RWMutex
	defaultConcurrency int
}

const providerTrae = "trae"

func NewStore(db *store.DB, codec Codec, defaultConcurrency int) *Store {
	if defaultConcurrency <= 0 {
		defaultConcurrency = 3
	}
	return &Store{
		db:                 db,
		codec:              codec,
		cred:               storage.NewCredentialStore(db, codec),
		aff:                storage.NewAffinityStore(db),
		defaultConcurrency: defaultConcurrency,
	}
}

func (s *Store) DefaultConcurrency() int {
	if s == nil {
		return 3
	}
	s.mu.RLock()
	v := s.defaultConcurrency
	s.mu.RUnlock()
	if v <= 0 {
		return 3
	}
	return v
}

// SetDefaultConcurrency 热更新默认并发上限。
func (s *Store) SetDefaultConcurrency(v int) {
	if s == nil {
		return
	}
	if v <= 0 {
		v = 3
	}
	s.mu.Lock()
	s.defaultConcurrency = v
	s.mu.Unlock()
}

func (s *Store) reader() (*sql.DB, error) {
	if s == nil || s.db == nil {
		return nil, ErrNoDB
	}
	conn := s.db.Read()
	if conn == nil {
		return nil, ErrNoDB
	}
	return conn, nil
}

func (s *Store) writer() (*sql.DB, error) {
	if s == nil || s.db == nil {
		return nil, ErrNoDB
	}
	conn := s.db.Write()
	if conn == nil {
		return nil, ErrNoDB
	}
	return conn, nil
}

const accountSelect = `
SELECT a.id, a.user_id, a.label, a.username, a.avatar_url, a.edition, a.host,
       a.client_id, a.plan, a.status, a.status_reason, a.cooldown_until,
       a.concurrency_limit, COALESCE(a.model_requests_enabled, 1),
       COALESCE(a.pool_id, ''), a.last_used_at, a.last_refreshed_at, a.last_error,
       a.source, COALESCE(a.note, ''), a.created_at, a.updated_at,
       COALESCE(ca.expires_at, s.token_expires_at),
       COALESCE(cr.expires_at, s.refresh_expires_at),
       CASE WHEN COALESCE(cr.secret_enc, '') <> '' OR COALESCE(s.refresh_token_enc, '') <> '' THEN 1 ELSE 0 END,
       COALESCE(a.pool_sort_order, 0),
       COALESCE((SELECT value FROM settings WHERE key = 'profile:user_tag:' || a.id), ''),
       COALESCE((SELECT value FROM settings WHERE key = 'profile:store_region:' || a.id), ''),
       COALESCE((SELECT value FROM settings WHERE key = 'profile:store_country:' || a.id), '')
FROM accounts a
LEFT JOIN account_secrets s ON s.account_id = a.id
LEFT JOIN account_credentials ca ON ca.provider = 'trae' AND ca.account_id = a.id AND ca.kind = 'access_token'
LEFT JOIN account_credentials cr ON cr.provider = 'trae' AND cr.account_id = a.id AND cr.kind = 'refresh_token'`

func scanAccount(row interface{ Scan(...any) error }) (AccountRecord, error) {
	var rec AccountRecord
	var cooldown, lastUsed, lastRefreshed, tokenExp, refreshExp sql.NullInt64
	var enabled int
	var hasRefresh int
	err := row.Scan(
		&rec.ID, &rec.UserID, &rec.Label, &rec.Username, &rec.AvatarURL,
		&rec.Edition, &rec.Host, &rec.ClientID, &rec.Plan, &rec.Status,
		&rec.StatusReason, &cooldown, &rec.ConcurrencyLimit, &enabled,
		&rec.PoolID, &lastUsed, &lastRefreshed, &rec.LastError,
		&rec.Source, &rec.Note, &rec.CreatedAt, &rec.UpdatedAt,
		&tokenExp, &refreshExp, &hasRefresh, &rec.PoolSortOrder,
		&rec.UserTag, &rec.StoreRegion, &rec.StoreCountry,
	)
	if err != nil {
		return rec, err
	}
	rec.CooldownUntil = cooldown.Int64
	rec.ModelRequestsEnabled = enabled != 0
	rec.LastUsedAt = lastUsed.Int64
	rec.LastRefreshedAt = lastRefreshed.Int64
	rec.TokenExpiresAt = tokenExp.Int64
	rec.RefreshExpiresAt = refreshExp.Int64
	rec.HasRefreshToken = hasRefresh != 0
	return rec, nil
}

// List 返回全部账号，按后台排序位与创建时间排序。
func (s *Store) List(ctx context.Context) ([]AccountRecord, error) {
	db, err := s.reader()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, accountSelect+" ORDER BY a.sort_order ASC, a.created_at ASC")
	if err != nil {
		return nil, fmt.Errorf("trae: list accounts: %w", err)
	}
	defer rows.Close()
	var out []AccountRecord
	for rows.Next() {
		rec, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// Get 读取单个账号，不存在时返回 nil, nil。
func (s *Store) Get(ctx context.Context, accountID string) (*AccountRecord, error) {
	db, err := s.reader()
	if err != nil {
		return nil, err
	}
	row := db.QueryRowContext(ctx, accountSelect+" WHERE a.id = ?", accountID)
	rec, err := scanAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// Secrets 读取并解密账号令牌，优先读取通用凭据表，缺失时回退旧表。
func (s *Store) Secrets(ctx context.Context, accountID string) (TokenBundle, error) {
	var out TokenBundle
	if s.cred != nil {
		creds, err := s.cred.LoadAll(ctx, providerTrae, accountID)
		if err == nil {
			access, hasAccess := creds[storage.CredentialAccessToken]
			refresh, hasRefresh := creds[storage.CredentialRefreshToken]
			if hasAccess || hasRefresh {
				if hasAccess {
					out.Token = access.Secret
					out.TokenExpiresAt = access.ExpiresAt
				}
				if hasRefresh {
					out.RefreshToken = refresh.Secret
					out.RefreshExpiresAt = refresh.ExpiresAt
				}
				return out, nil
			}
		}
	}
	db, err := s.reader()
	if err != nil {
		return out, err
	}
	var tokenEnc, refreshEnc sql.NullString
	var tokenExp, refreshExp sql.NullInt64
	err = db.QueryRowContext(ctx,
		"SELECT token_enc, refresh_token_enc, token_expires_at, refresh_expires_at "+
			"FROM account_secrets WHERE account_id = ?", accountID,
	).Scan(&tokenEnc, &refreshEnc, &tokenExp, &refreshExp)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if s.codec == nil {
		return out, errors.New("trae: secret box unavailable")
	}
	if tokenEnc.String != "" {
		if out.Token, err = s.codec.Decrypt(tokenEnc.String); err != nil {
			return out, fmt.Errorf("trae: decrypt token: %w", err)
		}
	}
	if refreshEnc.String != "" {
		if out.RefreshToken, err = s.codec.Decrypt(refreshEnc.String); err != nil {
			return out, fmt.Errorf("trae: decrypt refresh token: %w", err)
		}
	}
	out.TokenExpiresAt = tokenExp.Int64
	out.RefreshExpiresAt = refreshExp.Int64
	return out, nil
}

// Device 读取账号设备指纹，不存在时返回 nil, nil。
func (s *Store) Device(ctx context.Context, accountID string) (*DeviceProfile, error) {
	db, err := s.reader()
	if err != nil {
		return nil, err
	}
	var d DeviceProfile
	err = db.QueryRowContext(ctx, `
SELECT machine_id, device_id, brand, cpu, device_type, os_version,
       app_version, ide_version, ide_version_code, web_id, device_name,
       device_model, device_manufacturer, cpu_manufacturer, cpu_brand,
       cpu_model, cpu_family, cpu_stepping, cpu_speed, cpu_count, memory,
       os_name, os_release, os_kernel, platform, platform_code, device_class,
       screen_width, screen_height, language, public_key
FROM account_devices WHERE account_id = ?`, accountID).Scan(
		&d.MachineID, &d.DeviceID, &d.Brand, &d.CPU, &d.DeviceType, &d.OSVersion,
		&d.AppVersion, &d.IDEVersion, &d.IDEVersionCode, &d.WebID, &d.DeviceName,
		&d.DeviceModel, &d.DeviceManufacturer, &d.CPUManufacturer, &d.CPUBrand,
		&d.CPUModel, &d.CPUFamily, &d.CPUStepping, &d.CPUSpeed, &d.CPUCount, &d.Memory,
		&d.OSName, &d.OSRelease, &d.OSKernel, &d.Platform, &d.PlatformCode, &d.DeviceClass,
		&d.ScreenWidth, &d.ScreenHeight, &d.Language, &d.PublicKey,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// PoolAccountIDs 返回池内全部账号 ID。
func (s *Store) PoolAccountIDs(ctx context.Context, poolID string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	if poolID == "" {
		return out, nil
	}
	db, err := s.reader()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, "SELECT id FROM accounts WHERE pool_id = ?", poolID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

// DisabledPools 返回已停用的账号池 ID 集合，选号时跳过这些池里的账号。
func (s *Store) DisabledPools(ctx context.Context) map[string]bool {
	if s == nil || s.db == nil {
		return nil
	}
	return egress.DisabledPools(ctx, s.db)
}

// ConversationAccount 返回对话绑定的账号；超过 maxAge 秒视为失效并解绑。
func (s *Store) ConversationAccount(ctx context.Context, conversationKey string, maxAge int64) string {
	if conversationKey == "" {
		return ""
	}
	var accountID string
	var updatedAt int64
	found := false
	if s.aff != nil {
		if id, updated, ok := s.aff.Get(ctx, providerTrae, conversationKey); ok {
			accountID, updatedAt, found = id, updated, true
		}
	}
	if !found {
		db, err := s.reader()
		if err != nil {
			return ""
		}
		err = db.QueryRowContext(ctx,
			"SELECT account_id, updated_at FROM conversation_accounts WHERE conversation_key = ?",
			conversationKey,
		).Scan(&accountID, &updatedAt)
		if err != nil {
			return ""
		}
	}
	if maxAge > 0 && time.Now().Unix()-updatedAt > maxAge {
		_ = s.UnbindConversationAccount(ctx, conversationKey)
		return ""
	}
	return accountID
}

// BindConversationAccount 写入会话粘性绑定，新表与旧表双写。
func (s *Store) BindConversationAccount(ctx context.Context, conversationKey, accountID string, purgeBefore int64) error {
	if conversationKey == "" || accountID == "" {
		return nil
	}
	var affErr error
	if s.aff != nil {
		affErr = s.aff.Bind(ctx, providerTrae, conversationKey, accountID, purgeBefore)
	}
	db, err := s.writer()
	if err != nil {
		if affErr != nil {
			return affErr
		}
		return err
	}
	now := time.Now().Unix()
	if _, err := db.ExecContext(ctx, `
INSERT INTO conversation_accounts(conversation_key, account_id, updated_at)
VALUES(?,?,?) ON CONFLICT(conversation_key) DO UPDATE SET
account_id=excluded.account_id, updated_at=excluded.updated_at`,
		conversationKey, accountID, now); err != nil {
		return err
	}
	if purgeBefore > 0 {
		_, _ = db.ExecContext(ctx, "DELETE FROM conversation_accounts WHERE updated_at < ?", purgeBefore)
	}
	return affErr
}

func (s *Store) UnbindConversationAccount(ctx context.Context, conversationKey string) error {
	if conversationKey == "" {
		return nil
	}
	var affErr error
	if s.aff != nil {
		affErr = s.aff.Unbind(ctx, providerTrae, conversationKey)
	}
	db, err := s.writer()
	if err != nil {
		if affErr != nil {
			return affErr
		}
		return err
	}
	_, err = db.ExecContext(ctx, "DELETE FROM conversation_accounts WHERE conversation_key = ?", conversationKey)
	if err != nil {
		return err
	}
	return affErr
}

// RecordConversationAccount 把账号记入对话“曾绑定账号”集合（按 conversation_key + account_id 去重），
// 供 Router 判断单个对话是否已绑定过太多不同账号。purgeBefore>0 时顺带清理过期行。
func (s *Store) RecordConversationAccount(ctx context.Context, conversationKey, accountID string, purgeBefore int64) error {
	if conversationKey == "" || accountID == "" {
		return nil
	}
	db, err := s.writer()
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	if _, err := db.ExecContext(ctx, `
INSERT INTO conversation_account_history(conversation_key, account_id, updated_at)
VALUES(?,?,?) ON CONFLICT(conversation_key, account_id) DO UPDATE SET
updated_at=excluded.updated_at`, conversationKey, accountID, now); err != nil {
		return err
	}
	if purgeBefore > 0 {
		_, _ = db.ExecContext(ctx, "DELETE FROM conversation_account_history WHERE updated_at < ?", purgeBefore)
	}
	return nil
}

// ConversationBoundAccounts 返回对话曾绑定过的不同账号数量。
func (s *Store) ConversationBoundAccounts(ctx context.Context, conversationKey string) int {
	if conversationKey == "" {
		return 0
	}
	db, err := s.reader()
	if err != nil {
		return 0
	}
	var n int
	_ = db.QueryRowContext(ctx,
		"SELECT COUNT(DISTINCT account_id) FROM conversation_account_history WHERE conversation_key = ?",
		conversationKey).Scan(&n)
	return n
}

// ConversationHasBoundAccount 判断账号是否已在对话的“曾绑定账号”集合中。
func (s *Store) ConversationHasBoundAccount(ctx context.Context, conversationKey, accountID string) bool {
	if conversationKey == "" || accountID == "" {
		return false
	}
	db, err := s.reader()
	if err != nil {
		return false
	}
	var one int
	return db.QueryRowContext(ctx,
		"SELECT 1 FROM conversation_account_history WHERE conversation_key = ? AND account_id = ? LIMIT 1",
		conversationKey, accountID).Scan(&one) == nil
}

// SetStatus 更新账号状态并记录一条事件日志。
func (s *Store) SetStatus(ctx context.Context, accountID, status, reason string, cooldownUntil int64) error {
	db, err := s.writer()
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	var until any
	if cooldownUntil > 0 {
		until = cooldownUntil
	}
	if _, err := db.ExecContext(ctx,
		"UPDATE accounts SET status = ?, status_reason = ?, cooldown_until = ?, updated_at = ? WHERE id = ?",
		status, truncate(reason, 500), until, now, accountID,
	); err != nil {
		return err
	}
	_, _ = db.ExecContext(ctx,
		"INSERT INTO account_events(account_id, event, detail, created_at) VALUES(?,?,?,?)",
		accountID, "status_"+status, truncate(reason, 500), now,
	)
	return nil
}

// MarkError 只记录最近一次错误，不改变账号状态。
func (s *Store) MarkError(ctx context.Context, accountID, message string) error {
	db, err := s.writer()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx,
		"UPDATE accounts SET last_error = ?, updated_at = ? WHERE id = ?",
		truncate(message, 1000), time.Now().Unix(), accountID,
	)
	return err
}

// SetModelRequests 开启/关闭账号对外提供模型请求。
func (s *Store) SetModelRequests(ctx context.Context, accountID string, enabled bool) error {
	db, err := s.writer()
	if err != nil {
		return err
	}
	v := 0
	if enabled {
		v = 1
	}
	_, err = db.ExecContext(ctx,
		"UPDATE accounts SET model_requests_enabled = ?, updated_at = ? WHERE id = ?",
		v, time.Now().Unix(), accountID,
	)
	return err
}

// SetPool 把账号移入/移出账号池；移入时追加到目标池末尾，移出时清掉池内排序位。
func (s *Store) SetPool(ctx context.Context, accountID, poolID string) error {
	db, err := s.writer()
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var current string
	err = tx.QueryRowContext(ctx, "SELECT COALESCE(pool_id, '') FROM accounts WHERE id = ?", accountID).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	switch {
	case current == poolID:
		_, err = tx.ExecContext(ctx, "UPDATE accounts SET updated_at = ? WHERE id = ?", now, accountID)
	case poolID == "":
		_, err = tx.ExecContext(ctx,
			"UPDATE accounts SET pool_id = '', pool_sort_order = 0, updated_at = ? WHERE id = ?",
			now, accountID,
		)
	default:
		next := 0
		_ = tx.QueryRowContext(ctx,
			"SELECT COALESCE(MAX(pool_sort_order), -1) + 1 FROM accounts WHERE COALESCE(pool_id, '') = ?",
			poolID,
		).Scan(&next)
		_, err = tx.ExecContext(ctx,
			"UPDATE accounts SET pool_id = ?, pool_sort_order = ?, updated_at = ? WHERE id = ?",
			poolID, next, now, accountID,
		)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateTokens 写入刷新后的令牌（已加密）。
func (s *Store) UpdateTokens(ctx context.Context, accountID string, tokens TokenBundle) error {
	if s.codec == nil {
		return errors.New("trae: secret box unavailable")
	}
	tokenEnc, err := s.codec.Encrypt(tokens.Token)
	if err != nil {
		return err
	}
	refreshEnc, err := s.codec.Encrypt(tokens.RefreshToken)
	if err != nil {
		return err
	}
	db, err := s.writer()
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	var tokenExp, refreshExp any
	if tokens.TokenExpiresAt > 0 {
		tokenExp = tokens.TokenExpiresAt
	}
	if tokens.RefreshExpiresAt > 0 {
		refreshExp = tokens.RefreshExpiresAt
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO account_secrets(account_id, token_enc, refresh_token_enc, token_expires_at, refresh_expires_at, updated_at)
VALUES(?,?,?,?,?,?) ON CONFLICT(account_id) DO UPDATE SET
 token_enc=excluded.token_enc, refresh_token_enc=excluded.refresh_token_enc,
 token_expires_at=excluded.token_expires_at, refresh_expires_at=excluded.refresh_expires_at,
 updated_at=excluded.updated_at`,
		accountID, tokenEnc, refreshEnc, tokenExp, refreshExp, now,
	); err != nil {
		return err
	}
	if s.cred != nil {
		if err := s.cred.Save(ctx, providerTrae, accountID, storage.CredentialAccessToken, tokens.Token, tokens.TokenExpiresAt); err != nil {
			return err
		}
		if err := s.cred.Save(ctx, providerTrae, accountID, storage.CredentialRefreshToken, tokens.RefreshToken, tokens.RefreshExpiresAt); err != nil {
			return err
		}
	}
	_, err = db.ExecContext(ctx,
		"UPDATE accounts SET last_refreshed_at = ?, updated_at = ? WHERE id = ?",
		now, now, accountID,
	)
	return err
}

// SetDevice 写入/覆盖账号设备指纹（含设备私钥）。
func (s *Store) SetDevice(ctx context.Context, accountID string, d DeviceProfile) error {
	db, err := s.writer()
	if err != nil {
		return err
	}
	if err := upsertDevice(ctx, db, accountID, d); err != nil {
		return err
	}
	if d.PrivateKeyPEM != "" && s.codec != nil {
		enc, err := s.codec.Encrypt(d.PrivateKeyPEM)
		if err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, `
INSERT INTO account_device_keys(account_id, private_key_enc, created_at) VALUES(?,?,?)
ON CONFLICT(account_id) DO UPDATE SET private_key_enc=excluded.private_key_enc, created_at=excluded.created_at`,
			accountID, enc, time.Now().Unix())
		if err != nil {
			return err
		}
		if s.cred != nil {
			return s.cred.Save(ctx, providerTrae, accountID, storage.CredentialDevicePrivateKey, d.PrivateKeyPEM, 0)
		}
	}
	return nil
}

func upsertDevice(ctx context.Context, db *sql.DB, accountID string, d DeviceProfile) error {
	now := time.Now().Unix()
	_, err := db.ExecContext(ctx, `
INSERT INTO account_devices(
 account_id, machine_id, device_id, brand, cpu, device_type, os_version,
 app_version, ide_version, ide_version_code, web_id, device_name, device_model,
 device_manufacturer, cpu_manufacturer, cpu_brand, cpu_model, cpu_family,
 cpu_stepping, cpu_speed, cpu_count, memory, os_name, os_release, os_kernel,
 platform, platform_code, device_class, screen_width, screen_height, language,
 public_key, updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(account_id) DO UPDATE SET
 machine_id=excluded.machine_id, device_id=excluded.device_id, brand=excluded.brand,
 cpu=excluded.cpu, device_type=excluded.device_type, os_version=excluded.os_version,
 app_version=excluded.app_version, ide_version=excluded.ide_version,
 ide_version_code=excluded.ide_version_code, web_id=excluded.web_id,
 device_name=excluded.device_name, device_model=excluded.device_model,
 device_manufacturer=excluded.device_manufacturer, cpu_manufacturer=excluded.cpu_manufacturer,
 cpu_brand=excluded.cpu_brand, cpu_model=excluded.cpu_model, cpu_family=excluded.cpu_family,
 cpu_stepping=excluded.cpu_stepping, cpu_speed=excluded.cpu_speed, cpu_count=excluded.cpu_count,
 memory=excluded.memory, os_name=excluded.os_name, os_release=excluded.os_release,
 os_kernel=excluded.os_kernel, platform=excluded.platform, platform_code=excluded.platform_code,
 device_class=excluded.device_class, screen_width=excluded.screen_width,
 screen_height=excluded.screen_height, language=excluded.language,
 public_key=excluded.public_key, updated_at=excluded.updated_at`,
		accountID, d.MachineID, d.DeviceID, d.Brand, d.CPU, d.DeviceType, d.OSVersion,
		d.AppVersion, d.IDEVersion, d.IDEVersionCode, d.WebID, d.DeviceName, d.DeviceModel,
		d.DeviceManufacturer, d.CPUManufacturer, d.CPUBrand, d.CPUModel, d.CPUFamily,
		d.CPUStepping, d.CPUSpeed, d.CPUCount, d.Memory, d.OSName, d.OSRelease, d.OSKernel,
		d.Platform, d.PlatformCode, d.DeviceClass, d.ScreenWidth, d.ScreenHeight, d.Language,
		d.PublicKey, now,
	)
	return err
}

// --- 在途请求计数（共享模式写 account_inflight 表） ---

func (s *Store) AddInflight(ctx context.Context, accountID string) (int64, error) {
	db, err := s.writer()
	if err != nil {
		return 0, err
	}
	now := time.Now().Unix()
	res, err := db.ExecContext(ctx,
		"INSERT INTO account_inflight(account_id, owner_pid, created_at, expires_at) VALUES(?,?,?,?)",
		accountID, os.Getpid(), now, now+inflightTTL,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) RemoveInflight(ctx context.Context, rowID int64) error {
	db, err := s.writer()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "DELETE FROM account_inflight WHERE id = ?", rowID)
	return err
}

func (s *Store) RemoveLatestInflight(ctx context.Context, accountID string) error {
	db, err := s.writer()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `DELETE FROM account_inflight WHERE id IN (
SELECT id FROM account_inflight WHERE account_id = ? AND owner_pid = ? ORDER BY id DESC LIMIT 1)`,
		accountID, os.Getpid())
	return err
}

func (s *Store) InflightCounts(ctx context.Context) (map[string]int, error) {
	db, err := s.reader()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx,
		"SELECT account_id, COUNT(*) FROM account_inflight WHERE expires_at > ? GROUP BY account_id",
		time.Now().Unix(),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// TouchLeases 给共享模式下本进程持有的在途请求续租。
func (s *Store) TouchLeases(ctx context.Context, rowIDs []int64) error {
	if len(rowIDs) == 0 {
		return nil
	}
	db, err := s.writer()
	if err != nil {
		return err
	}
	expires := time.Now().Unix() + inflightTTL
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(rowIDs)), ",")
	args := make([]any, 0, len(rowIDs)+1)
	args = append(args, expires)
	for _, id := range rowIDs {
		args = append(args, id)
	}
	_, err = db.ExecContext(ctx,
		"UPDATE account_inflight SET expires_at = ? WHERE id IN ("+placeholders+")", args...)
	return err
}

// RuntimeOwnerID 生成跨进程唯一的锁持有者标识。
func RuntimeOwnerID(prefix string) string {
	host, _ := os.Hostname()
	buf := make([]byte, 4)
	_, _ = rand.Read(buf)
	return host + ":" + strconv.Itoa(os.Getpid()) + ":" + prefix + hex.EncodeToString(buf)
}

func (s *Store) tryRuntimeLock(ctx context.Context, name, owner string, ttl float64) bool {
	if s == nil || s.db == nil {
		return false
	}
	now := float64(time.Now().UnixNano()) / 1e9
	expires := now + ttl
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
	if err != nil {
		return false
	}
	return acquired
}

// AcquireRuntimeLock 在 timeout 内反复尝试获取跨进程锁。
func (s *Store) AcquireRuntimeLock(ctx context.Context, name, owner string, ttl, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if s.tryRuntimeLock(ctx, name, owner, ttl.Seconds()) {
			return true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// ReleaseRuntimeLock 释放跨进程锁。
func (s *Store) ReleaseRuntimeLock(ctx context.Context, name, owner string) {
	if s == nil || s.db == nil {
		return
	}
	_, _ = s.db.Write().ExecContext(ctx, "DELETE FROM runtime_locks WHERE name = ? AND owner = ?", name, owner)
}

func truncate(s string, limit int) string {
	r := []rune(s)
	if limit <= 0 || len(r) <= limit {
		return s
	}
	return string(r[:limit])
}
