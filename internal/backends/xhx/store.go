package xhx

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/storage"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

// Account 是 xhx 账号池中的单个账号。
type Account struct {
	AccountID       string
	Nickname        string
	AccessToken     string
	RefreshToken    string
	ExpiresAt       int64
	OfficeIdentity  string
	OfficeOrgName   string
	OfficeOrgRole   string
	ImportedAt      string
	RegisterAt      string
	DeviceBound     string
	DeviceCheckedAt string
	DeviceBoundAt   string
	DeviceID        string
	ClientDeviceID  string
	DeviceNeedsBind bool
	DeviceSessionID string
	SessionCapped   bool
	Disabled        bool
	ModelDisabled   bool
	LoginMethod     string
	Phone           string
	NationCode      string
	Password        string
	ReloginAt       string
	CreatedAt       int64
	UpdatedAt       int64
	PoolID          string
	SortOrder       int64
	PoolSortOrder   int64
	Note            string
	// RuntimeUUID 是 user_info 返回的账号 uuid，用于运行时心跳 X-Raccoon-Runtime-Id；
	// 存在通用凭据表 runtime_uuid 中，不改变旧表结构。
	RuntimeUUID string
}

func (a *Account) IsIAM() bool {
	return tokenIsIAM(a.AccessToken)
}

func (a *Account) CanRefresh() bool {
	return a.RefreshToken != "" && !a.IsIAM() && !a.SessionCapped
}

func (a *Account) CanRelogin() bool {
	// 导入账号若带有保存的密码，同样支持密码重登续期。
	return (a.LoginMethod == "password" || a.LoginMethod == "import") && a.Phone != "" && a.Password != "" && !a.SessionCapped
}

func (a *Account) PhoneMasked() string {
	if len(a.Phone) < 7 {
		return a.Phone
	}
	return a.Phone[:3] + "****" + a.Phone[len(a.Phone)-4:]
}

// tokenIsIAM 判断 JWT 是否为 IAM 票（iss 以 /iam 结尾）。
func tokenIsIAM(token string) bool {
	payload := jwtPayload(token)
	iss, _ := payload["iss"].(string)
	return strings.HasSuffix(iss, "/iam")
}

