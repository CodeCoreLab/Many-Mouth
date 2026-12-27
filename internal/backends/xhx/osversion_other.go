//go:build !windows

package xhx

// systemOSVersion 在非 Windows 平台不提供系统版本，由调用方回退设备画像版本。
func systemOSVersion() string { return "" }
