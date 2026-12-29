package main

import (
	"context"
	_ "embed"
	"os"
	"sync"
	"time"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

//go:embed assets/icon.ico
var trayIcon []byte

const gatewayAddress = "http://127.0.0.1:18792"

// Status 描述安装完成后的运行状态。
type Status struct {
	Address   string `json:"address"`
	StartedAt int64  `json:"startedAt"` // 毫秒时间戳
	Autostart bool   `json:"autostart"`
	Running   bool   `json:"running"`
}

// Info 是安装器启动时返回给界面的模式信息。
type Info struct {
	Mode             string `json:"mode"` // install / update / uninstall
	InstallDir       string `json:"installDir"`
	Version          string `json:"version"`
	InstalledVersion string `json:"installedVersion"`
	Autostart        bool   `json:"autostart"`
	Desktop          bool   `json:"desktop"`
	Backup           bool   `json:"backup"`
}

// App 是安装器窗口的后端：只负责调用 Windows 原生能力，界面逻辑都在前端。
type App struct {
	ctx context.Context

	mu         sync.Mutex
	startedAt  time.Time
	installed  bool
	installing bool
	autostart  bool
	desktop    bool
	backup     bool
	running    bool

	restarting     bool
	restartOKUntil time.Time

	// trayMode 表示本进程是网关拉起的纯托盘宿主（--tray），不显示安装窗口。
	trayMode bool

	mode             string
	version          string
	installDir       string
	installedVersion string

	updateMu    sync.Mutex
	updateState string
	updateURL   string

	trayOnce   sync.Once
	clickMu    sync.Mutex
	clickTimer *time.Timer
}

// NewApp 创建应用对象：根据已安装状态与本机启动参数判定安装/更新/卸载模式。
func NewApp() *App {
	state := detectInstalledState()
	mode := "install"
	dir := defaultInstallDir()
	installedVersion := ""
	trayMode := trayRequested()
	if trayMode {
		mode = "tray"
		if state.exists {
			dir = state.dir
			installedVersion = state.version
		}
	} else if uninstallRequested() {
		mode = "uninstall"
		if state.exists {
			dir = state.dir
			installedVersion = state.version
		}
	} else if state.exists {
		mode = "update"
		dir = state.dir
		installedVersion = state.version
	}
	a := &App{
		mode:             mode,
		version:          payloadVersion(),
		installDir:       dir,
		installedVersion: installedVersion,
		updateState:      updateIdle,
		backup:           true,
		trayMode:         trayMode,
	}
	if trayMode {
		a.installed = state.exists
	}
	if mode == "install" {
		a.autostart = true
		a.desktop = true
	} else {
		a.autostart = readAutostart()
		a.desktop = desktopShortcutExists()
	}
	a.running = gatewayHealthy()
	if a.running {
		a.startedAt = time.Now()
	}
	return a
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	a.ensureSingleInstance()
}

// Bootstrap 返回启动时的模式与目录信息，供前端决定文字与按钮含义。
func (a *App) Bootstrap() Info {
	a.mu.Lock()
	defer a.mu.Unlock()
	return Info{
		Mode:             a.mode,
		InstallDir:       a.installDir,
		Version:          a.version,
		InstalledVersion: a.installedVersion,
		Autostart:        a.autostart,
		Desktop:          a.desktop,
		Backup:           a.backup,
	}
}

// DefaultInstallDir 返回当前模式下的默认安装目录。
func (a *App) DefaultInstallDir() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.installDir
}

// PickFolder 打开 Windows 原生目录选择框；用户取消时返回空字符串。
// 更新模式固定沿用原安装目录，不弹选择框。
func (a *App) PickFolder(current string) (string, error) {
	a.mu.Lock()
	locked := a.mode == "update"
	a.mu.Unlock()
	if locked {
		return "", nil
	}
	opts := runtime.OpenDialogOptions{Title: "选择安装位置"}
	if current != "" {
		if st, err := os.Stat(current); err == nil && st.IsDir() {
			opts.DefaultDirectory = current
		}
	}
	return runtime.OpenDirectoryDialog(a.ctx, opts)
}

// SetTitle 设置窗口标题。
func (a *App) SetTitle(title string) {
	runtime.WindowSetTitle(a.ctx, title)
}

