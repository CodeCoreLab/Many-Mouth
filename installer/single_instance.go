package main

import (
	"syscall"
	"time"
	"unsafe"
)

// 单实例接管：安装完成后安装器会隐藏到托盘驻留；再次双击安装包时，
// 新实例通知旧实例优雅退出（旧实例会先移除自己的托盘图标），再接管，
// 避免托盘里越积越多的图标。

var (
	singleKernel32    = syscall.NewLazyDLL("kernel32.dll")
	procCreateMutexW  = singleKernel32.NewProc("CreateMutexW")
	procCreateEventW  = singleKernel32.NewProc("CreateEventW")
	procOpenEventW    = singleKernel32.NewProc("OpenEventW")
	procSetEvent      = singleKernel32.NewProc("SetEvent")
	procWaitForSingle = singleKernel32.NewProc("WaitForSingleObject")
	procCloseHandle   = singleKernel32.NewProc("CloseHandle")
	singleInstanceMu  uintptr
	singleExitEvent   uintptr
	singleExitedEvent uintptr
)

const (
	errorAlreadyExists = 183
	eventModify        = 0x0002
	infiniteWait       = 0xffffffff
	singletonMutexName = "Local\\ManyMouthSetupSingleton"
	exitEventName      = "Local\\ManyMouthSetupExit"
	exitedEventName    = "Local\\ManyMouthSetupExited"
)

// acquireTrayMutex 供 --tray 托盘宿主启动时使用：已有实例（安装窗口或托盘宿主）时
// 返回 false，由调用方直接退出，不打扰现有实例。
func acquireTrayMutex() bool {
	mutexName, _ := syscall.UTF16PtrFromString(singletonMutexName)
	h, _, err := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(mutexName)))
	if errno, ok := err.(syscall.Errno); ok && errno == errorAlreadyExists {
		if h != 0 {
			procCloseHandle.Call(h)
		}
		return false
	}
	if h == 0 {
		return false
	}
	singleInstanceMu = h
	return true
}

// ensureSingleInstance 保证同一时间只有一个安装器实例驻留托盘。
func (a *App) ensureSingleInstance() {
	mutexName, _ := syscall.UTF16PtrFromString(singletonMutexName)
	h, _, err := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(mutexName)))
	if h != 0 {
		singleInstanceMu = h
	}
	if errno, ok := err.(syscall.Errno); ok && errno == errorAlreadyExists {
		requestPreviousExit()
	}
	startExitListener(a)
}

// requestPreviousExit 通知已驻留的旧实例退出，并等它释放托盘图标。
func requestPreviousExit() {
	exitedName, _ := syscall.UTF16PtrFromString(exitedEventName)
	exited, _, _ := procOpenEventW.Call(eventModify, 0, uintptr(unsafe.Pointer(exitedName)))
	exitName, _ := syscall.UTF16PtrFromString(exitEventName)
	exitEv, _, _ := procOpenEventW.Call(eventModify, 0, uintptr(unsafe.Pointer(exitName)))
	if exitEv != 0 {
		procSetEvent.Call(exitEv)
	}
	if exited != 0 {
		procWaitForSingle.Call(exited, 3000)
	}
	if exitEv != 0 {
		procCloseHandle.Call(exitEv)
	}
	if exited != 0 {
		procCloseHandle.Call(exited)
	}
	// 给旧进程一点时间完成退出与托盘图标清理
	time.Sleep(450 * time.Millisecond)
}

// startExitListener 创建退出事件并等待：新实例接管时旧实例收到信号后优雅退出。
func startExitListener(a *App) {
	exitedName, _ := syscall.UTF16PtrFromString(exitedEventName)
	exited, _, _ := procCreateEventW.Call(0, 0, 0, uintptr(unsafe.Pointer(exitedName)))
	exitName, _ := syscall.UTF16PtrFromString(exitEventName)
	exitEv, _, _ := procCreateEventW.Call(0, 0, 0, uintptr(unsafe.Pointer(exitName)))
	singleExitedEvent = exited
	singleExitEvent = exitEv
	if exitEv == 0 {
		return
	}
	go func() {
		procWaitForSingle.Call(exitEv, infiniteWait)
		if exited != 0 {
			procSetEvent.Call(exited)
		}
		a.quitApp()
	}()
}
