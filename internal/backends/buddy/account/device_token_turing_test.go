package account

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTuringVariantAllows(t *testing.T) {
	cases := []struct {
		name string
		json string
		want bool
	}{
		{"domestic", `{"variant":"domestic"}`, true},
		{"overseas", `{"variant":"overseas"}`, false},
		{"missing field", `{"other":1}`, true},
		{"invalid json", `not json`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			release := filepath.Join(dir, "build", "Release")
			if err := os.MkdirAll(release, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(release, "turing-sdk-variant.json"), []byte(tc.json), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := turingVariantAllows(dir); got != tc.want {
				t.Fatalf("turingVariantAllows = %v, want %v", got, tc.want)
			}
		})
	}
	// 文件缺失时放行（兼容旧版 SDK）。
	if !turingVariantAllows(t.TempDir()) {
		t.Fatal("missing variant file must be allowed")
	}
}

func TestTuringWorkerOutputParsing(t *testing.T) {
	good := "v3:" + strings.Repeat("a", 1100)
	okLine := `{"ok":true,"token":"` + good + `"}`
	if got, err := parseTuringWorkerOutput("junk\n"+okLine+"\n", "warn", false, 0); err != nil || got != good {
		t.Fatalf("parse success = %q, err=%v", got, err)
	}
	// 原生 DLL 崩溃：无合法 JSON + 非零退出码 → 结构性失败。
	if _, err := parseTuringWorkerOutput("", "boom\nline2", false, 42); err == nil || !err.structural ||
		!strings.Contains(err.message, "code=42") || !strings.Contains(err.message, "boom line2") {
		t.Fatalf("crash err = %+v", err)
	}
	// worker 返回失败 JSON：按 reason 分类，结构化失败与瞬态失败区分。
	if _, err := parseTuringWorkerOutput(`{"ok":false,"reason":"fetch-failed","message":"net"}`, "", false, 2); err == nil || err.structural {
		t.Fatalf("fetch-failed err = %+v", err)
	}
	if _, err := parseTuringWorkerOutput(`{"ok":false,"reason":"load-failed","message":"missing"}`, "", false, 1); err == nil || !err.structural {
		t.Fatalf("load-failed err = %+v", err)
	}
	if _, err := parseTuringWorkerOutput(`{"ok":false,"reason":"unsupported"}`, "", false, 1); err == nil || !err.structural {
		t.Fatalf("unsupported err = %+v", err)
	}
	if _, err := parseTuringWorkerOutput(`{"ok":true,"token":"short"}`, "", false, 0); err == nil || err.structural {
		t.Fatalf("short token err = %+v", err)
	}
	// 父进程看门狗超时 → 结构性失败。
	if _, err := parseTuringWorkerOutput("", "", true, -1); err == nil || !err.structural {
		t.Fatalf("timeout err = %+v", err)
	}
}

func TestPlausibleDeviceToken(t *testing.T) {
	good := "v3:" + strings.Repeat("a", 1100)
	if !isPlausibleDeviceToken(good) || !isSignedDeviceToken(good) {
		t.Fatal("valid token must pass")
	}
	for _, bad := range []string{
		"", "v3:short", "v2:" + strings.Repeat("a", 1100),
		good + " extra", "v3:" + strings.Repeat("a", 9000), good + "é",
	} {
		if isPlausibleDeviceToken(bad) {
			t.Fatalf("token should be rejected: %.20q", bad)
		}
	}
}

