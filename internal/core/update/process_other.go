//go:build !windows

package update

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// restartSystemdService 由独立 updater 调用 systemctl restart 拉起新版本。
// 优先使用当前进程所属的 systemd unit（updater 由网关拉起，继承服务的 cgroup），
// 失败时回退到默认服务名。
func restartSystemdService() error {
	unit := "many-mouth.service"
	if raw, err := os.ReadFile("/proc/self/cgroup"); err == nil {
		const prefix = "0::/system.slice/"
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if !strings.HasPrefix(line, prefix) {
				continue
			}
			candidate := strings.TrimPrefix(line, prefix)
			if len(candidate) > len(".service") && strings.HasSuffix(candidate, ".service") {
				unit = candidate
				break
			}
		}
	}
	if out, err := exec.Command("systemctl", "restart", unit).CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl restart %s: %w: %s", unit, err, truncateRunes(string(out), 160))
	}
	return nil
}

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
