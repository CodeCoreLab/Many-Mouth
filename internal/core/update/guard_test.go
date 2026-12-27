package update

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	coreruntime "github.com/many-mouth/many-mouth/internal/core/runtime"
)

func TestRestoreTreeReplacesRunningExecutableViaRename(t *testing.T) {
	root := t.TempDir()
	updateDir := filepath.Join(root, "data", "update")
	backup := filepath.Join(updateDir, "backup-test")
	if err := os.MkdirAll(filepath.Join(backup, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "gateway.exe")
	if err := os.WriteFile(target, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backup, "files", "gateway.exe"), []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	rawManifest, _ := json.Marshal(map[string]any{
		"files": []map[string]any{{"path": "gateway.exe", "existed": true}},
		"dirs":  []string{},
	})
	if err := os.WriteFile(filepath.Join(backup, "manifest.json"), rawManifest, 0o644); err != nil {
		t.Fatal(err)
	}
	oldExecutable := currentExecutable
	t.Cleanup(func() { currentExecutable = oldExecutable })
	currentExecutable = func() (string, error) { return target, nil }

	if err := RestoreTree(root, backup, filepath.Join(updateDir, "update.log")); err != nil {
		t.Fatalf("RestoreTree: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "old" {
		t.Fatalf("restored = %q err=%v", string(got), err)
	}
	matches, _ := filepath.Glob(target + ".old-*")
	if len(matches) == 0 {
		t.Fatal("运行中的可执行文件应先改名让位")
	}
}

func TestGuardPendingUpdateRollsBackWhenStartedOnce(t *testing.T) {
	old := coreruntime.Version
	t.Cleanup(func() { coreruntime.Version = old })
	coreruntime.Version = coreruntime.DefaultVersion
	root := t.TempDir()
	updateDir := filepath.Join(root, "data", "update")
	backup := filepath.Join(updateDir, "backup-test")
	if err := os.MkdirAll(filepath.Join(backup, "files", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 当前文件已被新版本覆盖，备份里是旧版本内容。
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "app.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backup, "files", "bin", "app.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := map[string]any{
		"files": []map[string]any{{"path": "bin/app.txt", "existed": true}},
		"dirs":  []string{},
	}
	rawManifest, _ := json.Marshal(manifest)
	if err := os.WriteFile(filepath.Join(backup, "manifest.json"), rawManifest, 0o644); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(updateDir, "state.json")
	marker := map[string]any{
		"target":       "v9.9.9",
		"backup":       backup,
		"state":        statePath,
		"started_once": true,
	}
	raw, _ := json.Marshal(marker)
	if err := os.WriteFile(PendingPath(root), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	msg, rolledBack := GuardPendingUpdate(root)
	if !rolledBack || !strings.Contains(msg, "已自动回滚") {
		t.Fatalf("msg = %q rolledBack=%v", msg, rolledBack)
	}
	got, err := os.ReadFile(filepath.Join(root, "bin", "app.txt"))
	if err != nil || string(got) != "old" {
		t.Fatalf("restored = %q err=%v", string(got), err)
	}
	if _, err := os.Stat(PendingPath(root)); !os.IsNotExist(err) {
		t.Fatal("pending marker should be cleared")
	}
	stateRaw, err := os.ReadFile(statePath)
	if err != nil || !strings.Contains(string(stateRaw), "failed") {
		t.Fatalf("state = %s err=%v", string(stateRaw), err)
	}
}

func TestGuardPendingUpdateRollsBackWhenStartedOnceEvenIfVersionReached(t *testing.T) {
	old := coreruntime.Version
	t.Cleanup(func() { coreruntime.Version = old })
	coreruntime.Version = "1.9.0"

	root := t.TempDir()
	updateDir := filepath.Join(root, "data", "update")
	backup := filepath.Join(updateDir, "backup-test")
	if err := os.MkdirAll(filepath.Join(backup, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backup, "files", "VERSION"), []byte("1.8.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte("1.9.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := map[string]any{
		"files": []map[string]any{{"path": "VERSION", "existed": true}},
		"dirs":  []string{},
	}
	rawManifest, _ := json.Marshal(manifest)
	if err := os.WriteFile(filepath.Join(backup, "manifest.json"), rawManifest, 0o644); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{
		"target":       "v1.9.0",
		"backup":       backup,
		"started_once": true,
	})
	if err := os.WriteFile(PendingPath(root), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	msg, rolledBack := GuardPendingUpdate(root)
	if !rolledBack || !strings.Contains(msg, "已自动回滚") {
		t.Fatalf("started_once 后重启失败应回滚: msg=%q rolledBack=%v", msg, rolledBack)
	}
	got, err := os.ReadFile(filepath.Join(root, "VERSION"))
	if err != nil || string(got) != "1.8.1\n" {
		t.Fatalf("VERSION 应回滚为旧版本 = %q err=%v", string(got), err)
	}
	if _, err := os.Stat(PendingPath(root)); !os.IsNotExist(err) {
		t.Fatal("pending marker 应被清除")
	}
}

func TestGuardPendingUpdateRollsBackOnVersionMismatch(t *testing.T) {
	old := coreruntime.Version
	t.Cleanup(func() { coreruntime.Version = old })
	coreruntime.Version = "1.8.1"

	root := t.TempDir()
	updateDir := filepath.Join(root, "data", "update")
	backup := filepath.Join(updateDir, "backup-test")
	if err := os.MkdirAll(filepath.Join(backup, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backup, "files", "VERSION"), []byte("1.8.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte("1.9.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := map[string]any{
		"files": []map[string]any{{"path": "VERSION", "existed": true}},
		"dirs":  []string{},
	}
	rawManifest, _ := json.Marshal(manifest)
	if err := os.WriteFile(filepath.Join(backup, "manifest.json"), rawManifest, 0o644); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{
		"target":       "v1.9.0",
		"backup":       backup,
		"started_once": true,
	})
	if err := os.WriteFile(PendingPath(root), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	if msg, rolledBack := GuardPendingUpdate(root); !rolledBack || !strings.Contains(msg, "已自动回滚") {
		t.Fatalf("版本未到位应回滚: msg=%q rolledBack=%v", msg, rolledBack)
	}
	got, err := os.ReadFile(filepath.Join(root, "VERSION"))
	if err != nil || string(got) != "1.8.1\n" {
		t.Fatalf("应恢复旧 VERSION = %q err=%v", string(got), err)
	}
}
