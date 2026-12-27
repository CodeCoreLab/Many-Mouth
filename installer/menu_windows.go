package main

import (
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

// 托盘菜单：直接使用 Windows 原生弹出菜单（HMENU + TrackPopupMenuEx）。
// 圆角、阴影、悬停高亮、键盘导航、点外面收起都由系统处理。
// 原生菜单选中即关闭；KeepOpen 的项在关闭后立即在同一位置重新弹出，实现“点击后不关闭”。

// trayMenuEntry 描述菜单的一项；Separator 为 true 时画一条分隔线。
type trayMenuEntry struct {
	Label     string
	Separator bool
	KeepOpen  bool
	Checked   bool
	Action    func()
}

type winPoint struct {
	X int32
	Y int32
}

const (
	wmTimer = 0x0113
	wmNull  = 0x0000

	trayMenuTimerID = 1

	mfString    = 0x00000000
	mfChecked   = 0x00000008
	mfSeparator = 0x00000800
	mfByCommand = 0x00000000

	tpmLeftButton  = 0x0000
	tpmRightButton = 0x0002
	tpmTopAlign    = 0x0000
	tpmRightAlign  = 0x0008
	tpmBottomAlign = 0x0020
	tpmReturnCmd   = 0x0100
	tpmNoNotify    = 0x0080

	monitorDefaultToNearest = 0x02

	spiGetMenuAnimation = 0x1002
	spiSetMenuAnimation = 0x1003
	spiGetMenuFade      = 0x1012
	spiSetMenuFade      = 0x1013
	spifSendChange      = 0x0002

	wsPopup = 0x80000000
)

var (
	menuKernel32 = syscall.NewLazyDLL("kernel32.dll")
	menuUser32   = syscall.NewLazyDLL("user32.dll")

	pGetModuleHandleW     = menuKernel32.NewProc("GetModuleHandleW")
	pRegisterClassExW     = menuUser32.NewProc("RegisterClassExW")
	pCreateWindowExW      = menuUser32.NewProc("CreateWindowExW")
	pDefWindowProcW       = menuUser32.NewProc("DefWindowProcW")
	pDestroyWindow        = menuUser32.NewProc("DestroyWindow")
	pGetCursorPosM        = menuUser32.NewProc("GetCursorPos")
	pGetSystemMetricsM    = menuUser32.NewProc("GetSystemMetrics")
	pMonitorFromPoint     = menuUser32.NewProc("MonitorFromPoint")
	pGetMonitorInfoW      = menuUser32.NewProc("GetMonitorInfoW")
	pSetTimer             = menuUser32.NewProc("SetTimer")
	pKillTimer            = menuUser32.NewProc("KillTimer")
	pPostMessageW         = menuUser32.NewProc("PostMessageW")
	pSetForegroundWindow  = menuUser32.NewProc("SetForegroundWindow")
	pCreatePopupMenu      = menuUser32.NewProc("CreatePopupMenu")
	pAppendMenuW          = menuUser32.NewProc("AppendMenuW")
	pModifyMenuW          = menuUser32.NewProc("ModifyMenuW")
	pDestroyMenu          = menuUser32.NewProc("DestroyMenu")
	pTrackPopupMenuEx     = menuUser32.NewProc("TrackPopupMenuEx")
	pSystemParametersInfo = menuUser32.NewProc("SystemParametersInfoW")

	trayMenuClassName, _ = syscall.UTF16PtrFromString("ManyMouthTrayMenuOwner")
	trayMenuWndProc      = syscall.NewCallback(trayMenuWindowProc)
	trayMenuClassOnce    sync.Once
	trayMenuShowMu       sync.Mutex
)

// nativeMenu 是一次弹出菜单的状态：菜单句柄、当前项与刷新函数。
type nativeMenu struct {
	menu    uintptr
	entries []trayMenuEntry
	refresh func() []trayMenuEntry
}

var activeMenu *nativeMenu

type wndClassEx struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

func ensureTrayMenuClass() {
	trayMenuClassOnce.Do(func() {
		hInst, _, _ := pGetModuleHandleW.Call(0)
		wc := wndClassEx{
			cbSize:        uint32(unsafe.Sizeof(wndClassEx{})),
			lpfnWndProc:   trayMenuWndProc,
			hInstance:     hInst,
			lpszClassName: trayMenuClassName,
		}
		pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	})
}

type winRect struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

func monitorWorkArea(pt winPoint) winRect {
	packed := uintptr(uint32(pt.X)) | uintptr(uint32(pt.Y))<<32
	hmon, _, _ := pMonitorFromPoint.Call(packed, monitorDefaultToNearest)
	type monitorInfo struct {
		CbSize    uint32
		RcMonitor winRect
		RcWork    winRect
		DwFlags   uint32
	}
	if hmon != 0 {
		mi := monitorInfo{CbSize: uint32(unsafe.Sizeof(monitorInfo{}))}
		pGetMonitorInfoW.Call(hmon, uintptr(unsafe.Pointer(&mi)))
		return mi.RcWork
	}
	sw, _, _ := pGetSystemMetricsM.Call(0)
	sh, _, _ := pGetSystemMetricsM.Call(1)
	return winRect{Left: 0, Top: 0, Right: int32(sw), Bottom: int32(sh)}
}

func menuItemFlags(e trayMenuEntry) uintptr {
	if e.Separator {
		return mfSeparator
	}
	flags := uintptr(mfString)
	if e.Checked {
		flags |= mfChecked
	}
	return flags
}

func buildNativeMenu(entries []trayMenuEntry) uintptr {
	hmenu, _, _ := pCreatePopupMenu.Call()
	if hmenu == 0 {
		return 0
	}
	for i, e := range entries {
		if e.Separator {
			pAppendMenuW.Call(hmenu, mfSeparator, 0, 0)
			continue
		}
		text, _ := syscall.UTF16PtrFromString(e.Label)
		pAppendMenuW.Call(hmenu, menuItemFlags(e), uintptr(i+1), uintptr(unsafe.Pointer(text)))
	}
	return hmenu
}

// sync 在菜单打开期间按刷新函数更新文字与勾选状态（检查中 / 检查结果）。
func (m *nativeMenu) sync() {
	if m.refresh == nil {
		return
	}
	next := m.refresh()
	if len(next) != len(m.entries) {
		return
	}
	for i := range next {
		a, b := m.entries[i], next[i]
		if a.Separator != b.Separator {
			return
		}
		if a.Separator || (a.Label == b.Label && a.Checked == b.Checked) {
			continue
		}
		m.entries[i] = b
		text, _ := syscall.UTF16PtrFromString(b.Label)
		pModifyMenuW.Call(m.menu, uintptr(i+1), menuItemFlags(b)|mfByCommand, uintptr(i+1), uintptr(unsafe.Pointer(text)))
	}
}

func trayMenuWindowProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	if uint32(msg) == wmTimer && activeMenu != nil {
		activeMenu.sync()
		return 0
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}

// suspendMenuAnimation 临时关闭系统菜单淡入淡出，KeepOpen 重弹时直接瞬间切换；
// 返回恢复函数，菜单循环结束后恢复用户原设置。
func suspendMenuAnimation() func() {
	var anim, fade uintptr
	pSystemParametersInfo.Call(spiGetMenuAnimation, 0, uintptr(unsafe.Pointer(&anim)), 0)
	pSystemParametersInfo.Call(spiGetMenuFade, 0, uintptr(unsafe.Pointer(&fade)), 0)
	if anim != 0 {
		pSystemParametersInfo.Call(spiSetMenuAnimation, 0, 0, spifSendChange)
	}
	if fade != 0 {
		pSystemParametersInfo.Call(spiSetMenuFade, 0, 0, spifSendChange)
	}
	return func() {
		if anim != 0 {
			pSystemParametersInfo.Call(spiSetMenuAnimation, 1, 0, spifSendChange)
		}
		if fade != 0 {
			pSystemParametersInfo.Call(spiSetMenuFade, 1, 0, spifSendChange)
		}
	}
}

// showNativeTrayMenu 在鼠标附近弹出系统原生托盘菜单；refresh 返回实时菜单项，
// 菜单打开期间定时刷新文字。KeepOpen 的项选中后菜单保持打开（立即重新弹出）。
func showNativeTrayMenu(refresh func() []trayMenuEntry) {
	if refresh == nil {
		return
	}
	if !trayMenuShowMu.TryLock() {
		return
	}
	defer trayMenuShowMu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	restoreAnim := suspendMenuAnimation()
	defer restoreAnim()

	ensureTrayMenuClass()
	hInst, _, _ := pGetModuleHandleW.Call(0)
	hwnd, _, _ := pCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(trayMenuClassName)),
		uintptr(unsafe.Pointer(trayMenuClassName)),
		wsPopup,
		0, 0, 0, 0,
		0, 0, hInst, 0,
	)
	if hwnd == 0 {
		return
	}
	defer pDestroyWindow.Call(hwnd)

	// 锚点只取一次：KeepOpen 重弹时菜单保持原位。
	var pt winPoint
	pGetCursorPosM.Call(uintptr(unsafe.Pointer(&pt)))
	work := monitorWorkArea(pt)
	flags := uintptr(tpmLeftButton | tpmRightButton | tpmRightAlign | tpmReturnCmd | tpmNoNotify)
	if pt.Y >= (work.Top+work.Bottom)/2 {
		flags |= tpmBottomAlign
	} else {
		flags |= tpmTopAlign
	}

	for {
		entries := refresh()
		if len(entries) == 0 {
			return
		}
		hmenu := buildNativeMenu(entries)
		if hmenu == 0 {
			return
		}
		m := &nativeMenu{menu: hmenu, entries: entries, refresh: refresh}
		activeMenu = m

		pSetForegroundWindow.Call(hwnd)
		pSetTimer.Call(hwnd, trayMenuTimerID, 120, 0)
		cmd, _, _ := pTrackPopupMenuEx.Call(hmenu, flags, uintptr(pt.X), uintptr(pt.Y), hwnd, 0)
		pKillTimer.Call(hwnd, trayMenuTimerID)
		pPostMessageW.Call(hwnd, wmNull, 0, 0)
		activeMenu = nil
		pDestroyMenu.Call(hmenu)

		if cmd == 0 {
			return
		}
		idx := int(cmd) - 1
		if idx < 0 || idx >= len(m.entries) {
			return
		}
		entry := m.entries[idx]
		if entry.Action != nil {
			entry.Action()
		}
		if !entry.KeepOpen {
			return
		}
	}
}
