package account

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/storage"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

// ErrNoDB 表示底层数据库尚未就绪。
var ErrNoDB = errors.New("buddy: database unavailable")

// MaxNoteLength 是账号备注的长度上限（按字符计），超出部分截断。
const MaxNoteLength = 500

// Record 是 buddy_accounts 的一行，不含任何明文凭据。
type Record struct {
	ID                   string
	UID                  string
	Label                string
	Nickname             string
	Domain               string
	EnterpriseID         string
	AccountType          string
	DepartmentFullName   string
	IDSource             string
	AuthMethod           string
	PoolID               string
	Endpoint             string
	Status               string
	StatusReason         string
	CooldownUntil        int64
	ModelRequestsEnabled bool
	TokenExpiresAt       int64
	RefreshExpiresAt     int64
	IssuedAt             int64
	LastUsedAt           int64
	LastRefreshedAt      int64
	LastLoginAt          int64
	LastError            string
	Note                 string
	CreatedAt            int64
	UpdatedAt            int64
	SortOrder            int64
	PoolSortOrder        int64
	HasRefreshToken      bool
}

// Tokens 是解密后的令牌集合。
type Tokens struct {
	AccessToken      string
	RefreshToken     string
	AccessExpiresAt  int64
	RefreshExpiresAt int64
}

// LoginSession 是一次登录态建立过程的临时会话。
type LoginSession struct {
	State     string
	AuthURL   string
	Endpoint  string
	Status    string
	AccountID string
	Error     string
	// PoolID 是本次登录建态时选定的号池：登录请求经该池绑定的出口发出，登录成功后账号进该池。
	PoolID    string
	CreatedAt int64
	ExpiresAt int64
	UpdatedAt int64
}

// Event 是账号事件日志。
type Event struct {
	ID        int64
	AccountID string
	Event     string
	Detail    string
	CreatedAt int64
}

// Store 封装 buddy 账号池的 SQL 访问；令牌只以密文写入通用凭据表。
type Store struct {
	db     *store.DB
	cred   *storage.CredentialStore
	aff    *storage.AffinityStore
	cipher storage.Cipher

	// usedAt 记录各账号最近一次写入的 last_used_at，MarkUsed 据此跳过间隔内的重复写库。
	usedMu sync.Mutex
	usedAt map[string]int64
}

// NewStore 构造账号存储；cipher 为 nil 时凭据写入会返回错误。
func NewStore(db *store.DB, cipher storage.Cipher) *Store {
	return &Store{
		db: db, cred: storage.NewCredentialStore(db, cipher), aff: storage.NewAffinityStore(db), cipher: cipher,
	}
}

// Ready 返回底层数据库是否可用。
func (s *Store) Ready() bool {
	return s != nil && s.db != nil && s.db.Read() != nil && s.db.Write() != nil
}

const accountSelect = `
SELECT a.id, a.uid, a.label, a.nickname, a.domain, a.enterprise_id, a.account_type,
       a.department_full_name, a.id_source, a.auth_method, a.pool_id, a.endpoint,
       a.status, a.status_reason, a.cooldown_until, a.model_requests_enabled,
       a.token_expires_at, a.refresh_expires_at, a.issued_at, a.last_used_at,
       a.last_refreshed_at, a.last_login_at, a.last_error, a.created_at, a.updated_at, a.note,
       a.sort_order, a.pool_sort_order,
       CASE WHEN EXISTS (
           SELECT 1 FROM account_credentials c
           WHERE c.provider = 'buddy' AND c.account_id = a.id AND c.kind = 'refresh_token' AND c.secret_enc <> ''
       ) THEN 1 ELSE 0 END
FROM buddy_accounts a`

