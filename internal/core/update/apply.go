package update

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/restart"
)

const (
	CopyStart           = 90
	CopyEnd             = 97
	PendingFile         = "pending.json"
	GracefulStopSeconds = 30

	versionFileName   = "VERSION"
	userToolDirName   = "user tool"
	goExeWindows      = "gateway.exe"
	goExeUnix         = "gateway"
	updaterExeWindows = "updater.exe"
	updaterExeUnix    = "updater"
)

// 更新时跳过的顶层目录与文件，避免覆盖运行数据与密钥。
var SkipTop = map[string]bool{
	"data":          true,
	".git":          true,
	"node_modules":  true,
	"__pycache__":   true,
	".pytest_cache": true,
}

var SkipNames = map[string]bool{
	".env":               true,
	"master.key":         true,
	"admin-password.txt": true,
	"trae_mouth.lock":    true,
}

// Log 追加写入更新日志，写入失败忽略。
func Log(logPath, message string) {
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
	_, _ = handle.WriteString(time.Now().Format("2006-01-02 15:04:05") + " " + message + "\n")
}

// WriteState 合并更新进度文件字段，写入失败忽略。
func WriteState(path string, changes map[string]any) {
	data := map[string]any{}
	if _, err := os.Stat(path); err == nil {
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return
		}
		var parsed any
		if json.Unmarshal(raw, &parsed) != nil {
			return
		}
		current, ok := parsed.(map[string]any)
		if !ok || current == nil {
			return
		}
		data = current
	}
	for key, value := range changes {
		data[key] = value
	}
	data["updated_at"] = time.Now().Unix()
	raw, err := marshalNoEscape(data)
	if err != nil {
		return
	}
	tmp := withTmpSuffix(path)
	if err := os.WriteFile(tmp, []byte(raw), 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

// PendingPath 返回待确认标记路径。
func PendingPath(root string) string {
	return filepath.Join(root, "data", "update", PendingFile)
}

// WritePending 写入待确认标记。
func WritePending(root string, data map[string]any) error {
	path := PendingPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := marshalNoEscape(data)
	if err != nil {
		return err
	}
	tmp := withTmpSuffix(path)
	if err := os.WriteFile(tmp, []byte(raw), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ClearPending 删除待确认标记，错误忽略。
func ClearPending(root string) {
	_ = os.Remove(PendingPath(root))
}

func movePath(source, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	if info, err := os.Stat(target); err == nil {
		if info.IsDir() {
			_ = os.RemoveAll(target)
		} else {
			_ = os.Remove(target)
		}
	}
	if err := os.Rename(source, target); err == nil {
		return nil
	}
	return copyMove(source, target)
}

func copyMove(source, target string) error {
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		if err := copyFileOnce(source, target); err != nil {
			return err
		}
		return os.Remove(source)
	}
	if err := os.MkdirAll(target, info.Mode().Perm()); err != nil {
		return err
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := copyMove(filepath.Join(source, entry.Name()), filepath.Join(target, entry.Name())); err != nil {
			return err
		}
	}
	return os.RemoveAll(source)
}

func copyFileOnce(source, target string) error {
	src, err := os.Open(source)
	if err != nil {
		return err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	dst, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(dst, src)
	closeErr := dst.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	_ = os.Chtimes(target, info.ModTime(), info.ModTime())
	return nil
}

// SwapDir 用新目录替换目标目录；旧目录整体挪进 keep 保存，回滚时原样挪回。
func SwapDir(newDir, target, keep string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(target); err == nil {
		if err := movePath(target, keep); err != nil {
			return err
		}
	}
	if err := movePath(newDir, target); err != nil {
		if _, keepErr := os.Stat(keep); keepErr == nil {
			if _, targetErr := os.Stat(target); errors.Is(targetErr, os.ErrNotExist) {
				_ = movePath(keep, target)
			}
		}
		return err
	}
	return nil
}

// CopyFile 带重试地拷贝单个文件。
func CopyFile(source, target, logPath string) error {
	_ = logPath
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := copyFileOnce(source, target); err == nil {
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("copy failed: %s -> %s: %v", source, target, lastErr)
}

type manifestFile struct {
	Path    string `json:"path"`
	Existed bool   `json:"existed"`
}

type manifest struct {
	Dirs  []string       `json:"dirs"`
	Files []manifestFile `json:"files"`
}

func writeManifest(backup string, data *manifest) error {
	if err := os.MkdirAll(backup, 0o755); err != nil {
		return err
	}
	raw, err := marshalNoEscape(data)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(backup, "manifest.json"), []byte(raw), 0o644)
}

// isGoLayout 判断安装包是否为 Go 发布包布局（根目录带 VERSION 文件）。
func isGoLayout(staging string) bool {
	info, err := os.Stat(filepath.Join(staging, versionFileName))
	return err == nil && info.Mode().IsRegular()
}

func resolveCurrentExe(root, executable string) string {
	if executable != "" {
		return executable
	}
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(root, filepath.Base(exe))
	}
	return ""
}

func withinRoot(root, path string) bool {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absRoot, absPath)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// goExecutablePair 在 staging 里找当前平台可执行文件，返回源路径与替换目标路径。
func goExecutablePair(staging, root, currentExe string) (string, string) {
	base := ""
	if currentExe != "" {
		base = filepath.Base(currentExe)
	}
	candidates := make([]string, 0, 3)
	if base != "" {
		candidates = append(candidates, base)
	}
	if runtime.GOOS == "windows" {
		candidates = append(candidates, goExeWindows, goExeUnix)
	} else {
		candidates = append(candidates, goExeUnix, goExeWindows)
	}
	for _, name := range candidates {
		if name == "" {
			continue
		}
		source := filepath.Join(staging, name)
		info, err := os.Stat(source)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if currentExe != "" && withinRoot(root, currentExe) {
			// 正在运行的可执行文件不一定叫 gateway（如 many-mouth），
			// 必须替换正在运行的那一个，否则重启后跑的还是旧版本。
			if existing, statErr := os.Stat(currentExe); statErr == nil && existing.Mode().IsRegular() {
				return source, currentExe
			}
		}
		return source, filepath.Join(root, name)
	}
	return "", ""
}

func isGoExecutableName(name, currentExe string) bool {
	if name == goExeWindows || name == goExeUnix || name == updaterExeWindows || name == updaterExeUnix {
		return true
	}
	return currentExe != "" && name == filepath.Base(currentExe)
}

func updaterExecutableName() string {
	if runtime.GOOS == "windows" {
		return updaterExeWindows
	}
	return updaterExeUnix
}

func backupTargetFile(target, root, backup string) (string, bool, error) {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return "", false, err
	}
	info, statErr := os.Stat(target)
	if statErr != nil || info.IsDir() {
		return rel, false, nil
	}
	keep := filepath.Join(backup, "files", rel)
	if err := os.MkdirAll(filepath.Dir(keep), 0o755); err != nil {
		return rel, true, err
	}
	if err := copyFileOnce(target, keep); err != nil {
		return rel, true, err
	}
	return rel, true, nil
}

func backupAndCopyFile(source, target, root, backup, logPath string, data *manifest) error {
	rel, existed, err := backupTargetFile(target, root, backup)
	if err != nil {
		return err
	}
	if err := CopyFile(source, target, logPath); err != nil {
		return err
	}
	data.Files = append(data.Files, manifestFile{Path: filepath.ToSlash(rel), Existed: existed})
	return writeManifest(backup, data)
}

func replaceFile(source, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	if err := os.Rename(source, target); err == nil {
		return nil
	}
	if _, err := os.Stat(target); err == nil {
		if runtime.GOOS == "windows" {
			// 正在运行的可执行文件（主程序或 updater 自身）不能被删除或覆盖，
			// 但可以在同目录改名让位；旧文件留给下次更新或退出后清理。
			old := target + ".old-" + strconv.FormatInt(time.Now().UnixNano(), 10)
			if err := os.Rename(target, old); err == nil {
				if err := os.Rename(source, target); err == nil {
					return nil
				}
				_ = os.Rename(old, target)
			}
		}
		_ = os.Remove(target)
		if err := os.Rename(source, target); err == nil {
			return nil
		}
	}
	if err := copyFileOnce(source, target); err != nil {
		return err
	}
	return os.Remove(source)
}

func backupAndReplaceExecutable(source, target, root, backup string, data *manifest) error {
	rel, existed, err := backupTargetFile(target, root, backup)
	if err != nil {
		return err
	}
	if err := replaceFile(source, target); err != nil {
		return err
	}
	_ = os.Chmod(target, 0o755)
	data.Files = append(data.Files, manifestFile{Path: filepath.ToSlash(rel), Existed: existed})
	return writeManifest(backup, data)
}

func applyGoLayout(staging, root, logPath string, progress func(int, string), backup string, data *manifest, currentExe string) error {
	versionTarget := filepath.Join(root, versionFileName)
	if progress != nil {
		progress(84, "正在更新 VERSION")
	}
	if err := backupAndCopyFile(filepath.Join(staging, versionFileName), versionTarget, root, backup, logPath, data); err != nil {
		return err
	}
	Log(logPath, "replaced VERSION")

	if source, target := goExecutablePair(staging, root, currentExe); source != "" {
		if progress != nil {
			progress(86, "正在更新可执行文件")
		}
		if err := backupAndReplaceExecutable(source, target, root, backup, data); err != nil {
			return err
		}
		Log(logPath, "replaced executable "+filepath.Base(target))
	}
	updaterName := updaterExecutableName()
	updaterSource := filepath.Join(staging, updaterName)
	if info, err := os.Stat(updaterSource); err == nil && info.Mode().IsRegular() {
		if progress != nil {
			progress(87, "正在更新更新器")
		}
		if err := backupAndReplaceExecutable(updaterSource, filepath.Join(root, updaterName), root, backup, data); err != nil {
			return err
		}
		Log(logPath, "replaced executable "+updaterName)
	}

	userToolNew := filepath.Join(staging, userToolDirName)
	if info, err := os.Stat(userToolNew); err == nil && info.IsDir() {
		if progress != nil {
			progress(88, "正在备份并替换 user tool/")
		}
		if err := SwapDir(userToolNew, filepath.Join(root, userToolDirName), filepath.Join(backup, userToolDirName)); err != nil {
			return err
		}
		data.Dirs = append(data.Dirs, userToolDirName)
		if err := writeManifest(backup, data); err != nil {
			return err
		}
		Log(logPath, "swapped user tool/")
	}
	return nil
}

// ApplyTree 替换目录并拷贝其余文件，每一步都记入备份目录里的 manifest。
func ApplyTree(staging, root, logPath string, progress func(percent int, detail string), backup string) error {
	return applyTree(staging, root, logPath, progress, backup, "")
}

func applyTree(staging, root, logPath string, progress func(percent int, detail string), backup, currentExe string) error {
	data := manifest{Dirs: []string{}, Files: []manifestFile{}}
	goLayout := isGoLayout(staging)
	currentExe = resolveCurrentExe(root, currentExe)
	if goLayout {
		if err := applyGoLayout(staging, root, logPath, progress, backup, &data, currentExe); err != nil {
			return err
		}
	} else {
		appNew := filepath.Join(staging, "app")
		if info, err := os.Stat(appNew); err == nil && info.IsDir() {
			if progress != nil {
				progress(85, "正在备份并替换 app/")
			}
			if err := SwapDir(appNew, filepath.Join(root, "app"), filepath.Join(backup, "app")); err != nil {
				return err
			}
			data.Dirs = append(data.Dirs, "app")
			if err := writeManifest(backup, &data); err != nil {
				return err
			}
			Log(logPath, "swapped app/")
		}

		distNew := filepath.Join(staging, "admin-web", "dist")
		if info, err := os.Stat(distNew); err == nil && info.IsDir() {
			if progress != nil {
				progress(88, "正在备份并替换 admin-web/dist/")
			}
			if err := SwapDir(distNew, filepath.Join(root, "admin-web", "dist"), filepath.Join(backup, "admin-web", "dist")); err != nil {
				return err
			}
			data.Dirs = append(data.Dirs, "admin-web/dist")
			if err := writeManifest(backup, &data); err != nil {
				return err
			}
			Log(logPath, "swapped admin-web/dist/")
		}
	}

	type filePair struct{ source, target string }
	files := make([]filePair, 0)
	walkErr := filepath.WalkDir(staging, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return infoErr
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		rel, relErr := filepath.Rel(staging, path)
		if relErr != nil {
			return relErr
		}
		parts := strings.Split(rel, string(os.PathSeparator))
		if len(parts) == 0 || SkipTop[parts[0]] || parts[0] == "app" {
			return nil
		}
		if len(parts) >= 2 && parts[0] == "admin-web" && parts[1] == "dist" {
			return nil
		}
		if len(parts) >= 2 && parts[0] == "tools" && parts[1] == "workspace" {
			return nil
		}
		if SkipNames[filepath.Base(path)] {
			return nil
		}
		if goLayout {
			if parts[0] == userToolDirName {
				return nil
			}
			if len(parts) == 1 && (parts[0] == versionFileName || isGoExecutableName(parts[0], currentExe)) {
				return nil
			}
		}
		files = append(files, filePair{source: path, target: filepath.Join(root, rel)})
		return nil
	})
	if walkErr != nil {
		return walkErr
	}

	span := CopyEnd - CopyStart
	for index, pair := range files {
		rel, err := filepath.Rel(root, pair.target)
		if err != nil {
			return err
		}
		existed := false
		if _, statErr := os.Stat(pair.target); statErr == nil {
			existed = true
		}
		if existed {
			keep := filepath.Join(backup, "files", rel)
			if err := os.MkdirAll(filepath.Dir(keep), 0o755); err != nil {
				return err
			}
			if err := copyFileOnce(pair.target, keep); err != nil {
				return err
			}
		}
		if err := CopyFile(pair.source, pair.target, logPath); err != nil {
			return err
		}
		data.Files = append(data.Files, manifestFile{Path: filepath.ToSlash(rel), Existed: existed})
		if err := writeManifest(backup, &data); err != nil {
			return err
		}
		if progress != nil {
			denom := len(files)
			if denom < 1 {
				denom = 1
			}
			progress(CopyStart+span*(index+1)/denom, "正在拷贝文件")
		}
	}
	Log(logPath, "copied remaining files")
	return nil
}

