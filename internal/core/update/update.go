package update

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/egress"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

// 在线更新默认仓库：未配置该项时指向本项目 Release，开箱即可检查更新。
const DefaultRepo = "taylorpelisse/Many-Mouth"

const (
	UpdateScopePatch = "patch"
	UpdateScopeMinor = "minor"
	UpdateScopeAll   = "all"
)

// 更新范围与自动更新范围。
var (
	UpdateScopes     = []string{UpdateScopePatch, UpdateScopeMinor, UpdateScopeAll}
	AutoUpdateScopes = []string{UpdateScopePatch, UpdateScopeMinor}
)

const (
	AutoUpdateIdleSeconds = 60
	LastRequestKey        = "runtime:last_request_at"
	CacheTTL              = 3600
	MinRefreshGap         = 60
	MaxZipBytes           = 200 * 1024 * 1024
	MaxExtractBytes       = 300 * 1024 * 1024
	MaxFileBytes          = 50 * 1024 * 1024
	UserAgent             = "Many-Mouth-Updater"
	StateFile             = "state.json"
	VersionUnchangedError = "服务重启后版本未变化，请查看 data/update/update.log"
	TerminalTTL           = config.SecondsPerDay

	// 单一进度曲线：准备 1-2、下载 2-60、校验 60-62、解压 62-85、替换与拷贝 85-97、重启 97-100。
	DownloadStart = 2
	DownloadEnd   = 60
	VerifyEnd     = 62
	ExtractStart  = VerifyEnd
	ExtractEnd    = 85
	DeployStart   = ExtractEnd
)

var (
	JobStatuses    = []string{"downloading", "installing", "restarting", "done", "failed"}
	ActiveStatuses = []string{"downloading", "installing", "restarting"}
)

// GitHubTokenKey 是 GitHub Token 在 settings 表中的键。
const GitHubTokenKey = "update:github_token"

// 测试可覆盖的 GitHub API 基地址。
var apiBaseURL = "https://api.github.com"

var (
	tokenMu     sync.RWMutex
	githubToken string
)

// SetGitHubToken 设置访问 GitHub API 使用的 Token；空字符串表示匿名访问。
// 变化时清空检查缓存，让下一次检查立即使用新 Token。
func SetGitHubToken(token string) {
	token = strings.TrimSpace(token)
	tokenMu.Lock()
	changed := githubToken != token
	githubToken = token
	tokenMu.Unlock()
	if changed {
		ResetCache()
	}
}

// GitHubToken 返回当前配置的 GitHub Token。
func GitHubToken() string {
	tokenMu.RLock()
	defer tokenMu.RUnlock()
	return githubToken
}

var (
	baseVersionRe      = regexp.MustCompile(`^(\d+(?:\.\d+)*)`)
	versionLineRe      = regexp.MustCompile(`(?m)^VERSION\s*=\s*"([^"]+)"`)
	checksumRe         = regexp.MustCompile(`\b([0-9a-fA-F]{64})\b`)
	invalidTagRe       = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	errArchiveTooLarge = errors.New("release archive is too large")
)

// Repo 返回更新源仓库；环境变量显式留空表示不启用在线更新。
func Repo() string {
	if value, ok := os.LookupEnv("TRAE_MOUTH_UPDATE_REPO"); ok {
		return strings.TrimSpace(value)
	}
	return DefaultRepo
}

func ReleasesURL() string {
	repo := Repo()
	if repo == "" {
		return ""
	}
	return apiBaseURL + "/repos/" + repo + "/releases/latest"
}

func ReleasesListURL() string {
	repo := Repo()
	if repo == "" {
		return ""
	}
	return apiBaseURL + "/repos/" + repo + "/releases?per_page=30"
}

// ParseVersion 解析版本号为数字段；读不到时返回 nil。
func ParseVersion(value string) []int {
	text := strings.TrimLeft(strings.TrimSpace(value), "vV")
	match := baseVersionRe.FindStringSubmatch(text)
	if match == nil {
		return nil
	}
	rawParts := strings.Split(match[1], ".")
	parts := make([]int, 0, max(3, len(rawParts)))
	for _, part := range rawParts {
		n, err := strconv.Atoi(part)
		if err != nil {
			return nil
		}
		parts = append(parts, n)
	}
	for len(parts) < 3 {
		parts = append(parts, 0)
	}
	return parts
}

func compareVersions(a, b []int) int {
	n := max(len(a), len(b))
	for i := 0; i < n; i++ {
		av, bv := 0, 0
		if i < len(a) {
			av = a[i]
		}
		if i < len(b) {
			bv = b[i]
		}
		if av < bv {
			return -1
		}
		if av > bv {
			return 1
		}
	}
	return 0
}

// UpdateScope 返回允许的更新范围；无法识别的值按 minor 处理。
func UpdateScope(value string) string {
	text := strings.ToLower(strings.TrimSpace(value))
	if text == UpdateScopePatch || text == UpdateScopeMinor || text == UpdateScopeAll {
		return text
	}
	return UpdateScopeMinor
}

