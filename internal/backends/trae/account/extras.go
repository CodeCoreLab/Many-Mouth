package account

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/credit"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

const accountEventLimit = 1000

// EventCategories 是账号事件按前缀归类的映射，参考 store.py EVENT_CATEGORIES。
var EventCategories = map[string][]string{
	"checkin":     {"checkin_"},
	"token":       {"token_"},
	"credit":      {"credit_"},
	"maintenance": {"keepalive_", "catalog_", "maintenance_"},
	"status":      {"status_"},
	"account":     {"account_"},
}

func eventCategory(event string) string {
	for category, prefixes := range EventCategories {
		for _, prefix := range prefixes {
			if strings.HasPrefix(event, prefix) {
				return category
			}
		}
	}
	return "other"
}

// Event 是一条账号事件。
type Event struct {
	ID        int64  `json:"id"`
	AccountID string `json:"account_id,omitempty"`
	Event     string `json:"event"`
	Detail    string `json:"detail"`
	CreatedAt int64  `json:"created_at"`
}

func (s *Store) logEventTx(ctx context.Context, tx *sql.Tx, accountID *string, event, detail string) error {
	if runes := []rune(detail); len(runes) > 2000 {
		detail = string(runes[:2000])
	}
	now := time.Now().Unix()
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO account_events(account_id, event, detail, created_at) VALUES(?,?,?,?)",
		accountID, event, detail, now); err != nil {
		return err
	}
	if accountID != nil {
		_, _ = tx.ExecContext(ctx,
			"DELETE FROM account_events WHERE account_id = ? AND id <= ("+
				"SELECT id FROM account_events WHERE account_id = ? ORDER BY id DESC LIMIT 1 OFFSET ?)",
			*accountID, *accountID, accountEventLimit)
	}
	return nil
}

// LogEvent 记录一条账号事件。
func (s *Store) LogEvent(ctx context.Context, accountID, event, detail string) error {
	db, err := s.writer()
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var idPtr *string
	if accountID != "" {
		idPtr = &accountID
	}
	if err := s.logEventTx(ctx, tx, idPtr, event, detail); err != nil {
		return err
	}
	return tx.Commit()
}

// Events 按分类和游标倒序查询账号事件。
func (s *Store) Events(ctx context.Context, accountID string, limit int, before int64, category string) ([]Event, error) {
	db, err := s.reader()
	if err != nil {
		return nil, err
	}
	clauses := []string{"account_id = ?"}
	args := []any{accountID}
	if before > 0 {
		clauses = append(clauses, "id < ?")
		args = append(args, before)
	}
	if category == "other" {
		var likes []string
		for _, prefixes := range EventCategories {
			for _, p := range prefixes {
				likes = append(likes, "event LIKE ?")
				args = append(args, p+"%")
			}
		}
		clauses = append(clauses, "NOT ("+strings.Join(likes, " OR ")+")")
	} else if category != "" {
		prefixes, ok := EventCategories[category]
		if !ok {
			return []Event{}, nil
		}
		var likes []string
		for _, p := range prefixes {
			likes = append(likes, "event LIKE ?")
			args = append(args, p+"%")
		}
		clauses = append(clauses, "("+strings.Join(likes, " OR ")+")")
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > accountEventLimit {
		limit = accountEventLimit
	}
	args = append(args, limit)
	rows, err := db.QueryContext(ctx,
		"SELECT id, event, detail, created_at FROM account_events WHERE "+
			strings.Join(clauses, " AND ")+" ORDER BY id DESC LIMIT ?", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var ev Event
		if err := rows.Scan(&ev.ID, &ev.Event, &ev.Detail, &ev.CreatedAt); err != nil {
			return nil, err
		}
		ev.AccountID = accountID
		out = append(out, ev)
	}
	return out, rows.Err()
}

// EventCounts 返回账号各分类事件条数。
func (s *Store) EventCounts(ctx context.Context, accountID string) (map[string]int, error) {
	db, err := s.reader()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx,
		"SELECT event, COUNT(*) FROM account_events WHERE account_id = ? GROUP BY event", accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var event string
		var n int
		if err := rows.Scan(&event, &n); err != nil {
			return nil, err
		}
		counts[eventCategory(event)] += n
	}
	return counts, rows.Err()
}

