package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae"
	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/egress"
	"github.com/many-mouth/many-mouth/internal/core/gateway"
	"github.com/many-mouth/many-mouth/internal/core/importhandoff"
	"github.com/many-mouth/many-mouth/internal/core/security"
)

var (
	simDeviceIDRe  = regexp.MustCompile(`^[0-9]{10,16}$`)
	simMachineIDRe = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	relayHostRe    = regexp.MustCompile(`^[A-Za-z0-9._\-]+(?::\d{1,5})?$`)
	importLocalErr = "没有找到可导入的 Trae 登录信息。请确认本机已安装并登录 Trae CN，或使用“上传 storage.json”。"
)

// maxImportJSONBytes 是批量账号 JSON 导入请求体的上限（账号较多时会超过默认 1MiB）。
const maxImportJSONBytes = 16 << 20

func (a *Admin) traeProvider(w http.ResponseWriter) (*trae.Provider, bool) {
	if a.trae == nil {
		writeAdminError(w, http.StatusInternalServerError, "trae provider unavailable")
		return nil, false
	}
	return a.trae, true
}

func recordPublic(rec account.AccountRecord) map[string]any {
	return map[string]any{
		"provider":               "trae",
		"id":                     rec.ID,
		"user_id":                rec.UserID,
		"label":                  rec.Label,
		"note":                   rec.Note,
		"username":               rec.Username,
		"avatar_url":             rec.AvatarURL,
		"edition":                rec.Edition,
		"host":                   rec.Host,
		"client_id":              rec.ClientID,
		"plan":                   rec.Plan,
		"status":                 rec.Status,
		"status_reason":          rec.StatusReason,
		"cooldown_until":         nullIfZero(rec.CooldownUntil),
		"concurrency_limit":      rec.ConcurrencyLimit,
		"last_used_at":           nullIfZero(rec.LastUsedAt),
		"last_refreshed_at":      nullIfZero(rec.LastRefreshedAt),
		"last_error":             rec.LastError,
		"source":                 rec.Source,
		"created_at":             rec.CreatedAt,
		"updated_at":             rec.UpdatedAt,
		"token_expires_at":       nullIfZero(rec.TokenExpiresAt),
		"refresh_expires_at":     nullIfZero(rec.RefreshExpiresAt),
		"has_refresh_token":      rec.HasRefreshToken,
		"model_requests_enabled": rec.ModelRequestsEnabled,
		"pool_id":                rec.PoolID,
		"pool_sort_order":        rec.PoolSortOrder,
	}
}

func deviceToMap(d account.DeviceProfile) map[string]any {
	return map[string]any{
		"machine_id":          d.MachineID,
		"device_id":           d.DeviceID,
		"brand":               d.Brand,
		"cpu":                 d.CPU,
		"device_type":         d.DeviceType,
		"os_version":          d.OSVersion,
		"app_version":         d.AppVersion,
		"ide_version":         d.IDEVersion,
		"ide_version_code":    d.IDEVersionCode,
		"web_id":              d.WebID,
		"device_name":         d.DeviceName,
		"device_model":        d.DeviceModel,
		"device_manufacturer": d.DeviceManufacturer,
		"cpu_manufacturer":    d.CPUManufacturer,
		"cpu_brand":           d.CPUBrand,
		"cpu_model":           d.CPUModel,
		"cpu_family":          d.CPUFamily,
		"cpu_stepping":        d.CPUStepping,
		"cpu_speed":           d.CPUSpeed,
		"cpu_count":           d.CPUCount,
		"memory":              d.Memory,
		"os_name":             d.OSName,
		"os_release":          d.OSRelease,
		"os_kernel":           d.OSKernel,
		"platform":            d.Platform,
		"platform_code":       d.PlatformCode,
		"device_class":        d.DeviceClass,
		"screen_width":        d.ScreenWidth,
		"screen_height":       d.ScreenHeight,
		"language":            d.Language,
		"public_key":          d.PublicKey,
	}
}

func (a *Admin) getSetting(ctx context.Context, key string) string {
	if a.db == nil {
		return ""
	}
	v, _, _ := a.db.GetSetting(ctx, key)
	return v
}

func (a *Admin) setSetting(ctx context.Context, key, value string) {
	if a.db != nil {
		_ = a.db.SetSetting(ctx, key, value)
	}
}

func isSimulatedDevice(device *account.DeviceProfile) bool {
	if device == nil {
		return false
	}
	if !simDeviceIDRe.MatchString(device.DeviceID) {
		return false
	}
	if !simMachineIDRe.MatchString(device.MachineID) {
		return false
	}
	return device.DeviceName != "" && device.DeviceModel != "" && device.DeviceManufacturer != "" && device.CPUBrand != ""
}

func deviceStatus(device *account.DeviceProfile, marker, registered, source string) string {
	if marker == "imported" && device != nil {
		// 仅 OAuth PKCE 的真实登录设备绑定令牌；其他 imported 记录视为未完成上游注册。
		if source == "web_oauth" && registered != "0" {
			return "imported"
		}
		return "unregistered"
	}
	if marker == "simulate" && isSimulatedDevice(device) {
		if registered == "1" {
			return "registered"
		}
		if registered == "0" {
			return "unregistered"
		}
		return "unknown"
	}
	return "unregistered"
}

func (a *Admin) deviceOf(ctx context.Context, p *trae.Provider, accountID string) *account.DeviceProfile {
	info, err := p.DeviceStatus(ctx, accountID)
	if err != nil || info == nil {
		return nil
	}
	if d, ok := info["device"].(*account.DeviceProfile); ok {
		return d
	}
	return nil
}

func (a *Admin) devicePrivateKey(ctx context.Context, accountID string) string {
	if a.db == nil || a.db.Read() == nil || a.box == nil {
		return ""
	}
	var enc string
	if err := a.db.Read().QueryRowContext(ctx,
		"SELECT COALESCE(private_key_enc, '') FROM account_device_keys WHERE account_id = ?", accountID).Scan(&enc); err != nil || enc == "" {
		return ""
	}
	plain, err := a.box.Decrypt(enc)
	if err != nil {
		return ""
	}
	return plain
}

