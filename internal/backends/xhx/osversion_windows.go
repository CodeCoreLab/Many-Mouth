//go:build windows

package xhx

import (
	"fmt"
	"syscall"
	"unsafe"
)

type osVersionInfoExW struct {
	size             uint32
	majorVersion     uint32
	minorVersion     uint32
	buildNumber      uint32
	platformID       uint32
	csdVersion       [128]uint16
	servicePackMajor uint16
	servicePackMinor uint16
	suiteMask        uint16
	productType      byte
	reserved         byte
}

// systemOSVersion 读取真实 Windows 系统版本（对齐官方 process.getSystemVersion()）。
func systemOSVersion() string {
	ntdll := syscall.NewLazyDLL("ntdll.dll")
	proc := ntdll.NewProc("RtlGetVersion")
	var info osVersionInfoExW
	info.size = uint32(unsafe.Sizeof(info))
	r1, _, _ := proc.Call(uintptr(unsafe.Pointer(&info)))
	if r1 != 0 || info.majorVersion == 0 {
		return ""
	}
	return fmt.Sprintf("%d.%d.%d", info.majorVersion, info.minorVersion, info.buildNumber)
}