// UpdateProfile 更新账号资料。
func (s *Store) UpdateProfile(ctx context.Context, accountID, username, avatarURL, plan string) error {
	db, err := s.writer()
	if err != nil {
		return err
	}
	sets := []string{"updated_at = ?"}
	args := []any{time.Now().Unix()}
	if username != "" {
		sets = append(sets, "username = ?")
		args = append(args, username)
	}
	if avatarURL != "" {
		sets = append(sets, "avatar_url = ?")
		args = append(args, avatarURL)
	}
	if plan != "" {
		sets = append(sets, "plan = ?")
		args = append(args, plan)
	}
	args = append(args, accountID)
	_, err = db.ExecContext(ctx, "UPDATE accounts SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...)
	return err
}

// UpdateUserMeta 保存 GetUserInfo 返回的用户标签与区域资料（不改动数据库 schema）。
func (s *Store) UpdateUserMeta(ctx context.Context, accountID, userTag, storeRegion, storeCountry string) error {
	set := func(key, value string) error {
		value = strings.TrimSpace(value)
		if value == "" {
			return nil
		}
		return s.SetSetting(ctx, key, value)
	}
	if err := set("profile:user_tag:"+accountID, userTag); err != nil {
		return err
	}
	if err := set("profile:store_region:"+accountID, storeRegion); err != nil {
		return err
	}
	return set("profile:store_country:"+accountID, storeCountry)
}

// SetLabel 更新账号标签。
func (s *Store) SetLabel(ctx context.Context, accountID, label string) error {
	db, err := s.writer()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "UPDATE accounts SET label = ?, updated_at = ? WHERE id = ?",
		truncate(label, 120), time.Now().Unix(), accountID)
	return err
}

// SetNote 更新账号备注。
func (s *Store) SetNote(ctx context.Context, accountID, note string) error {
	db, err := s.writer()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "UPDATE accounts SET note = ?, updated_at = ? WHERE id = ?",
		truncate(note, 200), time.Now().Unix(), accountID)
	return err
}

// SetConcurrency 设置账号并发上限（1~32）。
func (s *Store) SetConcurrency(ctx context.Context, accountID string, value int) error {
	if value < 1 {
		value = 1
	}
	if value > 32 {
		value = 32
	}
	db, err := s.writer()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "UPDATE accounts SET concurrency_limit = ?, updated_at = ? WHERE id = ?",
		value, time.Now().Unix(), accountID)
	return err
}

