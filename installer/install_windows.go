package main

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// 安装器内嵌的真实项目载荷：主程序网关 + 版本号。
//
//go:embed all:payload
var payloadFS embed.FS

const (
	appName               = "Many Mouth"
	gatewayExeName        = "ManyMouth.exe"
	setupExeName          = "ManyMouth-Setup.exe"
	versionFileName       = "VERSION"
	installModeFileName   = "install_mode"
	defaultVersion        = "0.1"
	desktopShortcutName   = "Many Mouth.lnk"
	startMenuShortcutName = "ManyMouth.lnk"
	iconFileName          = "ManyMouth.ico"

	payloadGatewayPath = "payload/" + gatewayExeName
	payloadVersionPath = "payload/" + versionFileName
	payloadSHA256Path  = "payload/SHA256"

	uninstallRegKey = `Software\Microsoft\Windows\CurrentVersion\Uninstall\ManyMouth`
	runRegKey       = `Software\Microsoft\Windows\CurrentVersion\Run`
	runValueName    = "ManyMouth"
)

var healthClient = &http.Client{Timeout: 800 * time.Millisecond}

type installedState struct {
	exists  bool
	dir     string
	version string
}

func payloadVersion() string {
	data, err := payloadFS.ReadFile(payloadVersionPath)
	if err != nil {
		return defaultVersion
	}
	v := strings.TrimSpace(strings.TrimPrefix(string(data), "\ufeff"))
	if v == "" {
		return defaultVersion
	}
	return v
}

// payloadSHA256 返回载荷主程序的期望 SHA-256（构建时由 build-payload.ps1 生成）。
func payloadSHA256() string {
	data, err := payloadFS.ReadFile(payloadSHA256Path)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(string(data)))
}

// hashFileSHA256 计算文件的 SHA-256。
func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func uninstallRequested() bool {
	return slices.ContainsFunc(os.Args[1:], func(arg string) bool {
		return arg == "--uninstall" || strings.EqualFold(arg, "/uninstall")
	})
}

// trayRequested 判断是否以纯托盘宿主模式启动（网关启动时拉起，用于显示托盘图标）。
func trayRequested() bool {
	return slices.ContainsFunc(os.Args[1:], func(arg string) bool {
		return arg == "--tray" || strings.EqualFold(arg, "/tray")
	})
}

// defaultInstallDir 返回默认安装目录：%LOCALAPPDATA%\Programs\ManyMouth。
func defaultInstallDir() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		if home, err := os.UserHomeDir(); err == nil {
			base = filepath.Join(home, "AppData", "Local")
		}
	}
	if base == "" {
		return `C:\Program Files\ManyMouth`
	}
	return filepath.Join(base, "Programs", "ManyMouth")
}

func registryGetString(keyPath, valueName string) string {
	k, err := registry.OpenKey(registry.CURRENT_USER, keyPath, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	value, _, err := k.GetStringValue(valueName)
	if err != nil {
		return ""
	}
	return value
}

func registrySetString(keyPath, valueName, value string) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, keyPath, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	return k.SetStringValue(valueName, value)
}

func registryDeleteValue(keyPath, valueName string) {
	k, err := registry.OpenKey(registry.CURRENT_USER, keyPath, registry.SET_VALUE)
	if err != nil {
		return
	}
	defer k.Close()
	_ = k.DeleteValue(valueName)
}

func readVersionFile(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, versionFileName))
	if err != nil {
		return ""
	}
	v := strings.TrimSpace(strings.TrimPrefix(string(data), "\ufeff"))
	if v == "" {
		return defaultVersion
	}
	return v
}

func detectInstalledState() installedState {
	if loc := strings.TrimSpace(registryGetString(uninstallRegKey, "InstallLocation")); loc != "" {
		if st, err := os.Stat(filepath.Join(loc, gatewayExeName)); err == nil && !st.IsDir() {
			return installedState{
				exists:  true,
				dir:     loc,
				version: strings.TrimSpace(registryGetString(uninstallRegKey, "DisplayVersion")),
			}
		}
	}
	def := defaultInstallDir()
	if st, err := os.Stat(filepath.Join(def, gatewayExeName)); err == nil && !st.IsDir() {
		return installedState{exists: true, dir: def, version: readVersionFile(def)}
	}
	return installedState{}
}