// currentExecutable 便于测试替换当前运行的可执行文件路径。
var currentExecutable = os.Executable

// inContainer 便于测试替换容器判定。
var inContainer = restart.InContainer

func sameFilePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	aa, errA := filepath.Abs(a)
	bb, errB := filepath.Abs(b)
	if errA == nil {
		a = aa
	}
	if errB == nil {
		b = bb
	}
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// restoreFile 还原单个文件；优先用临时文件改名覆盖，
// 这样目标是正在运行的旧可执行文件时也能在 Linux 上完成回滚。
func restoreFile(keep, target, logPath string) error {
	self, _ := currentExecutable()
	if sameFilePath(target, self) {
		if _, err := os.Stat(target); err == nil {
			old := target + ".old-" + strconv.FormatInt(time.Now().UnixNano(), 10)
			if err := os.Rename(target, old); err == nil {
				if err := CopyFile(keep, target, logPath); err != nil {
					_ = os.Rename(old, target)
					return err
				}
				return nil
			}
		}
	}
	if err := copyFileAtomic(keep, target); err == nil {
		return nil
	}
	return CopyFile(keep, target, logPath)
}

// copyFileAtomic 先写临时文件再改名覆盖目标。
func copyFileAtomic(source, target string) error {
	tmp := target + ".tmp-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if err := copyFileOnce(source, tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// RestoreTree 按 manifest 把被替换的目录和被覆盖的文件还原到更新前。
func RestoreTree(root, backup, logPath string) error {
	manifestPath := filepath.Join(backup, "manifest.json")
	if _, err := os.Stat(manifestPath); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return err
	}
	var data manifest
	if err := json.Unmarshal(raw, &data); err != nil {
		return err
	}
	for i := len(data.Files) - 1; i >= 0; i-- {
		item := data.Files[i]
		rel := filepath.FromSlash(item.Path)
		target := filepath.Join(root, rel)
		keep := filepath.Join(backup, "files", rel)
		if item.Existed {
			if _, err := os.Stat(keep); err == nil {
				if err := restoreFile(keep, target, logPath); err != nil {
					return err
				}
			}
		} else {
			_ = os.Remove(target)
		}
	}
	for i := len(data.Dirs) - 1; i >= 0; i-- {
		name := data.Dirs[i]
		keep := filepath.Join(backup, filepath.FromSlash(name))
		if _, err := os.Stat(keep); err != nil {
			continue
		}
		current := filepath.Join(root, filepath.FromSlash(name))
		if _, err := os.Stat(current); err == nil {
			if err := os.RemoveAll(current); err != nil {
				return err
			}
		}
		if err := movePath(keep, current); err != nil {
			return err
		}
	}
	Log(logPath, fmt.Sprintf("restored files from %s", filepath.Base(backup)))
	return nil
}