func (a *Admin) saveAccountDevice(ctx context.Context, accountID string, d account.DeviceProfile) error {
	if a.db == nil || a.db.Write() == nil {
		return fmt.Errorf("database unavailable")
	}
	db := a.db.Write()
	now := time.Now().Unix()
	if _, err := db.ExecContext(ctx, `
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
	); err != nil {
		return err
	}
	if d.PrivateKeyPEM != "" && a.box != nil {
		enc, err := a.box.Encrypt(d.PrivateKeyPEM)
		if err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, `
INSERT INTO account_device_keys(account_id, private_key_enc, created_at) VALUES(?,?,?)
ON CONFLICT(account_id) DO UPDATE SET private_key_enc=excluded.private_key_enc, created_at=excluded.created_at`,
			accountID, enc, now)
		return err
	}
	return nil
}

// ensureLocalDevice 维护账号本地模拟设备档案，对应 Python _ensure_local_device。
func (a *Admin) ensureLocalDevice(ctx context.Context, p *trae.Provider, accountID string) *account.DeviceProfile {
	marker := a.getSetting(ctx, "device:mode:"+accountID)
	device := a.deviceOf(ctx, p, accountID)
	privateKey := a.devicePrivateKey(ctx, accountID)
	if marker == "imported" && device != nil {
		device.PrivateKeyPEM = privateKey
		return device
	}
	profile := a.cfg.TraeProfile()
	appVer, ideVer, ideCode := profile.NativeAppVersion, profile.IDEVersion, profile.IDEVersionCode
	if marker != "simulate" || !isSimulatedDevice(device) {
		webID := ""
		if device != nil {
			webID = device.WebID
		}
		fresh := account.BuildDevice(appVer, ideVer, ideCode, webID, "")
		if device != nil && device.PublicKey != "" && privateKey != "" {
			fresh.PublicKey = device.PublicKey
			fresh.PrivateKeyPEM = privateKey
		}
		if a.saveAccountDevice(ctx, accountID, fresh) == nil {
			a.setSetting(ctx, "device:mode:"+accountID, "simulate")
			a.setSetting(ctx, "device:registered:"+accountID, "0")
		}
		return &fresh
	}
	changed := false
	if device.IDEVersion != ideVer || device.IDEVersionCode != ideCode {
		device.IDEVersion = ideVer
		device.IDEVersionCode = ideCode
		changed = true
	}
	if device.PublicKey == "" || privateKey == "" {
		pub, priv := account.GenerateKeypair()
		device.PublicKey, device.PrivateKeyPEM = pub, priv
		changed = true
	} else {
		device.PrivateKeyPEM = privateKey
	}
	if changed {
		_ = a.saveAccountDevice(ctx, accountID, *device)
	}
	return device
}

func (a *Admin) handleAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	records, err := p.ListAccounts(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	rows := make([]map[string]any, 0, len(records))
	for _, rec := range records {
		row := recordPublic(rec)
		row["detached_models"] = gateway.DetachedModelsFor(rec.ID)
		row["detached_until"] = gateway.DetachedUntilFor(rec.ID)
		rows = append(rows, row)
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": rows, "server_time": time.Now().Unix()})
}

func (a *Admin) handleAccountOrder(w http.ResponseWriter, r *http.Request, userID string) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	var body struct {
		IDs []string `json:"ids"`
		// 不传表示重排全部账号；传了（含空字符串=未分组）则只重排该池内的顺序
		PoolID *string `json:"pool_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	var (
		ordered []string
		err     error
	)
	if body.PoolID != nil {
		ordered, err = p.SetAccountPoolOrder(r.Context(), *body.PoolID, body.IDs)
	} else {
		ordered, err = p.SetAccountOrder(r.Context(), body.IDs)
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	detail := fmt.Sprintf("%d accounts", len(ordered))
	if body.PoolID != nil {
		detail = fmt.Sprintf("%d accounts in pool %q", len(ordered), *body.PoolID)
	}
	a.audit(userID, "account_reorder", detail)
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "order": ordered})
}

func (a *Admin) handleDeviceStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	records, err := p.ListAccounts(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	rows := make([]map[string]any, 0, len(records))
	counts := map[string]int{"registered": 0, "imported": 0, "unregistered": 0, "unknown": 0}
	for _, rec := range records {
		device := a.deviceOf(r.Context(), p, rec.ID)
		marker := a.getSetting(r.Context(), "device:mode:"+rec.ID)
		registered := a.getSetting(r.Context(), "device:registered:"+rec.ID)
		status := deviceStatus(device, marker, registered, rec.Source)
		counts[status]++
		row := map[string]any{
			"account_id": rec.ID, "label": rec.Label, "username": rec.Username,
			"account_status": rec.Status, "device_status": status,
			"device_id": "", "device_name": "", "device_model": "",
		}
		if device != nil {
			row["device_id"] = device.DeviceID
			row["device_name"] = device.DeviceName
			row["device_model"] = device.DeviceModel
		}
		rows = append(rows, row)
	}
	summary := map[string]any{
		"total": len(rows), "registered": counts["registered"], "imported": counts["imported"],
		"unregistered": counts["unregistered"], "unknown": counts["unknown"],
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "summary": summary, "accounts": rows})
}

