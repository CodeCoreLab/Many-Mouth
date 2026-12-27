package update

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const precheckEnv = "MANY_MOUTH_PRECHECK"

// GuardPendingUpdate 在进程启动最前面确认上一次更新是否已被新版本接管，
// 新版本加载不了或上次启动后未完成启动时按备份回滚。
// 返回说明文字与是否已执行回滚（调用方应退出并拉起恢复后的旧版本）。
// 与 Python 版 run.py 的 guard_pending_update 行为一致：
// 是否清除 pending 只由应用启动完成后的 CommitPending 决定。
func GuardPendingUpdate(root string) (string, bool) {
	markerPath := PendingPath(root)
	raw, err := os.ReadFile(markerPath)
	if err != nil {
		return "", false
	}
	var marker map[string]any
	if json.Unmarshal(raw, &marker) != nil {
		marker = nil
	}
	backup := stringValue(marker["backup"])
	if marker == nil || backup == "" {
		ClearPending(root)
		return "", false
	}
	if info, statErr := os.Stat(backup); statErr != nil || !info.IsDir() {
		ClearPending(root)
		return "", false
	}
	// 上次运行留下的 .old-* 文件此时已不再被占用，顺手清理。
	cleanupOldExecutables(root)

	reason := ""
	if startedOnce(marker) {
		reason = "新版本启动失败"
	} else if !precheckNewCode(root) {
		reason = "新版本代码无法加载"
	} else {
		// 首次用新代码启动：先记下标记；只有真正启动完成才由 CommitPending 清除。
		marker["started_once"] = true
		if data, err := json.Marshal(marker); err == nil {
			_ = os.WriteFile(markerPath, data, 0o644)
		}
		return "", false
	}

	logPath := filepath.Join(root, "data", "update", "update.log")
	message := ""
	if restoreErr := RestoreTree(root, backup, logPath); restoreErr != nil {
		message = fmt.Sprintf("%s，自动回滚未完成：%s", reason, truncateRunes(restoreErr.Error(), 160))
	} else {
		message = fmt.Sprintf("%s，已自动回滚到更新前的版本", reason)
	}
	ClearPending(root)
	reportGuardFailure(marker, message)
	return message, true
}

// cleanupOldExecutables 删除回滚时被改名让位的旧可执行文件。
func cleanupOldExecutables(root string) {
	matches, _ := filepath.Glob(filepath.Join(root, "*.old-*"))
	for _, path := range matches {
		_ = os.Remove(path)
	}
}

func startedOnce(marker map[string]any) bool {
	switch v := marker["started_once"].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(strings.TrimSpace(v), "true") || v == "1"
	case float64:
		return v != 0
	}
	return false
}

// precheckNewCode 用子进程执行当前可执行文件的预检模式，确认新版本代码能启动。
func precheckNewCode(root string) bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-precheck", "-root", root)
	cmd.Env = append(os.Environ(), precheckEnv+"=1")
	cmd.Dir = root
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd.Run() == nil
}

func reportGuardFailure(marker map[string]any, message string) {
	statePath := stringValue(marker["state"])
	if statePath == "" {
		return
	}
	WriteState(statePath, map[string]any{
		"status":     "failed",
		"percent":    nil,
		"detail":     "",
		"error":      message,
		"updated_at": time.Now().Unix(),
	})
}