func readAutostart() bool {
	return strings.TrimSpace(registryGetString(runRegKey, runValueName)) != ""
}

func applyAutostart(dir string, on bool) error {
	if !on {
		registryDeleteValue(runRegKey, runValueName)
		return nil
	}
	exe := filepath.Join(dir, gatewayExeName)
	return registrySetString(runRegKey, runValueName, fmt.Sprintf("\"%s\" -root \"%s\"", exe, dir))
}

// desktopDir 返回当前用户桌面目录。
func desktopDir() string {
	if p, err := windows.KnownFolderPath(windows.FOLDERID_Desktop, 0); err == nil && p != "" {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, "Desktop")
	}
	return ""
}

// desktopShortcutPath 返回当前用户桌面上的快捷方式路径。
func desktopShortcutPath() string {
	dir := desktopDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, desktopShortcutName)
}

func desktopShortcutExists() bool {
	p := desktopShortcutPath()
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// psQuote 把字符串包成 PowerShell 单引号字面量。
func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func runPowerShell(script string) error {
	units := utf16.Encode([]rune(script))
	buf := make([]byte, len(units)*2)
	for i, u := range units {
		buf[i*2] = byte(u)
		buf[i*2+1] = byte(u >> 8)
	}
	encoded := base64.StdEncoding.EncodeToString(buf)
	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand", encoded)
	cmd.SysProcAttr = hiddenProcAttr()
	return cmd.Run()
}

// startMenuDir 返回开始菜单程序目录。
func startMenuDir() string {
	if p, err := windows.KnownFolderPath(windows.FOLDERID_Programs, 0); err == nil && p != "" {
		return p
	}
	if appdata := os.Getenv("APPDATA"); appdata != "" {
		return filepath.Join(appdata, "Microsoft", "Windows", "Start Menu", "Programs")
	}
	return ""
}

// startMenuShortcutPath 返回开始菜单程序目录里的快捷方式路径。
func startMenuShortcutPath() string {
	dir := startMenuDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, startMenuShortcutName)
}

// writeAppIcon 把安装器内置图标写到安装目录，供快捷方式与卸载项使用。
func writeAppIcon(dir string) error {
	return os.WriteFile(filepath.Join(dir, iconFileName), trayIcon, 0o644)
}

// shortcutScript 生成创建快捷方式的 PowerShell 脚本。
func shortcutScript(lnkPath, dir string) string {
	exe := filepath.Join(dir, gatewayExeName)
	icon := filepath.Join(dir, iconFileName)
	if _, err := os.Stat(icon); err != nil {
		icon = exe
	}
	return strings.Join([]string{
		"$ws = New-Object -ComObject WScript.Shell",
		"$lnk = $ws.CreateShortcut(" + psQuote(lnkPath) + ")",
		"$lnk.TargetPath = " + psQuote(exe),
		"$lnk.Arguments = " + psQuote("-root \""+dir+"\" -open"),
		"$lnk.WorkingDirectory = " + psQuote(dir),
		"$lnk.IconLocation = " + psQuote(icon+",0"),
		"$lnk.Description = 'Many Mouth'",
		"$lnk.Save()",
	}, "\n")
}

func removeShortcut(path string) error {
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// applyDesktopShortcut 创建或删除桌面的 Many Mouth 快捷方式。
func applyDesktopShortcut(dir string, on bool) error {
	path := desktopShortcutPath()
	if path == "" {
		return nil
	}
	if !on {
		return removeShortcut(path)
	}
	// 先删掉旧的同名文件：Windows 不区分大小写，直接写会沿用旧文件名的大小写
	_ = removeShortcut(path)
	return runPowerShell(shortcutScript(path, dir))
}

// applyStartMenuShortcut 创建开始菜单里的 ManyMouth 快捷方式。
// 旧版曾叫 Many Mouth.lnk，会和桌面上的同名文件夹撞名，安装/卸载时一并清理。
func applyStartMenuShortcut(dir string, on bool) error {
	path := startMenuShortcutPath()
	if path == "" {
		return nil
	}
	if legacy := startMenuDir(); legacy != "" {
		_ = removeShortcut(filepath.Join(legacy, desktopShortcutName))
	}
	if !on {
		return removeShortcut(path)
	}
	_ = removeShortcut(path)
	return runPowerShell(shortcutScript(path, dir))
}

func writeUninstallEntry(dir, version string) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, uninstallRegKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	exe := filepath.Join(dir, gatewayExeName)
	icon := filepath.Join(dir, iconFileName)
	if _, err := os.Stat(icon); err != nil {
		icon = exe
	}
	setup := filepath.Join(dir, setupExeName)
	values := map[string]string{
		"DisplayName":     appName,
		"DisplayVersion":  version,
		"Publisher":       appName,
		"InstallLocation": dir,
		"DisplayIcon":     icon,
		"UninstallString": fmt.Sprintf("\"%s\" --uninstall", setup),
	}
	for name, value := range values {
		if err := k.SetStringValue(name, value); err != nil {
			return err
		}
	}
	_ = k.SetDWordValue("NoModify", 1)
	_ = k.SetDWordValue("NoRepair", 1)
	return nil
}