func (a *Admin) handleRegisterDevices(w http.ResponseWriter, r *http.Request, userID string) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	var body struct {
		AccountIDs []string `json:"account_ids"`
		Force      bool     `json:"force"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	records, err := p.ListAccounts(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	byID := map[string]account.AccountRecord{}
	allIDs := make([]string, 0, len(records))
	for _, rec := range records {
		byID[rec.ID] = rec
		allIDs = append(allIDs, rec.ID)
	}
	targets := body.AccountIDs
	if len(targets) == 0 {
		targets = allIDs
	}
	for _, id := range targets {
		if _, ok := byID[id]; !ok {
			writeAdminError(w, http.StatusNotFound, "account not found: "+id)
			return
		}
	}
	results := make([]map[string]any, 0, len(targets))
	for _, id := range targets {
		rec := byID[id]
		device := a.deviceOf(r.Context(), p, id)
		marker := a.getSetting(r.Context(), "device:mode:"+id)
		registered := a.getSetting(r.Context(), "device:registered:"+id)
		before := deviceStatus(device, marker, registered, rec.Source)
		deviceID := ""
		if device != nil {
			deviceID = device.DeviceID
		}
		if (before == "registered" || before == "imported") && !body.Force {
			results = append(results, map[string]any{
				"account_id": id, "label": rec.Label, "username": rec.Username,
				"ok": true, "skipped": true, "device_status": before,
				"device_id": deviceID, "error": "",
			})
			continue
		}
		newID, regErr := p.RegisterAccountDevice(r.Context(), id)
		okFlag := regErr == nil && newID != ""
		if okFlag {
			deviceID = newID
		}
		errText := ""
		if regErr != nil {
			errText = truncateRunes(regErr.Error(), 200)
		}
		status := "unregistered"
		if okFlag {
			status = "registered"
		}
		results = append(results, map[string]any{
			"account_id": id, "label": rec.Label, "username": rec.Username,
			"ok": okFlag, "skipped": false, "device_status": status,
			"device_id": deviceID, "error": errText,
		})
	}
	okCount := 0
	for _, item := range results {
		if asBool(item["ok"]) {
			okCount++
		}
	}
	a.audit(userID, "account_device_register", fmt.Sprintf("%d/%d", okCount, len(results)))
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":      okCount == len(results),
		"results": results,
		"summary": map[string]any{"total": len(results), "ok": okCount, "failed": len(results) - okCount},
	})
}

func (a *Admin) exportFlatAccount(ctx context.Context, rec account.AccountRecord) map[string]any {
	var access, refresh, deviceID, machineID, publicKey, privateKey string
	var tokenExp, refreshExp int64
	if a.db != nil && a.db.Read() != nil {
		if row, err := queryRowMap(a.db.Read(),
			"SELECT token_enc, refresh_token_enc, token_expires_at, refresh_expires_at FROM account_secrets WHERE account_id = ?", rec.ID); err == nil {
			if a.box != nil {
				if enc := asString(row["token_enc"]); enc != "" {
					access, _ = a.box.Decrypt(enc)
				}
				if enc := asString(row["refresh_token_enc"]); enc != "" {
					refresh, _ = a.box.Decrypt(enc)
				}
			}
			tokenExp = asInt64(row["token_expires_at"])
			refreshExp = asInt64(row["refresh_expires_at"])
		}
		if row, err := queryRowMap(a.db.Read(),
			"SELECT private_key_enc FROM account_device_keys WHERE account_id = ?", rec.ID); err == nil && a.box != nil {
			if enc := asString(row["private_key_enc"]); enc != "" {
				privateKey, _ = a.box.Decrypt(enc)
			}
		}
	}
	var devName, devType, devModel, brand, cpuMfg, cpu, osName, osRelease, osVersion string
	if a.db != nil && a.db.Read() != nil {
		if row, err := queryRowMap(a.db.Read(),
			"SELECT device_id, machine_id, public_key, os_name, device_type, device_model, brand, cpu_manufacturer, cpu, os_release, os_version FROM account_devices WHERE account_id = ?", rec.ID); err == nil {
			deviceID = asString(row["device_id"])
			machineID = asString(row["machine_id"])
			publicKey = asString(row["public_key"])
			osName = asString(row["os_name"])
			devType = asString(row["device_type"])
			devModel = asString(row["device_model"])
			brand = asString(row["brand"])
			cpuMfg = asString(row["cpu_manufacturer"])
			cpu = asString(row["cpu"])
			osRelease = asString(row["os_release"])
			osVersion = asString(row["os_version"])
		}
	}
	if osName == "" {
		osName = devType
	}
	osInfo := osName
	if strings.Contains(strings.ToLower(osName), "win") {
		osInfo = "Windows"
	}
	if devName == "" {
		_ = devName
	}
	deviceBrand := devModel
	if deviceBrand == "" {
		deviceBrand = brand
	}
	deviceCPU := cpuMfg
	if deviceCPU == "" {
		deviceCPU = cpu
	}
	osVer := osRelease
	if osVer == "" {
		osVer = osVersion
	}
	osVerName := osVersion
	if osVerName == "" {
		osVerName = osRelease
	}
	var expires, refreshExpires any
	if tokenExp != 0 {
		expires = tokenExp * 1000
	}
	if refreshExp != 0 {
		refreshExpires = refreshExp * 1000
	}
	return map[string]any{
		"type": "oauth", "access": access, "refresh": refresh,
		"expires": expires, "refreshExpires": refreshExpires,
		"accountId": rec.Username, "uid": rec.UserID, "clientId": rec.ClientID,
		"deviceId": deviceID, "machineId": machineID,
		"devicePublicKey": publicKey, "devicePrivateKey": privateKey,
		"deviceBrand": deviceBrand, "deviceCPU": deviceCPU,
		"osInfo": osInfo, "osVersion": osVer, "osVersionName": osVerName,
		"host": rec.Host, "authHost": rec.Host, "loginType": "web_session",
	}
}

func (a *Admin) handleExportAccounts(w http.ResponseWriter, r *http.Request, userID string) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	var body struct {
		AccountIDs []string `json:"account_ids"`
		Disable    bool     `json:"disable"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	seen := map[string]bool{}
	ids := []string{}
	for _, item := range body.AccountIDs {
		id := strings.TrimSpace(item)
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		writeAdminError(w, http.StatusBadRequest, "未选择要导出的账号")
		return
	}
	records, err := p.ListAccounts(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	byID := map[string]account.AccountRecord{}
	for _, rec := range records {
		byID[rec.ID] = rec
	}
	for _, id := range ids {
		if _, ok := byID[id]; !ok {
			writeAdminError(w, http.StatusNotFound, "account not found: "+id)
			return
		}
	}
	exported := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		exported = append(exported, a.exportFlatAccount(r.Context(), byID[id]))
	}
	disabled := 0
	if body.Disable {
		for _, id := range ids {
			_ = p.SetAccountDisabled(r.Context(), id, true)
			if a.db != nil && a.db.Write() != nil {
				_, _ = a.db.Write().ExecContext(r.Context(), "UPDATE accounts SET status_reason = ? WHERE id = ?", "disabled by admin", id)
			}
			disabled++
		}
	}
	a.audit(userID, "account_export", fmt.Sprintf("%d accounts disable=%v", len(exported), body.Disable))
	filename := "many-mouth-accounts-" + time.Now().Format("20060102-150405") + ".json"
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "filename": filename, "accounts": exported,
		"exported": len(exported), "disabled": disabled,
	})
}

func (a *Admin) checkedPool(ctx context.Context, poolID string) (string, int, string) {
	poolID = strings.TrimSpace(poolID)
	if poolID != "" && !a.poolExists(ctx, poolID) {
		return "", http.StatusNotFound, "账号池不存在"
	}
	return poolID, 0, ""
}

func expandUserPath(path string) string {
	path = os.ExpandEnv(path)
	if path == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
	}
	if strings.HasPrefix(path, "~/") || strings.HasPrefix(path, "~\\") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