// InScope 判断 target 是否落在 current 允许更新的范围内。
func InScope(current, target, scope string) bool {
	level := UpdateScope(scope)
	if level == UpdateScopeAll {
		return true
	}
	base := ParseVersion(current)
	version := ParseVersion(target)
	if len(base) == 0 || len(version) == 0 {
		return false
	}
	kept := 1
	if level == UpdateScopePatch {
		kept = 2
	}
	for i := 0; i < kept; i++ {
		if version[i] != base[i] {
			return false
		}
	}
	return true
}

// ReleaseInfo 是从一条 Release 记录里提取出的字段。
type ReleaseInfo struct {
	Latest      string `json:"latest"`
	Notes       string `json:"notes"`
	ReleaseURL  string `json:"release_url"`
	PublishedAt string `json:"published_at"`
	ZipURL      string `json:"zip_url"`
	ShaURL      string `json:"sha_url"`
}

// CheckOptions 控制检查更新行为。
type CheckOptions struct {
	Force      bool
	MaxAge     *float64
	Scope      string
	HTTPClient *http.Client
}

// CheckResult 是检查更新的结果。
type CheckResult struct {
	OK      bool   `json:"ok"`
	Current string `json:"current"`
	ReleaseInfo
	LatestAny string `json:"latest_any"`
	Available bool   `json:"available"`
	Error     string `json:"error"`
	Scope     string `json:"scope"`
	Disabled  bool   `json:"disabled,omitempty"`
}

func emptyRelease() ReleaseInfo { return ReleaseInfo{} }

// ParseRelease 从一条 Release 记录里取出更新要用的字段。
func ParseRelease(data map[string]any) ReleaseInfo {
	if data == nil {
		return emptyRelease()
	}
	assets := []any{}
	if raw, ok := data["assets"].([]any); ok {
		assets = raw
	}
	var zipAsset, shaAsset map[string]any
	for _, raw := range assets {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name := stringValue(item["name"])
		if zipAsset == nil && strings.HasSuffix(name, ".zip") {
			zipAsset = item
		}
		if shaAsset == nil && strings.HasSuffix(name, ".zip.sha256") {
			shaAsset = item
		}
	}
	return ReleaseInfo{
		Latest:      strings.TrimSpace(stringValue(data["tag_name"])),
		Notes:       truncateRunes(stringValue(data["body"]), 20000),
		ReleaseURL:  stringValue(data["html_url"]),
		PublishedAt: stringValue(data["published_at"]),
		ZipURL:      stringValue(assetURL(zipAsset)),
		ShaURL:      stringValue(assetURL(shaAsset)),
	}
}

func assetURL(asset map[string]any) any {
	if asset == nil {
		return nil
	}
	return asset["browser_download_url"]
}

func stringValue(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		return fmt.Sprint(v)
	}
}

func truthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case float64:
		return v != 0
	case int:
		return v != 0
	case int64:
		return v != 0
	default:
		return true
	}
}

func truncateRunes(text string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit])
}

func newRequest(ctx context.Context, method, url string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", UserAgent)
	if token := GitHubToken(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req, nil
}

type httpStatusError struct {
	Status     int
	StatusText string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.StatusText)
}

// newestInScope 在发布列表里找比 current 新且在允许范围内的最新版本。
func newestInScope(ctx context.Context, client *http.Client, current, scope string) ReleaseInfo {
	url := ReleasesListURL()
	if url == "" {
		return emptyRelease()
	}
	req, err := newRequest(ctx, http.MethodGet, url)
	if err != nil {
		return emptyRelease()
	}
	resp, err := client.Do(req)
	if err != nil {
		return emptyRelease()
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return emptyRelease()
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return emptyRelease()
	}
	var parsed any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return emptyRelease()
	}
	items, ok := parsed.([]any)
	if !ok {
		return emptyRelease()
	}
	base := ParseVersion(current)
	chosen := emptyRelease()
	chosenVersion := base
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok || truthy(item["draft"]) || truthy(item["prerelease"]) {
			continue
		}
		tag := strings.TrimSpace(stringValue(item["tag_name"]))
		version := ParseVersion(tag)
		if compareVersions(version, chosenVersion) > 0 && InScope(current, tag, scope) {
			chosen = ParseRelease(item)
			chosenVersion = version
		}
	}
	return chosen
}

type updateCacheEntry struct {
	at   time.Time
	data CheckResult
}

var (
	cacheMu      sync.Mutex
	cacheByScope = map[string]updateCacheEntry{}
)

// ResetCache 清空检查更新缓存（测试用）。
func ResetCache() {
	cacheMu.Lock()
	cacheByScope = map[string]updateCacheEntry{}
	cacheMu.Unlock()
}