// WaitForExit 等待进程退出。
func WaitForExit(pid int, timeout time.Duration) {
	waitForExitPlatform(pid, timeout)
}

// StopServer 结束旧服务进程。
func StopServer(pid int, logPath string) {
	stopServerPlatform(pid, logPath)
}

// ManagedBySystemd 判断服务是否由 systemd 托管。
func ManagedBySystemd(pid int) bool {
	if runtime.GOOS == "windows" {
		return false
	}
	info, err := os.Stat("/run/systemd/system")
	if err != nil || !info.IsDir() {
		return false
	}
	return underSystemd(pid)
}

func underSystemd(pid int) bool {
	if pid <= 0 {
		return false
	}
	// 独立 updater 未必继承主服务的 INVOCATION_ID，直接按 /proc 的父进程判断。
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

// StartServer 拉起新进程；由 systemd 托管时交给 systemd 重启。
func StartServer(root, executable, logPath string, pid int) error {
	if ManagedBySystemd(pid) {
		if err := restartSystemdService(); err == nil {
			Log(logPath, "restarted via systemd")
			return nil
		} else {
			Log(logPath, fmt.Sprintf("systemd restart failed: %v", err))
			return err
		}
	}
	// 非 systemd（zip 直接运行、Windows 等）：文件替换完成后再结束旧服务，避免端口冲突。
	StopServer(pid, logPath)
	if executable == "" {
		var err error
		executable, err = os.Executable()
		if err != nil {
			return err
		}
	}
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
	cmd.Env = envWithoutUpdateHelper()
	cmd.SysProcAttr = detachedSysProcAttr()
	err = cmd.Start()
	_ = logFile.Close()
	if err != nil {
		return err
	}
	Log(logPath, "server restarted")
	return nil
}

func envWithoutUpdateHelper() []string {
	drop := map[string]bool{
		"TRAE_MOUTH_UPDATE_APPLY":      true,
		"TRAE_MOUTH_UPDATE_ROOT":       true,
		"TRAE_MOUTH_UPDATE_STAGING":    true,
		"TRAE_MOUTH_UPDATE_ARCHIVE":    true,
		"TRAE_MOUTH_UPDATE_PID":        true,
		"TRAE_MOUTH_UPDATE_EXECUTABLE": true,
		"TRAE_MOUTH_UPDATE_LOG":        true,
		"TRAE_MOUTH_UPDATE_STATE":      true,
		"TRAE_MOUTH_UPDATE_TARGET":     true,
	}
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, item := range env {
		key, _, _ := strings.Cut(item, "=")
		if drop[key] {
			continue
		}
		out = append(out, item)
	}
	return out
}

// ApplyOptions 是独立安装进程的参数。
type ApplyOptions struct {
	Root       string
	Staging    string
	Archive    string
	PID        int
	Executable string
	LogPath    string
	StatePath  string
	Target     string
}

// RunApply 执行安装、回滚与重启，返回退出码。
func RunApply(opts ApplyOptions) int {
	root := opts.Root
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	staging := opts.Staging
	if abs, err := filepath.Abs(staging); err == nil {
		staging = abs
	}
	archive := opts.Archive
	logPath := opts.LogPath
	if logPath == "" {
		logPath = filepath.Join(root, "data", "update", "update.log")
	}
	updateDir := filepath.Join(root, "data", "update")
	if opts.StatePath != "" {
		updateDir = filepath.Dir(opts.StatePath)
	}
	backup := filepath.Join(updateDir, "backup-"+time.Now().Format("20060102-150405"))
	statePath := opts.StatePath

	setProgress := func(percent int, detail, status string) {
		if statePath != "" {
			WriteState(statePath, map[string]any{
				"status":  status,
				"percent": percent,
				"detail":  detail,
				"error":   "",
			})
		}
	}
	progressFn := func(percent int, detail string) {
		setProgress(percent, detail, "installing")
	}
	cleanupOldExecutables(root)
	Log(logPath, fmt.Sprintf("updater started pid=%d root=%s", opts.PID, root))
	marker := map[string]any{
		"target":       opts.Target,
		"backup":       backup,
		"state":        statePath,
		"started_at":   time.Now().Unix(),
		"started_once": false,
	}
	if err := WritePending(root, marker); err != nil {
		Log(logPath, fmt.Sprintf("pending marker not written: %v", err))
	}

	pid := opts.PID
	if pid < 0 {
		pid = 0
	}
	container := inContainer()
	goLayout := isGoLayout(staging)
	currentExe := resolveCurrentExe(root, opts.Executable)
	startExe := opts.Executable
	if goLayout {
		startExe = currentExe
		if _, target := goExecutablePair(staging, root, currentExe); target != "" {
			startExe = target
		}
	}
	// 独立 updater 与容器模式都可以先替换文件再结束旧服务：
	// Linux 可直接 rename 覆盖正在运行的二进制；Windows 由 replaceFile 改名让位。
	// 先完成替换能避免「服务已停但更新未完成」的中间态。
	logLine := "replacing files while server runs"
	if container {
		logLine = "container: " + logLine
	}
	Log(logPath, logLine)
	errMsg := ""
	if err := applyTree(staging, root, logPath, progressFn, backup, currentExe); err != nil {
		errMsg = fmt.Sprintf("安装失败：%s", truncateRunes(err.Error(), 200))
		Log(logPath, fmt.Sprintf("update failed: %v", err))
		if rollbackErr := RestoreTree(root, backup, logPath); rollbackErr != nil {
			Log(logPath, fmt.Sprintf("rollback failed: %v", rollbackErr))
			errMsg = fmt.Sprintf("安装失败且回滚未完成：%s", truncateRunes(rollbackErr.Error(), 160))
		} else {
			Log(logPath, "rolled back: previous files restored")
		}
		ClearPending(root)
	} else {
		Log(logPath, "update applied")
	}
	_ = os.RemoveAll(staging)
	_ = os.Remove(archive)
	if errMsg != "" {
		if statePath != "" {
			WriteState(statePath, map[string]any{
				"status":  "failed",
				"percent": nil,
				"detail":  "",
				"error":   errMsg,
			})
		}
		if goLayout {
			startExe = currentExe
		}
	} else {
		setProgress(97, "正在重启服务", "restarting")
	}
	if container {
		if errMsg != "" {
			return 1
		}
		// 结束主进程，由容器重启策略拉起已替换的新版本
		StopServer(pid, logPath)
		return 0
	}
	if err := StartServer(root, startExe, logPath, pid); err != nil {
		Log(logPath, fmt.Sprintf("restart failed: %v", err))
		if errMsg == "" {
			// 文件已替换但服务没拉起来：回滚文件并清掉 pending，避免磁盘已是新版而进程仍是旧版。
			if rbErr := RestoreTree(root, backup, logPath); rbErr != nil {
				Log(logPath, fmt.Sprintf("rollback after restart failure failed: %v", rbErr))
			} else {
				Log(logPath, "rolled back after restart failure")
				ClearPending(root)
			}
			if !processAlive(pid) {
				// 原进程已退出时直接把回滚后的旧版本拉起来（不依赖 systemctl 权限）。
				oldExe := startExe
				if goLayout {
					oldExe = currentExe
				}
				if startErr := StartServer(root, oldExe, logPath, 0); startErr != nil {
					Log(logPath, fmt.Sprintf("start restored server failed: %v", startErr))
				}
			}
			if statePath != "" {
				WriteState(statePath, map[string]any{
					"status":  "failed",
					"percent": nil,
					"detail":  "",
					"error":   fmt.Sprintf("重启失败，已回滚到更新前文件：%s", truncateRunes(err.Error(), 160)),
				})
			}
			return 1
		}
		if statePath != "" {
			WriteState(statePath, map[string]any{
				"status": "failed",
				"error":  fmt.Sprintf("重启失败：%s", truncateRunes(err.Error(), 200)),
			})
		}
		return 1
	}
	if errMsg != "" {
		return 1
	}
	return 0
}

// RunApplyFromEnv 供程序入口在启动最开始调用：若当前进程是安装辅助进程则执行并返回 (退出码, true)。
func RunApplyFromEnv() (int, bool) {
	if os.Getenv("TRAE_MOUTH_UPDATE_APPLY") == "" {
		return 0, false
	}
	opts := ApplyOptions{
		Root:       os.Getenv("TRAE_MOUTH_UPDATE_ROOT"),
		Staging:    os.Getenv("TRAE_MOUTH_UPDATE_STAGING"),
		Archive:    os.Getenv("TRAE_MOUTH_UPDATE_ARCHIVE"),
		Executable: os.Getenv("TRAE_MOUTH_UPDATE_EXECUTABLE"),
		LogPath:    os.Getenv("TRAE_MOUTH_UPDATE_LOG"),
		StatePath:  os.Getenv("TRAE_MOUTH_UPDATE_STATE"),
		Target:     os.Getenv("TRAE_MOUTH_UPDATE_TARGET"),
	}
	opts.PID, _ = strconv.Atoi(strings.TrimSpace(os.Getenv("TRAE_MOUTH_UPDATE_PID")))
	if opts.Root == "" || opts.Staging == "" || opts.Archive == "" {
		return 2, true
	}
	return RunApply(opts), true
}