// SetOrder 按给定顺序重排账号，返回实际生效顺序。
func (s *Store) SetOrder(ctx context.Context, accountIDs []string) ([]string, error) {
	db, err := s.writer()
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, "SELECT id FROM accounts ORDER BY sort_order ASC, created_at ASC")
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
	known := map[string]bool{}
	for _, id := range existing {
		known[id] = true
	}
	wanted := map[string]bool{}
	for _, id := range accountIDs {
		wanted[id] = true
	}
	var ordered []string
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
	for i, id := range ordered {
		if _, err := tx.ExecContext(ctx, "UPDATE accounts SET sort_order = ? WHERE id = ?", i, id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ordered, nil
}

// SetPoolOrder 只重排某个账号池内的顺序，不影响全局排序和其他池；poolID 为空表示未分组。
func (s *Store) SetPoolOrder(ctx context.Context, poolID string, accountIDs []string) ([]string, error) {
	db, err := s.writer()
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx,
		"SELECT id FROM accounts WHERE COALESCE(pool_id, '') = ? ORDER BY pool_sort_order ASC, sort_order ASC, created_at ASC",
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
	known := map[string]bool{}
	for _, id := range existing {
		known[id] = true
	}
	wanted := map[string]bool{}
	for _, id := range accountIDs {
		wanted[id] = true
	}
	var ordered []string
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
	for i, id := range ordered {
		if _, err := tx.ExecContext(ctx, "UPDATE accounts SET pool_sort_order = ? WHERE id = ?", i, id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ordered, nil
}

// ClearPool 把池内账号全部移回未分组，返回移动数量。
func (s *Store) ClearPool(ctx context.Context, poolID string) (int, error) {
	db, err := s.writer()
	if err != nil {
		return 0, err
	}
	res, err := db.ExecContext(ctx, "UPDATE accounts SET pool_id = '', pool_sort_order = 0, updated_at = ? WHERE pool_id = ?",
		time.Now().Unix(), poolID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// Delete 删除账号及其关联设置。
func (s *Store) Delete(ctx context.Context, accountID, actor string) error {
	db, err := s.writer()
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var userID string
	err = tx.QueryRowContext(ctx, "SELECT user_id FROM accounts WHERE id = ?", accountID).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM accounts WHERE id = ?", accountID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM account_credentials WHERE provider = ? AND account_id = ?",
		providerTrae, accountID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM conversation_affinity WHERE provider = ? AND account_id = ?",
		providerTrae, accountID); err != nil {
		return err
	}
	suffix := ":" + accountID
	for _, prefix := range []string{"refresh", "checkin"} {
		_, _ = tx.ExecContext(ctx,
			"DELETE FROM settings WHERE key LIKE ? AND substr(key, -?) = ?",
			prefix+":%", len(suffix), suffix)
	}
	if err := s.logEventTx(ctx, tx, nil, "account_deleted", accountID+":"+userID+" "+actor); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateImportCode 签发导入码，返回明文码和过期时间。
func (s *Store) CreateImportCode(ctx context.Context, createdBy string, ttl int, poolID string) (string, int64, error) {
	if ttl < 30 {
		ttl = 30
	}
	code := "tmimp_" + randomTokenID()
	now := time.Now().Unix()
	expiresAt := now + int64(ttl)
	db, err := s.writer()
	if err != nil {
		return "", 0, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "UPDATE import_codes SET used_at = ? WHERE used_at IS NULL", now); err != nil {
		return "", 0, err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO import_codes(code_hash, created_by, created_at, expires_at, used_at, pool_id) VALUES(?,?,?,?,NULL,?)",
		HashToken(code), createdBy, now, expiresAt, poolID); err != nil {
		return "", 0, err
	}
	_, _ = tx.ExecContext(ctx, "DELETE FROM import_codes WHERE expires_at < ?", now-config.SecondsPerDay)
	if err := tx.Commit(); err != nil {
		return "", 0, err
	}
	return code, expiresAt, nil
}

// RevokeImportCodes 作废所有尚未使用的导入码（关闭登录助手）。
func (s *Store) RevokeImportCodes(ctx context.Context) error {
	db, err := s.writer()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "UPDATE import_codes SET used_at = ? WHERE used_at IS NULL", time.Now().Unix())
	return err
}

// HashToken 计算导入码哈希（sha256 hex）。
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ImportCodePool 返回导入码指定的账号池。
func (s *Store) ImportCodePool(ctx context.Context, code string) string {
	if code == "" {
		return ""
	}
	db, err := s.reader()
	if err != nil {
		return ""
	}
	var pool string
	if err := db.QueryRowContext(ctx, "SELECT COALESCE(pool_id, '') FROM import_codes WHERE code_hash = ?", HashToken(code)).Scan(&pool); err != nil {
		return ""
	}
	return pool
}

// CheckImportCode 校验导入码并返回过期时间。
func (s *Store) CheckImportCode(ctx context.Context, code string) *int64 {
	if code == "" {
		return nil
	}
	db, err := s.reader()
	if err != nil {
		return nil
	}
	now := time.Now().Unix()
	var expires int64
	err = db.QueryRowContext(ctx,
		"SELECT expires_at FROM import_codes WHERE code_hash = ? AND used_at IS NULL AND expires_at > ?",
		HashToken(code), now).Scan(&expires)
	if err != nil {
		return nil
	}
	return &expires
}

// ValidateImportCode 判断导入码是否有效。
func (s *Store) ValidateImportCode(ctx context.Context, code string) bool {
	return s.CheckImportCode(ctx, code) != nil
}

// ConsumeImportCode 核销导入码。
func (s *Store) ConsumeImportCode(ctx context.Context, code string) bool {
	if code == "" {
		return false
	}
	db, err := s.writer()
	if err != nil {
		return false
	}
	now := time.Now().Unix()
	res, err := db.ExecContext(ctx,
		"UPDATE import_codes SET used_at = ? WHERE code_hash = ? AND used_at IS NULL AND expires_at > ?",
		now, HashToken(code), now)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

// DevicePrivateKey 读取并解密账号设备私钥。
func (s *Store) DevicePrivateKey(ctx context.Context, accountID string) (string, error) {
	db, err := s.reader()
	if err != nil {
		return "", err
	}
	var enc string
	err = db.QueryRowContext(ctx, "SELECT private_key_enc FROM account_device_keys WHERE account_id = ?", accountID).Scan(&enc)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if s.codec == nil || enc == "" {
		return "", nil
	}
	return s.codec.Decrypt(enc)
}

// AccountCreditBalance 返回账号有效余额（校准余额 - 校准后消耗），无记录返回 nil。
func (s *Store) AccountCreditBalance(ctx context.Context, accountID string) *float64 {
	if accountID == "" {
		return nil
	}
	if snap, err := credit.Snapshot(ctx, s.db, credit.ProviderTrae, accountID); err == nil && snap != nil {
		v := round2(max(0, snap.Available))
		return &v
	}
	db, err := s.reader()
	if err != nil {
		return nil
	}
	var balance, spent float64
	err = db.QueryRowContext(ctx,
		"SELECT balance, COALESCE(spent, 0) FROM credit_balance WHERE account_id = ?", accountID).Scan(&balance, &spent)
	if err != nil {
		return nil
	}
	v := round2(max(0, balance-spent))
	return &v
}

// CreditBalances 返回全部账号有效余额。
func (s *Store) CreditBalances(ctx context.Context) map[string]float64 {
	out := map[string]float64{}
	if snaps, err := credit.Snapshots(ctx, s.db, credit.ProviderTrae); err == nil {
		for id, snap := range snaps {
			out[id] = round2(max(0, snap.Available))
		}
	}
	db, err := s.reader()
	if err != nil {
		return out
	}
	rows, err := db.QueryContext(ctx, "SELECT account_id, balance, COALESCE(spent, 0) FROM credit_balance")
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var balance, spent float64
		if err := rows.Scan(&id, &balance, &spent); err == nil {
			if _, ok := out[id]; !ok {
				out[id] = round2(max(0, balance-spent))
			}
		}
	}
	return out
}

// AddCreditSpent 累加校准后的已结算消耗。
func (s *Store) AddCreditSpent(ctx context.Context, accountID string, amount float64) error {
	if accountID == "" || amount <= 0 {
		return nil
	}
	db, err := s.writer()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx,
		"UPDATE credit_balance SET spent = COALESCE(spent, 0) + ? WHERE account_id = ?", amount, accountID)
	return err
}

// MarkCreditsSpent 把账号有效余额直接压到 0。
func (s *Store) MarkCreditsSpent(ctx context.Context, accountID string) error {
	if accountID == "" {
		return nil
	}
	db, err := s.writer()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx,
		"INSERT INTO credit_balance(account_id, balance, spent, updated_at) VALUES(?, 0, 0, ?) "+
			"ON CONFLICT(account_id) DO UPDATE SET spent = credit_balance.balance",
		accountID, time.Now().Unix())
	if err == nil {
		err = credit.SetZero(ctx, s.db, credit.ProviderTrae, accountID)
	}
	return err
}

// ExpiringAccounts 返回 window 秒内会过期且有剩余额度的账号最近到期时间。
func (s *Store) ExpiringAccounts(ctx context.Context, window int64) map[string]int64 {
	out := map[string]int64{}
	db, err := s.reader()
	if err != nil {
		return out
	}
	now := time.Now().Unix()
	rows, err := db.QueryContext(ctx,
		"SELECT account_id, MIN(expire_at) FROM credit_packs WHERE expire_at > ? AND expire_at <= ? AND remaining > 0 GROUP BY account_id",
		now, now+max(0, window))
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var exp int64
		if err := rows.Scan(&id, &exp); err == nil {
			out[id] = exp
		}
	}
	return out
}

// ConversationCredits 返回对话在指定账号上已消耗积分合计。
func (s *Store) ConversationCredits(ctx context.Context, conversationKey, accountID string) float64 {
	if conversationKey == "" || accountID == "" {
		return 0
	}
	db, err := s.reader()
	if err != nil {
		return 0
	}
	var total float64
	_ = db.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(credits), 0) FROM usage_events WHERE conversation_key = ? AND account_id = ?",
		conversationKey, accountID).Scan(&total)
	return total
}