// CheckUpdate 查询可更新到的 Release；max_age 可临时缩短缓存时间。
func CheckUpdate(ctx context.Context, current string, opts ...CheckOptions) CheckResult {
	option := CheckOptions{Scope: UpdateScopeAll}
	if len(opts) > 0 {
		option = opts[0]
		if option.Scope == "" {
			option.Scope = UpdateScopeAll
		}
	}
	level := UpdateScope(option.Scope)
	now := time.Now()
	ttlSeconds := float64(CacheTTL)
	if option.MaxAge != nil {
		ttlSeconds = math.Max(MinRefreshGap, *option.MaxAge)
	}
	ttl := time.Duration(ttlSeconds * float64(time.Second))
	cacheMu.Lock()
	if entry, ok := cacheByScope[level]; !option.Force && ok && now.Sub(entry.at) < ttl {
		cached := entry.data
		cacheMu.Unlock()
		return cached
	}
	cacheMu.Unlock()

	result := CheckResult{
		OK:      false,
		Current: current,
		Scope:   level,
	}
	url := ReleasesURL()
	if url == "" {
		result.OK = true
		result.Disabled = true
		saved := result
		cacheMu.Lock()
		cacheByScope[level] = updateCacheEntry{at: time.Now(), data: saved}
		cacheMu.Unlock()
		return result
	}
	currentVersion := ParseVersion(current)
	client := option.HTTPClient
	if client == nil {
		client = egress.NewHTTPClient(10 * time.Second)
	}
	req, err := newRequest(ctx, http.MethodGet, url)
	if err == nil {
		var resp *http.Response
		resp, err = client.Do(req)
		if err == nil {
			func() {
				defer resp.Body.Close()
				if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
					err = &httpStatusError{Status: resp.StatusCode, StatusText: http.StatusText(resp.StatusCode)}
					return
				}
				body, readErr := io.ReadAll(resp.Body)
				if readErr != nil {
					err = readErr
					return
				}
				var parsed any
				if jsonErr := json.Unmarshal(body, &parsed); jsonErr != nil {
					err = jsonErr
					return
				}
				data, _ := parsed.(map[string]any)
				fields := ParseRelease(data)
				newer := compareVersions(ParseVersion(fields.Latest), currentVersion) > 0
				if newer {
					result.LatestAny = fields.Latest
				}
				if newer && !InScope(current, fields.Latest, level) {
					fields = newestInScope(ctx, client, current, level)
				}
				result.ReleaseInfo = fields
				newer = compareVersions(ParseVersion(fields.Latest), currentVersion) > 0
				result.OK = true
				result.Available = newer && fields.ZipURL != "" && fields.ShaURL != ""
				if newer && !result.Available {
					result.Error = "release assets missing"
				}
			}()
		}
	}
	if err != nil {
		result.Error = truncateRunes(err.Error(), 300)
	}
	saved := result
	cacheMu.Lock()
	cacheByScope[level] = updateCacheEntry{at: time.Now(), data: saved}
	cacheMu.Unlock()
	return result
}

// IdleSeconds 返回距离最近一次请求活动过了多少秒；有请求正在处理时返回 0。
func IdleSeconds(ctx context.Context, db *store.DB, now ...time.Time) float64 {
	moment := time.Now()
	if len(now) > 0 {
		moment = now[0]
	}
	if db == nil {
		return 0
	}
	var latestCreated sql.NullInt64
	if err := db.Read().QueryRowContext(ctx,
		"SELECT MAX(created_at) FROM account_inflight WHERE expires_at > ?",
		moment.Unix()).Scan(&latestCreated); err != nil {
		return 0
	}
	if latestCreated.Valid && latestCreated.Int64 != 0 {
		return 0
	}
	raw, ok, err := db.GetSetting(ctx, LastRequestKey)
	if err != nil {
		return 0
	}
	if !ok {
		raw = ""
	}
	latest := parseSettingFloat(raw)
	idle := float64(moment.UnixNano())/1e9 - latest
	if idle < 0 {
		return 0
	}
	return idle
}

func parseSettingFloat(raw string) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if f, err := strconv.ParseFloat(raw, 64); err == nil {
		return f
	}
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return 0
	}
	switch v := value.(type) {
	case float64:
		return v
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return f
		}
	}
	return 0
}

// AutoUpdateOnce 执行一次自动更新检查，返回（结果，距最近请求的秒数，可更新到的版本）。
func AutoUpdateOnce(ctx context.Context, cfg *config.Config, db *store.DB, current string) (string, float64, string) {
	scope := ""
	if cfg != nil {
		scope = strings.ToLower(strings.TrimSpace(cfg.AutoUpdateScope))
	}
	if scope != UpdateScopePatch && scope != UpdateScopeMinor {
		scope = UpdateScopePatch
	}
	info := CheckUpdate(ctx, current, CheckOptions{Scope: scope})
	if !info.Available {
		return "none", 0, info.Latest
	}
	idle := IdleSeconds(ctx, db)
	if idle < AutoUpdateIdleSeconds {
		return "postponed", idle, info.Latest
	}
	result := ApplyUpdate(ctx, cfg, current, scope)
	if result.OK {
		return "started", idle, info.Latest
	}
	return "failed", idle, info.Latest
}

// Job 是更新进度记录，持久化在 data/update/state.json。
type Job struct {
	ID        string `json:"id"`
	Target    string `json:"target"`
	From      string `json:"from"`
	Status    string `json:"status"`
	Percent   *int   `json:"percent"`
	Detail    string `json:"detail"`
	Error     string `json:"error"`
	Notes     string `json:"notes"`
	StartedAt int64  `json:"started_at"`
	UpdatedAt int64  `json:"updated_at"`
}

// StatePath 返回进度文件路径。
func StatePath(cfg *config.Config) string {
	return filepath.Join(cfg.DataDir, "update", StateFile)
}

