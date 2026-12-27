//go:build !windows

package update

import (
	"fmt"
	"syscall"
	"time"
)

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

func waitForExitPlatform(pid int, timeout time.Duration) {
	if pid <= 0 {
		return
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func stopServerPlatform(pid int, logPath string) {
	if pid <= 0 {
		return
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		Log(logPath, fmt.Sprintf("stop pid=%d failed: %v", pid, err))
	}
	deadline := time.Now().Add(time.Duration(GracefulStopSeconds) * time.Second)
	for time.Now().Before(deadline) && processAlive(pid) {
		time.Sleep(200 * time.Millisecond)
	}
	if processAlive(pid) {
		Log(logPath, fmt.Sprintf("pid=%d did not exit in %ds; killing", pid, GracefulStopSeconds))
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			Log(logPath, fmt.Sprintf("kill pid=%d failed: %v", pid, err))
		}
	}
	WaitForExit(pid, 90*time.Second)
}

func detachedSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