// ConversationAffinity 返回绑定账号和最后活跃时间，优先读取新表并兼容旧表。
func (s *Store) ConversationAffinity(ctx context.Context, conversationKey string) (string, int64, bool) {
	if conversationKey == "" {
		return "", 0, false
	}
	if s.aff != nil {
		if id, updated, ok := s.aff.Get(ctx, providerTrae, conversationKey); ok {
			return id, updated, true
		}
	}
	db, err := s.reader()
	if err != nil {
		return "", 0, false
	}
	var id string
	var updated int64
	if err := db.QueryRowContext(ctx,
		"SELECT account_id, updated_at FROM conversation_accounts WHERE conversation_key = ?",
		conversationKey).Scan(&id, &updated); err != nil {
		return "", 0, false
	}
	return id, updated, true
}

// GetSetting 读取设置项。
func (s *Store) GetSetting(ctx context.Context, key string) string {
	if s == nil || s.db == nil {
		return ""
	}
	v, ok, err := s.db.GetSetting(ctx, key)
	if err != nil || !ok {
		return ""
	}
	return v
}

// SetSetting 写入设置项。
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	if s == nil || s.db == nil {
		return ErrNoDB
	}
	return s.db.SetSetting(ctx, key, value)
}

// DB 暴露底层数据库给同模块服务使用。
func (s *Store) DB() *store.DB { return s.db }

