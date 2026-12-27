package admin

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/egress"
	"github.com/many-mouth/many-mouth/internal/core/importhandoff"
	"github.com/many-mouth/many-mouth/internal/core/oneclick"
	"github.com/many-mouth/many-mouth/internal/core/security"
)

func (a *Admin) checkImportCode(ctx context.Context, code string) *int64 {
	if code == "" || a.db == nil || a.db.Read() == nil {
		return nil
	}
	var expires int64
	err := a.db.Read().QueryRowContext(ctx,
		"SELECT expires_at FROM import_codes WHERE code_hash = ? AND used_at IS NULL AND expires_at > ?",
		security.HashToken(code), time.Now().Unix()).Scan(&expires)
	if err != nil {
		return nil
	}
	return &expires
}

func (a *Admin) importCodePool(ctx context.Context, code string) string {
	if code == "" || a.db == nil || a.db.Read() == nil {
		return ""
	}
	var pool string
	if err := a.db.Read().QueryRowContext(ctx,
		"SELECT COALESCE(pool_id, '') FROM import_codes WHERE code_hash = ?", security.HashToken(code)).Scan(&pool); err != nil {
		return ""
	}
	return pool
}

func (a *Admin) consumeImportCode(ctx context.Context, code string) bool {
	if code == "" || a.db == nil || a.db.Write() == nil {
		return false
	}
	now := time.Now().Unix()
	res, err := a.db.Write().ExecContext(ctx,
		"UPDATE import_codes SET used_at = ? WHERE code_hash = ? AND used_at IS NULL AND expires_at > ?",
		now, security.HashToken(code), now)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

func (a *Admin) handlePublicImportCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		ImportCode string `json:"import_code"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	expires := a.checkImportCode(r.Context(), body.ImportCode)
	if expires == nil {
		writeAdminError(w, http.StatusForbidden, "导入码无效、已使用或已过期")
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "expires_at": *expires})
}

func pickMapString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := m[key]; ok && v != nil {
			if s := asString(v); s != "" {
				return s
			}
		}
	}
	return ""
}

func pickMapInt(m map[string]any, keys ...string) int {
	for _, key := range keys {
		if v, ok := m[key]; ok && v != nil {
			return int(asInt64(v))
		}
	}
	return 0
}

func pickMapFloat(m map[string]any, keys ...string) float64 {
	for _, key := range keys {
		if v, ok := m[key]; ok && v != nil {
			return asFloat(v)
		}
	}
	return 0
}

func deviceFromMap(m map[string]any) account.DeviceProfile {
	if m == nil {
		m = map[string]any{}
	}
	return account.DeviceProfile{
		MachineID:          pickMapString(m, "machine_id", "machineId"),
		DeviceID:           pickMapString(m, "device_id", "deviceId"),
		Brand:              pickMapString(m, "brand"),
		CPU:                pickMapString(m, "cpu"),
		DeviceType:         pickMapString(m, "device_type", "deviceType"),
		OSVersion:          pickMapString(m, "os_version", "osVersion"),
		AppVersion:         pickMapString(m, "app_version", "appVersion"),
		IDEVersion:         pickMapString(m, "ide_version", "ideVersion"),
		IDEVersionCode:     pickMapString(m, "ide_version_code", "ideVersionCode"),
		WebID:              pickMapString(m, "web_id", "webId"),
		DeviceName:         pickMapString(m, "device_name", "deviceName"),
		DeviceModel:        pickMapString(m, "device_model", "deviceModel"),
		DeviceManufacturer: pickMapString(m, "device_manufacturer", "deviceManufacturer"),
		CPUManufacturer:    pickMapString(m, "cpu_manufacturer", "cpuManufacturer"),
		CPUBrand:           pickMapString(m, "cpu_brand", "cpuBrand"),
		CPUModel:           pickMapString(m, "cpu_model", "cpuModel"),
		CPUFamily:          pickMapString(m, "cpu_family", "cpuFamily"),
		CPUStepping:        pickMapString(m, "cpu_stepping", "cpuStepping"),
		CPUSpeed:           pickMapFloat(m, "cpu_speed", "cpuSpeed"),
		CPUCount:           pickMapInt(m, "cpu_count", "cpuCount"),
		Memory:             int64(pickMapFloat(m, "memory")),
		OSName:             pickMapString(m, "os_name", "osName"),
		OSRelease:          pickMapString(m, "os_release", "osRelease"),
		OSKernel:           pickMapString(m, "os_kernel", "osKernel"),
		Platform:           pickMapString(m, "platform"),
		PlatformCode:       pickMapString(m, "platform_code", "platformCode"),
		DeviceClass:        pickMapString(m, "device_class", "deviceClass"),
		ScreenWidth:        pickMapInt(m, "screen_width", "screenWidth"),
		ScreenHeight:       pickMapInt(m, "screen_height", "screenHeight"),
		Language:           pickMapString(m, "language"),
		PublicKey:          pickMapString(m, "public_key", "publicKey"),
		PrivateKeyPEM:      pickMapString(m, "private_key_pem", "privateKeyPem"),
	}
}

func (a *Admin) handlePublicRegisterDevice(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		ImportCode string         `json:"import_code"`
		Device     map[string]any `json:"device"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if a.checkImportCode(r.Context(), body.ImportCode) == nil {
		writeAdminError(w, http.StatusForbidden, "导入码无效或已过期")
		return
	}
	appVer, ideVer, ideCode := "", "", ""
	if a.cfg != nil {
		appVer, ideVer, ideCode = a.cfg.LoginAppVersion, a.cfg.IDEVersion, a.cfg.IDEVersionCode
	}
	device := deviceFromMap(body.Device)
	normalized := account.NormalizeDevice(&device, appVer, ideVer, ideCode)
	deviceID, err := account.RegisterDevice(r.Context(), normalized, http.DefaultClient)
	if err != nil {
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": false, "error": truncateRunes(err.Error(), 200)})
		return
	}
	if deviceID == "" {
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "empty device id"})
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "device_id": deviceID})
}

