package main

import (
	"sync"
	"syscall"
	"unsafe"
)

// 纯 Win32 托盘宿主（--tray）：
// 托盘图标、菜单、通知全部是原生 Win32/COM 实现，不创建 Wails / WebView2 窗口。
// 这样即使进程被外部注入（例如沙箱的 tsbx.dll），也没有 WebView2 渲染进程会崩溃，
// 托盘宿主可以稳定常驻。

var (
	nativeShell32     = syscall.NewLazyDLL("shell32.dll")
	procShellExecuteW = nativeShell32.NewProc("ShellExecuteW")
	nativeQuitOnce    sync.Once
	nativeQuitCh      = make(chan struct{})
)

// runTrayNative 托盘模式主循环：启动托盘宿主与网关看守，阻塞直到需要退出。
func (a *App) runTrayNative() {
	startExitListener(a)
	a.startTrayWatcher()
	<-nativeQuitCh
}

// quitNative 通知纯 Win32 托盘主循环退出。
func (a *App) quitNative() {
	nativeQuitOnce.Do(func() { close(nativeQuitCh) })
}

// openURLNative 用系统默认浏览器打开 URL（托盘模式没有 Wails ctx 时使用）。
func openURLNative(url string) {
	if url == "" {
		return
	}
	verb, _ := syscall.UTF16PtrFromString("open")
	target, _ := syscall.UTF16PtrFromString(url)
	_, _, _ = procShellExecuteW.Call(
		0,
		uintptr(unsafe.Pointer(verb)),
		uintptr(unsafe.Pointer(target)),
		0,
		0,
		1, // SW_SHOWNORMAL
	)
}
