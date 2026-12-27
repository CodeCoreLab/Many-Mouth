package restart

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// GracefulStopSeconds 是终止旧实例前留给在途请求的收尾时间。
const GracefulStopSeconds = 30.0

// HelperOptions 是重启辅助进程的参数。
type HelperOptions struct {
	Root       string
	PID        int
	Executable string
	LogPath    string
	Delay      float64
}

// RunHelper 等待片刻后结束旧实例并重新拉起服务，返回退出码。
func RunHelper(opts HelperOptions) int {
	root := opts.Root
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	logPath := opts.LogPath
	if logPath == "" {
		logPath = filepath.Join(root, "data", "restart.log")
	}
	pid := opts.PID
	if pid <= 0 {
		logLine(logPath, "invalid pid")
		return 2
	}
	if opts.Delay > 0 {
		time.Sleep(time.Duration(opts.Delay * float64(time.Second)))
	}
	systemd := underSystemd(pid)
	logLine(logPath, fmt.Sprintf("restart helper started root=%s pid=%d systemd=%s", root, pid, boolWord(systemd)))
	if systemd {
		stopGracefully(pid, logPath)
		logLine(logPath, "left restart to systemd")
		return 0
	}
	stopProcess(pid, logPath)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && pidAlive(pid) {
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	executable := opts.Executable
	if executable == "" {
		var err error
		executable, err = os.Executable()
		if err != nil {
			logLine(logPath, fmt.Sprintf("start failed: %v", err))
			return 1
		}
	}
	if err := startDetachedServer(root, executable, logPath); err != nil {
		logLine(logPath, fmt.Sprintf("start failed: %v", err))
		return 1
	}
	return 0
}

// RunHelperFromEnv 供程序入口在启动最开始调用：若当前进程是重启辅助进程则执行并返回 (退出码, true)。
func RunHelperFromEnv() (int, bool) {
	if os.Getenv("TRAE_MOUTH_RESTART_HELPER") == "" {
		return 0, false
	}
	root := os.Getenv("TRAE_MOUTH_RESTART_ROOT")
	if root == "" {
		return 2, true
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(os.Getenv("TRAE_MOUTH_RESTART_PID")))
	delay := RestartDelay
	if raw := strings.TrimSpace(os.Getenv("TRAE_MOUTH_RESTART_DELAY")); raw != "" {
		if parsed, err := strconv.ParseFloat(raw, 64); err == nil {
			delay = parsed
		}
	}
	return RunHelper(HelperOptions{
		Root:       root,
		PID:        pid,
		Executable: os.Getenv("TRAE_MOUTH_RESTART_EXECUTABLE"),
		LogPath:    os.Getenv("TRAE_MOUTH_RESTART_LOG"),
		Delay:      delay,
	}), true
}

func startDetachedServer(root, executable, logPath string) error {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return err
	}
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	cmd := exec.Command(executable)
	cmd.Dir = root
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Env = envWithoutHelper()
	cmd.SysProcAttr = detachedSysProcAttr()
	err = cmd.Start()
	_ = logFile.Close()
	if err != nil {
		return err
	}
	logLine(logPath, "server restarted")
	return nil
}

func envWithoutHelper() []string {
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, item := range env {
		if strings.HasPrefix(item, "TRAE_MOUTH_RESTART_HELPER=") {
			continue
		}
		out = append(out, item)
	}
	return out
}

func logLine(logPath, message string) {
	if logPath == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return
	}
	handle, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer handle.Close()
	_, _ = handle.WriteString(time.Now().Format("2006-01-02 15:04:05") + " [restart] " + message + "\n")
}

func boolWord(value bool) string {
	if value {
		return "True"
	}
	return "False"
}

// underSystemd 判断服务进程是否由 systemd 直接托管。
func underSystemd(pid int) bool {
	if runtime.GOOS == "windows" || pid <= 0 || os.Getenv("INVOCATION_ID") == "" {
		return false
	}
	parent := parentPID(pid)
	if parent <= 0 {
		return false
	}
	return parent == 1 || parentComm(parent) == "systemd"
}

func parentPID(pid int) int {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return -1
	}
	text := string(raw)
	idx := strings.LastIndex(text, ")")
	if idx < 0 || idx+2 > len(text) {
		return -1
	}
	fields := strings.Fields(text[idx+2:])
	if len(fields) < 2 {
		return -1
	}
	parent, err := strconv.Atoi(fields[1])
	if err != nil {
		return -1
	}
	return parent
}

func parentComm(parent int) string {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", parent))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}