func callbackTruthy(m map[string]any, key string) bool {
	v, ok := m[key]
	if !ok || v == nil {
		return false
	}
	switch x := v.(type) {
	case string:
		return x != ""
	case bool:
		return x
	case float64:
		return x != 0
	default:
		return true
	}
}

func (a *Admin) handlePublicImportOAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	var body struct {
		ImportCode    string         `json:"import_code"`
		Callback      map[string]any `json:"callback"`
		Device        map[string]any `json:"device"`
		ClientID      string         `json:"client_id"`
		AuthURL       string         `json:"auth_url"`
		LoginTraceID  string         `json:"login_trace_id"`
		HelperVersion string         `json:"helper_version"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	callback := map[string]any{}
	for k, v := range body.Callback {
		callback[k] = v
	}
	if body.LoginTraceID != "" {
		if _, exists := callback["login_trace_id"]; !exists {
			callback["login_trace_id"] = body.LoginTraceID
		}
	}
	trace := asString(callback["login_trace_id"])
	if trace == "" {
		trace = body.LoginTraceID
	}
	if trace != "" && body.LoginTraceID != "" && trace != body.LoginTraceID {
		writeAdminError(w, http.StatusBadRequest, "login_trace_id mismatch")
		return
	}
	poolID := a.importCodePool(r.Context(), body.ImportCode)
	if !a.consumeImportCode(r.Context(), body.ImportCode) {
		writeAdminError(w, http.StatusForbidden, "导入码无效、已使用或已过期")
		return
	}
	importhandoff.Clear(a.cfg, body.ImportCode)
	usedAuthCode := callbackTruthy(callback, "authCodeInfo") || callbackTruthy(callback, "authcodeinfo") ||
		callbackTruthy(callback, "authCode") || callbackTruthy(callback, "code")
	var rec *account.AccountRecord
	var created bool
	var importErr error
	if clientID := strings.TrimSpace(body.ClientID); clientID != "" {
		if usedAuthCode {
			// 授权码回调的令牌绑定登录设备：把显式 client_id 注入回调后走
			// ImportFromOAuth 的 keep_device 路径，避免 ImportManual 重新注册模拟设备覆盖 device_id。
			callbackWithClient := make(map[string]any, len(callback)+1)
			for k, v := range callback {
				callbackWithClient[k] = v
			}
			hasClient := false
			for _, key := range []string{"clientID", "clientId", "client_id"} {
				if v, ok := callbackWithClient[key]; ok && asString(v) != "" {
					hasClient = true
					break
				}
			}
			if !hasClient {
				callbackWithClient["client_id"] = clientID
			}
			rec, created, importErr = p.ImportFromOAuth(r.Context(), callbackWithClient, body.Device, poolID)
		} else {
			// 请求体显式给的 client_id 作为默认值覆盖配置（回调内自带 client_id 优先）
			authHost, appVer, ideVer, ideCode := "", "", "", ""
			if a.cfg != nil {
				authHost, appVer, ideVer, ideCode = a.cfg.TraeAuthHost, a.cfg.LoginAppVersion, a.cfg.IDEVersion, a.cfg.IDEVersionCode
			}
			imported, err := account.ImportFromCallback(r.Context(), callback, account.CallbackOptions{
				DeviceData: body.Device, DefaultClientID: clientID, DefaultHost: authHost,
				AppVersion: appVer, IDEVersion: ideVer, IDEVersionCode: ideCode,
				HTTPClient: egress.NewHTTPClient(30 * time.Second),
			})
			if err != nil {
				writeAdminError(w, http.StatusBadRequest, err.Error())
				return
			}
			rec, created, importErr = p.ImportManual(r.Context(), imported.Profile, poolID)
		}
	} else if usedAuthCode {
		// PKCE 授权码换来的令牌绑定登录设备：保留真实设备（provider 写 imported/1）。
		rec, created, importErr = p.ImportFromOAuth(r.Context(), callback, body.Device, poolID)
	} else {
		// 非授权码回调：按 Python _store_imported 走模拟设备，由 provider 按上游注册结果写 registered。
		clientID, authHost, appVer, ideVer, ideCode := "", "", "", "", ""
		if a.cfg != nil {
			clientID, authHost = a.cfg.TraeClientID, a.cfg.TraeAuthHost
			appVer, ideVer, ideCode = a.cfg.LoginAppVersion, a.cfg.IDEVersion, a.cfg.IDEVersionCode
		}
		imported, err := account.ImportFromCallback(r.Context(), callback, account.CallbackOptions{
			DeviceData: body.Device, DefaultClientID: clientID, DefaultHost: authHost,
			AppVersion: appVer, IDEVersion: ideVer, IDEVersionCode: ideCode,
			HTTPClient: egress.NewHTTPClient(30 * time.Second),
		})
		if err != nil {
			writeAdminError(w, http.StatusBadRequest, err.Error())
			return
		}
		rec, created, importErr = p.ImportManual(r.Context(), imported.Profile, poolID)
	}
	if importErr != nil {
		writeAdminError(w, http.StatusBadRequest, importErr.Error())
		return
	}
	pub := recordPublic(*rec)
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "created": created, "account": pub})
	return
}

func (a *Admin) handlePublicImportStorage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	var body struct {
		ImportCode     string `json:"import_code"`
		EncryptedValue string `json:"encrypted_value"`
		Edition        string `json:"edition"`
		StoragePath    string `json:"storage_path"`
		ServerData     string `json:"server_data"`
		Source         string `json:"source"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	poolID := a.importCodePool(r.Context(), body.ImportCode)
	if !a.consumeImportCode(r.Context(), body.ImportCode) {
		writeAdminError(w, http.StatusForbidden, "导入码无效、已使用或已过期")
		return
	}
	importhandoff.Clear(a.cfg, body.ImportCode)
	edition := body.Edition
	if edition == "" {
		edition = "cn"
	}
	source := body.Source
	if source == "" {
		source = "local_storage"
	}
	clientID, authHost, appVer, ideVer, ideCode := "", "", "", "", ""
	if a.cfg != nil {
		clientID, authHost = a.cfg.TraeClientID, a.cfg.TraeAuthHost
		appVer, ideVer, ideCode = a.cfg.LoginAppVersion, a.cfg.IDEVersion, a.cfg.IDEVersionCode
	}
	imported, err := account.ImportFromEncryptedValue(body.EncryptedValue, edition, clientID, authHost, appVer, ideVer, ideCode, source)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.ServerData != "" {
		plan := account.ExtractStoragePlan(map[string]any{account.ServerDataKey: body.ServerData})
		if plan != "" {
			imported.Profile.Plan = plan
		}
	}
	rec, created, err := p.ImportManual(r.Context(), imported.Profile, poolID)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	pub := recordPublic(*rec)
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "created": created, "account": pub})
}

