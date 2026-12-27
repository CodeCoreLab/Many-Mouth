//go:build windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// spawnTrayHelper 在网关开始监听后拉起安装器的托盘宿主（ManyMouth-Setup.exe --tray），
// 让托盘图标跟着网关运行状态出现；已有安装器实例时宿主会立即退出。
func spawnTrayHelper(root string) {
	if root == "" {
		return
	}
	setup := filepath.Join(root, "ManyMouth-Setup.exe")
	if st, err := os.Stat(setup); err != nil || st.IsDir() {
		return
	}
	cmd := exec.Command(setup, "--tray")
	cmd.Dir = root
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	_ = cmd.Start()
}