// Minimise 最小化窗口（自绘标题栏使用）。
func (a *App) Minimise() {
	runtime.WindowMinimise(a.ctx)
}

// Quit 退出程序。
func (a *App) Quit() {
	a.quitApp()
}

// quitApp 先移除托盘图标再退出进程，避免托盘残留幽灵图标。
func (a *App) quitApp() {
	trayHide()
	time.Sleep(150 * time.Millisecond)
	if a.trayMode {
		// 纯 Win32 托盘宿主（runTrayNative）没有 Wails 运行时，用主循环退出信号结束。
		a.quitNative()
		return
	}
	if a.ctx != nil {
		runtime.Quit(a.ctx)
	}
}

// HideWindow 隐藏安装器窗口（托盘与后台继续保留）。
func (a *App) HideWindow() {
	if a.ctx != nil {
		runtime.WindowHide(a.ctx)
	}
}

// CloseWindow 窗口右上角关闭：安装完成且网关仍在运行时隐藏到托盘，
// 未安装或网关已关闭时直接退出（托盘图标随之消失）。
func (a *App) CloseWindow() {
	if a.ctx == nil {
		return
	}
	a.mu.Lock()
	installed := a.installed
	running := a.running && gatewayHealthy()
	a.mu.Unlock()
	if installed && running {
		runtime.WindowHide(a.ctx)
		return
	}
	a.quitApp()
}

// StartInstall 执行真实的安装/更新/卸载，异步推送进度事件。
// backup 仅在卸载模式下使用：是否把账号数据备份为 zip 到桌面。
func (a *App) StartInstall(dir string, backup bool) {
	a.mu.Lock()
	if a.installing {
		a.mu.Unlock()
		return
	}
	a.installing = true
	mode := a.mode
	autostart := a.autostart
	desktop := a.desktop
	if dir == "" {
		dir = a.installDir
	}
	a.mu.Unlock()

	go func() {
		emit := func(event string, payload interface{}) {
			if a.ctx != nil {
				runtime.EventsEmit(a.ctx, event, payload)
			}
		}
		progress := func(pct int) { emit("install:progress", pct) }
		var err error
		if mode == "uninstall" {
			err = uninstallManyMouth(dir, backup, progress)
		} else {
			err = installManyMouth(dir, autostart, desktop, progress)
		}
		a.mu.Lock()
		a.installing = false
		if err == nil {
			a.installDir = dir
			a.running = gatewayHealthy()
			if mode != "uninstall" {
				a.installedVersion = a.version
			}
		}
		a.mu.Unlock()
		if err != nil {
			emit("install:error", err.Error())
			return
		}
		emit("install:done", mode)
	}()
}

// InstallCompleted 前端安装进度走完时调用：记录状态并显示托盘图标。
func (a *App) InstallCompleted() Status {
	a.mu.Lock()
	if a.mode == "uninstall" {
		status := a.statusLocked()
		a.mu.Unlock()
		return status
	}
	if !a.installed {
		a.installed = true
		a.startedAt = time.Now()
		a.running = true
	}
	status := a.statusLocked()
	a.mu.Unlock()
	a.startTray()
	return status
}

// StartGateway 菜单第一行：确保网关在运行并用浏览器打开。
func (a *App) StartGateway() Status {
	a.mu.Lock()
	dir := a.installDir
	a.mu.Unlock()
	if dir != "" {
		_ = startGateway(dir)
	}
	a.mu.Lock()
	if !a.running || a.startedAt.IsZero() {
		a.running = true
		a.startedAt = time.Now()
	}
	status := a.statusLocked()
	a.mu.Unlock()
	a.OpenGateway()
	return status
}

// ToggleAutostart 菜单第三行：切换开机自启，返回切换后的状态。
func (a *App) ToggleAutostart() Status {
	a.mu.Lock()
	a.autostart = !a.autostart
	on := a.autostart
	dir := a.installDir
	installed := a.installed
	status := a.statusLocked()
	a.mu.Unlock()
	if installed && dir != "" {
		_ = applyAutostart(dir, on)
	}
	return status
}