func withTmpSuffix(path string) string {
	ext := filepath.Ext(path)
	if ext == "" {
		return path + ".tmp"
	}
	return strings.TrimSuffix(path, ext) + ".tmp"
}

func marshalNoEscape(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

func writeJob(path string, job *Job) {
	job.UpdatedAt = time.Now().Unix()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	raw, err := marshalNoEscape(job)
	if err != nil {
		return
	}
	tmp := withTmpSuffix(path)
	if err := os.WriteFile(tmp, []byte(raw), 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

func readJob(path string) *Job {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil || probe == nil {
		return nil
	}
	var job Job
	if err := json.Unmarshal(raw, &job); err != nil {
		return nil
	}
	if !slices.Contains(JobStatuses, job.Status) {
		return nil
	}
	if !slices.Contains(ActiveStatuses, job.Status) &&
		float64(time.Now().Unix()-job.UpdatedAt) > TerminalTTL {
		return nil
	}
	return &job
}

// ReadJob 读取当前进度记录；不存在、无效或过期返回 nil。
func ReadJob(cfg *config.Config) *Job {
	return readJob(StatePath(cfg))
}

// ClearJob 清除已结束的更新记录；进行中的更新不能被清除。
func ClearJob(cfg *config.Config) {
	path := StatePath(cfg)
	job := readJob(path)
	if job != nil && !slices.Contains(ActiveStatuses, job.Status) {
		_ = os.Remove(path)
	}
}

// DiskVersion 读取磁盘上的版本号：优先 Go 布局的 VERSION 文件，否则回退 app/main.py。
func DiskVersion(root string) string {
	if root == "" {
		return ""
	}
	if raw, err := os.ReadFile(filepath.Join(root, versionFileName)); err == nil {
		text := strings.TrimSpace(strings.TrimPrefix(string(raw), "\uFEFF"))
		if text != "" && ParseVersion(text) != nil {
			return text
		}
	}
	raw, err := os.ReadFile(filepath.Join(root, "app", "main.py"))
	if err != nil {
		return ""
	}
	match := versionLineRe.FindStringSubmatch(string(raw))
	if match == nil {
		return ""
	}
	return strings.TrimSpace(match[1])
}

// Reconcile 服务启动时核对没走到头的更新：版本到位记为完成，否则记为失败。
func Reconcile(cfg *config.Config, current string) *Job {
	path := StatePath(cfg)
	job := readJob(path)
	if job == nil {
		return nil
	}
	currentVersion := ParseVersion(current)
	targetVersion := ParseVersion(job.Target)
	if !slices.Contains(ActiveStatuses, job.Status) {
		if job.Status == "failed" && compareVersions(currentVersion, targetVersion) >= 0 &&
			strings.HasPrefix(job.Error, "服务重启后版本未变化") {
			done := 100
			job.Status = "done"
			job.Percent = &done
			job.Detail = ""
			job.Error = ""
			writeJob(path, job)
		}
		return job
	}
	if compareVersions(currentVersion, targetVersion) >= 0 {
		done := 100
		job.Status = "done"
		job.Percent = &done
		job.Detail = ""
		job.Error = ""
		writeJob(path, job)
		return job
	}
	diskVersion := ParseVersion(DiskVersion(cfg.Root))
	if len(diskVersion) > 0 && compareVersions(diskVersion, targetVersion) >= 0 {
		return job
	}
	errText := "更新过程中服务被中断，请重新更新"
	if job.Status == "restarting" {
		errText = VersionUnchangedError
	}
	job.Status = "failed"
	job.Percent = nil
	job.Detail = ""
	job.Error = errText
	writeJob(path, job)
	return job
}

func progress(job *Job, path, status string, percent *int, detail string) {
	var value *int
	if percent != nil {
		p := *percent
		if job.Percent != nil && p < *job.Percent {
			p = *job.Percent
		}
		value = &p
	}
	job.Status = status
	job.Percent = value
	job.Detail = detail
	writeJob(path, job)
}

func progressInt(job *Job, path, status string, percent int, detail string) {
	progress(job, path, status, &percent, detail)
}

func fetchChecksum(ctx context.Context, client *http.Client, url string) (string, error) {
	req, err := newRequest(ctx, http.MethodGet, url)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", &httpStatusError{Status: resp.StatusCode, StatusText: http.StatusText(resp.StatusCode)}
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	match := checksumRe.FindStringSubmatch(string(body))
	if match == nil {
		return "", nil
	}
	return strings.ToLower(match[1]), nil
}

// downloadArchive 下载安装包，断点续传最多重试三次。
func downloadArchive(ctx context.Context, client *http.Client, url, target string, onProgress func(int)) (string, error) {
	digest := sha256.New()
	var total int64
	var expected int64
	const span = DownloadEnd - DownloadStart
	for attempt := 1; attempt <= 3; attempt++ {
		req, err := newRequest(ctx, http.MethodGet, url)
		if err != nil {
			return "", err
		}
		if total > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", total))
		}
		resp, err := client.Do(req)
		if err != nil {
			if attempt >= 3 {
				return "", err
			}
			time.Sleep(time.Duration(1.5 * float64(attempt) * float64(time.Second)))
			continue
		}
		if total > 0 && resp.StatusCode == http.StatusOK {
			// 服务端忽略了 Range，只能从头开始
			total = 0
			digest = sha256.New()
			_ = os.Remove(target)
		}
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			resp.Body.Close()
			return "", &httpStatusError{Status: resp.StatusCode, StatusText: http.StatusText(resp.StatusCode)}
		}
		if rawLength := strings.TrimSpace(resp.Header.Get("Content-Length")); rawLength != "" {
			if length, parseErr := strconv.ParseInt(rawLength, 10, 64); parseErr == nil && length > 0 {
				expected = total + length
			}
		}
		flags := os.O_CREATE | os.O_WRONLY
		if total > 0 {
			flags |= os.O_APPEND
		} else {
			flags |= os.O_TRUNC
		}
		handle, openErr := os.OpenFile(target, flags, 0o644)
		if openErr != nil {
			resp.Body.Close()
			if attempt >= 3 {
				return "", openErr
			}
			time.Sleep(time.Duration(1.5 * float64(attempt) * float64(time.Second)))
			continue
		}
		buf := make([]byte, 65536)
		var copyErr error
		for {
			n, readErr := resp.Body.Read(buf)
			if n > 0 {
				total += int64(n)
				if total > MaxZipBytes {
					copyErr = errArchiveTooLarge
					break
				}
				if _, writeErr := handle.Write(buf[:n]); writeErr != nil {
					copyErr = writeErr
					break
				}
				digest.Write(buf[:n])
				if onProgress != nil && expected > 0 {
					p := DownloadStart + int(int64(span)*total/expected)
					if p > DownloadEnd {
						p = DownloadEnd
					}
					onProgress(p)
				}
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				copyErr = readErr
				break
			}
		}
		_ = handle.Close()
		resp.Body.Close()
		if copyErr != nil {
			if errors.Is(copyErr, errArchiveTooLarge) {
				return "", copyErr
			}
			if attempt >= 3 {
				return "", copyErr
			}
			time.Sleep(time.Duration(1.5 * float64(attempt) * float64(time.Second)))
			continue
		}
		return hex.EncodeToString(digest.Sum(nil)), nil
	}
	return "", errors.New("下载安装包失败，请重试")
}

func extractArchive(archivePath, destination string, onProgress func(int)) error {
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return err
	}
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer reader.Close()
	entries := make([]*zip.File, 0)
	for _, item := range reader.File {
		if item.FileInfo().IsDir() || strings.HasSuffix(item.Name, "/") {
			continue
		}
		entries = append(entries, item)
	}
	var total int64
	for index, item := range entries {
		name := strings.ReplaceAll(item.Name, "\\", "/")
		rawParts := strings.Split(name, "/")
		parts := make([]string, 0, len(rawParts))
		for _, part := range rawParts {
			if part != "" && part != "." {
				parts = append(parts, part)
			}
		}
		if len(parts) == 0 {
			continue
		}
		hasParent := false
		for _, part := range parts {
			if part == ".." {
				hasParent = true
				break
			}
		}
		if hasParent {
			continue
		}
		if SkipTop[parts[0]] {
			continue
		}
		if strings.HasPrefix(name, "tools/workspace/") || SkipNames[name] {
			continue
		}
		mode := item.ExternalAttrs >> 16
		if mode&0o170000 == 0o120000 || item.FileInfo().Mode()&os.ModeSymlink != 0 {
			continue
		}
		if item.UncompressedSize64 > MaxFileBytes {
			return fmt.Errorf("release file is too large: %s", name)
		}
		total += int64(item.UncompressedSize64)
		if total > MaxExtractBytes {
			return errors.New("release contents are too large")
		}
		targetParts := append([]string{destination}, parts...)
		target := filepath.Join(targetParts...)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		source, err := item.Open()
		if err != nil {
			return err
		}
		output, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			source.Close()
			return err
		}
		_, copyErr := io.CopyBuffer(output, source, make([]byte, 65536))
		closeErr := output.Close()
		source.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if onProgress != nil {
			span := ExtractEnd - ExtractStart
			onProgress(ExtractStart + span*(index+1)/len(entries))
		}
	}
	return nil
}