// CreditPack 是权益包明细。
type CreditPack struct {
	Name      string  `json:"name"`
	Remaining float64 `json:"remaining"`
	ExpireAt  int64   `json:"expire_at"`
}

// CachedCredit 返回本地缓存的积分信息（不请求上游）。
func (s *Store) CachedCredit(ctx context.Context, accountID string, expiringWindow int64, expiringLimit int) map[string]any {
	result := map[string]any{"balance": nil, "used_today": nil, "updated_at": 0, "expiring": []CreditPack{}}
	db, err := s.reader()
	if err != nil {
		return result
	}
	now := time.Now().Unix()
	if snap, err := credit.Snapshot(ctx, s.db, credit.ProviderTrae, accountID); err == nil && snap != nil {
		result["balance"] = round2(max(0, snap.Available))
		result["updated_at"] = snap.UpdatedAt
	} else {
		var balance, spent float64
		var updatedAt int64
		if err := db.QueryRowContext(ctx,
			"SELECT balance, COALESCE(spent, 0), updated_at FROM credit_balance WHERE account_id = ?", accountID).
			Scan(&balance, &spent, &updatedAt); err == nil {
			result["balance"] = round2(max(0, balance-spent))
			result["updated_at"] = updatedAt
		}
	}
	day := time.Now().Format("2006-01-02")
	var baseline, latest float64
	if err := db.QueryRowContext(ctx,
		"SELECT baseline, latest FROM credit_daily WHERE account_id = ? AND day = ?", accountID, day).
		Scan(&baseline, &latest); err == nil {
		result["used_today"] = max(0, latest-baseline)
	}
	rows, err := db.QueryContext(ctx,
		"SELECT name, remaining, expire_at FROM credit_packs WHERE account_id = ? AND expire_at > ? AND expire_at <= ? ORDER BY expire_at ASC LIMIT ?",
		accountID, now, now+expiringWindow, expiringLimit)
	if err == nil {
		defer rows.Close()
		packs := []CreditPack{}
		for rows.Next() {
			var p CreditPack
			if err := rows.Scan(&p.Name, &p.Remaining, &p.ExpireAt); err == nil {
				p.Remaining = round2(p.Remaining)
				packs = append(packs, p)
			}
		}
		result["expiring"] = packs
	}
	return result
}