// SetAutostart 安装界面的开机启动勾选同步到后端状态。
func (a *App) SetAutostart(on bool) Status {
	a.mu.Lock()
	a.autostart = on
	dir := a.installDir
	installed := a.installed
	status := a.statusLocked()
	a.mu.Unlock()
	if installed && dir != "" {
		_ = applyAutostart(dir, on)
	}
	return status
}

// SetDesktop 安装界面的桌面图标勾选同步到后端状态。
func (a *App) SetDesktop(on bool) Status {
	a.mu.Lock()
	a.desktop = on
	dir := a.installDir
	installed := a.installed
	status := a.statusLocked()
	a.mu.Unlock()
	if installed && dir != "" {
		_ = applyDesktopShortcut(dir, on)
	}
	return status
}

// VersionBlocked 更新模式下安装包版本不高于已装版本时返回 true（已是最新或更旧）。
func (a *App) VersionBlocked() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.mode != "update" || a.installedVersion == "" {
		return false
	}
	return !versionNewer(a.version, a.installedVersion)
}

// ConfirmReinstall 版本不高于已装版本时弹原生确认框，明确允许重新安装。
func (a *App) ConfirmReinstall() bool {
	a.mu.Lock()
	installed, version := a.installedVersion, a.version
	a.mu.Unlock()
	msg := "当前已是最新版本 " + installed + "。是否重新安装？"
	if versionNewer(installed, version) {
		msg = "已安装版本 " + installed + " 高于安装包版本 " + version + "。是否仍要继续安装？"
	}
	res, err := runtime.MessageDialog(a.ctx, runtime.MessageDialogOptions{
		Type:          runtime.QuestionDialog,
		Title:         "Many Mouth",
		Message:       msg,
		DefaultButton: "No",
	})
	if err != nil {
		return false
	}
	return res == "Yes"
}

// startRestartGateway 菜单「重启网关」：异步重启，期间显示重启中...，完成后短暂显示重启成功。
func (a *App) startRestartGateway() {
	a.mu.Lock()
	if a.restarting {
		a.mu.Unlock()
		return
	}
	a.restarting = true
	dir := a.installDir
	a.mu.Unlock()

	go func() {
		stopGatewayProcess()
		ok := false
		if dir != "" && startGateway(dir) == nil {
			ok = true
		}
		a.mu.Lock()
		a.restarting = false
		a.running = ok
		if ok {
			a.startedAt = time.Now()
			a.restartOKUntil = time.Now().Add(1500 * time.Millisecond)
		}
		a.mu.Unlock()
	}()
}

// StopGateway 菜单第五行：关闭网关，并连同托盘一起退出。
func (a *App) StopGateway() Status {
	stopGatewayProcess()
	a.mu.Lock()
	a.running = false
	status := a.statusLocked()
	a.mu.Unlock()
	a.quitApp()
	return status
}

func (a *App) statusLocked() Status {
	return Status{
		Address:   gatewayAddress,
		StartedAt: a.startedAt.UnixMilli(),
		Autostart: a.autostart,
		Running:   a.running,
	}
}

// OpenGateway 用默认浏览器打开网关地址。
func (a *App) OpenGateway() {
	if a.ctx != nil {
		runtime.BrowserOpenURL(a.ctx, gatewayAddress)
		return
	}
	if a.trayMode {
		openURLNative(gatewayAddress)
	}
}

// startTray 安装完成后启动托盘看守：托盘图标只在网关运行时显示。
func (a *App) startTray() {
	a.startTrayWatcher()
}

func (a *App) startTrayWatcher() {
	a.trayOnce.Do(func() {
		initToastAppData()
		initTrayHost(a.onTrayClick)
		go a.watchGateway()
		a.startAutoUpdateCheck()
	})
}

// watchGateway 持续检查网关健康状态：运行时挂上托盘图标，停止时移除并退出进程，
// 让托盘只随网关存在（退出也会释放单实例互斥，避免挡住下次网关拉起的托盘宿主）。
func (a *App) watchGateway() {
	everHealthy := gatewayHealthy()
	misses := 0
	for {
		a.mu.Lock()
		restarting := a.restarting
		a.mu.Unlock()
		if restarting {
			// 重启网关期间网关会短暂不可达，不能据此移除托盘或退出。
			time.Sleep(400 * time.Millisecond)
			continue
		}
		healthy := gatewayHealthy()
		a.mu.Lock()
		a.running = healthy
		if healthy && a.startedAt.IsZero() {
			a.startedAt = time.Now()
		}
		a.mu.Unlock()
		if healthy {
			misses = 0
			trayShow()
			everHealthy = true
		} else {
			misses++
			trayHide()
			if everHealthy || (a.trayMode && misses >= 3) {
				a.quitApp()
				return
			}
		}
		time.Sleep(800 * time.Millisecond)
	}
}

