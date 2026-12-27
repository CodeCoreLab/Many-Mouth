package account

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/devicespec"
)

// buddyDevicePlatform 是 buddy 客户端固定使用的 Windows 桌面平台标识。
const buddyDevicePlatform = "desktop-windows"

var (
	buddyNamePrefixes = []string{"DESKTOP", "LAPTOP", "PC"}
	buddyNameAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
)

// DeviceProfile 是每个 buddy 账号的模拟桌面设备档案。
// 官方协议目前只使用全局安装标识与设备令牌，不消费这些字段；
// 这里按账号生成并持久化，用于账号详情展示与后续扩展。
type DeviceProfile struct {
	AccountID          string `json:"-"`
	DeviceID           string `json:"device_id"`
	DeviceName         string `json:"device_name"`
	DeviceModel        string `json:"device_model"`
	DeviceManufacturer string `json:"device_manufacturer"`
	MachineID          string `json:"machine_id"`
	DeviceType         string `json:"device_type"`
	Platform           string `json:"platform"`
	PlatformCode       string `json:"platform_code"`
	OSName             string `json:"os_name"`
	OSVersion          string `json:"os_version"`
	OSKernel           string `json:"os_kernel"`
	CPUBrand           string `json:"cpu_brand"`
	CPUModel           string `json:"cpu_model"`
	CPU                string `json:"cpu"`
	CPUCount           int    `json:"cpu_count"`
	MemoryGB           int    `json:"-"`
	Memory             int64  `json:"memory"`
	ScreenWidth        int    `json:"screen_width"`
	ScreenHeight       int    `json:"screen_height"`
	Language           string `json:"language"`
	AppVersion         string `json:"app_version"`
	PublicKey          string `json:"public_key"`
}

const buddyDevicesDDL = `CREATE TABLE IF NOT EXISTS buddy_devices (
    account_id TEXT PRIMARY KEY,
    device_id TEXT NOT NULL DEFAULT '',
    device_name TEXT NOT NULL DEFAULT '',
    device_model TEXT NOT NULL DEFAULT '',
    device_manufacturer TEXT NOT NULL DEFAULT '',
    machine_id TEXT NOT NULL DEFAULT '',
    device_type TEXT NOT NULL DEFAULT 'windows',
    platform TEXT NOT NULL DEFAULT 'desktop-windows',
    platform_code TEXT NOT NULL DEFAULT 'desktop-windows',
    os_name TEXT NOT NULL DEFAULT 'Windows',
    os_version TEXT NOT NULL DEFAULT '',
    os_kernel TEXT NOT NULL DEFAULT '',
    cpu_brand TEXT NOT NULL DEFAULT '',
    cpu_count INTEGER NOT NULL DEFAULT 0,
    memory_gb INTEGER NOT NULL DEFAULT 0,
    screen_width INTEGER NOT NULL DEFAULT 0,
    screen_height INTEGER NOT NULL DEFAULT 0,
    language TEXT NOT NULL DEFAULT 'zh-CN',
    app_version TEXT NOT NULL DEFAULT '',
    public_key TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL DEFAULT 0
)`

func (s *Store) ensureDeviceTable(ctx context.Context) error {
	if !s.Ready() {
		return ErrNoDB
	}
	_, err := s.db.Write().ExecContext(ctx, buddyDevicesDDL)
	return err
}