// SafeTag 把版本号转成安全的文件名片段。
func SafeTag(value string) string {
	trimmed := strings.TrimLeft(value, "vV")
	out := invalidTagRe.ReplaceAllString(trimmed, "-")
	if out == "" {
		return "latest"
	}
	return out
}

func extractInto(ctx context.Context, cfg *config.Config, archivePath string, job *Job, path, tag string) (string, error) {
	_ = ctx
	staging := filepath.Join(cfg.DataDir, "update", "staging-"+tag)
	if _, err := os.Stat(staging); err == nil {
		if err := os.RemoveAll(staging); err != nil {
			return "", err
		}
	}
	progressInt(job, path, "installing", ExtractStart, "正在解压")
	if err := extractArchive(archivePath, staging, func(done int) {
		progressInt(job, path, "installing", done, "正在解压")
	}); err != nil {
		return "", err
	}
	return staging, nil
}

func prepare(ctx context.Context, cfg *config.Config, info CheckResult, job *Job, path string) (string, string, error) {
	updateDir := filepath.Join(cfg.DataDir, "update")
	if err := os.MkdirAll(updateDir, 0o755); err != nil {
		return "", "", err
	}
	tag := SafeTag(info.Latest)
	archivePath := filepath.Join(updateDir, "release-"+tag+".zip")
	progressInt(job, path, "downloading", DownloadStart, "正在下载更新包")
	client := egress.NewHTTPClient(120 * time.Second)
	actual, err := downloadArchive(ctx, client, info.ZipURL, archivePath, func(done int) {
		progressInt(job, path, "downloading", done, "正在下载更新包")
	})
	if err != nil {
		_ = os.Remove(archivePath)
		if errors.Is(err, errArchiveTooLarge) {
			return "", "", err
		}
		var statusErr *httpStatusError
		if errors.As(err, &statusErr) {
			return "", "", fmt.Errorf("下载安装包失败（HTTP %d），请稍后重试", statusErr.Status)
		}
		return "", "", errors.New("连接更新服务器失败，请检查网络后重试")
	}
	progressInt(job, path, "downloading", DownloadEnd, "正在校验安装包")
	expected, err := fetchChecksum(ctx, client, info.ShaURL)
	if err != nil {
		_ = os.Remove(archivePath)
		var statusErr *httpStatusError
		if errors.As(err, &statusErr) {
			return "", "", fmt.Errorf("下载安装包失败（HTTP %d），请稍后重试", statusErr.Status)
		}
		return "", "", errors.New("连接更新服务器失败，请检查网络后重试")
	}
	if expected == "" || actual != expected {
		_ = os.Remove(archivePath)
		return "", "", errors.New("安装包校验失败，请重新更新")
	}
	packaged, err := ArchiveVersion(archivePath)
	if err != nil {
		_ = os.Remove(archivePath)
		return "", "", fmt.Errorf("安装包无效，已取消更新：%v", err)
	}
	if compareVersions(ParseVersion(packaged), ParseVersion(info.Latest)) != 0 {
		_ = os.Remove(archivePath)
		return "", "", fmt.Errorf("安装包内的版本号 %s 与 Release %s 不一致，已取消更新，未改动任何文件", packaged, info.Latest)
	}
	progressInt(job, path, "downloading", VerifyEnd, "校验通过")
	staging, err := extractInto(ctx, cfg, archivePath, job, path, tag)
	if err != nil {
		return "", "", err
	}
	return archivePath, staging, nil
}