// openTrayMenu 弹出系统原生托盘菜单；选中项的动作在菜单内部执行。
// at 是触发这次弹出的托盘点击时间：菜单仍在弹出，或菜单是在这次点击之后才关闭的，
// 说明这次点击只是把已打开的菜单关掉，直接忽略，避免菜单关掉又弹回来。
func (a *App) openTrayMenu(at time.Time) {
	if trayMenuIsShowing() || !trayMenuClosedBefore(at) {
		return
	}
	showNativeTrayMenu(a.trayMenuItems)
}

func (a *App) trayMenuItems() []trayMenuEntry {
	a.mu.Lock()
	auto := a.autostart
	a.mu.Unlock()
	return []trayMenuEntry{
		{Label: "启动网关", Icon: trayIconPlay, Action: func() { a.StartGateway() }},
		a.updateMenuEntry(),
		{Separator: true},
		{Label: "开机启动", Toggle: true, Checked: auto, KeepOpen: true, Action: func() { a.ToggleAutostart() }},
		{Separator: true},
		a.restartMenuEntry(),
		{Label: "关闭网关", Icon: trayIconPower, Danger: true, Action: func() { a.StopGateway() }},
	}
}

func (a *App) restartMenuEntry() trayMenuEntry {
	a.mu.Lock()
	restarting := a.restarting
	okUntil := a.restartOKUntil
	a.mu.Unlock()
	switch {
	case restarting:
		return trayMenuEntry{Label: "重启中...", Icon: trayIconRestart, KeepOpen: true}
	case time.Now().Before(okUntil):
		return trayMenuEntry{Label: "重启成功", Icon: trayIconRestart, KeepOpen: true}
	default:
		return trayMenuEntry{Label: "重启网关", Icon: trayIconRestart, KeepOpen: true, Action: func() { a.startRestartGateway() }}
	}
}

func (a *App) updateMenuEntry() trayMenuEntry {
	a.updateMu.Lock()
	state, url := a.updateState, a.updateURL
	a.updateMu.Unlock()
	entry := trayMenuEntry{KeepOpen: true, Icon: trayIconDownload}
	switch state {
	case updateChecking:
		entry.Label = "检查中..."
		entry.Icon = trayIconClock
	case updateAvailable:
		entry.Label = "下载更新"
		entry.KeepOpen = false
		entry.Action = func() { a.openUpdateURL(url) }
	case updateUpToDate:
		entry.Label = "没有更新"
		entry.Icon = trayIconCheck
		entry.Action = func() { a.startUpdateCheck() }
	case updateTimeout:
		entry.Label = "连接超时"
		entry.Icon = trayIconClock
		entry.Action = func() { a.startUpdateCheck() }
	default:
		entry.Label = "检查更新"
		entry.Action = func() { a.startUpdateCheck() }
	}
	return entry
}

// openUpdateURL 用默认浏览器打开 Release 页面。
func (a *App) openUpdateURL(url string) {
	if url == "" {
		return
	}
	if a.ctx != nil {
		runtime.BrowserOpenURL(a.ctx, url)
		return
	}
	if a.trayMode {
		openURLNative(url)
	}
}

// onTrayClick 托盘点击：右键立即弹出菜单；左键延迟 260ms 合并双击（双击只弹一次菜单）。
// 左键等待期间再次点击不重新计时，避免连续点击把菜单一直往后推。
func (a *App) onTrayClick(right bool, at time.Time) {
	if right {
		a.openTrayMenu(at)
		return
	}
	a.clickMu.Lock()
	defer a.clickMu.Unlock()
	if a.clickTimer != nil {
		return
	}
	a.clickTimer = time.AfterFunc(260*time.Millisecond, func() {
		a.clickMu.Lock()
		a.clickTimer = nil
		a.clickMu.Unlock()
		a.openTrayMenu(at)
	})
}