func (a *Admin) handleImportLocal(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	if a.cfg == nil || !a.cfg.AllowLocalImport {
		writeAdminError(w, http.StatusForbidden, "local import disabled")
		return
	}
	var body struct {
		Path   string `json:"path"`
		PoolID string `json:"pool_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	poolID, status, detail := a.checkedPool(r.Context(), body.PoolID)
	if status != 0 {
		writeAdminError(w, status, detail)
		return
	}
	type item struct {
		rec     *account.AccountRecord
		created bool
	}
	items := []item{}
	if strings.TrimSpace(body.Path) != "" {
		rec, created, err := p.ImportFromStorage(r.Context(), expandUserPath(body.Path), "cn", poolID)
		if err != nil {
			writeAdminError(w, http.StatusBadRequest, err.Error())
			return
		}
		items = append(items, item{rec: rec, created: created})
	} else {
		results, err := p.ImportLocal(r.Context(), poolID)
		if err != nil {
			writeAdminError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if len(results) == 0 {
			writeAdminError(w, http.StatusNotFound, importLocalErr)
			return
		}
		lastErr := ""
		for _, res := range results {
			if !asBool(res["ok"]) {
				if e := asString(res["error"]); e != "" {
					lastErr = e
				}
				continue
			}
			id := asString(res["account_id"])
			rec, _ := p.GetAccount(r.Context(), id)
			if rec != nil {
				items = append(items, item{rec: rec, created: asBool(res["created"])})
			}
		}
		if len(items) == 0 {
			if lastErr != "" {
				writeAdminError(w, http.StatusBadRequest, lastErr)
			} else {
				writeAdminError(w, http.StatusNotFound, importLocalErr)
			}
			return
		}
	}
	added := make([]map[string]any, 0, len(items))
	createdCount, updatedCount := 0, 0
	for _, it := range items {
		rec := it.rec
		pub := recordPublic(*rec)
		if it.created {
			createdCount++
		} else {
			updatedCount++
		}
		added = append(added, pub)
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "created": createdCount, "updated": updatedCount, "accounts": added,
	})
}

func (a *Admin) handleImportJSON(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	var body struct {
		Accounts []any  `json:"accounts"`
		PoolID   string `json:"pool_id"`
	}
	if err := adminapi.DecodeJSONLimit(r, &body, maxImportJSONBytes); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if len(body.Accounts) == 0 {
		writeAdminError(w, http.StatusBadRequest, "JSON 中没有可导入的账号")
		return
	}
	poolID, status, detail := a.checkedPool(r.Context(), body.PoolID)
	if status != 0 {
		writeAdminError(w, status, detail)
		return
	}
	raw, _ := json.Marshal(map[string]any{"accounts": body.Accounts})
	results, err := p.ImportJSON(r.Context(), raw, "", poolID)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	added := []map[string]any{}
	failed := []map[string]any{}
	createdCount, updatedCount := 0, 0
	for _, res := range results {
		idx := int(asInt64(res["index"]))
		if !asBool(res["ok"]) {
			failed = append(failed, map[string]any{"index": idx + 1, "error": asString(res["error"])})
			continue
		}
		id := asString(res["account_id"])
		rec, _ := p.GetAccount(r.Context(), id)
		if rec == nil {
			failed = append(failed, map[string]any{"index": idx + 1, "error": "account not found"})
			continue
		}
		pub := recordPublic(*rec)
		if asBool(res["created"]) {
			createdCount++
		} else {
			updatedCount++
		}
		added = append(added, pub)
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "created": createdCount, "updated": updatedCount, "failed": failed, "accounts": added,
	})
}

func (a *Admin) handleImportManual(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	var body struct {
		Token        string `json:"token"`
		RefreshToken string `json:"refresh_token"`
		UserID       string `json:"user_id"`
		Host         string `json:"host"`
		ClientID     string `json:"client_id"`
		Label        string `json:"label"`
		Username     string `json:"username"`
		PoolID       string `json:"pool_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	poolID, status, detail := a.checkedPool(r.Context(), body.PoolID)
	if status != 0 {
		writeAdminError(w, status, detail)
		return
	}
	token := strings.TrimSpace(body.Token)
	refreshToken := strings.TrimSpace(body.RefreshToken)
	userID := strings.TrimSpace(body.UserID)
	clientID := strings.TrimSpace(body.ClientID)
	if clientID == "" && a.cfg != nil {
		clientID = a.cfg.TraeClientID
	}
	host := strings.TrimSpace(body.Host)
	if host == "" && a.cfg != nil {
		host = a.cfg.TraeAuthHost
	}
	var tokenExp, refreshExp int64
	if token == "" && refreshToken != "" {
		exchanged, err := account.ExchangeRefreshToken(r.Context(), refreshToken, account.ExchangeOptions{
			ClientID: clientID, UserID: userID, Host: host, HTTPClient: http.DefaultClient,
		})
		if err != nil {
			writeAdminError(w, http.StatusBadRequest, err.Error())
			return
		}
		token = exchanged.Token
		refreshToken = exchanged.RefreshToken
		if userID == "" {
			userID = exchanged.UserID
		}
		tokenExp = exchanged.TokenExpiresAt
		refreshExp = exchanged.RefreshExpiresAt
	}
	if token == "" {
		writeAdminError(w, http.StatusBadRequest, "token or refresh_token is required")
		return
	}
	if userID == "" {
		userID = security.JWTUserID(token)
	}
	if userID == "" {
		writeAdminError(w, http.StatusBadRequest, "cannot determine user id from token")
		return
	}
	if tokenExp == 0 {
		if exp := security.JWTExpiry(token); exp != nil {
			tokenExp = *exp
		}
	}
	appVer, ideVer, ideCode := "", "", ""
	if a.cfg != nil {
		appVer, ideVer, ideCode = a.cfg.LoginAppVersion, a.cfg.IDEVersion, a.cfg.IDEVersionCode
	}
	device := account.BuildDevice(appVer, ideVer, ideCode, "", "")
	rec, created, err := p.ImportManual(r.Context(), account.ManualAccount{
		UserID: userID, Token: token, RefreshToken: refreshToken, Host: host, ClientID: clientID,
		Label: body.Label, Username: body.Username, TokenExpiresAt: tokenExp, RefreshExpiresAt: refreshExp,
		Device: &device,
	}, poolID)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	createdInt := 0
	if created {
		createdInt = 1
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "created": createdInt, "account": recordPublic(*rec)})
}

