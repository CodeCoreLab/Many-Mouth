package main

import (
	"os"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// 托盘图标宿主：自己用 Shell_NotifyIconW 管理托盘图标，以便按需显示 / 移除；
// 图标是否出现只跟网关是否在运行绑定。

const (
	wmTrayDestroy  = 0x0002
	wmTrayCallback = 0x8000 + 1

	wmTrayLButtonUp = 0x0202
	wmTrayRButtonUp = 0x0205

	nimAdd    = 0x00000000
	nimDelete = 0x00000002

	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004
	nifGuid    = 0x00000020

	imageIcon      = 1
	lrLoadFromFile = 0x00000010

	smCxSmIcon = 49
	smCySmIcon = 50
)

type notifyIconDataW struct {
	cbSize           uint32
	hWnd             uintptr
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            uintptr
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uVersion         uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         [16]byte
	hBalloonIcon     uintptr
}

type trayMsg struct {
	HWnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      winPoint
	Private uint32
}

var (
	trayShell32 = syscall.NewLazyDLL("shell32.dll")

	pTrayShellNotifyIcon   = trayShell32.NewProc("Shell_NotifyIconW")
	pTrayLoadImage         = menuUser32.NewProc("LoadImageW")
	pTrayGetMessage        = menuUser32.NewProc("GetMessageW")
	pTrayTranslateMessage  = menuUser32.NewProc("TranslateMessage")
	pTrayDispatchMessage   = menuUser32.NewProc("DispatchMessageW")
	pTrayPostQuitMessage   = menuUser32.NewProc("PostQuitMessage")
	pTrayRegisterWindowMsg = menuUser32.NewProc("RegisterWindowMessageW")

	trayHostClassName, _ = syscall.UTF16PtrFromString("ManyMouthTrayHost")
	trayHostWndProc      = syscall.NewCallback(trayHostWindowProc)
	trayHostClassOnce    sync.Once
)

type trayIconHost struct {
	mu         sync.Mutex
	ready      bool
	hwnd       uintptr
	icon       uintptr
	visible    bool
	click      func(right bool, at time.Time)
	taskbarMsg uint32
}

var trayHost trayIconHost

// trayIconGUID 固定托盘图标的身份标识。
// 不设 GUID 时资源管理器按隐藏窗口句柄 + uID 记图标，托盘宿主每次重启（更新 / 重启网关）
// 句柄都会变，系统就当成了新图标，用户拖动的位置也随之重置；用固定 GUID 可以保留位置。
var trayIconGUID = [16]byte{
	0x2E, 0x1C, 0x3F, 0x7A, // Data1 小端
	0x4D, 0x5B, // Data2 小端
	0x6F, 0x4E, // Data3 小端
	0x9A, 0x8B, 0x0C, 0x1D, 0x2E, 0x3F, 0x4A, 0x5B,
}

func ensureTrayHostClass() {
	trayHostClassOnce.Do(func() {
		hInst, _, _ := pGetModuleHandleW.Call(0)
		wc := wndClassEx{
			cbSize:        uint32(unsafe.Sizeof(wndClassEx{})),
			lpfnWndProc:   trayHostWndProc,
			hInstance:     hInst,
			lpszClassName: trayHostClassName,
		}
		pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	})
}

// initTrayHost 创建隐藏的消息窗口并启动消息循环；click 为单击 / 右键托盘图标时的回调。
func initTrayHost(click func(right bool, at time.Time)) {
	trayHost.mu.Lock()
	trayHost.click = click
	if trayHost.ready {
		trayHost.mu.Unlock()
		return
	}
	trayHost.mu.Unlock()

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		ensureTrayHostClass()
		name, _ := syscall.UTF16PtrFromString("TaskbarCreated")
		msg, _, _ := pTrayRegisterWindowMsg.Call(uintptr(unsafe.Pointer(name)))
		trayHost.mu.Lock()
		trayHost.taskbarMsg = uint32(msg)
		trayHost.mu.Unlock()

		hInst, _, _ := pGetModuleHandleW.Call(0)
		hwnd, _, _ := pCreateWindowExW.Call(
			0,
			uintptr(unsafe.Pointer(trayHostClassName)),
			uintptr(unsafe.Pointer(trayHostClassName)),
			wsPopup,
			0, 0, 0, 0,
			0, 0, hInst, 0,
		)
		if hwnd == 0 {
			return
		}
		trayHost.mu.Lock()
		trayHost.hwnd = hwnd
		trayHost.ready = true
		trayHost.mu.Unlock()

		for {
			var m trayMsg
			r, _, _ := pTrayGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
			if int32(r) <= 0 {
				break
			}
			pTrayTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
			pTrayDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
		}
	}()
}

func trayHostWindowProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	switch uint32(msg) {
	case wmTrayCallback:
		switch uint32(lParam) {
		case wmTrayLButtonUp, wmTrayRButtonUp:
			trayHost.mu.Lock()
			click := trayHost.click
			trayHost.mu.Unlock()
			if click != nil {
				go click(uint32(lParam) == wmTrayRButtonUp, time.Now())
			}
		}
		return 0
	case wmTrayDestroy:
		pTrayPostQuitMessage.Call(0)
		return 0
	}
	trayHost.mu.Lock()
	taskbarMsg := trayHost.taskbarMsg
	trayHost.mu.Unlock()
	if taskbarMsg != 0 && uint32(msg) == taskbarMsg {
		// 资源管理器重启后重新挂上图标（仍然只在网关运行时显示）
		trayHost.mu.Lock()
		hwnd, icon, visible := trayHost.hwnd, trayHost.icon, trayHost.visible
		trayHost.mu.Unlock()
		if visible && hwnd != 0 && icon != 0 {
			addTrayIcon(hwnd, icon)
		}
		return 0
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}

func trayNotifyData(hwnd, icon uintptr) notifyIconDataW {
	var nid notifyIconDataW
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = hwnd
	nid.uID = 0
	nid.hIcon = icon
	nid.uFlags = nifMessage | nifIcon | nifTip | nifGuid
	nid.guidItem = trayIconGUID
	nid.uCallbackMessage = wmTrayCallback
	tip, _ := syscall.UTF16FromString("Many Mouth")
	copy(nid.szTip[:], tip)
	return nid
}

func addTrayIcon(hwnd, icon uintptr) bool {
	nid := trayNotifyData(hwnd, icon)
	r, _, _ := pTrayShellNotifyIcon.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	return r != 0
}

// loadTrayIcon 从内嵌 ico 载入托盘图标句柄。
func loadTrayIcon() uintptr {
	f, err := os.CreateTemp("", "manymouth-tray-*.ico")
	if err != nil {
		return 0
	}
	path := f.Name()
	_, werr := f.Write(trayIcon)
	f.Close()
	defer os.Remove(path)
	if werr != nil {
		return 0
	}
	cx, _, _ := pGetSystemMetricsM.Call(smCxSmIcon)
	cy, _, _ := pGetSystemMetricsM.Call(smCySmIcon)
	if cx == 0 || cy == 0 {
		cx, cy = 16, 16
	}
	pathPtr, _ := syscall.UTF16PtrFromString(path)
	h, _, _ := pTrayLoadImage.Call(0, uintptr(unsafe.Pointer(pathPtr)), imageIcon, cx, cy, lrLoadFromFile)
	return h
}

func (h *trayIconHost) show() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.ready || h.hwnd == 0 || h.visible {
		return
	}
	if h.icon == 0 {
		h.icon = loadTrayIcon()
	}
	if h.icon == 0 {
		return
	}
	if addTrayIcon(h.hwnd, h.icon) {
		h.visible = true
	}
}

func (h *trayIconHost) hide() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.visible || h.hwnd == 0 {
		return
	}
	nid := trayNotifyData(h.hwnd, h.icon)
	// 用 GUID 注册的图标删除时也要带 NIF_GUID，否则删不掉旧图标。
	nid.uFlags = nifGuid
	pTrayShellNotifyIcon.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
	h.visible = false
}

func trayShow() { trayHost.show() }
func trayHide() { trayHost.hide() }