func (a *Admin) handlePublicOneclick(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if a.checkImportCode(r.Context(), code) == nil {
		writeAdminError(w, http.StatusForbidden, "导入码无效或已过期")
		return
	}
	root := "."
	if a.cfg != nil && a.cfg.Root != "" {
		root = a.cfg.Root
	}
	helperPath := filepath.Join(root, "user tool", "login_helper.py")
	source, err := os.ReadFile(helperPath)
	if err != nil {
		writeAdminError(w, http.StatusNotFound, "helper not packaged")
		return
	}
	content, err := oneclick.BuildBat(a.relayBase(r), code, source)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="many-mouth-login.bat"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(content)
}

const bundleReadme = `Many Mouth 登录助手

1. 解压到任意目录。
2. 双击 start_login.bat。
3. 浏览器会自动打开 Trae 授权页，使用干净的 Chrome profile（未安装 Chrome 时用系统默认浏览器）。
4. 登录完成后自动回传并关闭浏览器。

注意：
- 导入码 10 分钟内有效，只能使用一次。
- 助手只监听 127.0.0.1，不会暴露局域网端口。
- 如未安装 Python 3.10+，请先安装；安装时勾选 Add Python to PATH。
`

func (a *Admin) handlePublicBundle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if a.checkImportCode(r.Context(), code) == nil {
		writeAdminError(w, http.StatusForbidden, "导入码无效或已过期")
		return
	}
	root := "."
	if a.cfg != nil && a.cfg.Root != "" {
		root = a.cfg.Root
	}
	helperPath := filepath.Join(root, "user tool", "login_helper.py")
	helperSource, err := os.ReadFile(helperPath)
	if err != nil {
		writeAdminError(w, http.StatusNotFound, "helper not packaged")
		return
	}
	relay := a.relayBase(r)
	bat := fmt.Sprintf(`@echo off
chcp 65001 >nul
setlocal EnableExtensions
cd /d "%%~dp0"
set "PYTHONIOENCODING=utf-8"
set "PYTHONUTF8=1"
set "RELAY=%s"
set "CODE=%s"
where python >nul 2>nul
if errorlevel 1 goto try_py
python -c "import sys" >nul 2>nul
if errorlevel 1 goto try_py
set "PY=python"
goto run
:try_py
py -3 -c "import sys" >nul 2>nul
if errorlevel 1 (
  echo [x] Python 3 not found. Install Python 3.10+ and enable "Add Python to PATH".
  pause
  exit /b 1
)
set "PY=py -3"
:run
%%PY%% "%%~dp0login_helper.py" --relay "%%RELAY%%" --code "%%CODE%%" %%*
set "RC=%%ERRORLEVEL%%"
if not "%%RC%%"=="0" (
  echo [x] Helper exited with code %%RC%%
  pause
)
exit /b %%RC%%
`, relay, code)
	bat = strings.ReplaceAll(bat, "\n", "\r\n")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	writeZip := func(name string, data []byte) error {
		w, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}
	if err := writeZip("start_login.bat", []byte(bat)); err != nil {
		_ = zw.Close()
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := writeZip("README.txt", []byte(bundleReadme)); err != nil {
		_ = zw.Close()
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := writeZip("login_helper.py", helperSource); err != nil {
		_ = zw.Close()
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := zw.Close(); err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="many-mouth-login.zip"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

var _ = json.Marshal