// newDeviceProfile 按账号确定性生成一台模拟 Windows 桌面设备；device_id 随机生成后落库保持稳定。
func newDeviceProfile(accountID, appVersion string) DeviceProfile {
	sum := sha256.Sum256([]byte("buddy-machine:" + accountID))
	digest := sum[:]
	spec := devicespec.Specs[int(digest[6])%len(devicespec.Specs)]
	var code strings.Builder
	for _, b := range digest[:7] {
		code.WriteByte(buddyNameAlphabet[int(b)%len(buddyNameAlphabet)])
	}
	prefix := buddyNamePrefixes[int(digest[0])%len(buddyNamePrefixes)]
	var guidBytes [16]byte
	copy(guidBytes[:], digest[:16])
	guidBytes[6] = (guidBytes[6] & 0x0f) | 0x40
	guidBytes[8] = (guidBytes[8] & 0x3f) | 0x80
	return DeviceProfile{
		AccountID:          accountID,
		DeviceID:           newUUID(),
		DeviceName:         prefix + "-" + code.String(),
		DeviceModel:        spec.Model,
		DeviceManufacturer: spec.Manufacturer,
		MachineID:          formatUUID(guidBytes[:]),
		DeviceType:         "windows",
		Platform:           buddyDevicePlatform,
		PlatformCode:       buddyDevicePlatform,
		OSName:             "Windows",
		OSVersion:          spec.OSRelease,
		OSKernel:           spec.OSRelease,
		CPUBrand:           spec.CPUBrand,
		CPU:                spec.CPUBrand,
		CPUCount:           spec.Cores,
		MemoryGB:           spec.MemoryGB,
		Memory:             int64(spec.MemoryGB) * 1024 * 1024 * 1024,
		ScreenWidth:        spec.ScreenWidth,
		ScreenHeight:       spec.ScreenHeight,
		Language:           "zh-CN",
		AppVersion:         appVersion,
	}
}

// EnsureDevice 返回账号的模拟设备档案，不存在时按账号生成并落库。
func (s *Store) EnsureDevice(ctx context.Context, accountID, appVersion string) (*DeviceProfile, error) {
	if !s.Ready() {
		return nil, ErrNoDB
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return nil, errors.New("buddy: account id is required")
	}
	if err := s.ensureDeviceTable(ctx); err != nil {
		return nil, fmt.Errorf("buddy: ensure device table: %w", err)
	}
	device, err := s.getDevice(ctx, accountID)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	if device != nil {
		if appVersion != "" && device.AppVersion != appVersion {
			device.AppVersion = appVersion
			if _, err := s.db.Write().ExecContext(ctx,
				"UPDATE buddy_devices SET app_version = ?, updated_at = ? WHERE account_id = ?",
				appVersion, now, accountID); err != nil {
				return nil, fmt.Errorf("buddy: update device: %w", err)
			}
		}
		return device, nil
	}
	profile := newDeviceProfile(accountID, appVersion)
	if _, err := s.db.Write().ExecContext(ctx, `INSERT OR IGNORE INTO buddy_devices(
		account_id, device_id, device_name, device_model, device_manufacturer, machine_id,
		device_type, platform, platform_code, os_name, os_version, os_kernel,
		cpu_brand, cpu_count, memory_gb, screen_width, screen_height, language, app_version, public_key, created_at, updated_at
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		profile.AccountID, profile.DeviceID, profile.DeviceName, profile.DeviceModel, profile.DeviceManufacturer, profile.MachineID,
		profile.DeviceType, profile.Platform, profile.PlatformCode, profile.OSName, profile.OSVersion, profile.OSKernel,
		profile.CPUBrand, profile.CPUCount, profile.MemoryGB, profile.ScreenWidth, profile.ScreenHeight,
		profile.Language, profile.AppVersion, profile.PublicKey, now, now); err != nil {
		return nil, fmt.Errorf("buddy: create device: %w", err)
	}
	device, err = s.getDevice(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if device == nil {
		return nil, errors.New("buddy: device unavailable")
	}
	return device, nil
}

func (s *Store) getDevice(ctx context.Context, accountID string) (*DeviceProfile, error) {
	row := s.db.Read().QueryRowContext(ctx, `SELECT account_id, device_id, device_name, device_model, device_manufacturer, machine_id,
		device_type, platform, platform_code, os_name, os_version, os_kernel,
		cpu_brand, cpu_count, memory_gb, screen_width, screen_height, language, app_version, public_key
		FROM buddy_devices WHERE account_id = ?`, accountID)
	var d DeviceProfile
	err := row.Scan(&d.AccountID, &d.DeviceID, &d.DeviceName, &d.DeviceModel, &d.DeviceManufacturer, &d.MachineID,
		&d.DeviceType, &d.Platform, &d.PlatformCode, &d.OSName, &d.OSVersion, &d.OSKernel,
		&d.CPUBrand, &d.CPUCount, &d.MemoryGB, &d.ScreenWidth, &d.ScreenHeight, &d.Language, &d.AppVersion, &d.PublicKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("buddy: get device: %w", err)
	}
	d.CPU = d.CPUBrand
	d.Memory = int64(d.MemoryGB) * 1024 * 1024 * 1024
	return &d, nil
}