// ArchiveVersion 从安装包里读版本号，同时确认这是一份完整的发布包。
func ArchiveVersion(archivePath string) (string, error) {
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		return "", err
	}
	defer reader.Close()
	names := make(map[string]bool)
	var mainFile, versionFile *zip.File
	for _, item := range reader.File {
		if item.FileInfo().IsDir() || strings.HasSuffix(item.Name, "/") {
			continue
		}
		name := strings.ReplaceAll(item.Name, "\\", "/")
		names[name] = true
		if name == "app/main.py" {
			mainFile = item
		}
		if name == versionFileName {
			versionFile = item
		}
	}
	if versionFile != nil {
		handle, err := versionFile.Open()
		if err != nil {
			return "", err
		}
		raw, err := io.ReadAll(handle)
		handle.Close()
		if err != nil {
			return "", err
		}
		text := strings.TrimSpace(strings.TrimPrefix(strings.ToValidUTF8(string(raw), "\uFFFD"), "\uFEFF"))
		if text == "" {
			return "", errors.New("安装包里读不到版本号")
		}
		if ParseVersion(text) == nil {
			return "", fmt.Errorf("安装包里的版本号无效：%s", truncateRunes(text, 60))
		}
		return text, nil
	}
	if !names["app/main.py"] {
		return "", errors.New("安装包里没有 app/main.py，不是有效的更新包")
	}
	if !names["admin-web/dist/index.html"] {
		return "", errors.New("安装包里没有 admin-web/dist/index.html，不是有效的更新包")
	}
	if mainFile == nil {
		return "", errors.New("安装包里读不到版本号")
	}
	handle, err := mainFile.Open()
	if err != nil {
		return "", err
	}
	raw, err := io.ReadAll(handle)
	handle.Close()
	if err != nil {
		return "", err
	}
	text := strings.ToValidUTF8(string(raw), "\uFFFD")
	match := versionLineRe.FindStringSubmatch(text)
	if match == nil {
		return "", errors.New("安装包里读不到版本号")
	}
	return strings.TrimSpace(match[1]), nil
}

func serverPID() int {
	raw := os.Getenv("TRAE_MOUTH_MASTER_PID")
	if raw == "" {
		return os.Getpid()
	}
	pid, err := strconv.Atoi(raw)
	if err != nil {
		return os.Getpid()
	}
	return pid
}

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		for i := range buf {
			buf[i] = byte(time.Now().UnixNano() >> (i % 8))
		}
	}
	return hex.EncodeToString(buf)
}

func intPtr(v int) *int { return &v }

func copyJob(job *Job) *Job {
	if job == nil {
		return nil
	}
	cp := *job
	if job.Percent != nil {
		v := *job.Percent
		cp.Percent = &v
	}
	return &cp
}

var launchApplyFunc = defaultLaunchApply

func launchApply(cfg *config.Config, archivePath, staging, target string) (*exec.Cmd, error) {
	return launchApplyFunc(cfg, archivePath, staging, target)
}

