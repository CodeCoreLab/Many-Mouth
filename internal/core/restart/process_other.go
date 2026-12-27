//go:build !windows

package restart

import (
	"fmt"
	"syscall"
	"time"
)

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

func stopGracefully(pid int, logPath string) {
	if pid <= 0 {
		return
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		logLine(logPath, fmt.Sprintf("stop pid=%d failed: %v", pid, err))
	}
	deadline := time.Now().Add(time.Duration(GracefulStopSeconds * float64(time.Second)))
	for time.Now().Before(deadline) && pidAlive(pid) {
		time.Sleep(200 * time.Millisecond)
	}
	if pidAlive(pid) {
		logLine(logPath, fmt.Sprintf("pid=%d did not exit in %.1fs; killing", pid, GracefulStopSeconds))
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			logLine(logPath, fmt.Sprintf("kill pid=%d failed: %v", pid, err))
		}
	}
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && pidAlive(pid) {
		time.Sleep(200 * time.Millisecond)
	}
}

func stopProcess(pid int, logPath string) {
	stopGracefully(pid, logPath)
}

func detachedSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