func (a *Admin) handleImportCode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	var body struct {
		TTL    *int   `json:"ttl"`
		PoolID string `json:"pool_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	poolID, status, detail := a.checkedPool(r.Context(), body.PoolID)
	if status != 0 {
		writeAdminError(w, status, detail)
		return
	}
	ttl := 600
	if a.cfg != nil && a.cfg.ImportCodeTTL > 0 {
		ttl = a.cfg.ImportCodeTTL
	}
	if body.TTL != nil {
		if *body.TTL < 30 || *body.TTL > config.SecondsPerDay {
			writeAdminError(w, http.StatusBadRequest, "ttl must be between 30 and 86400")
			return
		}
		ttl = *body.TTL
	}
	code, expiresAt, err := p.CreateImportCode(r.Context(), "admin", ttl, poolID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	relay := a.relayBase(r)
	if a.isLocalRequest(r) {
		importhandoff.Write(a.cfg, code, expiresAt, relay)
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "code": code, "expires_at": expiresAt, "relay": relay,
		"bundle_url":   relay + "/public/helper/bundle?code=" + code,
		"oneclick_url": relay + "/public/helper/oneclick.bat?code=" + code,
		"command":      fmt.Sprintf("start_login.bat \"%s\" \"%s\"", relay, code),
	})
}

func (a *Admin) handleCloseImportCode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	if err := p.RevokeImportCodes(r.Context()); err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	importhandoff.Clear(a.cfg, "")
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *Admin) handleAccountDetail(w http.ResponseWriter, r *http.Request, accountID string) {
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	rec, err := p.GetAccount(r.Context(), accountID)
	if err != nil || rec == nil {
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	var dev any
	if device := a.ensureLocalDevice(r.Context(), p, accountID); device != nil {
		dev = deviceToMap(*device)
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "account": recordPublic(*rec), "device": dev})
}

func deepCloneJSONMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	for key, value := range src {
		out[key] = deepCloneJSONValue(value)
	}
	return out
}

func deepCloneJSONValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		return deepCloneJSONMap(v)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = deepCloneJSONValue(item)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(v))
		for i, item := range v {
			out[i] = deepCloneJSONMap(item)
		}
		return out
	default:
		return value
	}
}

func stripRawFromCatalog(catalog map[string]any) {
	if catalog == nil {
		return
	}
	groups, _ := catalog["groups"].(map[string]any)
	for _, rawGroup := range groups {
		group, ok := rawGroup.(map[string]any)
		if !ok {
			continue
		}
		models, _ := group["models"].([]any)
		for _, rawModel := range models {
			if model, ok := rawModel.(map[string]any); ok {
				delete(model, "raw")
			}
		}
	}
}

func (a *Admin) catalogWithMeta(ctx context.Context, p *trae.Provider) map[string]any {
	catalog, err := p.GetModelCatalog(ctx, "")
	if err != nil || catalog == nil {
		catalog = map[string]any{"groups": map[string]any{}}
	} else {
		// 管理端会删除嵌套 raw 字段，先深拷贝，避免污染 Provider 共享的目录缓存。
		catalog = deepCloneJSONMap(catalog)
	}
	if _, ok := catalog["groups"]; !ok {
		catalog["groups"] = map[string]any{}
	}
	if _, ok := catalog["errors"]; !ok {
		catalog["errors"] = map[string]any{}
	}
	count := 0
	if groups, ok := catalog["groups"].(map[string]any); ok {
		for _, rawGroup := range groups {
			if group, ok := rawGroup.(map[string]any); ok {
				count += int(asInt64(group["model_count"]))
			}
		}
	}
	catalog["model_count"] = count
	if _, ok := catalog["fetched_at"]; !ok {
		fetched := int64(0)
		if a.db != nil && a.db.Read() != nil {
			var v int64
			if a.db.Read().QueryRowContext(ctx, "SELECT COALESCE(MAX(fetched_at), 0) FROM model_catalog_snapshot").Scan(&v) == nil {
				fetched = v
			}
		}
		if fetched == 0 {
			fetched = time.Now().Unix()
		}
		catalog["fetched_at"] = fetched
	}
	return catalog
}

func (a *Admin) hasCatalogSnapshot(ctx context.Context) bool {
	if a.db == nil || a.db.Read() == nil {
		return false
	}
	var n int
	if err := a.db.Read().QueryRowContext(ctx, "SELECT COUNT(*) FROM model_catalog_snapshot").Scan(&n); err != nil {
		return false
	}
	return n > 0
}

func (a *Admin) handleAccountModels(w http.ResponseWriter, r *http.Request, accountID string) {
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	rec, err := p.GetAccount(r.Context(), accountID)
	if err != nil || rec == nil {
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	refresh := strings.TrimSpace(r.URL.Query().Get("refresh"))
	if refresh != "" && refresh != "0" && refresh != "false" {
		a.refreshAccountModels(w, r, p, rec)
		return
	}
	if !a.hasCatalogSnapshot(r.Context()) {
		writeAdminError(w, http.StatusNotFound, "model catalog unavailable")
		return
	}
	catalog := a.catalogWithMeta(r.Context(), p)
	stripRawFromCatalog(catalog)
	adminapi.WriteJSON(w, http.StatusOK, catalog)
}

type accountCatalogRefresher interface {
	RefreshCatalogForAccount(ctx context.Context, accountID string, force bool) (map[string]any, error)
}

func (a *Admin) refreshAccountModels(w http.ResponseWriter, r *http.Request, p *trae.Provider, rec *account.AccountRecord) {
	var catalog map[string]any
	var err error
	if refresher, ok := any(p).(accountCatalogRefresher); ok {
		catalog, err = refresher.RefreshCatalogForAccount(r.Context(), rec.ID, false)
	} else {
		catalog, err = p.RefreshCatalog(r.Context(), false)
	}
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	if catalog == nil {
		catalog = a.catalogWithMeta(r.Context(), p)
	} else {
		catalog = deepCloneJSONMap(catalog)
	}
	stripRawFromCatalog(catalog)
	adminapi.WriteJSON(w, http.StatusOK, catalog)
}

func (a *Admin) handleAccountModelsRefresh(w http.ResponseWriter, r *http.Request, accountID string) {
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	rec, err := p.GetAccount(r.Context(), accountID)
	if err != nil || rec == nil {
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	a.refreshAccountModels(w, r, p, rec)
}

func (a *Admin) handleAccountEvents(w http.ResponseWriter, r *http.Request, accountID string) {
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	rec, err := p.GetAccount(r.Context(), accountID)
	if err != nil || rec == nil {
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	_ = rec
	q := r.URL.Query()
	limit := 50
	if n, err := strconv.Atoi(q.Get("limit")); err == nil {
		limit = n
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 1000 {
		limit = 1000
	}
	before := int64(0)
	if n, err := strconv.ParseInt(q.Get("before"), 10, 64); err == nil {
		before = n
	}
	category := strings.TrimSpace(q.Get("category"))
	rows, err := p.AccountEvents(r.Context(), accountID, limit+1, before, category)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	counts, _ := p.AccountEventCounts(r.Context(), accountID)
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	events := make([]map[string]any, 0, len(rows))
	for _, ev := range rows {
		events = append(events, map[string]any{
			"id": ev.ID, "event": ev.Event, "detail": ev.Detail, "created_at": ev.CreatedAt,
		})
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "events": events, "counts": counts, "has_more": hasMore})
}

func (a *Admin) handleAccountRefresh(w http.ResponseWriter, r *http.Request, userID, accountID string) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	rec, err := p.GetAccount(r.Context(), accountID)
	if err != nil || rec == nil {
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	if rec.Status == account.StatusDisabled {
		a.audit(userID, "account_refresh", accountID)
		pub := recordPublic(*rec)
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "skipped": true, "message": "disabled", "account": pub,
		})
		return
	}
	if a.cfg != nil && !a.cfg.TokenRefreshEnabled {
		a.audit(userID, "account_refresh", accountID)
		pub := recordPublic(*rec)
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "skipped": true, "message": "token refresh disabled", "account": pub,
		})
		return
	}
	result, err := p.RefreshAccountToken(r.Context(), accountID, true)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.audit(userID, "account_refresh", accountID)
	latest, _ := p.GetAccount(r.Context(), accountID)
	var accountOut any
	if latest != nil {
		accountOut = recordPublic(*latest)
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": result.OK, "skipped": result.Skipped, "message": result.Message, "account": accountOut,
	})
}

func (a *Admin) handleAccountTest(w http.ResponseWriter, r *http.Request, accountID string) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	rec, err := p.GetAccount(r.Context(), accountID)
	if err != nil || rec == nil {
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	// 账号测试的临期刷新与 main.py test_account 一致，经刷新器门控（关闭开关时不换新令牌）。
	if (a.cfg == nil || a.cfg.TokenRefreshEnabled) && rec.TokenExpiresAt > 0 && rec.TokenExpiresAt <= time.Now().Unix()+60 && rec.HasRefreshToken {
		_, _ = p.RefreshAccountToken(r.Context(), accountID, false)
		if updated, _ := p.GetAccount(r.Context(), accountID); updated != nil {
			rec = updated
		}
	}
	a.ensureLocalDevice(r.Context(), p, accountID)
	result, err := p.TestAccount(r.Context(), accountID)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !asBool(result["ok"]) && a.db != nil && a.db.Write() != nil {
		_, _ = a.db.Write().ExecContext(r.Context(),
			"UPDATE accounts SET last_error = ?, updated_at = ? WHERE id = ?",
			accountTestFailureMessage(result), time.Now().Unix(), accountID)
	}
	latest, _ := p.GetAccount(r.Context(), accountID)
	if latest == nil {
		latest = rec
	}
	pub := recordPublic(*latest)
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "result": result, "account": pub})
}

// accountTestFailureMessage 取账号测试结果里的真实失败原因，没有时用技术兜底。
func accountTestFailureMessage(result map[string]any) string {
	for _, key := range []string{"message", "error"} {
		if msg := strings.TrimSpace(asString(result[key])); msg != "" {
			return msg
		}
	}
	const keys = 2
	parts := make([]string, 0, keys)
	for _, key := range []string{"web", "ide"} {
		sub, _ := result[key].(map[string]any)
		if msg := strings.TrimSpace(asString(sub["error"])); msg != "" {
			parts = append(parts, msg)
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, "; ")
	}
	return "account test failed"
}

func (a *Admin) handleAccountDisable(w http.ResponseWriter, r *http.Request, userID, accountID string, disable bool) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	rec, err := p.GetAccount(r.Context(), accountID)
	if err != nil || rec == nil {
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	if !disable && a.poolDisabled(r.Context(), rec.PoolID) {
		writeAdminError(w, http.StatusConflict, adminapi.PoolDisabledEnableMessage)
		return
	}
	if err := p.SetAccountDisabled(r.Context(), accountID, disable); err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if disable && a.db != nil && a.db.Write() != nil {
		_, _ = a.db.Write().ExecContext(r.Context(), "UPDATE accounts SET status_reason = ? WHERE id = ?", "disabled by admin", accountID)
	}
	action := "account_enable"
	if disable {
		action = "account_disable"
	}
	a.audit(userID, action, accountID)
	latest, _ := p.GetAccount(r.Context(), accountID)
	if latest == nil {
		latest = rec
	}
	pub := recordPublic(*latest)
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "account": pub})
}

func (a *Admin) handleAccountPatch(w http.ResponseWriter, r *http.Request, userID, accountID string) {
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	rec, err := p.GetAccount(r.Context(), accountID)
	if err != nil || rec == nil {
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	var body struct {
		Label                *string `json:"label"`
		Note                 *string `json:"note"`
		Disabled             *bool   `json:"disabled"`
		ConcurrencyLimit     *int    `json:"concurrency_limit"`
		ModelRequestsEnabled *bool   `json:"model_requests_enabled"`
		PoolID               *string `json:"pool_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	update := trae.AccountUpdate{}
	if body.Label != nil {
		v := strings.TrimSpace(*body.Label)
		update.Label = &v
	}
	if body.Note != nil {
		v := strings.TrimSpace(*body.Note)
		update.Note = &v
	}
	if body.ConcurrencyLimit != nil {
		if *body.ConcurrencyLimit < 1 || *body.ConcurrencyLimit > 32 {
			writeAdminError(w, http.StatusBadRequest, "concurrency_limit must be between 1 and 32")
			return
		}
		update.ConcurrencyLimit = body.ConcurrencyLimit
	}
	if body.ModelRequestsEnabled != nil {
		update.ModelRequests = body.ModelRequestsEnabled
	}
	targetPool := rec.PoolID
	if body.PoolID != nil {
		poolID, status, detail := a.checkedPool(r.Context(), *body.PoolID)
		if status != 0 {
			writeAdminError(w, status, detail)
			return
		}
		update.PoolID = &poolID
		targetPool = poolID
	}
	// 由号池管理停用的账号（所在号池已停用）不支持单个启用，要先移出该号池。
	enabling := (body.Disabled != nil && !*body.Disabled) || (body.ModelRequestsEnabled != nil && *body.ModelRequestsEnabled)
	if enabling && a.poolDisabled(r.Context(), targetPool) {
		writeAdminError(w, http.StatusConflict, adminapi.PoolDisabledEnableMessage)
		return
	}
	if err := p.UpdateAccount(r.Context(), accountID, update); err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if body.Disabled != nil {
		if err := p.SetAccountDisabled(r.Context(), accountID, *body.Disabled); err != nil {
			writeAdminError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if *body.Disabled && a.db != nil && a.db.Write() != nil {
			_, _ = a.db.Write().ExecContext(r.Context(), "UPDATE accounts SET status_reason = ? WHERE id = ?", "disabled by admin", accountID)
		}
	}
	a.audit(userID, "account_update", accountID)
	latest, _ := p.GetAccount(r.Context(), accountID)
	if latest == nil {
		latest = rec
	}
	pub := recordPublic(*latest)
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "account": pub})
}

