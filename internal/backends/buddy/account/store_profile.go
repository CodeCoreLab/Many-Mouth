package account

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// profileTableSQL 是 buddy_account_profile 的建表语句，可重复执行。
// 该表的迁移由迁移文件维护；这里按需补建，迁移合入前的旧库也能保存套餐资料。
const profileTableSQL = `CREATE TABLE IF NOT EXISTS buddy_account_profile (
    account_id TEXT PRIMARY KEY,
    profile_json TEXT NOT NULL DEFAULT '',
    packages_json TEXT NOT NULL DEFAULT '',
    updated_at INTEGER NOT NULL DEFAULT 0
)`

// PackagesSnapshot 是账号最近一次同步的资源包列表及其时间；Packages 为空表示账号当前没有有效资源包。
type PackagesSnapshot struct {
	Packages []Package `json:"packages"`
	SyncedAt int64     `json:"synced_at"`
}

// ProfileRecord 是 buddy_account_profile 的一行；Profile 与 Packages 各自同步，没同步过的为 nil。
type ProfileRecord struct {
	Profile  *Profile
	Packages *PackagesSnapshot
}

// profileEnsureTable 幂等建表，写入前调用。
func (s *Store) profileEnsureTable(ctx context.Context) error {
	if _, err := s.db.Write().ExecContext(ctx, profileTableSQL); err != nil {
		return fmt.Errorf("buddy: migrate account profile: %w", err)
	}
	return nil
}

// profileNoTable 判断读取失败是否因为表还没建过；此时按「没有同步过」处理。
func profileNoTable(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no such table")
}

// SaveProfile 写入账号最近一次同步的套餐资料，不影响已保存的资源包列表。
func (s *Store) SaveProfile(ctx context.Context, accountID string, prof Profile) error {
	if !s.Ready() {
		return ErrNoDB
	}
	if strings.TrimSpace(accountID) == "" {
		return errors.New("buddy: account id is required")
	}
	raw, err := json.Marshal(prof)
	if err != nil {
		return fmt.Errorf("buddy: encode account profile: %w", err)
	}
	if err := s.profileEnsureTable(ctx); err != nil {
		return err
	}
	_, err = s.db.Write().ExecContext(ctx,
		`INSERT INTO buddy_account_profile(account_id, profile_json, packages_json, updated_at) VALUES(?,?,?,?)
		 ON CONFLICT(account_id) DO UPDATE SET profile_json = excluded.profile_json, updated_at = excluded.updated_at`,
		accountID, string(raw), "", time.Now().Unix())
	if err != nil {
		return fmt.Errorf("buddy: save account profile: %w", err)
	}
	return nil
}

// SavePackages 写入账号最近一次同步的资源包列表，不影响已保存的套餐资料。
func (s *Store) SavePackages(ctx context.Context, accountID string, snap PackagesSnapshot) error {
	if !s.Ready() {
		return ErrNoDB
	}
	if strings.TrimSpace(accountID) == "" {
		return errors.New("buddy: account id is required")
	}
	if snap.Packages == nil {
		snap.Packages = []Package{}
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("buddy: encode packages: %w", err)
	}
	if err := s.profileEnsureTable(ctx); err != nil {
		return err
	}
	_, err = s.db.Write().ExecContext(ctx,
		`INSERT INTO buddy_account_profile(account_id, profile_json, packages_json, updated_at) VALUES(?,?,?,?)
		 ON CONFLICT(account_id) DO UPDATE SET packages_json = excluded.packages_json, updated_at = excluded.updated_at`,
		accountID, "", string(raw), time.Now().Unix())
	if err != nil {
		return fmt.Errorf("buddy: save packages: %w", err)
	}
	return nil
}

// LoadProfile 读取账号最近一次同步的套餐资料；没有记录时返回 nil。
func (s *Store) LoadProfile(ctx context.Context, accountID string) (*Profile, error) {
	if !s.Ready() {
		return nil, ErrNoDB
	}
	var raw string
	err := s.db.Read().QueryRowContext(ctx,
		"SELECT profile_json FROM buddy_account_profile WHERE account_id = ?", accountID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || profileNoTable(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("buddy: load account profile: %w", err)
	}
	return profileDecodeProfile(raw), nil
}

// LoadPackages 读取账号最近一次同步的资源包列表；没有记录时返回 nil。
func (s *Store) LoadPackages(ctx context.Context, accountID string) (*PackagesSnapshot, error) {
	if !s.Ready() {
		return nil, ErrNoDB
	}
	var raw string
	err := s.db.Read().QueryRowContext(ctx,
		"SELECT packages_json FROM buddy_account_profile WHERE account_id = ?", accountID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || profileNoTable(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("buddy: load packages: %w", err)
	}
	return profileDecodePackages(raw), nil
}

// LoadProfileRecords 一次读出全部账号的套餐资料与资源包列表，按账号主键索引；表还没建过时返回空结果。
func (s *Store) LoadProfileRecords(ctx context.Context) (map[string]ProfileRecord, error) {
	out := map[string]ProfileRecord{}
	if !s.Ready() {
		return out, ErrNoDB
	}
	rows, err := s.db.Read().QueryContext(ctx,
		"SELECT account_id, profile_json, packages_json FROM buddy_account_profile")
	if profileNoTable(err) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("buddy: list account profiles: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var accountID, profileRaw, packagesRaw string
		if err := rows.Scan(&accountID, &profileRaw, &packagesRaw); err != nil {
			return out, fmt.Errorf("buddy: scan account profile: %w", err)
		}
		out[accountID] = ProfileRecord{Profile: profileDecodeProfile(profileRaw), Packages: profileDecodePackages(packagesRaw)}
	}
	return out, rows.Err()
}

// profileDecodeProfile 解析套餐资料；内容为空或无法解析时返回 nil。
func profileDecodeProfile(raw string) *Profile {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var prof Profile
	if json.Unmarshal([]byte(raw), &prof) != nil {
		return nil
	}
	return &prof
}

// profileDecodePackages 解析资源包列表；内容为空或无法解析时返回 nil。
func profileDecodePackages(raw string) *PackagesSnapshot {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var snap PackagesSnapshot
	if json.Unmarshal([]byte(raw), &snap) != nil {
		return nil
	}
	if snap.Packages == nil {
		snap.Packages = []Package{}
	}
	return &snap
}