func gatewayHealthy() bool {
	resp, err := healthClient.Get(gatewayAddress + "/healthz")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

func hiddenProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
}

func stopGatewayProcess() {
	cmd := exec.Command("taskkill", "/F", "/IM", gatewayExeName)
	cmd.SysProcAttr = hiddenProcAttr()
	_ = cmd.Run()
	for i := 0; i < 20; i++ {
		if !gatewayHealthy() {
			break
		}
		time.Sleep(120 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
}

func startGateway(dir string) error {
	exe := filepath.Join(dir, gatewayExeName)
	if _, err := os.Stat(exe); err != nil {
		return err
	}
	if gatewayHealthy() {
		return nil
	}
	logPath := filepath.Join(dir, "data", "gateway.log")
	_ = os.MkdirAll(filepath.Dir(logPath), 0o755)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		logFile = nil
	}
	cmd := exec.Command(exe, "-root", dir)
	cmd.Dir = dir
	cmd.SysProcAttr = hiddenProcAttr()
	if logFile != nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	if err := cmd.Start(); err != nil {
		if logFile != nil {
			logFile.Close()
		}
		return err
	}
	_ = cmd.Process.Release()
	if logFile != nil {
		_ = logFile.Close()
	}
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if gatewayHealthy() {
			return nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return errors.New("网关启动超时，进程未在 6 秒内就绪")
}

func writeFileProgress(path string, data []byte, progress func(done, total int)) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	total := len(data)
	const chunk = 256 * 1024
	for off := 0; off < total; off += chunk {
		end := off + chunk
		if end > total {
			end = total
		}
		if _, err := f.Write(data[off:end]); err != nil {
			return err
		}
		if progress != nil {
			progress(end, total)
		}
	}
	return f.Sync()
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	_ = os.Remove(dst)
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// installManyMouth 执行真实安装/更新：写入内嵌网关、版本号、卸载入口、开机自启、桌面图标并启动网关。
func installManyMouth(dir string, autostart, desktop bool, progress func(int)) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	dir = abs
	progress(1)

	stopGatewayProcess()
	progress(4)

	if err := os.MkdirAll(filepath.Join(dir, "data"), 0o755); err != nil {
		return fmt.Errorf("创建安装目录失败: %w", err)
	}

	data, err := payloadFS.ReadFile(payloadGatewayPath)
	if err != nil {
		return fmt.Errorf("安装包缺少主程序: %w", err)
	}
	expected := payloadSHA256()
	if expected == "" {
		return errors.New("安装包缺少校验信息")
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != expected {
		return errors.New("安装包校验失败，主程序可能已损坏")
	}
	target := filepath.Join(dir, gatewayExeName)
	tmpTarget := target + ".new"
	_ = os.Remove(tmpTarget)
	if err := writeFileProgress(tmpTarget, data, func(done, total int) {
		if total <= 0 {
			return
		}
		progress(5 + done*65/total)
	}); err != nil {
		_ = os.Remove(tmpTarget)
		return fmt.Errorf("写入主程序失败: %w", err)
	}
	got, err := hashFileSHA256(tmpTarget)
	if err != nil {
		_ = os.Remove(tmpTarget)
		return fmt.Errorf("校验主程序失败: %w", err)
	}
	if got != expected {
		_ = os.Remove(tmpTarget)
		return errors.New("主程序写入后校验失败")
	}
	_ = os.Remove(target)
	if err := os.Rename(tmpTarget, target); err != nil {
		_ = os.Remove(tmpTarget)
		return fmt.Errorf("替换主程序失败: %w", err)
	}
	progress(72)

	version := payloadVersion()
	if err := os.WriteFile(filepath.Join(dir, versionFileName), []byte(version+"\n"), 0o644); err != nil {
		return fmt.Errorf("写入版本文件失败: %w", err)
	}
	// 安装形态标记：网关据此关闭网页端的自更新与自动更新开关。
	if err := os.WriteFile(filepath.Join(dir, installModeFileName), []byte("exe\n"), 0o644); err != nil {
		return fmt.Errorf("写入安装标记失败: %w", err)
	}

	if self, err := os.Executable(); err == nil {
		selfTarget := filepath.Join(dir, setupExeName)
		if !strings.EqualFold(filepath.Clean(self), filepath.Clean(selfTarget)) {
			// 正在运行的旧安装器可能占着目标文件，复制失败不阻断安装。
			_ = copyFile(self, selfTarget)
		}
	}
	progress(85)

	_ = writeAppIcon(dir)
	_ = applyAutostart(dir, autostart)
	_ = applyDesktopShortcut(dir, desktop)
	_ = applyStartMenuShortcut(dir, true)
	if err := writeUninstallEntry(dir, version); err != nil {
		return fmt.Errorf("写入卸载信息失败: %w", err)
	}
	progress(92)

	if err := startGateway(dir); err != nil {
		return fmt.Errorf("启动网关失败: %w", err)
	}
	progress(100)
	return nil
}

// backupAccounts 用内嵌网关把全部账号导出为 zip 放到桌面，返回生成的路径；
// 面板里没有任何账号时不创建文件，返回空字符串。
func backupAccounts(dir string) string {
	desk := desktopDir()
	if desk == "" {
		return ""
	}
	data, err := payloadFS.ReadFile(payloadGatewayPath)
	if err != nil {
		return ""
	}
	tmp, err := os.MkdirTemp("", "manymouth-backup-")
	if err != nil {
		return ""
	}
	defer os.RemoveAll(tmp)
	exe := filepath.Join(tmp, gatewayExeName)
	if err := os.WriteFile(exe, data, 0o755); err != nil {
		return ""
	}
	zipPath := filepath.Join(desk, "many-mouth-accounts-"+time.Now().Format("20060102-150405")+".zip")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-root", dir, "-export-accounts", zipPath)
	cmd.SysProcAttr = hiddenProcAttr()
	_ = cmd.Run()
	if st, err := os.Stat(zipPath); err == nil && !st.IsDir() && st.Size() > 0 {
		return zipPath
	}
	_ = os.Remove(zipPath)
	return ""
}

// uninstallManyMouth 执行卸载：停网关、可选备份账号、清注册表、删目录（运行中的 exe 退出后由计划命令删除）。
func uninstallManyMouth(dir string, backup bool, progress func(int)) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	dir = abs
	progress(5)
	stopGatewayProcess()
	progress(12)

	if backup {
		backupAccounts(dir)
	}
	progress(20)

	registryDeleteValue(runRegKey, runValueName)
	_ = applyDesktopShortcut(dir, false)
	_ = applyStartMenuShortcut(dir, false)
	_ = registry.DeleteKey(registry.CURRENT_USER, uninstallRegKey)
	progress(35)

	self, _ := os.Executable()
	selfInDir := false
	if self != "" {
		if rel, err := filepath.Rel(dir, self); err == nil && !strings.HasPrefix(rel, "..") {
			selfInDir = true
		}
	}

	progress(55)
	err = os.RemoveAll(dir)
	progress(80)
	if err != nil || selfInDir {
		scheduleRemoveDir(dir)
	}
	progress(100)
	return nil
}

func scheduleRemoveDir(dir string) {
	script := fmt.Sprintf(`ping -n 2 127.0.0.1 >nul & rmdir /s /q "%s"`, dir)
	cmd := exec.Command("cmd", "/C", script)
	cmd.SysProcAttr = hiddenProcAttr()
	_ = cmd.Start()
}