// SaveCreditPacks 按上游返回整体替换权益包明细，参考 maintenance.store_credit_packs。
func (s *Store) SaveCreditPacks(ctx context.Context, accountID string, packs []map[string]any) error {
	db, err := s.writer()
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	existing := map[string]bool{}
	rows, _ := tx.QueryContext(ctx, "SELECT pack_id FROM credit_packs WHERE account_id = ?", accountID)
	if rows != nil {
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				existing[id] = true
			}
		}
		_ = rows.Close()
	}
	marker := "credit:packs_seen:" + accountID
	firstSync := true
	if s.db != nil {
		if v, ok, _ := s.db.GetSetting(ctx, marker); ok && v != "" {
			firstSync = false
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM credit_packs WHERE account_id = ?", accountID); err != nil {
		return err
	}
	for idx, pack := range packs {
		base, _ := pack["entitlement_base_info"].(map[string]any)
		quota, _ := base["quota"].(map[string]any)
		limit, ok := numberValue(quota["credits_limit"])
		if !ok || limit <= 0 {
			continue
		}
		usage, _ := pack["usage"].(map[string]any)
		used, _ := numberValue(usage["credits_amount"])
		remaining := round4(limit - used)
		expireAt := int64Value(pack["expire_time"])
		if expireAt == 0 {
			expireAt = int64Value(base["end_time"])
		}
		if remaining <= 0 || expireAt <= now {
			continue
		}
		name := firstNonEmptyStr(pack["display_desc"], pack["group_name"], "积分包")
		if len([]rune(name)) > 60 {
			name = string([]rune(name)[:60])
		}
		packID := firstNonEmptyStr(base["entitlement_id"], pack["source_id"], fmt.Sprintf("idx-%d", idx))
		if len([]rune(packID)) > 80 {
			packID = string([]rune(packID)[:80])
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT OR REPLACE INTO credit_packs(account_id, pack_id, name, remaining, expire_at, updated_at) VALUES(?,?,?,?,?,?)",
			accountID, packID, name, remaining, expireAt, now); err != nil {
			return err
		}
		if firstSync || existing[packID] || strings.HasPrefix(packID, "checkin_") {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO credit_events(account_id, amount, reason, created_at) VALUES(?,?,?,?)",
			accountID, limit, "bonus", now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if firstSync && s.db != nil {
		_ = s.db.SetSetting(ctx, marker, "1")
	}
	return nil
}

// ApplyCreditUsage 将一次权益接口返回记入本地，返回 (余额, 今日已用)。
func (s *Store) ApplyCreditUsage(ctx context.Context, accountID string, data map[string]any) (*float64, *float64, error) {
	if packs, ok := data["user_entitlement_pack_list"].([]any); ok {
		list := make([]map[string]any, 0, len(packs))
		for _, item := range packs {
			if m, ok := item.(map[string]any); ok {
				list = append(list, m)
			}
		}
		if err := s.SaveCreditPacks(ctx, accountID, list); err != nil {
			return nil, nil, err
		}
	}
	db, err := s.writer()
	if err != nil {
		return nil, nil, err
	}
	now := time.Now().Unix()
	day := time.Now().Format("2006-01-02")
	var usedToday *float64
	if usage, ok := data["usage_summary"].(map[string]any); ok {
		if consumed, ok := numberValue(usage["consumed_amount"]); ok {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return nil, nil, err
			}
			var baseline float64
			err = tx.QueryRowContext(ctx,
				"SELECT baseline FROM credit_daily WHERE account_id = ? AND day = ?", accountID, day).Scan(&baseline)
			if errors.Is(err, sql.ErrNoRows) {
				if _, err := tx.ExecContext(ctx,
					"INSERT INTO credit_daily(account_id, day, baseline, latest, updated_at) VALUES(?,?,?,?,?)",
					accountID, day, consumed, consumed, now); err != nil {
					_ = tx.Rollback()
					return nil, nil, err
				}
				baseline = consumed
			} else if err == nil {
				if _, err := tx.ExecContext(ctx,
					"UPDATE credit_daily SET latest = ?, updated_at = ? WHERE account_id = ? AND day = ?",
					consumed, now, accountID, day); err != nil {
					_ = tx.Rollback()
					return nil, nil, err
				}
			} else {
				_ = tx.Rollback()
				return nil, nil, err
			}
			if err := tx.Commit(); err != nil {
				return nil, nil, err
			}
			v := max(0, consumed-baseline)
			usedToday = &v
		}
	}
	balance, ok := ReadBalance(data)
	if ok {
		if _, err := credit.Sync(ctx, s.db, credit.ProviderTrae, accountID, balance, ""); err != nil {
			return nil, usedToday, err
		}
		return &balance, usedToday, nil
	}
	return nil, usedToday, nil
}

// CreditRestoreBalanceThreshold 是积分用尽停用态自动解除的余额门槛：
// 只有当积分刷新看到余额大于 500 时才自动恢复，避免刚够一点积分就放行又立刻耗尽。
const CreditRestoreBalanceThreshold = 500.0

// MarkCreditsExhaustedIfZero 在积分刷新后按余额同步账号状态，让 0 积分账号立刻在面板上
// 显示为「用尽·仅签到」，而不是等到某次请求撞上 4008 才被 MarkFailure 停用。
//
//   - balance <= 0：账号当前是 active 或 cooldown（即未被手动停用，也不是待重登/已失效）时，
//     按积分耗尽停用：status=disabled、reason=积分用尽、cooldown_until=now+cooldownSeconds，
//     与 MarkFailure 的 creditsExhausted 分支保持同一状态形态（停用模型请求，但签到仍照常进行）。
//   - balance > CreditRestoreBalanceThreshold（500）：账号正处于积分耗尽停用态
//     （disabled 且带 cooldown_until）时恢复为 active；余额在 (0, 500] 之间保持停用，
//     等停用到期（默认 7 天）或后续刷新余额超过 500 再恢复。
//     手动停用（cooldown_until<=0）、待重登、已失效的账号不受影响。
//
// 未命中任何分支时不写库、不记事件，避免每次刷新都产生状态噪音。
func (s *Store) MarkCreditsExhaustedIfZero(ctx context.Context, accountID string, balance float64, cooldownSeconds int64) error {
	if s == nil || accountID == "" {
		return nil
	}
	rec, err := s.Get(ctx, accountID)
	if err != nil || rec == nil {
		return err
	}
	if balance <= 0 {
		switch rec.Status {
		case StatusActive, StatusCooldown:
			if cooldownSeconds <= 0 {
				cooldownSeconds = int64(config.DefaultCreditExhaustedCooldownSeconds)
			}
			if err := s.SetStatus(ctx, accountID, StatusDisabled, "积分用尽", time.Now().Unix()+cooldownSeconds); err != nil {
				return err
			}
			return s.LogEvent(ctx, accountID, "credit_exhausted", "balance=0")
		}
		return nil
	}
	if balance > CreditRestoreBalanceThreshold && rec.Status == StatusDisabled && rec.CooldownUntil > 0 {
		if err := s.SetStatus(ctx, accountID, StatusActive, "", 0); err != nil {
			return err
		}
		return s.LogEvent(ctx, accountID, "credit_restored", fmt.Sprintf("balance=%.2f", balance))
	}
	return nil
}

// ReadBalance 从权益接口返回里读取总余额。
func ReadBalance(data map[string]any) (float64, bool) {
	if data == nil {
		return 0, false
	}
	if v, ok := numberValue(data["total_balance"]); ok {
		return v, true
	}
	if summary, ok := data["balance_summary"].([]any); ok {
		total := 0.0
		found := false
		for _, item := range summary {
			if m, ok := item.(map[string]any); ok {
				if v, ok := numberValue(m["total_balance"]); ok {
					total += v
					found = true
				}
			}
		}
		if found {
			return total, true
		}
	}
	return 0, false
}

// ExtractPlan 从权益接口返回里识别套餐名。
func ExtractPlan(data map[string]any, fallback string) string {
	packs, ok := data["user_entitlement_pack_list"].([]any)
	plan := ""
	if ok {
		for _, item := range packs {
			pack, _ := item.(map[string]any)
			if pack == nil {
				continue
			}
			base, ok := pack["entitlement_base_info"].(map[string]any)
			if !ok || base == nil {
				continue
			}
			productType, hasProductType := numberValue(base["product_type"])
			if !hasProductType || productType != 0 {
				continue
			}
			desc := strings.TrimSpace(strValue(pack["display_desc"]))
			group := strings.TrimSpace(strValue(pack["group_name"]))
			if desc != "" && desc != "免费" {
				plan = desc
				break
			}
			if group != "" && group != "免费" {
				plan = group
				break
			}
		}
		if plan == "" {
			for _, item := range packs {
				pack, _ := item.(map[string]any)
				if pack == nil {
					continue
				}
				if strings.TrimSpace(strValue(pack["display_desc"])) == "免费" ||
					strings.TrimSpace(strValue(pack["group_name"])) == "免费" {
					plan = "Free"
					break
				}
			}
		}
	}
	if plan == "" {
		return fallback
	}
	return plan
}

func round2(v float64) float64 { return float64(int64(v*100+0.5)) / 100 }
func round4(v float64) float64 { return float64(int64(v*10000+0.5)) / 10000 }

func strValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	default:
		return ""
	}
}

func firstNonEmptyStr(values ...any) string {
	for _, v := range values {
		s := strValue(v)
		if strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func numberValue(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func int64Value(v any) int64 {
	if s, ok := v.(string); ok {
		s = strings.TrimSpace(s)
		if s == "" {
			return 0
		}
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return i
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return int64(f)
		}
		return 0
	}
	if f, ok := numberValue(v); ok {
		return int64(f)
	}
	return 0
}
