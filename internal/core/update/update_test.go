package update

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	coreruntime "github.com/many-mouth/many-mouth/internal/core/runtime"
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

type zipEntry struct {
	name    string
	content string
	symlink bool
}

func makeZipBytes(t *testing.T, entries []zipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, entry := range entries {
		header := &zip.FileHeader{Name: entry.name, Method: zip.Deflate}
		if entry.symlink {
			header.SetMode(os.ModeSymlink | 0o777)
		} else {
			header.SetMode(0o644)
		}
		w, err := zw.CreateHeader(header)
		if err != nil {
			t.Fatalf("zip create %s: %v", entry.name, err)
		}
		if _, err := w.Write([]byte(entry.content)); err != nil {
			t.Fatalf("zip write: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func makeZipFiles(t *testing.T, files map[string]string) []byte {
	t.Helper()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	entries := make([]zipEntry, 0, len(names))
	for _, name := range names {
		entries = append(entries, zipEntry{name: name, content: files[name]})
	}
	return makeZipBytes(t, entries)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

func TestVersionAndScope(t *testing.T) {
	cases := []struct {
		input string
		want  []int
	}{
		{"v1.8.1", []int{1, 8, 1}},
		{"1.2", []int{1, 2, 0}},
		{"V2.0.0.1", []int{2, 0, 0, 1}},
		{"vv3.1.4-beta", []int{3, 1, 4}},
		{"1.2.x", []int{1, 2, 0}},
		{"", nil},
		{"abc", nil},
	}
	for _, tc := range cases {
		got := ParseVersion(tc.input)
		if len(got) != len(tc.want) {
			t.Fatalf("ParseVersion(%q) = %v, want %v", tc.input, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("ParseVersion(%q) = %v, want %v", tc.input, got, tc.want)
			}
		}
	}
	if compareVersions(ParseVersion("1.8.1"), ParseVersion("1.8.2")) != -1 ||
		compareVersions(ParseVersion("1.8.1"), ParseVersion("1.8.1")) != 0 ||
		compareVersions(ParseVersion("1.8.1"), ParseVersion("1.8")) != 1 ||
		compareVersions(ParseVersion("v2.0"), ParseVersion("1.99.99")) != 1 {
		t.Fatal("compareVersions 结果不正确")
	}

	for input, want := range map[string]string{
		"patch": "patch", " MINOR ": "minor", "ALL": "all", "bogus": "minor", "": "minor",
	} {
		if got := UpdateScope(input); got != want {
			t.Fatalf("UpdateScope(%q) = %q, want %q", input, got, want)
		}
	}

	scopeCases := []struct {
		current, target, scope string
		want                   bool
	}{
		{"1.6.1", "1.6.2", "patch", true},
		{"1.6.1", "1.7.0", "patch", false},
		{"1.6.1", "1.7.0", "minor", true},
		{"1.6.1", "2.0.0", "minor", false},
		{"1.0.0", "9.0.0", "all", true},
		{"bad", "1.0.0", "patch", false},
		{"bad", "1.0.0", "all", true},
		{"1.8.1", "v1.8.9", "unknown", true},
	}
	for _, tc := range scopeCases {
		if got := InScope(tc.current, tc.target, tc.scope); got != tc.want {
			t.Fatalf("InScope(%q,%q,%q) = %v, want %v", tc.current, tc.target, tc.scope, got, tc.want)
		}
	}
}

func TestSafeTag(t *testing.T) {
	cases := map[string]string{
		"v1.8.1":       "1.8.1",
		"V2.0.0 beta!": "2.0.0-beta-",
		"":             "latest",
		"v":            "latest",
		"///":          "-",
		"v1/2":         "1-2",
		"vV1.0":        "1.0",
	}
	for input, want := range cases {
		if got := SafeTag(input); got != want {
			t.Fatalf("SafeTag(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestParseRelease(t *testing.T) {
	if got := ParseRelease(nil); got != (ReleaseInfo{}) {
		t.Fatalf("nil release = %+v", got)
	}
	body := strings.Repeat("n", 20005)
	data := map[string]any{
		"tag_name":     " v1.9.0 ",
		"body":         body,
		"html_url":     "https://example/release",
		"published_at": "2025-01-02T03:04:05Z",
		"assets": []any{
			map[string]any{"name": "notes.txt", "browser_download_url": "https://example/notes"},
			map[string]any{"name": "release.zip.sha256", "browser_download_url": "https://example/release.zip.sha256"},
			map[string]any{"name": "release.zip", "browser_download_url": "https://example/release.zip"},
			map[string]any{"name": "other.zip", "browser_download_url": "https://example/other.zip"},
		},
	}
	got := ParseRelease(data)
	if got.Latest != "v1.9.0" || got.Notes != strings.Repeat("n", 20000) ||
		got.ReleaseURL != "https://example/release" || got.PublishedAt != "2025-01-02T03:04:05Z" ||
		got.ZipURL != "https://example/release.zip" || got.ShaURL != "https://example/release.zip.sha256" {
		t.Fatalf("ParseRelease = %+v", got)
	}
	missing := ParseRelease(map[string]any{"tag_name": "v1.0.0"})
	if missing.ZipURL != "" || missing.ShaURL != "" || missing.Notes != "" {
		t.Fatalf("missing assets = %+v", missing)
	}
}

func TestArchiveVersionAndExtract(t *testing.T) {
	entries := []zipEntry{
		{name: "app/main.py", content: "x = 1\nVERSION = \"1.9.0\"\n"},
		{name: "admin-web/dist/index.html", content: "<html></html>"},
		{name: "extra/ok.txt", content: "ok"},
		{name: "./dot.txt", content: "dot"},
		{name: "../evil.txt", content: "evil"},
		{name: "data/secret.txt", content: "secret"},
		{name: ".env", content: "SECRET=1"},
		{name: "tools/workspace/x.txt", content: "tool"},
		{name: "link", content: "/etc/passwd", symlink: true},
	}
	archivePath := filepath.Join(t.TempDir(), "release.zip")
	if err := os.WriteFile(archivePath, makeZipBytes(t, entries), 0o644); err != nil {
		t.Fatalf("write zip: %v", err)
	}
	version, err := ArchiveVersion(archivePath)
	if err != nil || version != "1.9.0" {
		t.Fatalf("ArchiveVersion = %q, %v", version, err)
	}

	missingMain := filepath.Join(t.TempDir(), "no-main.zip")
	if err := os.WriteFile(missingMain, makeZipFiles(t, map[string]string{"admin-web/dist/index.html": "x"}), 0o644); err != nil {
		t.Fatalf("write zip: %v", err)
	}
	if _, err := ArchiveVersion(missingMain); err == nil || !strings.Contains(err.Error(), "app/main.py") {
		t.Fatalf("缺少 app/main.py err = %v", err)
	}
	missingIndex := filepath.Join(t.TempDir(), "no-index.zip")
	if err := os.WriteFile(missingIndex, makeZipFiles(t, map[string]string{"app/main.py": "VERSION = \"1.0.0\""}), 0o644); err != nil {
		t.Fatalf("write zip: %v", err)
	}
	if _, err := ArchiveVersion(missingIndex); err == nil || !strings.Contains(err.Error(), "admin-web/dist/index.html") {
		t.Fatalf("缺少 index.html err = %v", err)
	}
	noVersion := filepath.Join(t.TempDir(), "no-version.zip")
	if err := os.WriteFile(noVersion, makeZipFiles(t, map[string]string{
		"app/main.py": "print('hi')", "admin-web/dist/index.html": "x",
	}), 0o644); err != nil {
		t.Fatalf("write zip: %v", err)
	}
	if _, err := ArchiveVersion(noVersion); err == nil || !strings.Contains(err.Error(), "读不到版本号") {
		t.Fatalf("无版本号 err = %v", err)
	}

	dest := filepath.Join(t.TempDir(), "staging")
	var progress []int
	if err := extractArchive(archivePath, dest, func(p int) { progress = append(progress, p) }); err != nil {
		t.Fatalf("extractArchive: %v", err)
	}
	if got := readTestFile(t, filepath.Join(dest, "extra", "ok.txt")); got != "ok" {
		t.Fatalf("extra/ok.txt = %q", got)
	}
	if got := readTestFile(t, filepath.Join(dest, "dot.txt")); got != "dot" {
		t.Fatalf("dot.txt = %q", got)
	}
	for _, skipped := range []string{
		filepath.Join(dest, "data"), filepath.Join(dest, ".env"),
		filepath.Join(dest, "tools"), filepath.Join(dest, "link"),
		filepath.Join(dest, "evil.txt"), filepath.Join(filepath.Dir(dest), "evil.txt"),
	} {
		if _, err := os.Stat(skipped); !os.IsNotExist(err) {
			t.Fatalf("应跳过 %s", skipped)
		}
	}
	if len(progress) == 0 {
		t.Fatal("应报告解压进度")
	}
	for _, p := range progress {
		if p < ExtractStart || p > ExtractEnd {
			t.Fatalf("解压进度越界: %d", p)
		}
	}
}

func TestCheckUpdateHTTP(t *testing.T) {
	oldBase := apiBaseURL
	t.Cleanup(func() {
		apiBaseURL = oldBase
		ResetCache()
	})
	t.Setenv("TRAE_MOUTH_UPDATE_REPO", "owner/repo")

	var baseURL string
	var latestBody string
	var listRaw []byte
	var latestHits int32
	var listHits int32
	var failLatest atomic.Bool

	releaseItem := func(tag string, draft, prerelease bool) map[string]any {
		return map[string]any{
			"tag_name":     tag,
			"draft":        draft,
			"prerelease":   prerelease,
			"body":         "notes-" + tag,
			"html_url":     "https://example/" + tag,
			"published_at": "2025-01-01T00:00:00Z",
			"assets": []any{
				map[string]any{"name": "release.zip", "browser_download_url": baseURL + "/release.zip"},
				map[string]any{"name": "release.zip.sha256", "browser_download_url": baseURL + "/release.zip.sha256"},
			},
		}
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/releases/latest":
			atomic.AddInt32(&latestHits, 1)
			if failLatest.Load() {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(latestBody))
		case "/repos/owner/repo/releases":
			atomic.AddInt32(&listHits, 1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(listRaw)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	baseURL = server.URL
	apiBaseURL = server.URL
	ResetCache()

	listData, err := json.Marshal([]any{
		releaseItem("v9.0.0", true, false),
		releaseItem("v8.0.0", false, true),
		releaseItem("v1.7.0", false, false),
		releaseItem("v1.8.2", false, false),
		releaseItem("v1.8.3", false, false),
		releaseItem("v1.9.0", false, false),
	})
	if err != nil {
		t.Fatalf("marshal list: %v", err)
	}
	listRaw = listData
	setLatest := func(data map[string]any) {
		raw, err := json.Marshal(data)
		if err != nil {
			t.Fatalf("marshal latest: %v", err)
		}
		latestBody = string(raw)
	}

	ctx := context.Background()
	setLatest(releaseItem("v1.9.0", false, false))
	res := CheckUpdate(ctx, "1.8.1", CheckOptions{Force: true, Scope: "all"})
	if !res.OK || !res.Available || res.Latest != "v1.9.0" || res.LatestAny != "v1.9.0" ||
		res.ZipURL != baseURL+"/release.zip" || res.ShaURL != baseURL+"/release.zip.sha256" ||
		res.Notes != "notes-v1.9.0" || res.ReleaseURL != "https://example/v1.9.0" ||
		res.PublishedAt != "2025-01-01T00:00:00Z" || res.Scope != "all" || res.Error != "" {
		t.Fatalf("all 结果 = %+v", res)
	}

	// patch 范围：latest 超范围时改查发布列表，选范围内最新 v1.8.3
	res = CheckUpdate(ctx, "1.8.1", CheckOptions{Force: true, Scope: "patch"})
	if !res.OK || !res.Available || res.Latest != "v1.8.3" || res.LatestAny != "v1.9.0" || res.Scope != "patch" {
		t.Fatalf("patch 结果 = %+v", res)
	}
	if atomic.LoadInt32(&listHits) == 0 {
		t.Fatal("patch 范围应查询发布列表")
	}

	// minor 范围内不需要查列表
	listBefore := atomic.LoadInt32(&listHits)
	res = CheckUpdate(ctx, "1.8.1", CheckOptions{Force: true, Scope: "minor"})
	if !res.OK || res.Latest != "v1.9.0" || res.Scope != "minor" {
		t.Fatalf("minor 结果 = %+v", res)
	}
	if atomic.LoadInt32(&listHits) != listBefore {
		t.Fatal("minor 范围内不应查询发布列表")
	}

	// 缺少校验资源
	setLatest(map[string]any{"tag_name": "v1.9.0", "body": "", "assets": []any{}})
	res = CheckUpdate(ctx, "1.8.1", CheckOptions{Force: true, Scope: "all"})
	if !res.OK || res.Available || res.Error != "release assets missing" || res.Latest != "v1.9.0" {
		t.Fatalf("缺少资源结果 = %+v", res)
	}

	// 没有更新版本
	setLatest(releaseItem("v1.8.1", false, false))
	res = CheckUpdate(ctx, "1.8.1", CheckOptions{Force: true, Scope: "all"})
	if !res.OK || res.Available || res.Latest != "v1.8.1" || res.LatestAny != "" || res.Error != "" {
		t.Fatalf("无更新结果 = %+v", res)
	}

	// 缓存：不带 Force 命中缓存，Force 重新请求
	setLatest(releaseItem("v1.9.0", false, false))
	_ = CheckUpdate(ctx, "1.8.1", CheckOptions{Force: true, Scope: "all"})
	hitsBefore := atomic.LoadInt32(&latestHits)
	setLatest(releaseItem("v2.0.0", false, false))
	cached := CheckUpdate(ctx, "1.8.1", CheckOptions{Scope: "all"})
	if cached.Latest != "v1.9.0" || atomic.LoadInt32(&latestHits) != hitsBefore {
		t.Fatalf("应命中缓存: %+v, hits=%d", cached, atomic.LoadInt32(&latestHits))
	}
	fresh := CheckUpdate(ctx, "1.8.1", CheckOptions{Force: true, Scope: "all"})
	if fresh.Latest != "v2.0.0" || atomic.LoadInt32(&latestHits) != hitsBefore+1 {
		t.Fatalf("Force 应重新请求: %+v", fresh)
	}

	// HTTP 错误
	failLatest.Store(true)
	res = CheckUpdate(ctx, "1.8.1", CheckOptions{Force: true, Scope: "all"})
	if res.OK || !strings.Contains(res.Error, "HTTP 500") {
		t.Fatalf("HTTP 错误结果 = %+v", res)
	}
	failLatest.Store(false)

	// 显式留空仓库表示禁用在线更新
	t.Setenv("TRAE_MOUTH_UPDATE_REPO", "")
	ResetCache()
	res = CheckUpdate(ctx, "1.8.1", CheckOptions{Force: true})
	if !res.OK || !res.Disabled || res.Available || res.Latest != "" || res.Scope != "all" {
		t.Fatalf("禁用结果 = %+v", res)
	}

	// 仓库配置读取
	t.Setenv("TRAE_MOUTH_UPDATE_REPO", "  spaced/repo  ")
	if got := Repo(); got != "spaced/repo" {
		t.Fatalf("Repo = %q", got)
	}
	_ = os.Unsetenv("TRAE_MOUTH_UPDATE_REPO")
	if got := Repo(); got != DefaultRepo {
		t.Fatalf("默认 Repo = %q", got)
	}
}

func TestIdleSeconds(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	now := time.Unix(1700000000, 0)

	idle := IdleSeconds(ctx, db, now)
	if math.Abs(idle-float64(now.Unix())) > 0.001 {
		t.Fatalf("无记录 idle = %f", idle)
	}

	if err := db.SetSetting(ctx, LastRequestKey, strconv.FormatFloat(float64(now.Unix()-30), 'f', -1, 64)); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if idle := IdleSeconds(ctx, db, now); math.Abs(idle-30) > 0.001 {
		t.Fatalf("idle = %f, want 30", idle)
	}

	if _, err := db.Write().Exec(
		"INSERT INTO account_inflight(account_id, owner_pid, created_at, expires_at) VALUES(?,?,?,?)",
		"a1", os.Getpid(), now.Unix()-5, now.Unix()+60); err != nil {
		t.Fatalf("insert inflight: %v", err)
	}
	if idle := IdleSeconds(ctx, db, now); idle != 0 {
		t.Fatalf("有在途请求 idle = %f, want 0", idle)
	}

	// 过期的在途请求不计入
	if _, err := db.Write().Exec("DELETE FROM account_inflight"); err != nil {
		t.Fatalf("delete inflight: %v", err)
	}
	if _, err := db.Write().Exec(
		"INSERT INTO account_inflight(account_id, owner_pid, created_at, expires_at) VALUES(?,?,?,?)",
		"a2", os.Getpid(), now.Unix(), now.Unix()-1); err != nil {
		t.Fatalf("insert expired inflight: %v", err)
	}
	if idle := IdleSeconds(ctx, db, now); math.Abs(idle-30) > 0.001 {
		t.Fatalf("过期在途请求 idle = %f, want 30", idle)
	}

	// 最近请求时间在未来时钳制为 0
	if err := db.SetSetting(ctx, LastRequestKey, strconv.FormatFloat(float64(now.Unix()+100), 'f', -1, 64)); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if idle := IdleSeconds(ctx, db, now); idle != 0 {
		t.Fatalf("未来时间 idle = %f, want 0", idle)
	}
}

func TestJobStateAndReconcile(t *testing.T) {
	cfg := &config.Config{Root: t.TempDir(), DataDir: t.TempDir()}
	path := StatePath(cfg)
	if path != filepath.Join(cfg.DataDir, "update", StateFile) {
		t.Fatalf("StatePath = %q", path)
	}
	if job := ReadJob(cfg); job != nil {
		t.Fatalf("无文件 ReadJob = %+v", job)
	}

	job := &Job{ID: "j1", Target: "v1.9.0", From: "1.8.1", Status: "downloading", Percent: intPtr(10), Detail: "d", Notes: "n", StartedAt: 1}
	writeJob(path, job)
	got := ReadJob(cfg)
	if got == nil || got.ID != "j1" || got.Target != "v1.9.0" || got.Status != "downloading" ||
		got.Percent == nil || *got.Percent != 10 || got.Detail != "d" || got.UpdatedAt == 0 {
		t.Fatalf("ReadJob = %+v", got)
	}
	if _, err := os.Stat(withTmpSuffix(path)); !os.IsNotExist(err) {
		t.Fatalf("临时文件未清理")
	}

	// 进度只增不减
	progressInt(job, path, "downloading", 5, "low")
	if job.Percent == nil || *job.Percent != 10 || job.Detail != "low" {
		t.Fatalf("进度回退: %+v", job)
	}
	progressInt(job, path, "installing", 20, "up")
	if job.Percent == nil || *job.Percent != 20 || job.Status != "installing" {
		t.Fatalf("进度更新: %+v", job)
	}

	// 进行中的记录不能被 ClearJob 清除
	ClearJob(cfg)
	if ReadJob(cfg) == nil {
		t.Fatal("进行中的 job 不应被清除")
	}
	job.Status = "done"
	writeJob(path, job)
	ClearJob(cfg)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("已结束 job 应被清除")
	}

	// 终态记录过期与非法状态
	writeTestFile(t, path, fmt.Sprintf(`{"status":"done","updated_at":%d}`, time.Now().Unix()-TerminalTTL-10))
	if ReadJob(cfg) != nil {
		t.Fatal("过期终态记录应返回 nil")
	}
	writeTestFile(t, path, `{"status":"bogus","updated_at":1}`)
	if ReadJob(cfg) != nil {
		t.Fatal("非法状态应返回 nil")
	}

	// Reconcile：版本已到位记完成
	writeJob(path, &Job{ID: "a", Target: "v1.9.0", Status: "downloading", Percent: intPtr(50)})
	got = Reconcile(cfg, "1.9.0")
	if got == nil || got.Status != "done" || got.Percent == nil || *got.Percent != 100 || got.Detail != "" || got.Error != "" {
		t.Fatalf("Reconcile done = %+v", got)
	}
	if disk := ReadJob(cfg); disk == nil || disk.Status != "done" || disk.Percent == nil || *disk.Percent != 100 {
		t.Fatalf("Reconcile done 未写盘: %+v", disk)
	}

	// restarting 且版本未变：版本未变化错误
	writeJob(path, &Job{ID: "b", Target: "v1.9.0", Status: "restarting", Percent: intPtr(97)})
	got = Reconcile(cfg, "1.8.1")
	if got == nil || got.Status != "failed" || got.Percent != nil || got.Error != VersionUnchangedError {
		t.Fatalf("Reconcile restarting = %+v", got)
	}

	// 磁盘已是新版本时保留进行中状态
	writeTestFile(t, filepath.Join(cfg.Root, "app", "main.py"), "VERSION = \"1.9.0\"\n")
	writeJob(path, &Job{ID: "c", Target: "v1.9.0", Status: "downloading", Percent: intPtr(85)})
	got = Reconcile(cfg, "1.8.1")
	if got == nil || got.Status != "downloading" {
		t.Fatalf("磁盘已是新版本时应保持进行中: %+v", got)
	}
	if disk := ReadJob(cfg); disk == nil || disk.Status != "downloading" {
		t.Fatalf("磁盘已是新版本时不应写失败: %+v", disk)
	}

	// failed + 版本未变化前缀 + 新版本启动：改判完成
	writeJob(path, &Job{ID: "d", Target: "v1.9.0", Status: "failed", Error: VersionUnchangedError})
	got = Reconcile(cfg, "1.9.0")
	if got == nil || got.Status != "done" || got.Percent == nil || *got.Percent != 100 || got.Error != "" {
		t.Fatalf("Reconcile 改判 = %+v", got)
	}

	// 其他进行中状态且版本未到位：中断失败
	writeTestFile(t, filepath.Join(cfg.Root, "app", "main.py"), "VERSION = \"1.8.1\"\n")
	writeJob(path, &Job{ID: "e", Target: "v1.9.0", Status: "installing", Percent: intPtr(90)})
	got = Reconcile(cfg, "1.8.1")
	if got == nil || got.Status != "failed" || got.Percent != nil || got.Error != "更新过程中服务被中断，请重新更新" {
		t.Fatalf("Reconcile 中断 = %+v", got)
	}

	// 无记录
	_ = os.Remove(path)
	if got := Reconcile(cfg, "1.8.1"); got != nil {
		t.Fatalf("无记录 Reconcile = %+v", got)
	}
}

func TestCommitPendingAndWriteState(t *testing.T) {
	cfg := &config.Config{Root: t.TempDir(), DataDir: t.TempDir()}
	pending := PendingPath(cfg.Root)
	if pending != filepath.Join(cfg.Root, "data", "update", PendingFile) {
		t.Fatalf("PendingPath = %q", pending)
	}
	if err := WritePending(cfg.Root, map[string]any{"target": "v1.9.0", "backup": "b"}); err != nil {
		t.Fatalf("WritePending: %v", err)
	}
	if _, err := os.Stat(pending); err != nil {
		t.Fatalf("pending 未写入: %v", err)
	}
	if _, err := os.Stat(withTmpSuffix(pending)); !os.IsNotExist(err) {
		t.Fatalf("pending 临时文件未清理")
	}

	updateDir := filepath.Join(cfg.DataDir, "update")
	for _, name := range []string{"backup-20240101-000001", "backup-20240101-000002", "backup-20240101-000003"} {
		writeTestFile(t, filepath.Join(updateDir, name, "f.txt"), name)
	}
	CommitPending(cfg, "1.8.1")
	if _, err := os.Stat(pending); err != nil {
		t.Fatal("版本未到目标时不应清除 pending")
	}
	for i := 1; i <= 3; i++ {
		p := filepath.Join(updateDir, fmt.Sprintf("backup-20240101-00000%d", i))
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("不应清理备份 %s", p)
		}
	}

	CommitPending(cfg, "1.9.0")
	if _, err := os.Stat(pending); !os.IsNotExist(err) {
		t.Fatal("版本到位应清除 pending")
	}
	if _, err := os.Stat(filepath.Join(updateDir, "backup-20240101-000001")); !os.IsNotExist(err) {
		t.Fatal("最旧备份应被清理")
	}
	for i := 2; i <= 3; i++ {
		p := filepath.Join(updateDir, fmt.Sprintf("backup-20240101-00000%d", i))
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("最近备份应保留 %s", p)
		}
	}

	// current 为空时直接清理 pending 并保留最近两份
	if err := WritePending(cfg.Root, map[string]any{"target": "v1.9.0"}); err != nil {
		t.Fatalf("WritePending: %v", err)
	}
	writeTestFile(t, filepath.Join(updateDir, "backup-20240101-000004", "f.txt"), "4")
	CommitPending(cfg, "")
	if _, err := os.Stat(pending); !os.IsNotExist(err) {
		t.Fatal("current 为空应清除 pending")
	}
	if _, err := os.Stat(filepath.Join(updateDir, "backup-20240101-000002")); !os.IsNotExist(err) {
		t.Fatal("第三旧备份应被清理")
	}
	for _, name := range []string{"backup-20240101-000003", "backup-20240101-000004"} {
		if _, err := os.Stat(filepath.Join(updateDir, name)); err != nil {
			t.Fatalf("最近两份备份应保留 %s", name)
		}
	}

	// WriteState 合并字段并保留未知字段
	statePath := filepath.Join(t.TempDir(), "state.json")
	writeTestFile(t, statePath, `{"id":"keep","status":"downloading","percent":10}`)
	WriteState(statePath, map[string]any{"status": "installing", "percent": 20, "detail": "d"})
	var data map[string]any
	if err := json.Unmarshal([]byte(readTestFile(t, statePath)), &data); err != nil {
		t.Fatalf("state json: %v", err)
	}
	if data["id"] != "keep" || data["status"] != "installing" || data["percent"] != float64(20) || data["detail"] != "d" {
		t.Fatalf("state = %+v", data)
	}
	if _, ok := data["updated_at"]; !ok {
		t.Fatalf("缺少 updated_at: %+v", data)
	}
	WriteState(statePath, map[string]any{"percent": nil})
	if err := json.Unmarshal([]byte(readTestFile(t, statePath)), &data); err != nil {
		t.Fatalf("state json: %v", err)
	}
	if value, ok := data["percent"]; !ok || value != nil {
		t.Fatalf("percent 应为 null: %+v", data)
	}

	// 非法现有文件不被覆盖
	writeTestFile(t, statePath, "{bad")
	WriteState(statePath, map[string]any{"status": "failed"})
	if got := readTestFile(t, statePath); got != "{bad" {
		t.Fatalf("非法文件不应被覆盖: %q", got)
	}
	WriteState(filepath.Join(t.TempDir(), "missing", "state.json"), map[string]any{"a": 1})
}

func TestPrepareDownloadVerifyExtract(t *testing.T) {
	goodZip := makeZipFiles(t, map[string]string{
		"app/main.py":               "VERSION = \"1.9.0\"\n",
		"admin-web/dist/index.html": "<html></html>",
		"extra/hello.txt":           "hi",
	})
	badVerZip := makeZipFiles(t, map[string]string{
		"app/main.py":               "VERSION = \"1.8.0\"\n",
		"admin-web/dist/index.html": "x",
	})
	invalidZip := makeZipFiles(t, map[string]string{
		"app/main.py": "VERSION = \"1.9.0\"\n",
	})
	goodSHA := sha256Hex(goodZip)
	badVerSHA := sha256Hex(badVerZip)
	invalidSHA := sha256Hex(invalidZip)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/release.zip":
			_, _ = w.Write(goodZip)
		case "/release.zip.sha256":
			_, _ = w.Write([]byte(goodSHA + "  release.zip\n"))
		case "/badsha.sha256":
			_, _ = w.Write([]byte(strings.Repeat("0", 64) + "  release.zip\n"))
		case "/v180.zip":
			_, _ = w.Write(badVerZip)
		case "/v180.zip.sha256":
			_, _ = w.Write([]byte(badVerSHA + "  v180.zip\n"))
		case "/invalid.zip":
			_, _ = w.Write(invalidZip)
		case "/invalid.zip.sha256":
			_, _ = w.Write([]byte(invalidSHA + "  invalid.zip\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ctx := context.Background()

	newSetup := func() (*config.Config, string, *Job) {
		cfg := &config.Config{Root: t.TempDir(), DataDir: t.TempDir()}
		path := StatePath(cfg)
		job := &Job{ID: "j", Target: "v1.9.0", From: "1.8.1", Status: "downloading", Percent: intPtr(0)}
		writeJob(path, job)
		return cfg, path, job
	}

	cfg, path, job := newSetup()
	info := CheckResult{ReleaseInfo: ReleaseInfo{
		Latest: "v1.9.0", ZipURL: server.URL + "/release.zip", ShaURL: server.URL + "/release.zip.sha256",
	}}
	archivePath, staging, err := prepare(ctx, cfg, info, job, path)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	wantArchive := filepath.Join(cfg.DataDir, "update", "release-1.9.0.zip")
	wantStaging := filepath.Join(cfg.DataDir, "update", "staging-1.9.0")
	if archivePath != wantArchive || staging != wantStaging {
		t.Fatalf("路径 = %q, %q", archivePath, staging)
	}
	if _, err := os.Stat(archivePath); err != nil {
		t.Fatalf("archive 不存在: %v", err)
	}
	if got := readTestFile(t, filepath.Join(staging, "extra", "hello.txt")); got != "hi" {
		t.Fatalf("staging 内容 = %q", got)
	}
	if job.Status != "installing" || job.Percent == nil || *job.Percent < VerifyEnd || *job.Percent > ExtractEnd {
		t.Fatalf("prepare 后 job = %+v percent=%v", job, job.Percent)
	}

	errorCases := []struct {
		name     string
		info     CheckResult
		contains string
	}{
		{"checksum mismatch", CheckResult{ReleaseInfo: ReleaseInfo{Latest: "v1.9.0", ZipURL: server.URL + "/release.zip", ShaURL: server.URL + "/badsha.sha256"}}, "安装包校验失败，请重新更新"},
		{"version mismatch", CheckResult{ReleaseInfo: ReleaseInfo{Latest: "v1.9.0", ZipURL: server.URL + "/v180.zip", ShaURL: server.URL + "/v180.zip.sha256"}}, "不一致，已取消更新，未改动任何文件"},
		{"invalid archive", CheckResult{ReleaseInfo: ReleaseInfo{Latest: "v1.9.0", ZipURL: server.URL + "/invalid.zip", ShaURL: server.URL + "/invalid.zip.sha256"}}, "安装包无效，已取消更新"},
		{"http 404", CheckResult{ReleaseInfo: ReleaseInfo{Latest: "v1.9.0", ZipURL: server.URL + "/missing", ShaURL: server.URL + "/release.zip.sha256"}}, "下载安装包失败（HTTP 404），请稍后重试"},
	}
	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, path, job := newSetup()
			_, _, err := prepare(ctx, cfg, tc.info, job, path)
			if err == nil || !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("err = %v, want contains %q", err, tc.contains)
			}
			archive := filepath.Join(cfg.DataDir, "update", "release-1.9.0.zip")
			if _, statErr := os.Stat(archive); !os.IsNotExist(statErr) {
				t.Fatalf("失败后应删除 archive %s", archive)
			}
		})
	}
}

func TestDownloadResume(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789abcdef"), 12500)
	half := len(content) / 2
	var requests int32
	var gotRange string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		if r.Header.Get("Range") == "" {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("不支持 Hijack")
				return
			}
			conn, buf, err := hijacker.Hijack()
			if err != nil {
				t.Errorf("Hijack: %v", err)
				return
			}
			_, _ = fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", len(content))
			_, _ = buf.Write(content[:half])
			_ = buf.Flush()
			_ = conn.Close()
			return
		}
		gotRange = r.Header.Get("Range")
		w.Header().Set("Content-Length", strconv.Itoa(len(content)-half))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(content[half:])
	}))
	defer server.Close()

	target := filepath.Join(t.TempDir(), "out.zip")
	var progress []int
	client := &http.Client{Timeout: 10 * time.Second}
	digest, err := downloadArchive(context.Background(), client, server.URL+"/file", target, func(p int) {
		progress = append(progress, p)
	})
	if err != nil {
		t.Fatalf("downloadArchive: %v", err)
	}
	if digest != sha256Hex(content) {
		t.Fatalf("digest = %q", digest)
	}
	if got := readTestFile(t, target); got != string(content) {
		t.Fatalf("下载文件内容不一致")
	}
	if atomic.LoadInt32(&requests) != 2 {
		t.Fatalf("requests = %d, want 2", requests)
	}
	if gotRange != fmt.Sprintf("bytes=%d-", half) {
		t.Fatalf("Range = %q", gotRange)
	}
	if len(progress) == 0 || progress[len(progress)-1] != DownloadEnd {
		t.Fatalf("progress = %v", progress)
	}
	for _, p := range progress {
		if p < DownloadStart || p > DownloadEnd {
			t.Fatalf("进度越界: %d", p)
		}
	}
}

