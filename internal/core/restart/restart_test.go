package restart

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

func testDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func TestServerPID(t *testing.T) {
	self := os.Getpid()
	for _, raw := range []string{"invalid", "0", "-5", "999999999"} {
		t.Setenv("TRAE_MOUTH_MASTER_PID", raw)
		if got := ServerPID(); got != self {
			t.Fatalf("raw %q: ServerPID = %d, want %d", raw, got, self)
		}
	}
	t.Setenv("TRAE_MOUTH_MASTER_PID", strconv.Itoa(self))
	if got := ServerPID(); got != self {
		t.Fatalf("ServerPID = %d, want %d", got, self)
	}
}

func TestInContainer(t *testing.T) {
	if runtime.GOOS == "windows" && InContainer() {
		t.Fatalf("Windows 不应判定为容器")
	}
}

func TestOwnerID(t *testing.T) {
	host, _ := os.Hostname()
	prefix := host + ":" + strconv.Itoa(os.Getpid()) + ":restart-"
	first := OwnerID("restart-")
	second := OwnerID("restart-")
	if !strings.HasPrefix(first, prefix) {
		t.Fatalf("OwnerID = %q, want prefix %q", first, prefix)
	}
	if len(first) != len(prefix)+8 {
		t.Fatalf("OwnerID 随机后缀长度不对: %q", first)
	}
	if first == second {
		t.Fatalf("两次 OwnerID 不应相同: %q", first)
	}
}

func TestTryLockReleaseLock(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	owner1 := OwnerID("test-")
	owner2 := OwnerID("test-")

	if !TryLock(ctx, db, "job", owner1, 30) {
		t.Fatal("首次拿锁应成功")
	}
	if TryLock(ctx, db, "job", owner2, 30) {
		t.Fatal("已被占用时拿锁应失败")
	}
	if !TryLock(ctx, db, "job", owner1, 30) {
		t.Fatal("自己持有应可续期")
	}

	// 错误持有者释放不应删除锁
	ReleaseLock(ctx, db, "job", owner2)
	if TryLock(ctx, db, "job", owner2, 30) {
		t.Fatal("错误持有者释放后锁仍应存在")
	}
	ReleaseLock(ctx, db, "job", owner1)
	if !TryLock(ctx, db, "job", owner2, 30) {
		t.Fatal("释放后应可拿锁")
	}
	ReleaseLock(ctx, db, "job", owner2)

	// 过期锁会被清理
	if _, err := db.Write().Exec(
		"INSERT INTO runtime_locks(name, owner, expires_at) VALUES(?,?,?)",
		"old", "someone", float64(time.Now().Unix())-10); err != nil {
		t.Fatalf("insert expired: %v", err)
	}
	if !TryLock(ctx, db, "old", owner1, 30) {
		t.Fatal("过期锁应可获取")
	}
	ReleaseLock(ctx, db, "old", owner1)

	// ttl 下限为 1 秒
	before := float64(time.Now().UnixNano()) / 1e9
	if !TryLock(ctx, db, "short", owner1, 0.01) {
		t.Fatal("TryLock short 失败")
	}
	var expires float64
	if err := db.Read().QueryRow("SELECT expires_at FROM runtime_locks WHERE name = ?", "short").Scan(&expires); err != nil {
		t.Fatalf("query expires: %v", err)
	}
	if expires < before+0.5 {
		t.Fatalf("expires_at = %f, want >= %f", expires, before+0.5)
	}
	ReleaseLock(ctx, db, "short", owner1)
}

func TestRequestRestartLockedAndMissingHelper(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	cfg := &config.Config{Root: t.TempDir(), DataDir: t.TempDir()}
	if _, err := db.Write().Exec(
		"INSERT INTO runtime_locks(name, owner, expires_at) VALUES(?,?,?)",
		RestartLock, "other", float64(time.Now().Unix())+60); err != nil {
		t.Fatalf("insert lock: %v", err)
	}
	started, err := RequestRestart(ctx, cfg, db)
	if err != nil || started {
		t.Fatalf("已有重启锁时应返回 false,nil，实际 %v, %v", started, err)
	}

	if _, err := db.Write().Exec("DELETE FROM runtime_locks WHERE name = ?", RestartLock); err != nil {
		t.Fatalf("delete lock: %v", err)
	}
	missing := filepath.Join(t.TempDir(), "missing-helper")
	started, err = RequestRestart(ctx, cfg, db, RestartOptions{Delay: 0, Executable: missing})
	if started || err == nil || !strings.Contains(err.Error(), "restart helper missing") {
		t.Fatalf("缺失 helper 应报错，实际 %v, %v", started, err)
	}
	// 失败后应释放锁
	probeOwner := OwnerID("probe-")
	if !TryLock(ctx, db, RestartLock, probeOwner, 30) {
		t.Fatal("失败后应释放重启锁")
	}
	ReleaseLock(ctx, db, RestartLock, probeOwner)
}

func TestWaitForBoot(t *testing.T) {
	calls := 0
	probe := func(ctx context.Context) (string, error) {
		calls++
		if calls < 3 {
			return "old", nil
		}
		return "new", nil
	}
	boot, ok := WaitForBoot(context.Background(), "old", probe, 5*time.Millisecond, time.Second)
	if !ok || boot != "new" || calls != 3 {
		t.Fatalf("WaitForBoot = %q, %v, calls=%d", boot, ok, calls)
	}

	boot, ok = WaitForBoot(context.Background(), "old", func(context.Context) (string, error) {
		return "old", nil
	}, 5*time.Millisecond, 30*time.Millisecond)
	if ok || boot != "" {
		t.Fatalf("超时应返回 false: %q, %v", boot, ok)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if boot, ok := WaitForBoot(ctx, "old", func(context.Context) (string, error) {
		return "new", nil
	}, 5*time.Millisecond, time.Second); ok {
		t.Fatalf("取消的 ctx 不应成功: %q", boot)
	}

	n := 0
	boot, ok = WaitForBoot(context.Background(), "old", func(context.Context) (string, error) {
		n++
		if n == 1 {
			return "", os.ErrNotExist
		}
		return "fresh", nil
	}, 5*time.Millisecond, time.Second)
	if !ok || boot != "fresh" {
		t.Fatalf("错误后重试 = %q, %v", boot, ok)
	}
}

func TestRunHelperInvalidPIDAndEnv(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "restart.log")
	code := RunHelper(HelperOptions{Root: t.TempDir(), PID: 0, LogPath: logPath})
	if code != 2 {
		t.Fatalf("RunHelper code = %d, want 2", code)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	text := string(raw)
	if !strings.Contains(text, "[restart]") || !strings.Contains(text, "invalid pid") {
		t.Fatalf("log = %q", text)
	}

	t.Setenv("TRAE_MOUTH_RESTART_HELPER", "")
	if _, ok := RunHelperFromEnv(); ok {
		t.Fatal("未设置 helper 环境变量时不应运行")
	}
	t.Setenv("TRAE_MOUTH_RESTART_HELPER", "1")
	t.Setenv("TRAE_MOUTH_RESTART_ROOT", "")
	if code, ok := RunHelperFromEnv(); !ok || code != 2 {
		t.Fatalf("RunHelperFromEnv = %d, %v", code, ok)
	}
}