// UpdaterExecutable 返回独立安装程序路径；优先使用与主程序同目录的 updater
// 二进制（Windows 为 updater.exe，其它平台为 updater）。
// 未找到时回退到主程序自身，兼容尚未携带独立安装程序的旧发布包。
func UpdaterExecutable(root, executable string) string {
	if executable == "" {
		if self, err := os.Executable(); err == nil {
			executable = self
		}
	}
	name := updaterExecutableName()
	candidates := []string{}
	if executable != "" {
		dir := filepath.Dir(executable)
		candidates = append(candidates, filepath.Join(dir, name))
	}
	if root != "" {
		candidates = append(candidates, filepath.Join(root, name))
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate
		}
	}
	return executable
}

func defaultLaunchApply(cfg *config.Config, archivePath, staging, target string) (*exec.Cmd, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(executable); err != nil {
		return nil, errors.New("updater script missing")
	}
	updateDir := filepath.Join(cfg.DataDir, "update")
	if err := os.MkdirAll(updateDir, 0o755); err != nil {
		return nil, err
	}
	helperExe := UpdaterExecutable(cfg.Root, executable)
	info, statErr := os.Stat(helperExe)
	if statErr != nil || !info.Mode().IsRegular() {
		return nil, errors.New("updater executable missing")
	}
	if sameFilePath(helperExe, executable) && runtime.GOOS == "windows" {
		// 兼容旧发布包：没有独立 updater 时，安装辅助进程不能占用待替换的 gateway.exe。
		cleanupApplyHelpers(updateDir)
		helperExe = filepath.Join(updateDir, "apply-"+randomHex(4)+filepath.Ext(executable))
		if err := copyFileOnce(executable, helperExe); err != nil {
			return nil, err
		}
	}
	logPath := filepath.Join(updateDir, "update.log")
	statePath := filepath.Join(updateDir, StateFile)
	root := cfg.Root
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(helperExe)
	cmd.Dir = cfg.Root
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Env = append(os.Environ(),
		"TRAE_MOUTH_UPDATE_APPLY=1",
		"TRAE_MOUTH_UPDATE_ROOT="+root,
		"TRAE_MOUTH_UPDATE_STAGING="+staging,
		"TRAE_MOUTH_UPDATE_ARCHIVE="+archivePath,
		"TRAE_MOUTH_UPDATE_PID="+strconv.Itoa(serverPID()),
		"TRAE_MOUTH_UPDATE_EXECUTABLE="+executable,
		"TRAE_MOUTH_UPDATE_LOG="+logPath,
		"TRAE_MOUTH_UPDATE_STATE="+statePath,
		"TRAE_MOUTH_UPDATE_TARGET="+target,
	)
	cmd.SysProcAttr = detachedSysProcAttr()
	err = cmd.Start()
	_ = logFile.Close()
	if err != nil {
		return nil, err
	}
	return cmd, nil
}

func waitApplyProcess(cmd *exec.Cmd, timeout time.Duration) (any, error) {
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		if err == nil {
			return 0, nil
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), nil
		}
		return nil, err
	case <-timer.C:
		_ = cmd.Process.Kill()
		return "超时", nil
	}
}

func failJob(job *Job, path, message string) {
	job.Status = "failed"
	job.Percent = nil
	job.Detail = ""
	job.Error = message
	writeJob(path, job)
}

var (
	applyMu  sync.Mutex
	applying bool
)

func tryBeginApply() bool {
	applyMu.Lock()
	defer applyMu.Unlock()
	if applying {
		return false
	}
	applying = true
	return true
}

func endApply() {
	applyMu.Lock()
	applying = false
	applyMu.Unlock()
}

// ApplyResult 是发起更新/导入的结果。
type ApplyResult struct {
	OK        bool   `json:"ok"`
	Error     string `json:"error,omitempty"`
	Started   bool   `json:"started,omitempty"`
	Current   string `json:"current,omitempty"`
	Latest    string `json:"latest,omitempty"`
	LatestAny string `json:"latest_any,omitempty"`
	Scope     string `json:"scope,omitempty"`
	Job       *Job   `json:"job,omitempty"`
}

func runUpdate(cfg *config.Config, info CheckResult, job *Job) {
	defer endApply()
	path := StatePath(cfg)
	ctx := context.Background()
	archivePath, staging, err := prepare(ctx, cfg, info, job, path)
	if err != nil {
		failJob(job, path, truncateRunes(err.Error(), 300))
		return
	}
	progressInt(job, path, "installing", DeployStart, "正在替换文件")
	process, err := launchApply(cfg, archivePath, staging, info.Latest)
	if err != nil {
		failJob(job, path, truncateRunes(err.Error(), 300))
		return
	}
	code, waitErr := waitApplyProcess(process, 600*time.Second)
	if waitErr != nil {
		return
	}
	failJob(job, path, fmt.Sprintf("安装脚本异常退出（%v），请重新更新", code))
}