// writeFakeTuringSDK 在 root 下创建可被发现的 turing-sdk 目录（版本化或根布局）。
func writeFakeTuringSDK(t *testing.T, root, version string, variant string) string {
	t.Helper()
	var dir string
	if version != "" {
		dir = filepath.Join(root, "versions", version, "resources", "app.asar.unpacked", "native", "turing-sdk")
	} else {
		dir = filepath.Join(root, "resources", "app.asar.unpacked", "native", "turing-sdk")
	}
	release := filepath.Join(dir, "build", "Release")
	if err := os.MkdirAll(release, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.cjs"), []byte("module.exports={}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(release, "turing_sdk.node"), []byte("bin"), 0o644); err != nil {
		t.Fatal(err)
	}
	if variant != "" {
		if err := os.WriteFile(filepath.Join(release, "turing-sdk-variant.json"), []byte(`{"variant":"`+variant+`"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestLocateTuringSDKDirLayouts(t *testing.T) {
	t.Run("explicit sdk dir", func(t *testing.T) {
		root := t.TempDir()
		sdk := writeFakeTuringSDK(t, root, "5.13.2", "domestic")
		if got := locateTuringSDKDir(sdk); got != sdk {
			t.Fatalf("explicit sdk dir = %q, want %q", got, sdk)
		}
	})
	t.Run("explicit install root prefers highest version", func(t *testing.T) {
		root := t.TempDir()
		_ = writeFakeTuringSDK(t, root, "5.9.3", "domestic")
		high := writeFakeTuringSDK(t, root, "5.13.2", "domestic")
		if got := locateTuringSDKDir(root); got != high {
			t.Fatalf("root lookup = %q, want %q", got, high)
		}
	})
	t.Run("explicit root layout", func(t *testing.T) {
		root := t.TempDir()
		sdk := writeFakeTuringSDK(t, root, "", "domestic")
		if got := locateTuringSDKDir(root); got != sdk {
			t.Fatalf("root layout = %q, want %q", got, sdk)
		}
	})
	t.Run("overseas variant rejected", func(t *testing.T) {
		root := t.TempDir()
		_ = writeFakeTuringSDK(t, root, "5.13.2", "overseas")
		if got := turingSDKDirUnderRoot(root); got != "" {
			t.Fatalf("overseas sdk must be rejected, got %q", got)
		}
	})
}

func TestTuringProductVersionAndChannel(t *testing.T) {
	root := t.TempDir()
	sdk := writeFakeTuringSDK(t, root, "5.13.2", "domestic")
	res := filepath.Join(root, "versions", "5.13.2", "resources")
	if err := os.WriteFile(filepath.Join(res, "install-manifest.json"), []byte(`{"appVersion":"5.13.2"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(res, "app.asar.unpacked", "cli")
	if err := os.MkdirAll(cli, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cli, "product.json"), []byte(`{"turingSdk":{"channelId":109144}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := turingProductVersionOf(sdk); got != "5.13.2" {
		t.Fatalf("product version = %q", got)
	}
	if got := turingChannelIDOf(sdk); got != "109144" {
		t.Fatalf("channel id = %q", got)
	}
	if got := turingProductVersionOf(t.TempDir()); got != "" {
		t.Fatalf("missing manifest should be empty, got %q", got)
	}
}

func TestTuringTokenSourceCacheAndBackoff(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	good := "v3:" + strings.Repeat("a", 120)
	calls := 0
	var failErr *turingFetchError
	src := &turingTokenSource{nowFn: func() time.Time { return now }}
	src.fetchFn = func(context.Context, DeviceBucket) (string, *turingFetchError) {
		calls++
		if failErr != nil {
			return "", failErr
		}
		return good, nil
	}
	if got := src.token(); got != good || calls != 1 {
		t.Fatalf("first token=%q calls=%d", got, calls)
	}
	// 刷新周期内直接命中缓存，不重复取数。
	now = now.Add(200 * time.Second)
	if got := src.token(); got != good || calls != 1 {
		t.Fatalf("cached token=%q calls=%d", got, calls)
	}
	// 超过刷新间隔后重新取数。
	now = now.Add(50 * time.Second)
	if got := src.token(); got != good || calls != 2 {
		t.Fatalf("refreshed token=%q calls=%d", got, calls)
	}
	freshAt := now
	// 刷新失败：5 分钟有效期内沿用旧令牌，退避期内不重试。
	failErr = &turingFetchError{message: "net", structural: false}
	now = freshAt.Add(turingRefreshInterval + time.Second)
	if got := src.token(); got != good || calls != 3 {
		t.Fatalf("failure fallback token=%q calls=%d", got, calls)
	}
	now = freshAt.Add(turingRefreshInterval + 30*time.Second)
	if got := src.token(); got != good || calls != 3 {
		t.Fatalf("backoff must not retry: token=%q calls=%d", got, calls)
	}
	// 超过最大沿用年龄且退避结束：重试失败后返回空（不附带陈旧令牌）。
	now = freshAt.Add(turingTokenMaxAge + 2*time.Second)
	if got := src.token(); got != "" || calls != 4 {
		t.Fatalf("stale token must be dropped: token=%q calls=%d", got, calls)
	}
	// 结构性失败按 1 小时退避。
	src2 := &turingTokenSource{nowFn: func() time.Time { return now }}
	src2Calls := 0
	src2.fetchFn = func(context.Context, DeviceBucket) (string, *turingFetchError) {
		src2Calls++
		return "", &turingFetchError{message: "no sdk", structural: true}
	}
	_ = src2.token()
	now = now.Add(10 * time.Minute)
	_ = src2.token()
	if src2Calls != 1 {
		t.Fatalf("structural backoff retried early: calls=%d", src2Calls)
	}
	now = now.Add(turingStructuralBackoff)
	_ = src2.token()
	if src2Calls != 2 {
		t.Fatalf("structural backoff should retry after hour: calls=%d", src2Calls)
	}
}

func TestDeviceTokenSignedPassthrough(t *testing.T) {
	signed := "v3:" + strings.Repeat("b", 200)
	src := newDeviceTokenSource(signed, "")
	if got := src.getFor("acct-a", DeviceBucket{Key: "acct:acct-a"}); got != signed {
		t.Fatalf("signed token must pass through unchanged, got %.20q", got)
	}
	if got := src.getFor("", DeviceBucket{Key: "install"}); got != signed {
		t.Fatalf("anonymous flow must keep signed token, got %.20q", got)
	}
	// 动态来源同样按原值发送。
	src2 := newDeviceTokenSource("", "")
	src2.turing = &turingTokenSource{nowFn: time.Now}
	src2.turing.fetchFn = func(context.Context, DeviceBucket) (string, *turingFetchError) { return signed, nil }
	if got := src2.getFor("acct-b", DeviceBucket{Key: "acct:acct-b"}); got != signed {
		t.Fatalf("dynamic token must pass through unchanged, got %.20q", got)
	}
}

// TestTuringTokenLive 是可选的真实 SDK 探测：BUDDY_TURING_LIVE=1 时走本机已安装客户端
// 自动发现 + 真实 turing-sdk 子进程，验证能签发形态合法的令牌。
func TestTuringTokenLive(t *testing.T) {
	if os.Getenv("BUDDY_TURING_LIVE") != "1" {
		t.Skip("set BUDDY_TURING_LIVE=1 to run a live turing-sdk token probe")
	}
	src := newTuringTokenSource(turingTokenOptions{})
	tok := src.token()
	if !isPlausibleDeviceToken(tok) {
		t.Fatalf("live turing token invalid (len=%d)", len(tok))
	}
}