func scanRecord(row interface{ Scan(...any) error }) (Record, error) {
	var rec Record
	var enabled, hasRefresh int
	err := row.Scan(
		&rec.ID, &rec.UID, &rec.Label, &rec.Nickname, &rec.Domain, &rec.EnterpriseID,
		&rec.AccountType, &rec.DepartmentFullName, &rec.IDSource, &rec.AuthMethod,
		&rec.PoolID, &rec.Endpoint, &rec.Status, &rec.StatusReason, &rec.CooldownUntil,
		&enabled, &rec.TokenExpiresAt, &rec.RefreshExpiresAt, &rec.IssuedAt, &rec.LastUsedAt,
		&rec.LastRefreshedAt, &rec.LastLoginAt, &rec.LastError, &rec.CreatedAt, &rec.UpdatedAt, &rec.Note,
		&rec.SortOrder, &rec.PoolSortOrder,
		&hasRefresh,
	)
	if err != nil {
		return rec, err
	}
	rec.ModelRequestsEnabled = enabled != 0
	rec.HasRefreshToken = hasRefresh != 0
	return rec, nil
}

// List 返回全部账号，按自定义顺序排列，未排序时按创建时间正序。
func (s *Store) List(ctx context.Context) ([]Record, error) {
	if !s.Ready() {
		return nil, ErrNoDB
	}
	rows, err := s.db.Read().QueryContext(ctx, accountSelect+" ORDER BY a.sort_order ASC, a.created_at ASC")
	if err != nil {
		return nil, fmt.Errorf("buddy: list accounts: %w", err)
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		rec, err := scanRecord(rows)
		if err != nil {
			return nil, fmt.Errorf("buddy: scan account: %w", err)
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// Get 读取单个账号，不存在时返回 nil, nil。
func (s *Store) Get(ctx context.Context, accountID string) (*Record, error) {
	if !s.Ready() {
		return nil, ErrNoDB
	}
	rec, err := scanRecord(s.db.Read().QueryRowContext(ctx, accountSelect+" WHERE a.id = ?", accountID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("buddy: get account: %w", err)
	}
	return &rec, nil
}

// Upsert 写入或更新账号行（不含凭据）；created_at、last_used_at、last_refreshed_at、pool_id 与已有备注保持原值。
func (s *Store) Upsert(ctx context.Context, rec Record) error {
	if !s.Ready() {
		return ErrNoDB
	}
	now := time.Now().Unix()
	if rec.CreatedAt == 0 {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	if err := upsertAccount(ctx, s.db.Write(), rec); err != nil {
		return fmt.Errorf("buddy: upsert account: %w", err)
	}
	return nil
}

// execer 是单条写入与事务共用的执行接口。
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// upsertAccount 写入或更新账号行。备注只在本地修改：已有备注不被覆盖，
// 仅当账号还没有备注时才带入本次记录里的备注（导入的临时账号归位时沿用管理员填写的备注）。
func upsertAccount(ctx context.Context, db execer, rec Record) error {
	enabled := 0
	if rec.ModelRequestsEnabled {
		enabled = 1
	}
	_, err := db.ExecContext(ctx, `
INSERT INTO buddy_accounts(
  id, uid, label, nickname, domain, enterprise_id, account_type,
  department_full_name, id_source, auth_method, endpoint,
  status, status_reason, cooldown_until, model_requests_enabled,
  token_expires_at, refresh_expires_at, issued_at, last_used_at, last_refreshed_at, last_login_at,
  last_error, note, created_at, updated_at, sort_order
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,(SELECT COALESCE(MAX(sort_order), -1) + 1 FROM buddy_accounts))
ON CONFLICT(id) DO UPDATE SET
  uid=excluded.uid, label=excluded.label, nickname=excluded.nickname, domain=excluded.domain,
  enterprise_id=excluded.enterprise_id, account_type=excluded.account_type,
  department_full_name=excluded.department_full_name, id_source=excluded.id_source, auth_method=excluded.auth_method,
  endpoint=excluded.endpoint,
  status=excluded.status, status_reason=excluded.status_reason, cooldown_until=excluded.cooldown_until,
  model_requests_enabled=excluded.model_requests_enabled,
  token_expires_at=excluded.token_expires_at, refresh_expires_at=excluded.refresh_expires_at,
  issued_at=excluded.issued_at, last_login_at=excluded.last_login_at,
  last_error=excluded.last_error,
  note=CASE WHEN buddy_accounts.note = '' THEN excluded.note ELSE buddy_accounts.note END,
  updated_at=excluded.updated_at`,
		rec.ID, rec.UID, rec.Label, rec.Nickname, rec.Domain, rec.EnterpriseID, rec.AccountType,
		rec.DepartmentFullName, rec.IDSource, rec.AuthMethod, rec.Endpoint,
		rec.Status, truncate(rec.StatusReason, 500), rec.CooldownUntil, enabled,
		rec.TokenExpiresAt, rec.RefreshExpiresAt, rec.IssuedAt, rec.LastUsedAt, rec.LastRefreshedAt, rec.LastLoginAt,
		truncate(rec.LastError, 1000), truncate(strings.TrimSpace(rec.Note), MaxNoteLength), rec.CreatedAt, rec.UpdatedAt)
	return err
}

// SetNote 修改账号备注：去掉首尾空白，超过 MaxNoteLength 的部分截断。
// 备注与原值相同时不做任何写入；备注发生变化时记一条 note_updated 事件，详情为新备注。
func (s *Store) SetNote(ctx context.Context, accountID, note string) error {
	if !s.Ready() {
		return ErrNoDB
	}
	note = truncate(strings.TrimSpace(note), MaxNoteLength)
	res, err := s.db.Write().ExecContext(ctx,
		"UPDATE buddy_accounts SET note = ?, updated_at = ? WHERE id = ? AND note <> ?",
		note, time.Now().Unix(), accountID, note)
	if err != nil {
		return fmt.Errorf("buddy: set note: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// 没有行被更新：要么备注没有变化，要么账号不存在。
		rec, err := s.Get(ctx, accountID)
		if err != nil {
			return err
		}
		if rec == nil {
			return fmt.Errorf("buddy: account %q not found", accountID)
		}
		return nil
	}
	return s.LogEvent(ctx, accountID, "note_updated", note)
}

// markUsedInterval 是 last_used_at 的最小写入间隔（秒）。
const markUsedInterval = 60

// MarkUsed 记录账号最近一次使用时间，供账号页展示「最近使用」。
// 每次对话请求都可以调用：距上次写入不足 markUsedInterval 秒时直接返回，不访问数据库；
// 真正写入时只更新 last_used_at，不改动 updated_at。at 为零值时取当前时间。
func (s *Store) MarkUsed(ctx context.Context, accountID string, at time.Time) error {
	if !s.Ready() {
		return ErrNoDB
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return errors.New("buddy: account id is required")
	}
	if at.IsZero() {
		at = time.Now()
	}
	ts := at.Unix()
	s.usedMu.Lock()
	if last, ok := s.usedAt[accountID]; ok && ts-last < markUsedInterval {
		s.usedMu.Unlock()
		return nil
	}
	s.usedMu.Unlock()

	// 库里的值仍然较新时不写：多个进程各自调用时，每个账号每分钟至多落库一次。
	if _, err := s.db.Write().ExecContext(ctx,
		"UPDATE buddy_accounts SET last_used_at = ? WHERE id = ? AND last_used_at <= ?",
		ts, accountID, ts-markUsedInterval); err != nil {
		return fmt.Errorf("buddy: mark used: %w", err)
	}
	s.usedMu.Lock()
	if s.usedAt == nil {
		s.usedAt = map[string]int64{}
	}
	s.usedAt[accountID] = ts
	s.usedMu.Unlock()
	return nil
}

// SetPool 把账号移入或移出账号池；poolID 为空表示移出账号池。
func (s *Store) SetPool(ctx context.Context, accountID, poolID string) error {
	if !s.Ready() {
		return ErrNoDB
	}
	if _, err := s.db.Write().ExecContext(ctx,
		"UPDATE buddy_accounts SET pool_id = ?, updated_at = ? WHERE id = ?",
		strings.TrimSpace(poolID), time.Now().Unix(), accountID); err != nil {
		return fmt.Errorf("buddy: set pool: %w", err)
	}
	return nil
}

// SetOrder 按给定顺序重排全部账号，返回实际生效顺序。
func (s *Store) SetOrder(ctx context.Context, accountIDs []string) ([]string, error) {
	return s.setOrder(ctx, accountIDs, false, "")
}

// SetPoolOrder 只重排某个账号池内的顺序，不影响全局排序和其他池；poolID 为空表示未分组。
func (s *Store) SetPoolOrder(ctx context.Context, poolID string, accountIDs []string) ([]string, error) {
	return s.setOrder(ctx, accountIDs, true, poolID)
}

func (s *Store) setOrder(ctx context.Context, accountIDs []string, pool bool, poolID string) ([]string, error) {
	if !s.Ready() {
		return nil, ErrNoDB
	}
	tx, err := s.db.Write().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	query := "SELECT id FROM buddy_accounts ORDER BY sort_order ASC, created_at ASC"
	args := []any(nil)
	if pool {
		query = "SELECT id FROM buddy_accounts WHERE COALESCE(pool_id, '') = ? ORDER BY pool_sort_order ASC, sort_order ASC, created_at ASC"
		args = []any{poolID}
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var existing []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		existing = append(existing, id)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	ordered := orderAccountIDs(existing, accountIDs)
	column := "sort_order"
	if pool {
		column = "pool_sort_order"
	}
	for i, id := range ordered {
		if _, err := tx.ExecContext(ctx, "UPDATE buddy_accounts SET "+column+" = ? WHERE id = ?", i, id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ordered, nil
}

// orderAccountIDs 按请求顺序排已有账号，未提及的账号按原顺序接在后面。
func orderAccountIDs(existing, accountIDs []string) []string {
	known := map[string]bool{}
	for _, id := range existing {
		known[id] = true
	}
	wanted := map[string]bool{}
	for _, id := range accountIDs {
		wanted[id] = true
	}
	ordered := make([]string, 0, len(existing))
	seen := map[string]bool{}
	for _, id := range accountIDs {
		if known[id] && !seen[id] {
			ordered = append(ordered, id)
			seen[id] = true
		}
	}
	for _, id := range existing {
		if !wanted[id] {
			ordered = append(ordered, id)
		}
	}
	return ordered
}

// SetEnabled 停用或启用账号；重新启用后账号回到可用状态，登录态是否仍有效由随后的换票确认。
func (s *Store) SetEnabled(ctx context.Context, accountID string, disabled bool) error {
	if !s.Ready() {
		return ErrNoDB
	}
	status, event := StatusActive, "status_active"
	if disabled {
		status, event = StatusDisabled, "status_disabled"
	}
	res, err := s.db.Write().ExecContext(ctx,
		"UPDATE buddy_accounts SET status = ?, status_reason = '', cooldown_until = 0, updated_at = ? WHERE id = ?",
		status, time.Now().Unix(), accountID)
	if err != nil {
		return fmt.Errorf("buddy: set enabled: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("buddy: account %q not found", accountID)
	}
	return s.LogEvent(ctx, accountID, event, "")
}

// SetModelRequests 打开或关闭账号的模型请求；账号状态与令牌刷新不受影响。
func (s *Store) SetModelRequests(ctx context.Context, accountID string, enabled bool) error {
	if !s.Ready() {
		return ErrNoDB
	}
	flag, event := 1, "status_model_enabled"
	if !enabled {
		flag, event = 0, "status_model_disabled"
	}
	res, err := s.db.Write().ExecContext(ctx,
		"UPDATE buddy_accounts SET model_requests_enabled = ?, updated_at = ? WHERE id = ?",
		flag, time.Now().Unix(), accountID)
	if err != nil {
		return fmt.Errorf("buddy: set model requests: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("buddy: account %q not found", accountID)
	}
	return s.LogEvent(ctx, accountID, event, "")
}

// Adopt 把导入后的临时账号归位到上游返回的真实账号主键：
// 账号行与凭据在同一事务内迁移，临时行及其日志一并删除。
func (s *Store) Adopt(ctx context.Context, pendingID, accountID string, rec Record, tokens Tokens) error {
	if !s.Ready() {
		return ErrNoDB
	}
	if s.cipher == nil {
		return errors.New("buddy: secret box unavailable")
	}
	if accountID == "" || accountID == pendingID {
		return errors.New("buddy: account id is required")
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
	rec.ID = accountID
	if rec.CreatedAt == 0 {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := upsertAccount(ctx, tx, rec); err != nil {
			return err
		}
		if err := upsertCredential(ctx, tx, accountID, storage.CredentialAccessToken, accessEnc, tokens.AccessExpiresAt, now); err != nil {
			return err
		}
		if refreshEnc != "" {
			if err := upsertCredential(ctx, tx, accountID, storage.CredentialRefreshToken, refreshEnc, tokens.RefreshExpiresAt, now); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM account_credentials WHERE provider = ? AND account_id = ?", ProviderID, pendingID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM buddy_events WHERE account_id = ?", pendingID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM buddy_accounts WHERE id = ?", pendingID)
		return err
	})
	if err != nil {
		return fmt.Errorf("buddy: adopt pending account: %w", err)
	}
	return s.LogEvent(ctx, accountID, "import_ok", "")
}

// SaveTokens 加密写入访问令牌与刷新令牌；空串视为删除该条凭据。
func (s *Store) SaveTokens(ctx context.Context, accountID string, tokens Tokens) error {
	if !s.Ready() {
		return ErrNoDB
	}
	if s.cred == nil {
		return errors.New("buddy: credential store unavailable")
	}
	if err := s.cred.Save(ctx, ProviderID, accountID, storage.CredentialAccessToken, tokens.AccessToken, tokens.AccessExpiresAt); err != nil {
		return fmt.Errorf("buddy: save access token: %w", err)
	}
	if err := s.cred.Save(ctx, ProviderID, accountID, storage.CredentialRefreshToken, tokens.RefreshToken, tokens.RefreshExpiresAt); err != nil {
		return fmt.Errorf("buddy: save refresh token: %w", err)
	}
	return nil
}

// LoadTokens 读取并解密账号令牌。
func (s *Store) LoadTokens(ctx context.Context, accountID string) (Tokens, error) {
	var out Tokens
	if !s.Ready() {
		return out, ErrNoDB
	}
	creds, err := s.cred.LoadAll(ctx, ProviderID, accountID)
	if err != nil {
		return out, fmt.Errorf("buddy: load credentials: %w", err)
	}
	if v, ok := creds[storage.CredentialAccessToken]; ok {
		out.AccessToken, out.AccessExpiresAt = v.Secret, v.ExpiresAt
	}
	if v, ok := creds[storage.CredentialRefreshToken]; ok {
		out.RefreshToken, out.RefreshExpiresAt = v.Secret, v.ExpiresAt
	}
	return out, nil
}

// ClearTokens 删除账号的访问令牌与刷新令牌。
func (s *Store) ClearTokens(ctx context.Context, accountID string) error {
	if !s.Ready() {
		return ErrNoDB
	}
	if err := s.cred.Delete(ctx, ProviderID, accountID, storage.CredentialAccessToken); err != nil {
		return fmt.Errorf("buddy: delete access token: %w", err)
	}
	if err := s.cred.Delete(ctx, ProviderID, accountID, storage.CredentialRefreshToken); err != nil {
		return fmt.Errorf("buddy: delete refresh token: %w", err)
	}
	return nil
}

// Delete 删除账号行、事件、积分与资料快照、凭据。
func (s *Store) Delete(ctx context.Context, accountID string) error {
	if !s.Ready() {
		return ErrNoDB
	}
	// 资料表按需创建，旧库可能还没有；建不出来时跳过清理，不影响删除账号。
	profileReady := s.profileEnsureTable(ctx) == nil
	deviceReady := s.ensureDeviceTable(ctx) == nil
	err := s.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM buddy_accounts WHERE id = ?", accountID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM buddy_events WHERE account_id = ?", accountID)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM buddy_billing WHERE account_id = ?", accountID)
		if err != nil {
			return err
		}
		if profileReady {
			_, err = tx.ExecContext(ctx, "DELETE FROM buddy_account_profile WHERE account_id = ?", accountID)
		}
		if err == nil && deviceReady {
			_, err = tx.ExecContext(ctx, "DELETE FROM buddy_devices WHERE account_id = ?", accountID)
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("buddy: delete account: %w", err)
	}
	if err := s.cred.DeleteAccount(ctx, ProviderID, accountID); err != nil {
		return fmt.Errorf("buddy: delete credentials: %w", err)
	}
	return nil
}

// SetStatus 更新账号状态并记录一条事件日志。
func (s *Store) SetStatus(ctx context.Context, accountID, status, reason string, cooldownUntil int64) error {
	if !s.Ready() {
		return ErrNoDB
	}
	if _, err := s.db.Write().ExecContext(ctx,
		"UPDATE buddy_accounts SET status = ?, status_reason = ?, cooldown_until = ?, updated_at = ? WHERE id = ?",
		status, truncate(reason, 500), cooldownUntil, time.Now().Unix(), accountID); err != nil {
		return fmt.Errorf("buddy: set status: %w", err)
	}
	return s.LogEvent(ctx, accountID, "status_"+status, reason)
}

// MarkError 只记录最近一次错误，不改变账号状态。
func (s *Store) MarkError(ctx context.Context, accountID, message string) error {
	if !s.Ready() {
		return ErrNoDB
	}
	_, err := s.db.Write().ExecContext(ctx,
		"UPDATE buddy_accounts SET last_error = ?, updated_at = ? WHERE id = ?",
		truncate(message, 1000), time.Now().Unix(), accountID)
	if err != nil {
		return fmt.Errorf("buddy: mark error: %w", err)
	}
	return nil
}

// LogEvent 写入一条账号事件。
func (s *Store) LogEvent(ctx context.Context, accountID, event, detail string) error {
	if !s.Ready() {
		return ErrNoDB
	}
	_, err := s.db.Write().ExecContext(ctx,
		"INSERT INTO buddy_events(account_id, event, detail, created_at) VALUES(?,?,?,?)",
		accountID, event, truncate(detail, 500), time.Now().Unix())
	if err != nil {
		return fmt.Errorf("buddy: log event: %w", err)
	}
	return nil
}

// ActivityEvents 返回跨账号最近的活动日志（签到/旅行/任务/连登/礼包/抽奖/活跃上报等）。
func (s *Store) ActivityEvents(ctx context.Context, limit int) ([]Event, error) {
	if !s.Ready() {
		return nil, ErrNoDB
	}
	if limit <= 0 || limit > 300 {
		limit = 100
	}
	rows, err := s.db.Read().QueryContext(ctx,
		`SELECT id, account_id, event, detail, created_at FROM buddy_events
		 WHERE event LIKE 'travel_%' OR event LIKE 'task_%' OR event LIKE 'streak_%'
		    OR event LIKE 'makeup_%' OR event LIKE 'buddy_%' OR event LIKE 'gift_%'
		    OR event LIKE 'compensation_%' OR event LIKE 'lottery_%' OR event LIKE 'redeem_%'
		    OR event LIKE 'activity_report_%' OR event LIKE 'checkin_%' OR event LIKE 'reward_%'
		 ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("buddy: list activity events: %w", err)
	}
	defer rows.Close()
	out := make([]Event, 0, limit)
	for rows.Next() {
		var ev Event
		if err := rows.Scan(&ev.ID, &ev.AccountID, &ev.Event, &ev.Detail, &ev.CreatedAt); err != nil {
			return nil, fmt.Errorf("buddy: scan activity event: %w", err)
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// Events 返回账号最近的事件日志。
func (s *Store) Events(ctx context.Context, accountID string, limit int) ([]Event, error) {
	if !s.Ready() {
		return nil, ErrNoDB
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.Read().QueryContext(ctx,
		"SELECT id, account_id, event, detail, created_at FROM buddy_events WHERE account_id = ? ORDER BY id DESC LIMIT ?",
		accountID, limit)
	if err != nil {
		return nil, fmt.Errorf("buddy: list events: %w", err)
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var ev Event
		if err := rows.Scan(&ev.ID, &ev.AccountID, &ev.Event, &ev.Detail, &ev.CreatedAt); err != nil {
			return nil, fmt.Errorf("buddy: scan event: %w", err)
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// maxEventPage 是单页账号日志的上限。
const maxEventPage = 500

// EventCategories 是账号日志弹窗使用的分类集合（与前端 LOG_CATEGORIES 对齐）。
var EventCategories = []string{"checkin", "token", "credit", "maintenance", "status", "account", "other"}

// PageEvent 把内部事件名映射为前端账号日志弹窗使用的事件名与分类。
func PageEvent(event string) (string, string) {
	switch {
	case event == "import_ok":
		return "account_imported", "account"
	case strings.HasPrefix(event, "status_"):
		return event, "status"
	case strings.HasPrefix(event, "token_"):
		return event, "token"
	case strings.HasPrefix(event, "login_check_"):
		return event, "maintenance"
	case strings.HasPrefix(event, "credit_"):
		return event, "credit"
	case strings.HasPrefix(event, "checkin_"), strings.HasPrefix(event, "reward_"),
		strings.HasPrefix(event, "travel_"), strings.HasPrefix(event, "task_"), strings.HasPrefix(event, "streak_"),
		strings.HasPrefix(event, "makeup_"), strings.HasPrefix(event, "buddy_"),
		strings.HasPrefix(event, "gift_"), strings.HasPrefix(event, "compensation_"),
		strings.HasPrefix(event, "lottery_"), strings.HasPrefix(event, "redeem_"):
		// 奖励、定时活动与签到同属活动，归入签到分类。
		return event, "checkin"
	case event == "login_ok" || event == "logout_ok" || event == "credential_export" || event == "import_pending" ||
		event == "note_updated":
		return event, "account"
	}
	return event, "other"
}

// EventPage 是账号日志的一页；分类计数覆盖该账号的全部日志，不随翻页变化。
type EventPage struct {
	Events  []Event
	Counts  map[string]int
	HasMore bool
}

// EventPage 返回账号日志（倒序），支持按分类筛选与按 before 游标向前翻页。
func (s *Store) EventPage(ctx context.Context, accountID, category string, limit int, before int64) (EventPage, error) {
	page := EventPage{Events: []Event{}, Counts: map[string]int{}}
	for _, name := range EventCategories {
		page.Counts[name] = 0
	}
	if !s.Ready() {
		return page, ErrNoDB
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > maxEventPage {
		limit = maxEventPage
	}
	rows, err := s.db.Read().QueryContext(ctx,
		"SELECT id, account_id, event, detail, created_at FROM buddy_events WHERE account_id = ? ORDER BY id DESC",
		accountID)
	if err != nil {
		return page, fmt.Errorf("buddy: list events: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var ev Event
		if err := rows.Scan(&ev.ID, &ev.AccountID, &ev.Event, &ev.Detail, &ev.CreatedAt); err != nil {
			return page, fmt.Errorf("buddy: scan event: %w", err)
		}
		name, cat := PageEvent(ev.Event)
		page.Counts[cat]++
		if before > 0 && ev.ID >= before {
			continue
		}
		if category != "" && category != "all" && cat != category {
			continue
		}
		if len(page.Events) < limit+1 {
			ev.Event = name
			page.Events = append(page.Events, ev)
		}
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if page.HasMore = len(page.Events) > limit; page.HasMore {
		page.Events = page.Events[:limit]
	}
	return page, nil
}

// CreateSession 写入或覆盖登录态临时会话。
func (s *Store) CreateSession(ctx context.Context, sess LoginSession) error {
	if !s.Ready() {
		return ErrNoDB
	}
	now := time.Now().Unix()
	if sess.Status == "" {
		sess.Status = SessionPending
	}
	if sess.CreatedAt == 0 {
		sess.CreatedAt = now
	}
	sess.UpdatedAt = now
	_, err := s.db.Write().ExecContext(ctx, `
INSERT INTO buddy_login_sessions(state, auth_url, endpoint, status, account_id, error, pool_id, created_at, expires_at, updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(state) DO UPDATE SET
  auth_url=excluded.auth_url, endpoint=excluded.endpoint, status=excluded.status,
  account_id=excluded.account_id, error=excluded.error, pool_id=excluded.pool_id,
  expires_at=excluded.expires_at, updated_at=excluded.updated_at`,
		sess.State, sess.AuthURL, sess.Endpoint, sess.Status, sess.AccountID, truncate(sess.Error, 500),
		strings.TrimSpace(sess.PoolID), sess.CreatedAt, sess.ExpiresAt, sess.UpdatedAt)
	if err != nil {
		return fmt.Errorf("buddy: create login session: %w", err)
	}
	return nil
}

// Session 读取登录态临时会话，不存在时返回 nil, nil。
func (s *Store) Session(ctx context.Context, state string) (*LoginSession, error) {
	if !s.Ready() {
		return nil, ErrNoDB
	}
	var sess LoginSession
	err := s.db.Read().QueryRowContext(ctx, `
SELECT state, auth_url, endpoint, status, account_id, error, pool_id, created_at, expires_at, updated_at
FROM buddy_login_sessions WHERE state = ?`, state).Scan(
		&sess.State, &sess.AuthURL, &sess.Endpoint, &sess.Status, &sess.AccountID, &sess.Error, &sess.PoolID,
		&sess.CreatedAt, &sess.ExpiresAt, &sess.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("buddy: read login session: %w", err)
	}
	return &sess, nil
}

// UpdateSession 更新登录态临时会话的终态。
func (s *Store) UpdateSession(ctx context.Context, state, status, accountID, errMsg string) error {
	if !s.Ready() {
		return ErrNoDB
	}
	_, err := s.db.Write().ExecContext(ctx,
		"UPDATE buddy_login_sessions SET status = ?, account_id = ?, error = ?, updated_at = ? WHERE state = ?",
		status, accountID, truncate(errMsg, 500), time.Now().Unix(), state)
	if err != nil {
		return fmt.Errorf("buddy: update login session: %w", err)
	}
	return nil
}

// ExpireSessions 把已超时的待完成会话标记为过期。
func (s *Store) ExpireSessions(ctx context.Context, now int64) error {
	if !s.Ready() {
		return ErrNoDB
	}
	_, err := s.db.Write().ExecContext(ctx,
		"UPDATE buddy_login_sessions SET status = ?, error = ?, updated_at = ? WHERE status = ? AND expires_at > 0 AND expires_at <= ?",
		SessionExpired, "login session expired", now, SessionPending, now)
	if err != nil {
		return fmt.Errorf("buddy: expire login sessions: %w", err)
	}
	return nil
}

func truncate(s string, limit int) string {
	r := []rune(s)
	if limit <= 0 || len(r) <= limit {
		return s
	}
	return string(r[:limit])
}
