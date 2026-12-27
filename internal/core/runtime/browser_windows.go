//go:build windows

package runtime

import (
	"os/exec"
	"syscall"
)

// OpenBrowser 用系统默认浏览器打开指定地址。
func OpenBrowser(url string) error {
	cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	return cmd.Start()
}