func runImport(cfg *config.Config, archivePath, version string, job *Job) {
	defer endApply()
	path := StatePath(cfg)
	ctx := context.Background()
	progressInt(job, path, "downloading", DownloadEnd, "安装包已上传")
	progressInt(job, path, "downloading", VerifyEnd, "校验通过")
	staging, err := extractInto(ctx, cfg, archivePath, job, path, SafeTag(version))
	if err != nil {
		failJob(job, path, truncateRunes(err.Error(), 300))
		return
	}
	progressInt(job, path, "installing", DeployStart, "正在替换文件")
	target := "v" + strings.TrimLeft(version, "vV")
	process, err := launchApply(cfg, archivePath, staging, target)
	if err != nil {
		failJob(job, path, truncateRunes(err.Error(), 300))
		return
	}
	code, waitErr := waitApplyProcess(process, 600*time.Second)
	if waitErr != nil {
		return
	}
	failJob(job, path, fmt.Sprintf("安装脚本异常退出（%v），请重新更新", code))
}

func cleanupApplyHelpers(updateDir string) {
	matches, _ := filepath.Glob(filepath.Join(updateDir, "apply-*"))
	for _, path := range matches {
		_ = os.Remove(path)
	}
}

func moveFile(source, target string) error {
	if err := os.Rename(source, target); err == nil {
		return nil
	}
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("cannot move directory: %s", source)
	}
	if err := copyFileOnce(source, target); err != nil {
		return err
	}
	return os.Remove(source)
}

// ApplyUpdate 检查并后台发起在线更新。
func ApplyUpdate(ctx context.Context, cfg *config.Config, current, scope string) ApplyResult {
	if !tryBeginApply() {
		return ApplyResult{OK: false, Error: "update already running"}
	}
	info := CheckUpdate(ctx, current, CheckOptions{Force: true, Scope: scope})
	if !info.Available {
		endApply()
		errText := info.Error
		if errText == "" {
			errText = "no_update"
		}
		return ApplyResult{
			OK:        false,
			Error:     errText,
			Current:   current,
			Latest:    info.Latest,
			LatestAny: info.LatestAny,
			Scope:     info.Scope,
		}
	}
	now := time.Now().Unix()
	job := &Job{
		ID:        randomHex(16),
		Target:    info.Latest,
		From:      current,
		Status:    "downloading",
		Percent:   intPtr(0),
		Notes:     truncateRunes(info.Notes, 20000),
		StartedAt: now,
		UpdatedAt: now,
	}
	writeJob(StatePath(cfg), job)
	go runUpdate(cfg, info, job)
	return ApplyResult{
		OK:      true,
		Started: true,
		Current: current,
		Latest:  info.Latest,
		Job:     copyJob(job),
	}
}

// ImportUpdate 用本地导入的 zip 更新；用于服务器连不上 GitHub 时的兜底。
func ImportUpdate(ctx context.Context, cfg *config.Config, current, upload string) ApplyResult {
	_ = ctx
	if !tryBeginApply() {
		return ApplyResult{OK: false, Error: "update already running"}
	}
	updateDir := filepath.Join(cfg.DataDir, "update")
	if err := os.MkdirAll(updateDir, 0o755); err != nil {
		endApply()
		return ApplyResult{OK: false, Error: truncateRunes(err.Error(), 300)}
	}
	archivePath := filepath.Join(updateDir, "import-"+randomHex(6)+".zip")
	if err := moveFile(upload, archivePath); err != nil {
		_ = os.Remove(archivePath)
		_ = os.Remove(upload)
		endApply()
		return ApplyResult{OK: false, Error: truncateRunes(err.Error(), 300)}
	}
	version, err := ArchiveVersion(archivePath)
	if err != nil {
		_ = os.Remove(archivePath)
		_ = os.Remove(upload)
		endApply()
		return ApplyResult{OK: false, Error: truncateRunes(err.Error(), 300)}
	}
	now := time.Now().Unix()
	job := &Job{
		ID:        randomHex(16),
		Target:    "v" + strings.TrimLeft(version, "vV"),
		From:      current,
		Status:    "downloading",
		Percent:   intPtr(DownloadEnd),
		Notes:     fmt.Sprintf("### 新增\n- 本地导入安装包 %s。", version),
		StartedAt: now,
		UpdatedAt: now,
	}
	writeJob(StatePath(cfg), job)
	go runImport(cfg, archivePath, version, job)
	return ApplyResult{
		OK:      true,
		Started: true,
		Current: current,
		Latest:  job.Target,
		Job:     copyJob(job),
	}
}

// CommitPending 新版本启动完成后调用：清除待确认标记，只保留最近两份更新备份。
func CommitPending(cfg *config.Config, current string) {
	if current != "" {
		var marker map[string]any
		if raw, err := os.ReadFile(PendingPath(cfg.Root)); err == nil {
			if json.Unmarshal(raw, &marker) != nil {
				marker = nil
			}
		}
		target := ""
		if marker != nil {
			target = stringValue(marker["target"])
		}
		if target != "" && compareVersions(ParseVersion(current), ParseVersion(target)) < 0 {
			return
		}
	}
	ClearPending(cfg.Root)
	updateDir := filepath.Join(cfg.DataDir, "update")
	backups, _ := filepath.Glob(filepath.Join(updateDir, "backup-*"))
	sort.Strings(backups)
	if len(backups) > 2 {
		for _, stale := range backups[:len(backups)-2] {
			_ = os.RemoveAll(stale)
		}
	}
}