func TestApplyTreeAndRestore(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "app", "main.py"), "old app\n")
	writeTestFile(t, filepath.Join(root, "app", "keep.txt"), "old keep\n")
	writeTestFile(t, filepath.Join(root, "admin-web", "dist", "index.html"), "old index\n")
	writeTestFile(t, filepath.Join(root, "README.md"), "old readme\n")
	writeTestFile(t, filepath.Join(root, ".env"), "SECRET=1\n")

	staging := t.TempDir()
	writeTestFile(t, filepath.Join(staging, "app", "main.py"), "new app\n")
	writeTestFile(t, filepath.Join(staging, "app", "extra_new.txt"), "new extra\n")
	writeTestFile(t, filepath.Join(staging, "admin-web", "dist", "index.html"), "new index\n")
	writeTestFile(t, filepath.Join(staging, "admin-web", "dist", "asset.js"), "asset\n")
	writeTestFile(t, filepath.Join(staging, "README.md"), "new readme\n")
	writeTestFile(t, filepath.Join(staging, "newfile.txt"), "new file\n")
	writeTestFile(t, filepath.Join(staging, "data", "ignore.txt"), "ignored\n")
	writeTestFile(t, filepath.Join(staging, ".env"), "HACKED\n")
	writeTestFile(t, filepath.Join(staging, "tools", "workspace", "x.txt"), "ignored\n")
	writeTestFile(t, filepath.Join(staging, "node_modules", "pkg", "x.js"), "ignored\n")

	backup := filepath.Join(t.TempDir(), "backup")
	logPath := filepath.Join(t.TempDir(), "update.log")
	var progress []int
	if err := ApplyTree(staging, root, logPath, func(p int, detail string) { progress = append(progress, p) }, backup); err != nil {
		t.Fatalf("ApplyTree: %v", err)
	}

	if got := readTestFile(t, filepath.Join(root, "app", "main.py")); got != "new app\n" {
		t.Fatalf("app/main.py = %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "app", "keep.txt")); !os.IsNotExist(err) {
		t.Fatal("旧 app 目录应被整体替换")
	}
	if got := readTestFile(t, filepath.Join(root, "admin-web", "dist", "index.html")); got != "new index\n" {
		t.Fatalf("index.html = %q", got)
	}
	if got := readTestFile(t, filepath.Join(root, "admin-web", "dist", "asset.js")); got != "asset\n" {
		t.Fatalf("asset.js = %q", got)
	}
	if got := readTestFile(t, filepath.Join(root, "README.md")); got != "new readme\n" {
		t.Fatalf("README = %q", got)
	}
	if got := readTestFile(t, filepath.Join(root, "newfile.txt")); got != "new file\n" {
		t.Fatalf("newfile = %q", got)
	}
	if got := readTestFile(t, filepath.Join(root, ".env")); got != "SECRET=1\n" {
		t.Fatalf(".env 被覆盖: %q", got)
	}
	for _, skipped := range []string{
		filepath.Join(root, "data", "ignore.txt"),
		filepath.Join(root, "tools", "workspace", "x.txt"),
		filepath.Join(root, "node_modules", "pkg", "x.js"),
	} {
		if _, err := os.Stat(skipped); !os.IsNotExist(err) {
			t.Fatalf("应跳过 %s", skipped)
		}
	}

	if got := readTestFile(t, filepath.Join(backup, "app", "main.py")); got != "old app\n" {
		t.Fatalf("backup app/main.py = %q", got)
	}
	if got := readTestFile(t, filepath.Join(backup, "app", "keep.txt")); got != "old keep\n" {
		t.Fatalf("backup app/keep.txt = %q", got)
	}
	if got := readTestFile(t, filepath.Join(backup, "admin-web", "dist", "index.html")); got != "old index\n" {
		t.Fatalf("backup index.html = %q", got)
	}
	if got := readTestFile(t, filepath.Join(backup, "files", "README.md")); got != "old readme\n" {
		t.Fatalf("backup README = %q", got)
	}

	var manifestData manifest
	if err := json.Unmarshal([]byte(readTestFile(t, filepath.Join(backup, "manifest.json"))), &manifestData); err != nil {
		t.Fatalf("manifest json: %v", err)
	}
	if len(manifestData.Dirs) != 2 || manifestData.Dirs[0] != "app" || manifestData.Dirs[1] != "admin-web/dist" {
		t.Fatalf("manifest dirs = %v", manifestData.Dirs)
	}
	if len(manifestData.Files) != 2 || manifestData.Files[0].Path != "README.md" || !manifestData.Files[0].Existed ||
		manifestData.Files[1].Path != "newfile.txt" || manifestData.Files[1].Existed {
		t.Fatalf("manifest files = %+v", manifestData.Files)
	}
	if len(progress) < 4 || progress[0] != 85 || progress[1] != 88 || progress[len(progress)-1] != 97 {
		t.Fatalf("progress = %v", progress)
	}
	for i := 1; i < len(progress); i++ {
		if progress[i] < progress[i-1] {
			t.Fatalf("进度应单调不减: %v", progress)
		}
	}
	logText := readTestFile(t, logPath)
	if !strings.Contains(logText, "swapped app/") || !strings.Contains(logText, "copied remaining files") {
		t.Fatalf("log = %q", logText)
	}

	if err := RestoreTree(root, backup, logPath); err != nil {
		t.Fatalf("RestoreTree: %v", err)
	}
	if got := readTestFile(t, filepath.Join(root, "app", "main.py")); got != "old app\n" {
		t.Fatalf("恢复 app/main.py = %q", got)
	}
	if got := readTestFile(t, filepath.Join(root, "app", "keep.txt")); got != "old keep\n" {
		t.Fatalf("恢复 app/keep.txt = %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "app", "extra_new.txt")); !os.IsNotExist(err) {
		t.Fatal("恢复后新文件应消失")
	}
	if got := readTestFile(t, filepath.Join(root, "admin-web", "dist", "index.html")); got != "old index\n" {
		t.Fatalf("恢复 index.html = %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "admin-web", "dist", "asset.js")); !os.IsNotExist(err) {
		t.Fatal("恢复后新 asset.js 应消失")
	}
	if got := readTestFile(t, filepath.Join(root, "README.md")); got != "old readme\n" {
		t.Fatalf("恢复 README = %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "newfile.txt")); !os.IsNotExist(err) {
		t.Fatal("恢复后新文件 newfile.txt 应消失")
	}
	if got := readTestFile(t, filepath.Join(root, ".env")); got != "SECRET=1\n" {
		t.Fatalf("恢复后 .env = %q", got)
	}

	// SwapDir 目标不存在时直接替换
	newDir := filepath.Join(t.TempDir(), "new")
	writeTestFile(t, filepath.Join(newDir, "a.txt"), "a")
	target := filepath.Join(t.TempDir(), "target")
	keep := filepath.Join(t.TempDir(), "keep")
	if err := SwapDir(newDir, target, keep); err != nil {
		t.Fatalf("SwapDir: %v", err)
	}
	if got := readTestFile(t, filepath.Join(target, "a.txt")); got != "a" {
		t.Fatalf("SwapDir 内容 = %q", got)
	}
	if _, err := os.Stat(keep); !os.IsNotExist(err) {
		t.Fatal("目标不存在时不应生成 keep")
	}
}

func TestImportAndApplyFailure(t *testing.T) {
	t.Setenv("TRAE_MOUTH_UPDATE_REPO", "")
	ResetCache()
	t.Cleanup(ResetCache)
	cfg := &config.Config{Root: t.TempDir(), DataDir: t.TempDir()}
	ctx := context.Background()

	res := ApplyUpdate(ctx, cfg, "1.8.1", "all")
	if res.OK || res.Error != "no_update" || res.Current != "1.8.1" || res.Scope != "all" {
		t.Fatalf("ApplyUpdate no_update = %+v", res)
	}
	if res2 := ApplyUpdate(ctx, cfg, "1.8.1", "all"); res2.Error != "no_update" {
		t.Fatalf("applying 未复位: %+v", res2)
	}

	db := testDB(t)
	cfg.AutoUpdateScope = "patch"
	status, idle, latest := AutoUpdateOnce(ctx, cfg, db, "1.8.1")
	if status != "none" || idle != 0 || latest != "" {
		t.Fatalf("AutoUpdateOnce = %q, %v, %q", status, idle, latest)
	}

	upload := filepath.Join(t.TempDir(), "bad.zip")
	if err := os.WriteFile(upload, []byte("not a zip"), 0o644); err != nil {
		t.Fatalf("write upload: %v", err)
	}
	res = ImportUpdate(ctx, cfg, "1.8.1", upload)
	if res.OK || res.Error == "" || res.Started {
		t.Fatalf("ImportUpdate invalid = %+v", res)
	}
	if _, err := os.Stat(upload); !os.IsNotExist(err) {
		t.Fatal("导入失败应删除上传文件")
	}
	res = ImportUpdate(ctx, cfg, "1.8.1", upload)
	if res.OK || res.Error == "" || strings.Contains(res.Error, "update already running") {
		t.Fatalf("applying 应已复位: %+v", res)
	}
}

func TestArchiveVersionGoLayout(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "go.zip")
	if err := os.WriteFile(archive, makeZipFiles(t, map[string]string{
		"VERSION":             " 1.9.0\n",
		"gateway.exe":         "exe",
		"user tool/start.bat": "echo",
	}), 0o644); err != nil {
		t.Fatalf("write zip: %v", err)
	}
	version, err := ArchiveVersion(archive)
	if err != nil || version != "1.9.0" {
		t.Fatalf("Go 布局 ArchiveVersion = %q, %v", version, err)
	}

	emptyVersion := filepath.Join(t.TempDir(), "empty.zip")
	if err := os.WriteFile(emptyVersion, makeZipFiles(t, map[string]string{
		"VERSION":     " \n",
		"gateway.exe": "exe",
	}), 0o644); err != nil {
		t.Fatalf("write zip: %v", err)
	}
	if _, err := ArchiveVersion(emptyVersion); err == nil || !strings.Contains(err.Error(), "读不到版本号") {
		t.Fatalf("空 VERSION err = %v", err)
	}

	invalidVersion := filepath.Join(t.TempDir(), "invalid.zip")
	if err := os.WriteFile(invalidVersion, makeZipFiles(t, map[string]string{
		"VERSION":     "not-a-version\n",
		"gateway.exe": "exe",
	}), 0o644); err != nil {
		t.Fatalf("write zip: %v", err)
	}
	if _, err := ArchiveVersion(invalidVersion); err == nil || !strings.Contains(err.Error(), "版本号无效") {
		t.Fatalf("非法 VERSION err = %v", err)
	}
}

func TestApplyTreeGoLayoutAndRestore(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "VERSION"), "1.8.1\n")
	writeTestFile(t, filepath.Join(root, "gateway.exe"), "old exe")
	writeTestFile(t, filepath.Join(root, "user tool", "start_login.bat"), "old tool")
	writeTestFile(t, filepath.Join(root, "user tool", "old_only.txt"), "old only")
	writeTestFile(t, filepath.Join(root, "README.md"), "old readme\n")
	writeTestFile(t, filepath.Join(root, ".env"), "SECRET=1\n")
	writeTestFile(t, filepath.Join(root, "data", "keep.txt"), "keep\n")
	writeTestFile(t, filepath.Join(root, "trae_mouth.lock"), "old lock")

	staging := t.TempDir()
	writeTestFile(t, filepath.Join(staging, "VERSION"), "1.9.0\n")
	writeTestFile(t, filepath.Join(staging, "gateway.exe"), "new exe")
	writeTestFile(t, filepath.Join(staging, "user tool", "start_login.bat"), "new tool")
	writeTestFile(t, filepath.Join(staging, "user tool", "new_only.txt"), "new only")
	writeTestFile(t, filepath.Join(staging, "README.md"), "new readme\n")
	writeTestFile(t, filepath.Join(staging, "newfile.txt"), "new file\n")
	writeTestFile(t, filepath.Join(staging, ".env"), "HACKED\n")
	writeTestFile(t, filepath.Join(staging, "trae_mouth.lock"), "evil lock")
	writeTestFile(t, filepath.Join(staging, "data", "ignore.txt"), "ignored\n")
	writeTestFile(t, filepath.Join(staging, "tools", "workspace", "x.txt"), "ignored\n")

	backup := filepath.Join(t.TempDir(), "backup")
	logPath := filepath.Join(t.TempDir(), "update.log")
	var progress []int
	if err := ApplyTree(staging, root, logPath, func(p int, detail string) { progress = append(progress, p) }, backup); err != nil {
		t.Fatalf("ApplyTree Go 布局: %v", err)
	}
	if got := readTestFile(t, filepath.Join(root, "VERSION")); got != "1.9.0\n" {
		t.Fatalf("VERSION = %q", got)
	}
	if got := readTestFile(t, filepath.Join(root, "gateway.exe")); got != "new exe" {
		t.Fatalf("gateway.exe = %q", got)
	}
	if got := readTestFile(t, filepath.Join(root, "user tool", "start_login.bat")); got != "new tool" {
		t.Fatalf("user tool 未替换: %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "user tool", "new_only.txt")); err != nil {
		t.Fatalf("user tool 新文件缺失: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "user tool", "old_only.txt")); !os.IsNotExist(err) {
		t.Fatal("user tool 旧文件应被整体替换")
	}
	if got := readTestFile(t, filepath.Join(root, "README.md")); got != "new readme\n" {
		t.Fatalf("README.md = %q", got)
	}
	if got := readTestFile(t, filepath.Join(root, "newfile.txt")); got != "new file\n" {
		t.Fatalf("newfile.txt = %q", got)
	}
	if got := readTestFile(t, filepath.Join(root, ".env")); got != "SECRET=1\n" {
		t.Fatalf(".env 被覆盖: %q", got)
	}
	if got := readTestFile(t, filepath.Join(root, "data", "keep.txt")); got != "keep\n" {
		t.Fatalf("data 被改动: %q", got)
	}
	if got := readTestFile(t, filepath.Join(root, "trae_mouth.lock")); got != "old lock" {
		t.Fatalf("trae_mouth.lock 被覆盖: %q", got)
	}
	for _, skipped := range []string{filepath.Join(root, "data", "ignore.txt"), filepath.Join(root, "tools", "workspace", "x.txt")} {
		if _, err := os.Stat(skipped); !os.IsNotExist(err) {
			t.Fatalf("应跳过 %s", skipped)
		}
	}

	if got := readTestFile(t, filepath.Join(backup, "files", "VERSION")); got != "1.8.1\n" {
		t.Fatalf("备份 VERSION = %q", got)
	}
	if got := readTestFile(t, filepath.Join(backup, "files", "gateway.exe")); got != "old exe" {
		t.Fatalf("备份 gateway.exe = %q", got)
	}
	if got := readTestFile(t, filepath.Join(backup, "user tool", "start_login.bat")); got != "old tool" {
		t.Fatalf("备份 user tool = %q", got)
	}

	var manifestData manifest
	if err := json.Unmarshal([]byte(readTestFile(t, filepath.Join(backup, "manifest.json"))), &manifestData); err != nil {
		t.Fatalf("manifest json: %v", err)
	}
	if len(manifestData.Dirs) != 1 || manifestData.Dirs[0] != "user tool" {
		t.Fatalf("manifest dirs = %v", manifestData.Dirs)
	}
	fileState := map[string]bool{}
	for _, item := range manifestData.Files {
		fileState[item.Path] = item.Existed
	}
	for _, path := range []string{"VERSION", "gateway.exe", "README.md"} {
		if existed, ok := fileState[path]; !ok || !existed {
			t.Fatalf("manifest 缺少已存在文件 %s: %+v", path, manifestData.Files)
		}
	}
	if existed, ok := fileState["newfile.txt"]; !ok || existed {
		t.Fatalf("manifest newfile.txt = %v, %v", existed, ok)
	}
	if len(progress) < 4 || progress[0] != 84 || progress[1] != 86 || progress[2] != 88 || progress[len(progress)-1] != 97 {
		t.Fatalf("progress = %v", progress)
	}
	for i := 1; i < len(progress); i++ {
		if progress[i] < progress[i-1] {
			t.Fatalf("进度应单调不减: %v", progress)
		}
	}

	if err := RestoreTree(root, backup, logPath); err != nil {
		t.Fatalf("RestoreTree Go 布局: %v", err)
	}
	if got := readTestFile(t, filepath.Join(root, "VERSION")); got != "1.8.1\n" {
		t.Fatalf("恢复 VERSION = %q", got)
	}
	if got := readTestFile(t, filepath.Join(root, "gateway.exe")); got != "old exe" {
		t.Fatalf("恢复 gateway.exe = %q", got)
	}
	if got := readTestFile(t, filepath.Join(root, "user tool", "start_login.bat")); got != "old tool" {
		t.Fatalf("恢复 user tool = %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "user tool", "new_only.txt")); !os.IsNotExist(err) {
		t.Fatal("恢复后 user tool 新文件应消失")
	}
	if got := readTestFile(t, filepath.Join(root, "README.md")); got != "old readme\n" {
		t.Fatalf("恢复 README.md = %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "newfile.txt")); !os.IsNotExist(err) {
		t.Fatal("恢复后 newfile.txt 应消失")
	}
	if got := readTestFile(t, filepath.Join(root, ".env")); got != "SECRET=1\n" {
		t.Fatalf("恢复后 .env = %q", got)
	}
}

func TestGoLayoutCommitPendingAndVersionMismatch(t *testing.T) {
	old := coreruntime.Version
	t.Cleanup(func() { coreruntime.Version = old })
	coreruntime.Version = coreruntime.DefaultVersion

	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	cfg := &config.Config{Root: root, DataDir: dataDir}
	updateDir := filepath.Join(dataDir, "update")
	for i := 1; i <= 3; i++ {
		writeTestFile(t, filepath.Join(updateDir, fmt.Sprintf("backup-20240101-00000%d", i), "f.txt"), "x")
	}
	writeTestFile(t, filepath.Join(root, "VERSION"), "1.9.0\n")
	if err := WritePending(root, map[string]any{"target": "v1.9.0", "backup": filepath.Join(updateDir, "backup-20240101-000003")}); err != nil {
		t.Fatalf("WritePending: %v", err)
	}

	// 版本尚未到达目标：不能清除 pending
	CommitPending(cfg, "1.8.1")
	if _, err := os.Stat(PendingPath(root)); err != nil {
		t.Fatal("版本不匹配时不应清除 pending")
	}

	// 新进程从磁盘 VERSION 读取版本号，与 target 一致后清除 pending 并裁剪备份
	loaded := coreruntime.LoadVersion(root)
	if loaded != "1.9.0" {
		t.Fatalf("LoadVersion = %q", loaded)
	}
	coreruntime.Version = loaded
	CommitPending(cfg, coreruntime.Version)
	if _, err := os.Stat(PendingPath(root)); !os.IsNotExist(err) {
		t.Fatal("版本到位应清除 pending")
	}
	if _, err := os.Stat(filepath.Join(updateDir, "backup-20240101-000001")); !os.IsNotExist(err) {
		t.Fatal("最旧备份应被清理")
	}
	for i := 2; i <= 3; i++ {
		if _, err := os.Stat(filepath.Join(updateDir, fmt.Sprintf("backup-20240101-00000%d", i))); err != nil {
			t.Fatalf("最近备份应保留 backup-%d: %v", i, err)
		}
	}
	if got := DiskVersion(root); got != "1.9.0" {
		t.Fatalf("DiskVersion = %q", got)
	}
}

func TestDiskVersionAndSystemd(t *testing.T) {
	root := t.TempDir()
	if got := DiskVersion(root); got != "" {
		t.Fatalf("缺失 main.py DiskVersion = %q", got)
	}
	if got := DiskVersion(""); got != "" {
		t.Fatalf("空 root DiskVersion = %q", got)
	}
	writeTestFile(t, filepath.Join(root, "app", "main.py"), "VERSION = \"1.8.1\"\nOTHER = 1\n")
	if got := DiskVersion(root); got != "1.8.1" {
		t.Fatalf("DiskVersion = %q", got)
	}
	if ManagedBySystemd(0) {
		t.Fatal("pid 0 不应判定为 systemd 托管")
	}
}

func TestGoExecutablePairRenamedBinary(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "many-mouth"), "old exe")
	staging := t.TempDir()
	writeTestFile(t, filepath.Join(staging, "gateway"), "new exe")
	source, target := goExecutablePair(staging, root, filepath.Join(root, "many-mouth"))
	if filepath.Base(source) != "gateway" || target != filepath.Join(root, "many-mouth") {
		t.Fatalf("goExecutablePair = %q, %q", source, target)
	}
}

func TestRunApplyInContainer(t *testing.T) {
	prev := inContainer
	inContainer = func() bool { return true }
	defer func() { inContainer = prev }()

	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "VERSION"), "1.8.1\n")
	writeTestFile(t, filepath.Join(root, "many-mouth"), "old exe")
	staging := t.TempDir()
	writeTestFile(t, filepath.Join(staging, "VERSION"), "1.9.0\n")
	writeTestFile(t, filepath.Join(staging, "gateway"), "new exe")
	archive := filepath.Join(t.TempDir(), "release.zip")
	writeTestFile(t, archive, "zip")
	state := filepath.Join(root, "data", "update", "state.json")
	logPath := filepath.Join(root, "data", "update", "update.log")

	code := RunApply(ApplyOptions{
		Root: root, Staging: staging, Archive: archive, PID: 0,
		Executable: filepath.Join(root, "many-mouth"), LogPath: logPath, StatePath: state,
	})
	if code != 0 {
		t.Fatalf("RunApply 容器模式退出码 = %d", code)
	}
	if got := readTestFile(t, filepath.Join(root, "many-mouth")); got != "new exe" {
		t.Fatalf("many-mouth = %q", got)
	}
	if got := readTestFile(t, filepath.Join(root, "VERSION")); got != "1.9.0\n" {
		t.Fatalf("VERSION = %q", got)
	}
}
