//go:build !windows

package runtime

import (
	"os/exec"
	"runtime"
)

// OpenBrowser 用系统默认浏览器打开指定地址。
func OpenBrowser(url string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	return exec.Command(name, url).Start()
}