func (a *Admin) handleAccountDelete(w http.ResponseWriter, r *http.Request, userID, accountID string) {
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	rec, err := p.GetAccount(r.Context(), accountID)
	if err != nil || rec == nil {
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	if err := p.DeleteAccount(r.Context(), accountID, "admin"); err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.audit(userID, "account_delete", accountID)
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- 账号池 ---

func parsePoolIDs(raw string) map[string]string {
	out := map[string]string{}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return out
	}
	var parsed map[string]string
	if json.Unmarshal([]byte(raw), &parsed) != nil {
		return out
	}
	for k, v := range parsed {
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if k != "" && v != "" {
			out[k] = v
		}
	}
	return out
}

func marshalPoolIDs(ids map[string]string) string {
	if len(ids) == 0 {
		return ""
	}
	body, err := json.Marshal(ids)
	if err != nil {
		return ""
	}
	return string(body)
}

func keyUsesPool(row map[string]any, poolID string) bool {
	if strings.TrimSpace(asString(row["pool_id"])) == poolID {
		return true
	}
	for _, id := range parsePoolIDs(asString(row["pool_ids"])) {
		if id == poolID {
			return true
		}
	}
	return false
}

func (a *Admin) poolKeyCounts(ctx context.Context) map[string]int64 {
	counts := map[string]int64{}
	if a.db == nil || a.db.Read() == nil {
		return counts
	}
	rows, err := queryRowsMap(a.db.Read(), "SELECT pool_id, pool_ids FROM api_keys")
	if err != nil {
		return counts
	}
	for _, row := range rows {
		if id := strings.TrimSpace(asString(row["pool_id"])); id != "" {
			counts[id]++
		}
		for _, id := range parsePoolIDs(asString(row["pool_ids"])) {
			counts[id]++
		}
	}
	return counts
}

func (a *Admin) countKeysUsingPool(ctx context.Context, poolID string) int64 {
	if a.db == nil || a.db.Read() == nil {
		return 0
	}
	rows, err := queryRowsMap(a.db.Read(), "SELECT pool_id, pool_ids FROM api_keys")
	if err != nil {
		return 0
	}
	var n int64
	for _, row := range rows {
		if keyUsesPool(row, poolID) {
			n++
		}
	}
	return n
}

// poolDisableMode 返回号池停用方式：停用时为 checkin_only（仅签到停用）或 full（完整停用），启用时为空串。
func poolDisableMode(row map[string]any) string {
	if !asBool(row["disabled"]) {
		return ""
	}
	if asString(row["disable_mode"]) == "full" {
		return "full"
	}
	return "checkin_only"
}

func poolPublic(row map[string]any) map[string]any {
	if row == nil {
		return map[string]any{}
	}
	checkin := true
	if v, ok := row["checkin_enabled"]; ok {
		checkin = asBool(v)
	}
	provider := asString(row["provider"])
	if provider == "" {
		provider = "trae"
	}
	return map[string]any{
		"id": asString(row["id"]), "name": asString(row["name"]), "note": asString(row["note"]),
		"sort_order": asInt64(row["sort_order"]), "created_at": asInt64(row["created_at"]),
		"updated_at": asInt64(row["updated_at"]), "checkin_enabled": checkin, "provider": provider,
		"disabled": asBool(row["disabled"]), "disable_mode": poolDisableMode(row),
	}
}

func (a *Admin) handlePools(w http.ResponseWriter, r *http.Request, userID string) {
	switch r.Method {
	case http.MethodGet:
		pools := []map[string]any{}
		if a.db != nil && a.db.Read() != nil {
			accountCount := map[string]int64{}
			if rows, err := queryRowsMap(a.db.Read(), "SELECT pool_id, COUNT(*) AS n FROM accounts WHERE pool_id <> '' GROUP BY pool_id"); err == nil {
				for _, row := range rows {
					accountCount[asString(row["pool_id"])] = asInt64(row["n"])
				}
			}
			keyCount := a.poolKeyCounts(r.Context())
			if rows, err := queryRowsMap(a.db.Read(), "SELECT * FROM account_pools WHERE COALESCE(NULLIF(provider, ''), 'trae') = 'trae' ORDER BY sort_order ASC, created_at ASC"); err == nil {
				for _, row := range rows {
					p := poolPublic(row)
					p["account_count"] = accountCount[asString(row["id"])]
					p["key_count"] = keyCount[asString(row["id"])]
					pools = append(pools, p)
				}
			}
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "pools": pools})
	case http.MethodPost:
		var body struct {
			Name string `json:"name"`
			Note string `json:"note"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		name := truncateRunes(strings.TrimSpace(body.Name), 40)
		if name == "" {
			writeAdminError(w, http.StatusBadRequest, "账号池名称不能为空")
			return
		}
		note := truncateRunes(strings.TrimSpace(body.Note), 200)
		if a.db == nil || a.db.Read() == nil || a.db.Write() == nil {
			writeAdminError(w, http.StatusInternalServerError, "database unavailable")
			return
		}
		if _, err := queryRowMap(a.db.Read(), "SELECT 1 FROM account_pools WHERE name = ? AND COALESCE(NULLIF(provider, ''), 'trae') = 'trae'", name); err == nil {
			writeAdminError(w, http.StatusBadRequest, "账号池名称已存在")
			return
		}
		now := time.Now().Unix()
		poolID := "pool_" + security.NewToken(8)
		if poolID == "pool_" {
			poolID = "pool_" + randomID()
		}
		nextOrder := int64(0)
		if row, err := queryRowMap(a.db.Read(), "SELECT COALESCE(MAX(sort_order), -1) + 1 AS n FROM account_pools WHERE COALESCE(NULLIF(provider, ''), 'trae') = 'trae'"); err == nil {
			nextOrder = asInt64(row["n"])
		}
		if _, err := a.db.Write().ExecContext(r.Context(),
			"INSERT INTO account_pools(id, name, note, sort_order, created_at, updated_at, provider) VALUES(?,?,?,?,?,?,'trae')",
			poolID, name, note, nextOrder, now, now); err != nil {
			writeAdminError(w, http.StatusInternalServerError, "账号池创建失败")
			return
		}
		a.audit(userID, "pool_create", poolID+" "+name)
		row, _ := queryRowMap(a.db.Read(), "SELECT * FROM account_pools WHERE id = ?", poolID)
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "pool": poolPublic(row)})
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// poolDisabled 判断账号池是否存在且处于停用状态。
func (a *Admin) poolDisabled(ctx context.Context, poolID string) bool {
	if poolID == "" || a.db == nil || a.db.Read() == nil {
		return false
	}
	row, err := queryRowMap(a.db.Read(), "SELECT disabled FROM account_pools WHERE id = ?", poolID)
	if err != nil {
		return false
	}
	return asBool(row["disabled"])
}

// handlePoolOrder 保存账号池的展示顺序（只对 Trae 号池生效）。
func (a *Admin) handlePoolOrder(w http.ResponseWriter, r *http.Request, userID string) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if a.db == nil || a.db.Read() == nil || a.db.Write() == nil {
		writeAdminError(w, http.StatusInternalServerError, "database unavailable")
		return
	}
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	rows, err := queryRowsMap(a.db.Read(), "SELECT id FROM account_pools WHERE COALESCE(NULLIF(provider, ''), 'trae') = 'trae' ORDER BY sort_order ASC, created_at ASC")
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	existing := make([]string, 0, len(rows))
	for _, row := range rows {
		existing = append(existing, asString(row["id"]))
	}
	ordered := adminapi.OrderIDs(existing, body.IDs)
	now := time.Now().Unix()
	tx, err := a.db.Write().BeginTx(r.Context(), nil)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() { _ = tx.Rollback() }()
	for index, id := range ordered {
		if _, err := tx.ExecContext(r.Context(), "UPDATE account_pools SET sort_order = ?, updated_at = ? WHERE id = ?", index, now, id); err != nil {
			writeAdminError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.audit(userID, "pool_reorder", fmt.Sprintf("%d pools", len(ordered)))
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "order": ordered})
}

func (a *Admin) handlePoolPatch(w http.ResponseWriter, r *http.Request, userID, poolID string) {
	if a.db == nil || a.db.Read() == nil || a.db.Write() == nil {
		writeAdminError(w, http.StatusInternalServerError, "database unavailable")
		return
	}
	if _, err := queryRowMap(a.db.Read(), "SELECT id FROM account_pools WHERE id = ? AND COALESCE(NULLIF(provider, ''), 'trae') = 'trae'", poolID); err != nil {
		writeAdminError(w, http.StatusNotFound, "账号池不存在")
		return
	}
	var body struct {
		Name           *string `json:"name"`
		Note           *string `json:"note"`
		CheckinEnabled *bool   `json:"checkin_enabled"`
		Disabled       *bool   `json:"disabled"`
		DisableMode    *string `json:"disable_mode"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if body.DisableMode != nil {
		mode := strings.TrimSpace(*body.DisableMode)
		if mode != "" && mode != "checkin_only" && mode != "full" {
			writeAdminError(w, http.StatusBadRequest, "disable_mode 只支持 checkin_only / full")
			return
		}
	}
	sets := []string{}
	args := []any{}
	if body.Name != nil {
		name := truncateRunes(strings.TrimSpace(*body.Name), 40)
		if name == "" {
			writeAdminError(w, http.StatusBadRequest, "账号池名称不能为空")
			return
		}
		if _, err := queryRowMap(a.db.Read(), "SELECT 1 FROM account_pools WHERE name = ? AND id <> ? AND COALESCE(NULLIF(provider, ''), 'trae') = 'trae'", name, poolID); err == nil {
			writeAdminError(w, http.StatusBadRequest, "账号池名称已存在")
			return
		}
		sets = append(sets, "name = ?")
		args = append(args, name)
	}
	if body.Note != nil {
		sets = append(sets, "note = ?")
		args = append(args, truncateRunes(strings.TrimSpace(*body.Note), 200))
	}
	if body.CheckinEnabled != nil {
		v := 0
		if *body.CheckinEnabled {
			v = 1
		}
		sets = append(sets, "checkin_enabled = ?")
		args = append(args, v)
	}
	if body.Disabled != nil {
		if *body.Disabled {
			mode := "checkin_only"
			if body.DisableMode != nil && strings.TrimSpace(*body.DisableMode) == "full" {
				mode = "full"
			}
			sets = append(sets, "disabled = ?", "disable_mode = ?")
			args = append(args, 1, mode)
		} else {
			sets = append(sets, "disabled = ?", "disable_mode = ?")
			args = append(args, 0, "")
			egress.ResetPoolFailures("trae", poolID)
		}
	} else if body.DisableMode != nil && strings.TrimSpace(*body.DisableMode) != "" {
		sets = append(sets, "disable_mode = ?")
		args = append(args, strings.TrimSpace(*body.DisableMode))
	}
	if len(sets) > 0 {
		sets = append(sets, "updated_at = ?")
		args = append(args, time.Now().Unix(), poolID)
		if _, err := a.db.Write().ExecContext(r.Context(), "UPDATE account_pools SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...); err != nil {
			writeAdminError(w, http.StatusInternalServerError, "failed to update pool")
			return
		}
	}
	a.audit(userID, "pool_update", poolID)
	row, _ := queryRowMap(a.db.Read(), "SELECT * FROM account_pools WHERE id = ?", poolID)
	var out any
	if row != nil {
		out = poolPublic(row)
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "pool": out})
}

func (a *Admin) handlePoolDelete(w http.ResponseWriter, r *http.Request, userID, poolID string) {
	if a.db == nil || a.db.Read() == nil || a.db.Write() == nil {
		writeAdminError(w, http.StatusInternalServerError, "database unavailable")
		return
	}
	if _, err := queryRowMap(a.db.Read(), "SELECT id FROM account_pools WHERE id = ? AND COALESCE(NULLIF(provider, ''), 'trae') = 'trae'", poolID); err != nil {
		writeAdminError(w, http.StatusNotFound, "账号池不存在")
		return
	}
	if used := a.countKeysUsingPool(r.Context(), poolID); used > 0 {
		writeAdminError(w, http.StatusConflict, fmt.Sprintf("仍有 %d 个密钥在使用这个账号池，先给它们换池或改为全部账号", used))
		return
	}
	res, _ := a.db.Write().ExecContext(r.Context(), "UPDATE accounts SET pool_id = '', updated_at = ? WHERE pool_id = ?", time.Now().Unix(), poolID)
	moved := int64(0)
	if res != nil {
		moved, _ = res.RowsAffected()
	}
	_, _ = a.db.Write().ExecContext(r.Context(), "DELETE FROM account_pools WHERE id = ?", poolID)
	a.audit(userID, "pool_delete", fmt.Sprintf("%s accounts=%d", poolID, moved))
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "moved": moved})
}