func jwtPayload(token string) map[string]any {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 {
		return nil
	}
	raw, err := base64URLDecode(parts[1])
	if err != nil {
		return nil
	}
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

func base64URLDecode(segment string) ([]byte, error) {
	segment = strings.TrimRight(segment, "=")
	return base64RawURLDecode(segment)
}

// base64RawURLDecode 在 store 内部使用，避免额外依赖。
func base64RawURLDecode(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(s)
}

func expiresAtMillis(token string) int64 {
	payload := jwtPayload(token)
	if payload == nil {
		return 0
	}
	switch exp := payload["exp"].(type) {
	case float64:
		if exp > 0 {
			return int64(exp) * 1000
		}
	case int64:
		if exp > 0 {
			return exp * 1000
		}
	}
	return 0
}

// DeviceProfile 是每账号稳定的虚拟设备档案。
type DeviceProfile struct {
	ClientDeviceID string         `json:"client_device_id"`
	DeviceName     string         `json:"device_name"`
	OsVersion      string         `json:"os_version"`
	Machine        map[string]any `json:"machine"`
	CreatedAt      string         `json:"created_at"`
}

// accountStore 封装 xhx 账号、设备、积分快照与目录缓存的持久化。
type accountStore struct {
	db   *store.DB
	box  *security.SecretBox
	cred *storage.CredentialStore
	aff  *storage.AffinityStore
	cat  *storage.CatalogStore
}

func newAccountStore(db *store.DB, box *security.SecretBox) *accountStore {
	var cipher storage.Cipher
	if box != nil {
		cipher = box
	}
	return &accountStore{
		db:   db,
		box:  box,
		cred: storage.NewCredentialStore(db, cipher),
		aff:  storage.NewAffinityStore(db),
		cat:  storage.NewCatalogStore(db),
	}
}

func (s *accountStore) seal(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	if s.box == nil {
		return "", errors.New("master key is not configured")
	}
	return s.box.Encrypt(value)
}

func (s *accountStore) open(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	if s.box == nil {
		return "", errors.New("master key is not configured")
	}
	return s.box.Decrypt(value)
}

func (s *accountStore) ready() bool {
	return s != nil && s.db != nil && s.db.Write() != nil && s.db.Read() != nil
}

func (s *accountStore) listAccounts(ctx context.Context) ([]Account, error) {
	if !s.ready() {
		return nil, nil
	}
	rows, err := s.db.Read().QueryContext(ctx, `SELECT uid,nickname,access_token_enc,refresh_token_enc,expires_at,
		office_identity,office_org_name,office_org_role,imported_at,register_at,device_bound,device_checked_at,
		device_bound_at,device_id,client_device_id,device_needs_bind,device_session_id,session_capped,disabled,model_disabled,
		login_method,phone,nation_code,password_enc,relogin_at,pool_id,created_at,updated_at,sort_order,pool_sort_order,note FROM xhx_accounts ORDER BY sort_order ASC, created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Account, 0)
	for rows.Next() {
		var a Account
		var accessEnc, refreshEnc, passwordEnc string
		var needsBind, capped, disabled, modelDisabled int
		if err := rows.Scan(&a.AccountID, &a.Nickname, &accessEnc, &refreshEnc, &a.ExpiresAt,
			&a.OfficeIdentity, &a.OfficeOrgName, &a.OfficeOrgRole, &a.ImportedAt, &a.RegisterAt,
			&a.DeviceBound, &a.DeviceCheckedAt, &a.DeviceBoundAt, &a.DeviceID, &a.ClientDeviceID,
			&needsBind, &a.DeviceSessionID, &capped, &disabled, &modelDisabled, &a.LoginMethod, &a.Phone,
			&a.NationCode, &passwordEnc, &a.ReloginAt, &a.PoolID, &a.CreatedAt, &a.UpdatedAt,
			&a.SortOrder, &a.PoolSortOrder, &a.Note); err != nil {
			return nil, err
		}
		a.DeviceNeedsBind = needsBind != 0
		a.SessionCapped = capped != 0
		a.Disabled = disabled != 0
		a.ModelDisabled = modelDisabled != 0
		if a.AccessToken, err = s.open(accessEnc); err != nil {
			return nil, fmt.Errorf("decrypt access token for %s: %w", a.AccountID, err)
		}
		if a.RefreshToken, err = s.open(refreshEnc); err != nil {
			return nil, fmt.Errorf("decrypt refresh token for %s: %w", a.AccountID, err)
		}
		if a.Password, err = s.open(passwordEnc); err != nil {
			return nil, fmt.Errorf("decrypt password for %s: %w", a.AccountID, err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		s.overlayCredentials(ctx, &out[i])
	}
	return out, nil
}

func (s *accountStore) getAccount(ctx context.Context, accountID string) (*Account, error) {
	if !s.ready() {
		return nil, nil
	}
	row := s.db.Read().QueryRowContext(ctx, `SELECT uid,nickname,access_token_enc,refresh_token_enc,expires_at,
		office_identity,office_org_name,office_org_role,imported_at,register_at,device_bound,device_checked_at,
		device_bound_at,device_id,client_device_id,device_needs_bind,device_session_id,session_capped,disabled,model_disabled,
		login_method,phone,nation_code,password_enc,relogin_at,pool_id,created_at,updated_at,sort_order,pool_sort_order,note FROM xhx_accounts WHERE uid = ?`, accountID)
	var a Account
	var accessEnc, refreshEnc, passwordEnc string
	var needsBind, capped, disabled, modelDisabled int
	if err := row.Scan(&a.AccountID, &a.Nickname, &accessEnc, &refreshEnc, &a.ExpiresAt,
		&a.OfficeIdentity, &a.OfficeOrgName, &a.OfficeOrgRole, &a.ImportedAt, &a.RegisterAt,
		&a.DeviceBound, &a.DeviceCheckedAt, &a.DeviceBoundAt, &a.DeviceID, &a.ClientDeviceID,
		&needsBind, &a.DeviceSessionID, &capped, &disabled, &modelDisabled, &a.LoginMethod, &a.Phone,
		&a.NationCode, &passwordEnc, &a.ReloginAt, &a.PoolID, &a.CreatedAt, &a.UpdatedAt,
		&a.SortOrder, &a.PoolSortOrder, &a.Note); err != nil {
		return nil, nil
	}
	a.DeviceNeedsBind = needsBind != 0
	a.SessionCapped = capped != 0
	a.Disabled = disabled != 0
	a.ModelDisabled = modelDisabled != 0
	var err error
	if a.AccessToken, err = s.open(accessEnc); err != nil {
		return nil, err
	}
	if a.RefreshToken, err = s.open(refreshEnc); err != nil {
		return nil, err
	}
	if a.Password, err = s.open(passwordEnc); err != nil {
		return nil, err
	}
	s.overlayCredentials(ctx, &a)
	return &a, nil
}

// SetOrder 按给定顺序重排全部账号，返回实际生效顺序。
func (s *accountStore) SetOrder(ctx context.Context, accountIDs []string) ([]string, error) {
	if !s.ready() {
		return nil, errors.New("database unavailable")
	}
	db := s.db.Write()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, "SELECT uid FROM xhx_accounts ORDER BY sort_order ASC, created_at ASC")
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
	ordered := orderAccountIDs(existing, accountIDs)
	for i, id := range ordered {
		if _, err := tx.ExecContext(ctx, "UPDATE xhx_accounts SET sort_order = ? WHERE uid = ?", i, id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ordered, nil
}

// SetPoolOrder 只重排某个账号池内的顺序，不影响全局排序和其他池；poolID 为空表示未分组。
func (s *accountStore) SetPoolOrder(ctx context.Context, poolID string, accountIDs []string) ([]string, error) {
	if !s.ready() {
		return nil, errors.New("database unavailable")
	}
	db := s.db.Write()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx,
		"SELECT uid FROM xhx_accounts WHERE COALESCE(pool_id, '') = ? ORDER BY pool_sort_order ASC, sort_order ASC, created_at ASC",
		poolID)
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
	ordered := orderAccountIDs(existing, accountIDs)
	for i, id := range ordered {
		if _, err := tx.ExecContext(ctx, "UPDATE xhx_accounts SET pool_sort_order = ? WHERE uid = ?", i, id); err != nil {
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

// overlayCredentials 用通用凭据表覆盖旧列解出的值；新表无数据时保留旧列结果。
func (s *accountStore) overlayCredentials(ctx context.Context, a *Account) {
	if a == nil || s.cred == nil {
		return
	}
	creds, err := s.cred.LoadAll(ctx, "xhx", a.AccountID)
	if err != nil {
		return
	}
	if v, ok := creds[storage.CredentialAccessToken]; ok && v.Secret != "" {
		a.AccessToken = v.Secret
		if v.ExpiresAt > 0 {
			a.ExpiresAt = v.ExpiresAt
		}
	}
	if v, ok := creds[storage.CredentialRefreshToken]; ok && v.Secret != "" {
		a.RefreshToken = v.Secret
	}
	if v, ok := creds[storage.CredentialPassword]; ok && v.Secret != "" {
		a.Password = v.Secret
	}
	if v, ok := creds[credentialRuntimeUUID]; ok && v.Secret != "" {
		a.RuntimeUUID = v.Secret
	}
}

// saveCredentials 将凭据双写到通用凭据表；空值由 CredentialStore 转为删除。
func (s *accountStore) saveCredentials(ctx context.Context, a *Account) error {
	if a == nil || s.cred == nil {
		return nil
	}
	if err := s.cred.Save(ctx, "xhx", a.AccountID, storage.CredentialAccessToken, a.AccessToken, a.ExpiresAt); err != nil {
		return err
	}
	if err := s.cred.Save(ctx, "xhx", a.AccountID, storage.CredentialRefreshToken, a.RefreshToken, 0); err != nil {
		return err
	}
	if err := s.cred.Save(ctx, "xhx", a.AccountID, storage.CredentialPassword, a.Password, 0); err != nil {
		return err
	}
	if err := s.cred.Save(ctx, "xhx", a.AccountID, credentialRuntimeUUID, a.RuntimeUUID, 0); err != nil {
		return err
	}
	return nil
}

func (s *accountStore) saveAccount(ctx context.Context, a *Account) error {
	if !s.ready() {
		return errors.New("xhx store unavailable")
	}
	if a == nil || strings.TrimSpace(a.AccountID) == "" {
		return errors.New("account uid is required")
	}
	now := time.Now().Unix()
	if a.CreatedAt == 0 {
		a.CreatedAt = now
	}
	a.UpdatedAt = now
	accessEnc, err := s.seal(a.AccessToken)
	if err != nil {
		return err
	}
	refreshEnc, err := s.seal(a.RefreshToken)
	if err != nil {
		return err
	}
	passwordEnc, err := s.seal(a.Password)
	if err != nil {
		return err
	}
	_, err = s.db.Write().ExecContext(ctx, `INSERT INTO xhx_accounts(uid,nickname,access_token_enc,refresh_token_enc,expires_at,
		office_identity,office_org_name,office_org_role,imported_at,register_at,device_bound,device_checked_at,
		device_bound_at,device_id,client_device_id,device_needs_bind,device_session_id,session_capped,disabled,model_disabled,
		login_method,phone,nation_code,password_enc,relogin_at,pool_id,created_at,updated_at,sort_order)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,(SELECT COALESCE(MAX(sort_order), -1) + 1 FROM xhx_accounts))
		ON CONFLICT(uid) DO UPDATE SET nickname=excluded.nickname, access_token_enc=excluded.access_token_enc,
		refresh_token_enc=excluded.refresh_token_enc, expires_at=excluded.expires_at, office_identity=excluded.office_identity,
		office_org_name=excluded.office_org_name, office_org_role=excluded.office_org_role, imported_at=excluded.imported_at,
		register_at=excluded.register_at, device_bound=excluded.device_bound, device_checked_at=excluded.device_checked_at,
		device_bound_at=excluded.device_bound_at, device_id=excluded.device_id, client_device_id=excluded.client_device_id,
		device_needs_bind=excluded.device_needs_bind, device_session_id=excluded.device_session_id, session_capped=excluded.session_capped,
		disabled=excluded.disabled, model_disabled=excluded.model_disabled, login_method=excluded.login_method, phone=excluded.phone, nation_code=excluded.nation_code,
		password_enc=excluded.password_enc, relogin_at=excluded.relogin_at, pool_id=excluded.pool_id, updated_at=excluded.updated_at`,
		a.AccountID, a.Nickname, accessEnc, refreshEnc, a.ExpiresAt, a.OfficeIdentity, a.OfficeOrgName, a.OfficeOrgRole,
		a.ImportedAt, a.RegisterAt, a.DeviceBound, a.DeviceCheckedAt, a.DeviceBoundAt, a.DeviceID, a.ClientDeviceID,
		boolInt(a.DeviceNeedsBind), a.DeviceSessionID, boolInt(a.SessionCapped), boolInt(a.Disabled), boolInt(a.ModelDisabled),
		a.LoginMethod, a.Phone, a.NationCode, passwordEnc, a.ReloginAt, a.PoolID, a.CreatedAt, a.UpdatedAt)
	if err != nil {
		return err
	}
	return s.saveCredentials(ctx, a)
}

func (s *accountStore) deleteAccount(ctx context.Context, accountID string) error {
	if !s.ready() {
		return errors.New("xhx store unavailable")
	}
	if _, err := s.db.Write().ExecContext(ctx, "DELETE FROM xhx_accounts WHERE uid = ?", accountID); err != nil {
		return err
	}
	_, _ = s.db.Write().ExecContext(ctx, "DELETE FROM xhx_devices WHERE uid = ?", accountID)
	_, _ = s.db.Write().ExecContext(ctx, "DELETE FROM xhx_points WHERE uid = ?", accountID)
	if s.cred != nil {
		_ = s.cred.DeleteAccount(ctx, "xhx", accountID)
	}
	return nil
}

func (s *accountStore) setDisabled(ctx context.Context, accountID string, disabled bool) error {
	if !s.ready() {
		return errors.New("xhx store unavailable")
	}
	_, err := s.db.Write().ExecContext(ctx, "UPDATE xhx_accounts SET disabled = ?, updated_at = ? WHERE uid = ?", boolInt(disabled), time.Now().Unix(), accountID)
	return err
}

func (s *accountStore) setModelDisabled(ctx context.Context, accountID string, disabled bool) error {
	if !s.ready() {
		return errors.New("xhx store unavailable")
	}
	_, err := s.db.Write().ExecContext(ctx, "UPDATE xhx_accounts SET model_disabled = ?, updated_at = ? WHERE uid = ?", boolInt(disabled), time.Now().Unix(), accountID)
	return err
}

// setNote 保存账号本地备注（最多 200 字符）。
func (s *accountStore) setNote(ctx context.Context, accountID, note string) error {
	if !s.ready() {
		return errors.New("xhx store unavailable")
	}
	note = truncateString(strings.TrimSpace(note), 200)
	_, err := s.db.Write().ExecContext(ctx, "UPDATE xhx_accounts SET note = ?, updated_at = ? WHERE uid = ?", note, time.Now().Unix(), accountID)
	return err
}

// conversationCredits 返回指定对话在该账号上已消耗的积分合计（取 usage_events 的 credits）。
func (s *accountStore) conversationCredits(ctx context.Context, conversationKey, accountID string) float64 {
	if s == nil || !s.ready() || strings.TrimSpace(conversationKey) == "" || strings.TrimSpace(accountID) == "" {
		return 0
	}
	var total float64
	_ = s.db.Read().QueryRowContext(ctx,
		"SELECT COALESCE(SUM(credits), 0) FROM usage_events WHERE COALESCE(NULLIF(provider,''),'trae') = 'xhx' AND conversation_key = ? AND account_id = ?",
		conversationKey, accountID).Scan(&total)
	return total
}

func (s *accountStore) conversationAffinity(ctx context.Context, key string) (string, int64, bool) {
	if !s.ready() || key == "" {
		return "", 0, false
	}
	if s.aff != nil {
		if accountID, updated, ok := s.aff.Get(ctx, "xhx", strings.TrimPrefix(key, "xhx:")); ok {
			return accountID, updated, true
		}
	}
	var accountID string
	var updated int64
	if err := s.db.Read().QueryRowContext(ctx, "SELECT uid, updated_at FROM xhx_conversation_accounts WHERE conversation_key = ?", key).Scan(&accountID, &updated); err != nil {
		return "", 0, false
	}
	return accountID, updated, true
}

func (s *accountStore) bindConversation(ctx context.Context, key, accountID string, purgeBefore int64) error {
	if !s.ready() || key == "" || accountID == "" {
		return nil
	}
	now := time.Now().Unix()
	if s.aff != nil {
		if err := s.aff.Bind(ctx, "xhx", strings.TrimPrefix(key, "xhx:"), accountID, purgeBefore); err != nil {
			return err
		}
	}
	if _, err := s.db.Write().ExecContext(ctx, `INSERT INTO xhx_conversation_accounts(conversation_key, uid, updated_at)
		VALUES(?,?,?) ON CONFLICT(conversation_key) DO UPDATE SET uid=excluded.uid, updated_at=excluded.updated_at`,
		key, accountID, now); err != nil {
		return err
	}
	if purgeBefore > 0 {
		_, _ = s.db.Write().ExecContext(ctx, "DELETE FROM xhx_conversation_accounts WHERE updated_at < ?", purgeBefore)
	}
	return nil
}

func (s *accountStore) unbindConversation(ctx context.Context, key string) error {
	if !s.ready() || key == "" {
		return nil
	}
	var firstErr error
	if s.aff != nil {
		if err := s.aff.Unbind(ctx, "xhx", strings.TrimPrefix(key, "xhx:")); err != nil {
			firstErr = err
		}
	}
	if _, err := s.db.Write().ExecContext(ctx, "DELETE FROM xhx_conversation_accounts WHERE conversation_key = ?", key); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func (s *accountStore) conversationAffinityCount(ctx context.Context, prefix string, since int64) int {
	if !s.ready() {
		return 0
	}
	if s.aff != nil && (prefix == "" || prefix == "xhx" || prefix == "xhx:") {
		if count := s.aff.Count(ctx, "xhx", since); count > 0 {
			return count
		}
	}
	var count int
	if err := s.db.Read().QueryRowContext(ctx,
		"SELECT COUNT(*) FROM xhx_conversation_accounts WHERE conversation_key LIKE ? AND updated_at >= ?",
		prefix+"%", since).Scan(&count); err != nil {
		return 0
	}
	return count
}

func (s *accountStore) loadDevice(ctx context.Context, accountID string) (*DeviceProfile, error) {
	if !s.ready() {
		return nil, nil
	}
	row := s.db.Read().QueryRowContext(ctx, "SELECT client_device_id, device_name, os_version, machine_json, created_at FROM xhx_devices WHERE uid = ?", accountID)
	var p DeviceProfile
	var machineJSON string
	var created int64
	if err := row.Scan(&p.ClientDeviceID, &p.DeviceName, &p.OsVersion, &machineJSON, &created); err != nil {
		return nil, nil
	}
	_ = json.Unmarshal([]byte(machineJSON), &p.Machine)
	if created > 0 {
		p.CreatedAt = time.Unix(created, 0).Format(time.RFC3339)
	}
	return &p, nil
}

func (s *accountStore) ensureDevice(ctx context.Context, accountID string) (*DeviceProfile, error) {
	if p, _ := s.loadDevice(ctx, accountID); p != nil && p.ClientDeviceID != "" {
		return p, nil
	}
	return s.createDevice(ctx, accountID, "")
}

// ensureDeviceWithID 确保账号设备档案存在并使用指定的 client_device_id。
// 登录请求携带的 X-Client-Device-ID 会被上游绑定到会话，后续设备绑定必须与之一致，
// 因此新登录拿到账号后要把同一 client_device_id 落到设备档案里。
func (s *accountStore) ensureDeviceWithID(ctx context.Context, accountID, clientDeviceID string) (*DeviceProfile, error) {
	clientDeviceID = strings.TrimSpace(clientDeviceID)
	if clientDeviceID == "" {
		return s.ensureDevice(ctx, accountID)
	}
	if p, _ := s.loadDevice(ctx, accountID); p != nil && p.ClientDeviceID == clientDeviceID {
		return p, nil
	}
	return s.createDevice(ctx, accountID, clientDeviceID)
}

func (s *accountStore) createDevice(ctx context.Context, accountID, clientDeviceID string) (*DeviceProfile, error) {
	ident := newDeviceIdentity(accountID)
	if clientDeviceID != "" {
		ident.ClientDeviceID = clientDeviceID
	}
	p := &DeviceProfile{
		ClientDeviceID: ident.ClientDeviceID,
		DeviceName:     ident.DeviceName,
		OsVersion:      ident.OsVersion,
		Machine:        ident.Machine,
		CreatedAt:      time.Now().Format(time.RFC3339),
	}
	if s.ready() {
		machineJSON, _ := json.Marshal(p.Machine)
		now := time.Now().Unix()
		_, _ = s.db.Write().ExecContext(ctx, `INSERT INTO xhx_devices(uid,client_device_id,device_name,os_version,machine_json,created_at,updated_at)
			VALUES(?,?,?,?,?,?,?) ON CONFLICT(uid) DO UPDATE SET client_device_id=excluded.client_device_id,
			device_name=excluded.device_name, os_version=excluded.os_version, machine_json=excluded.machine_json, updated_at=excluded.updated_at`,
			accountID, p.ClientDeviceID, p.DeviceName, p.OsVersion, string(machineJSON), now, now)
	}
	return p, nil
}

func (s *accountStore) loadPoints(ctx context.Context, accountID string) (map[string]any, error) {
	if !s.ready() {
		return nil, nil
	}
	var raw string
	if err := s.db.Read().QueryRowContext(ctx, "SELECT snapshot_json FROM xhx_points WHERE uid = ?", accountID).Scan(&raw); err != nil {
		return nil, nil
	}
	var out map[string]any
	if json.Unmarshal([]byte(raw), &out) != nil {
		return nil, nil
	}
	return out, nil
}

func (s *accountStore) savePoints(ctx context.Context, accountID string, snapshot map[string]any) error {
	if !s.ready() {
		return errors.New("xhx store unavailable")
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	_, err = s.db.Write().ExecContext(ctx, `INSERT INTO xhx_points(uid,snapshot_json,updated_at) VALUES(?,?,?)
		ON CONFLICT(uid) DO UPDATE SET snapshot_json=excluded.snapshot_json, updated_at=excluded.updated_at`, accountID, string(raw), now)
	return err
}

func (s *accountStore) deletePoints(ctx context.Context, accountID string) error {
	if !s.ready() {
		return nil
	}
	_, err := s.db.Write().ExecContext(ctx, "DELETE FROM xhx_points WHERE uid = ?", accountID)
	return err
}

func (s *accountStore) loadCatalog(ctx context.Context) ([]byte, int64) {
	if !s.ready() {
		return nil, 0
	}
	if s.cat != nil {
		if payload, fetched, ok, err := s.cat.Load(ctx, "xhx"); err == nil && ok {
			return []byte(payload), fetched
		}
	}
	var payload string
	var fetched int64
	if err := s.db.Read().QueryRowContext(ctx, "SELECT payload, fetched_at FROM xhx_catalog WHERE id = 1").Scan(&payload, &fetched); err != nil {
		return nil, 0
	}
	return []byte(payload), fetched
}

func (s *accountStore) saveCatalog(ctx context.Context, payload []byte, fetchedAt int64) error {
	if !s.ready() {
		return errors.New("xhx store unavailable")
	}
	var firstErr error
	if s.cat != nil {
		if err := s.cat.Save(ctx, "xhx", string(payload), fetchedAt); err != nil {
			firstErr = err
		}
	}
	if _, err := s.db.Write().ExecContext(ctx, `INSERT INTO xhx_catalog(id,payload,fetched_at) VALUES(1,?,?)
		ON CONFLICT(id) DO UPDATE SET payload=excluded.payload, fetched_at=excluded.fetched_at`, string(payload), fetchedAt); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func (s *accountStore) addEvent(ctx context.Context, kind, accountID, code, message string) {
	if !s.ready() {
		return
	}
	_, _ = s.db.Write().ExecContext(ctx, "INSERT INTO xhx_events(kind,uid,code,message,created_at) VALUES(?,?,?,?,?)",
		kind, accountID, code, message, time.Now().Unix())
}

// xhxEventCategories 是账号日志弹窗使用的分类集合（与前端 LOG_CATEGORIES 对齐）。
var xhxEventCategories = []string{"checkin", "token", "credit", "maintenance", "status", "account", "other"}

// xhxEventKey 把内部事件 kind/code 映射为前端日志事件名与分类。
func xhxEventKey(kind, code string) (event, category string) {
	switch kind {
	case "account":
		switch code {
		case "delete":
			return "account_deleted", "account"
		case "reimport":
			return "account_reimported", "account"
		default:
			return "account_imported", "account"
		}
	case "status":
		switch code {
		case "disable":
			return "status_disabled", "status"
		case "enable":
			return "status_active", "status"
		default:
			return "status_" + code, "status"
		}
	case "token":
		switch code {
		case "failed":
			return "token_refresh_failed", "token"
		case "skipped":
			return "token_refresh_skipped", "token"
		default:
			return "token_refresh_ok", "token"
		}
	case "checkin":
		switch code {
		case "already":
			return "checkin_already", "checkin"
		case "rate_limited":
			return "checkin_rate_limited", "checkin"
		case "failed":
			return "checkin_failed", "checkin"
		default:
			return "checkin_ok", "checkin"
		}
	case "credit":
		switch code {
		case "failed":
			return "credit_refresh_failed", "credit"
		case "exhausted":
			return "credit_exhausted", "credit"
		}
		return "credit_refresh_ok", "credit"
	case "device":
		if code == "failed" {
			return "device_bind_failed", "account"
		}
		return "device_bind_ok", "account"
	case "risk":
		return "status_cooldown", "status"
	case "affinity":
		// 会话亲和绑定事件（switch=换号改绑，rotate=余额或消耗占比触发轮换解绑）。
		return "affinity_" + code, "other"
	case "upstream_model_service_denied":
		// 200114 降级 v1 旁路的观察事件，不改变账号状态。
		return "upstream_model_service_denied", "other"
	case "maintenance":
		return "maintenance_" + code, "maintenance"
	}
	if kind == "" {
		return "event", "other"
	}
	return "event_" + kind, "other"
}

// accountEvents 返回指定账号的日志（倒序）、各分类总数与是否还有更早记录。
func (s *accountStore) accountEvents(ctx context.Context, accountID, category string, limit int, before int64) ([]map[string]any, map[string]int, bool, error) {
	counts := map[string]int{}
	for _, name := range xhxEventCategories {
		counts[name] = 0
	}
	if !s.ready() {
		return []map[string]any{}, counts, false, nil
	}
	rows, err := s.db.Read().QueryContext(ctx,
		"SELECT id, kind, code, message, created_at FROM xhx_events WHERE uid = ? ORDER BY id DESC", accountID)
	if err != nil {
		return nil, counts, false, err
	}
	defer rows.Close()
	events := make([]map[string]any, 0)
	for rows.Next() {
		var id, created int64
		var kind, code, message string
		if err := rows.Scan(&id, &kind, &code, &message, &created); err != nil {
			return nil, counts, false, err
		}
		event, cat := xhxEventKey(kind, code)
		counts[cat]++
		if before > 0 && id >= before {
			continue
		}
		if category != "" && category != "all" && cat != category {
			continue
		}
		if len(events) < limit+1 {
			detail := strings.TrimSpace(message)
			if detail == "" {
				detail = code
			}
			events = append(events, map[string]any{
				"id": id, "event": event, "detail": detail, "created_at": created,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, counts, false, err
	}
	hasMore := len(events) > limit
	if hasMore {
		events = events[:limit]
	}
	return events, counts, hasMore, nil
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

const credentialRuntimeUUID = "runtime_uuid"

func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		now := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(now >> (uint(i) * 8))
		}
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
