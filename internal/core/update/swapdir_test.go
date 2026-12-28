package update

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSwapDirReplacesExistingTarget(t *testing.T) {
	base := t.TempDir()
	newDir := filepath.Join(base, "staging", "user tool")
	target := filepath.Join(base, "user tool")
	keep := filepath.Join(base, "backup", "user tool")
	writeTestFile(t, filepath.Join(newDir, "new.txt"), "new")
	writeTestFile(t, filepath.Join(target, "old.txt"), "old")

	if err := SwapDir(newDir, target, keep); err != nil {
		t.Fatalf("SwapDir: %v", err)
	}
	if got := readTestFile(t, filepath.Join(target, "new.txt")); got != "new" {
		t.Fatalf("target new.txt = %q", got)
	}
	if _, err := os.Stat(filepath.Join(target, "old.txt")); !os.IsNotExist(err) {
		t.Fatalf("target 不应残留旧文件 old.txt: %v", err)
	}
	if got := readTestFile(t, filepath.Join(keep, "old.txt")); got != "old" {
		t.Fatalf("keep old.txt = %q", got)
	}
}

func TestSwapDirRestoresKeepWhenSourceMissing(t *testing.T) {
	base := t.TempDir()
	newDir := filepath.Join(base, "missing-staging")
	target := filepath.Join(base, "user tool")
	keep := filepath.Join(base, "backup", "user tool")
	writeTestFile(t, filepath.Join(target, "old.txt"), "old")

	if err := SwapDir(newDir, target, keep); err == nil {
		t.Fatal("源目录不存在时 SwapDir 应报错")
	}
	if got := readTestFile(t, filepath.Join(target, "old.txt")); got != "old" {
		t.Fatalf("失败后应保留原 target 内容，got %q", got)
	}
}

func TestRunApplyRestartFailureRollsBackFiles(t *testing.T) {
	if inContainer() {
		t.Skip("容器环境下重启路径不同")
	}
	exeName := goExeUnix
	if runtime.GOOS == "windows" {
		exeName = goExeWindows
	}
	root := t.TempDir()
	staging := t.TempDir()
	statePath := filepath.Join(root, "data", "update", "state.json")

	writeTestFile(t, filepath.Join(root, "VERSION"), "0.2.1\n")
	oldExe := filepath.Join(root, exeName)
	writeTestFile(t, oldExe, "old-binary-not-executable")
	writeTestFile(t, filepath.Join(root, userToolDirName, "login_helper.py"), "old-helper")

	writeTestFile(t, filepath.Join(staging, "VERSION"), "0.2.2\n")
	writeTestFile(t, filepath.Join(staging, exeName), "new-binary-not-executable")
	writeTestFile(t, filepath.Join(staging, userToolDirName, "login_helper.py"), "new-helper")

	// 可执行文件内容是纯文本，exec 启动必失败且不会拉起真实服务进程。
	code := RunApply(ApplyOptions{
		Root:       root,
		Staging:    staging,
		Archive:    filepath.Join(t.TempDir(), "pkg.zip"),
		Executable: oldExe,
		PID:        0,
		StatePath:  statePath,
		Target:     "v0.2.2",
	})
	if code == 0 {
		t.Fatal("重启失败时 RunApply 应返回非 0")
	}
	if got := strings.TrimSpace(readTestFile(t, filepath.Join(root, "VERSION"))); got != "0.2.1" {
		t.Fatalf("重启失败后 VERSION 应回滚为 0.2.1，got %q", got)
	}
	if got := readTestFile(t, oldExe); got != "old-binary-not-executable" {
		t.Fatalf("重启失败后可执行文件应回滚，got %q", got)
	}
	if got := readTestFile(t, filepath.Join(root, userToolDirName, "login_helper.py")); got != "old-helper" {
		t.Fatalf("重启失败后 user tool 应回滚，got %q", got)
	}
	if _, err := os.Stat(PendingPath(root)); !os.IsNotExist(err) {
		t.Fatalf("重启失败回滚后不应残留 pending.json: %v", err)
	}
	var st map[string]any
	if err := json.Unmarshal([]byte(readTestFile(t, statePath)), &st); err != nil {
		t.Fatalf("读取 state.json: %v", err)
	}
	if st["status"] != "failed" {
		t.Fatalf("state.json status = %v, want failed", st["status"])
	}
	errText, _ := st["error"].(string)
	if !strings.Contains(errText, "已回滚") {
		t.Fatalf("state.json error 应说明已回滚: %q", errText)
	}
}
