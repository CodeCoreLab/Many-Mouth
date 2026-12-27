package restart

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

const (
	RestartLock  = "restart"
	RestartDelay = 1.5
)

// RestartOptions 控制重启辅助进程的拉起参数。
type RestartOptions struct {
	Delay      float64
	Executable string
}

// ServerPID 返回当前服务实例的根进程号（多 worker 时是主进程）。
func ServerPID() int {
	raw := strings.TrimSpace(os.Getenv("TRAE_MOUTH_MASTER_PID"))
	if raw != "" {
		if pid, err := strconv.Atoi(raw); err == nil && pid > 0 && pidAlive(pid) {
			return pid
		}
	}
	return os.Getpid()
}

// InContainer 判断是否运行在容器内：容器内不能靠辅助进程原地重启。
func InContainer() bool {
	if runtime.GOOS == "windows" {
		return false
	}
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	if _, err := os.Stat("/run/.containerenv"); err == nil {
		return true
	}
	return false
}

// RequestRestart 拉起重启辅助进程；已有重启在进行时返回 false。
func RequestRestart(ctx context.Context, cfg *config.Config, db *store.DB, opts ...RestartOptions) (bool, error) {
	option := RestartOptions{Delay: RestartDelay}
	if len(opts) > 0 {
		option = opts[0]
	}
	owner := OwnerID("restart-")
	if !TryLock(ctx, db, RestartLock, owner, 30.0) {
		return false, nil
	}
	released := false
	defer func() {
		if !released {
			ReleaseLock(ctx, db, RestartLock, owner)
		}
	}()

	executable := option.Executable
	if executable == "" {
		var err error
		executable, err = os.Executable()
		if err != nil {
			return false, err
		}
	}
	if _, err := os.Stat(executable); err != nil {
		return false, errors.New("restart helper missing")
	}
	if cfg == nil {
		return false, errors.New("restart: nil config")
	}
	root := cfg.Root
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	logPath := filepath.Join(cfg.DataDir, "restart.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return false, err
	}
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return false, err
	}
	cmd := exec.Command(executable)
	cmd.Dir = cfg.Root
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Env = append(os.Environ(),
		"TRAE_MOUTH_RESTART_HELPER=1",
		"TRAE_MOUTH_RESTART_ROOT="+root,
		"TRAE_MOUTH_RESTART_PID="+strconv.Itoa(ServerPID()),
		"TRAE_MOUTH_RESTART_EXECUTABLE="+executable,
		"TRAE_MOUTH_RESTART_LOG="+logPath,
		"TRAE_MOUTH_RESTART_DELAY="+strconv.FormatFloat(option.Delay, 'g', -1, 64),
	)
	cmd.SysProcAttr = detachedSysProcAttr()
	err = cmd.Start()
	_ = logFile.Close()
	if err != nil {
		return false, err
	}
	released = true
	return true, nil
}

// WaitForBoot 轮询 probe 返回的 boot_id，直到出现与 oldBootID 不同的新值或超时。
func WaitForBoot(ctx context.Context, oldBootID string, probe func(context.Context) (string, error), interval, timeout time.Duration) (string, bool) {
	if interval <= 0 {
		interval = 500 * time.Millisecond
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		if ctx.Err() != nil {
			return "", false
		}
		if probe != nil {
			if boot, err := probe(ctx); err == nil && boot != "" && boot != oldBootID {
				return boot, true
			}
		}
		if !time.Now().Before(deadline) {
			return "", false
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", false
		case <-timer.C:
		}
	}
}

// OwnerID 生成跨进程唯一的持有者标识：主机名 + 进程号 + 随机后缀。
func OwnerID(prefix string) string {
	host, _ := os.Hostname()
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%s:%d:%s%08x", host, os.Getpid(), prefix, time.Now().UnixNano()&0xffffffff)
	}
	return fmt.Sprintf("%s:%d:%s%s", host, os.Getpid(), prefix, hex.EncodeToString(buf))
}

// TryLock 尝试获取跨进程锁；成功（或本来由自己持有）返回 true。
func TryLock(ctx context.Context, db *store.DB, name, owner string, ttl float64) bool {
	if db == nil {
		return false
	}
	lease := ttl
	if lease < 1 {
		lease = 1
	}
	ok := false
	err := db.Tx(ctx, func(tx *sql.Tx) error {
		now := float64(time.Now().UnixNano()) / 1e9
		if _, err := tx.ExecContext(ctx, "DELETE FROM runtime_locks WHERE expires_at <= ?", now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT OR IGNORE INTO runtime_locks(name, owner, expires_at) VALUES(?,?,?)",
			name, owner, now+lease); err != nil {
			return err
		}
		var current string
		err := tx.QueryRowContext(ctx, "SELECT owner FROM runtime_locks WHERE name = ?", name).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if current != owner {
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE runtime_locks SET expires_at = ? WHERE name = ? AND owner = ?",
			now+lease, name, owner); err != nil {
			return err
		}
		ok = true
		return nil
	})
	if err != nil {
		return false
	}
	return ok
}

// ReleaseLock 释放自己持有的跨进程锁，错误忽略。
func ReleaseLock(ctx context.Context, db *store.DB, name, owner string) {
	if db == nil {
		return
	}
	_ = db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			"DELETE FROM runtime_locks WHERE name = ? AND owner = ?", name, owner)
		return err
	})
}
