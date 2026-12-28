package update

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestUpdaterExecutablePrefersDedicatedBinary(t *testing.T) {
	dir := t.TempDir()
	mainExe := filepath.Join(dir, "gateway")
	updaterName := "updater"
	if runtime.GOOS == "windows" {
		mainExe += ".exe"
		updaterName += ".exe"
	}
	updaterExe := filepath.Join(dir, updaterName)
	writeTestFile(t, mainExe, "main")
	writeTestFile(t, updaterExe, "updater")

	if got := UpdaterExecutable("", mainExe); got != updaterExe {
		t.Fatalf("UpdaterExecutable = %q, want %q", got, updaterExe)
	}

	// 旧发布包未携带独立 updater 时回退到主程序，保持兼容。
	if err := os.Remove(updaterExe); err != nil {
		t.Fatal(err)
	}
	if got := UpdaterExecutable("", mainExe); got != mainExe {
		t.Fatalf("UpdaterExecutable fallback = %q, want %q", got, mainExe)
	}
}

func TestApplyGoLayoutReplacesUpdaterBinary(t *testing.T) {
	root := t.TempDir()
	staging := t.TempDir()
	backup := filepath.Join(t.TempDir(), "backup")
	gatewayName := goExeUnix
	updaterName := updaterExeUnix
	if runtime.GOOS == "windows" {
		gatewayName = goExeWindows
		updaterName = updaterExeWindows
	}
	writeTestFile(t, filepath.Join(root, versionFileName), "0.2.0")
	writeTestFile(t, filepath.Join(root, gatewayName), "old-gateway")
	writeTestFile(t, filepath.Join(root, updaterName), "old-updater")
	writeTestFile(t, filepath.Join(root, "data", "keep.db"), "keep")
	writeTestFile(t, filepath.Join(staging, versionFileName), "0.2.1")
	writeTestFile(t, filepath.Join(staging, gatewayName), "new-gateway")
	writeTestFile(t, filepath.Join(staging, updaterName), "new-updater")
	writeTestFile(t, filepath.Join(staging, "data", "skip.txt"), "skip")

	logPath := filepath.Join(root, "data", "update", "update.log")
	if err := ApplyTree(staging, root, logPath, nil, backup); err != nil {
		t.Fatalf("ApplyTree: %v", err)
	}
	assertFile := func(path, want string) {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if string(got) != want {
			t.Fatalf("%s = %q, want %q", path, got, want)
		}
	}
	assertFile(filepath.Join(root, versionFileName), "0.2.1")
	assertFile(filepath.Join(root, gatewayName), "new-gateway")
	assertFile(filepath.Join(root, updaterName), "new-updater")
	assertFile(filepath.Join(root, "data", "keep.db"), "keep")
	if _, err := os.Stat(filepath.Join(root, "data", "skip.txt")); !os.IsNotExist(err) {
		t.Fatalf("data/skip.txt should be skipped, stat err = %v", err)
	}
}
