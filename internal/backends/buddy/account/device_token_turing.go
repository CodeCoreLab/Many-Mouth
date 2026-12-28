package account

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// 动态设备令牌：WorkBuddy 5.13.2 起 CN 端模型请求会校验约 1KB 的 X-Device-Token（由官方客户端
// 自带的 turing-sdk 向腾讯服务端签发，约 5 分钟轮换）。这里在运行时调用本机官方客户端里的
// turing-sdk 获取真实令牌：仅驻内存、不落盘、不进日志；取不到时回落为不附带该头，绝不伪造。
//
// 可用环境变量：
//   - BUDDY_TURING_TOKEN=off 关闭动态签发（默认开启）
//   - BUDDY_TURING_SDK_DIR 显式指定 turing-sdk 目录或客户端安装根
//   - BUDDY_TURING_NODE 替换 node 命令前缀（例如 Debian+Wine：wine64 /opt/wb-token/node.exe）
//   - BUDDY_TURING_PRODUCT_VERSION / BUDDY_TURING_CHANNEL_ID 覆盖 SDK configure 参数
const (
	turingRefreshInterval   = 240 * time.Second
	turingTokenMaxAge       = 300 * time.Second
	turingTransientBackoff  = 60 * time.Second
	turingStructuralBackoff = time.Hour
	turingFetchTimeout      = 15 * time.Second
	turingLogMinInterval    = 30 * time.Minute
	turingMinTokenLen       = 100
	turingMaxTokenLen       = 8192
	turingDefaultChannelID  = "109144"
	turingDefaultProduct    = "WorkBuddy"
	turingPipeDrainLimit    = 64 << 10
)

// turingWorkerScript 在短生命周期 Node 子进程里加载官方 turing-sdk 并取一次令牌，
// 结果写 TURING_OUT 指定的临时文件（没有时写 stdout 一行 JSON）；15 秒看门狗防止原生模块挂死不返回。
const turingWorkerScript = `(function(){
const s=(process.env.TURING_SDK_DIR||'').trim();
const t=Number.parseInt(process.env.TURING_TIMEOUT_MS||'',10)||15000;
const out=(process.env.TURING_OUT||'').trim();
let done=false,wd=null;
function fin(c,o){if(done)return;done=true;if(wd)clearTimeout(wd);if(out){try{require('fs').writeFileSync(out,JSON.stringify(o));}catch(e){}process.exit(c);}try{process.stdout.write(JSON.stringify(o)+'\n',function(){process.exit(c);});}catch(e){process.exit(c);}}
wd=setTimeout(function(){fin(3,{ok:false,reason:'timeout'});},t);
try{
 const sdk=require(s);
 const sup=(typeof sdk.isSupported==='function')?sdk.isSupported():true;
 if(!sup){fin(1,{ok:false,reason:'unsupported'});return;}
 const ch=Number.parseInt(process.env.TURING_CHANNEL_ID||'109144',10);
 const pv=process.env.TURING_PRODUCT_VERSION||'5.13.2';
 const pn=process.env.TURING_PRODUCT_NAME||'WorkBuddy';
 sdk.configure(ch,pn,pv,false);
 Promise.resolve(sdk.fetchDeviceToken({usingCachedMessage:true,includesOutdatedMessage:true,includesDeviceInfo:true,timeoutMs:Math.max(1000,t-2000)}))
  .then(function(v){const raw=(typeof v==='string')?v:(v&&(v.token||v.deviceToken))||'';const tok=String(raw).trim();if(!tok){fin(2,{ok:false,reason:'empty'});return;}fin(0,{ok:true,token:tok});})
  .catch(function(e){fin(2,{ok:false,reason:'fetch-failed',message:String(e&&e.message||e).slice(0,300)});});
}catch(e){fin(1,{ok:false,reason:'load-failed',message:String(e&&e.message||e).slice(0,300)});}
})();
`

// turingTokenOptions 是动态签发设备令牌的可选覆盖项；空值走自动发现与官方默认值。
type turingTokenOptions struct {
	sdkDir         string
	nodeCmd        string
	channelID      string
	productVersion string
	productName    string
	// engine 为空或 native 时用纯 Go 链路（device_token_native.go）签发；
	// 仅显式设为 wine 时才回退到旧的 Wine/Node + turing-sdk 子进程链路。
	engine string
}

type turingFailState struct {
	at         time.Time
	structural bool
	message    string
}

// turingFetchError 描述一次取令牌失败；结构性失败（缺 SDK/node、SDK 不支持、看门狗超时）
// 按 1 小时退避，瞬态失败（取令牌报错、空令牌）按 60 秒退避。
type turingFetchError struct {
	message    string
	structural bool
}

func (e *turingFetchError) Error() string { return e.message }

// turingBucketState 是一个设备桶的令牌缓存与退避状态：桶内账号共用，桶间互不影响。
type turingBucketState struct {
	fetchMu sync.Mutex // 同一时刻只允许一个取数过程

	mu               sync.Mutex
	cached           string
	cachedAt         time.Time
	lastFail         *turingFailState
	lastFailLoggedAt time.Time
	lastResultFailed bool
	successLogged    bool
}

// turingTokenSource 按设备桶缓存并刷新动态设备令牌。
type turingTokenSource struct {
	opts turingTokenOptions

	nowFn   func() time.Time
	fetchFn func(ctx context.Context, bucket DeviceBucket) (string, *turingFetchError)

	mu             sync.Mutex
	resolvedSDKDir string
	buckets        map[string]*turingBucketState
}

func newTuringTokenSource(opts turingTokenOptions) *turingTokenSource {
	s := &turingTokenSource{opts: opts, nowFn: time.Now}
	s.fetchFn = s.fetch
	return s
}

// turingSourceFromConfig 按配置构造动态设备令牌来源；未开启或处于单测进程时返回 nil，
// 避免测试误触发本机 SDK 子进程与网络请求。
func turingSourceFromConfig(cfg Config) *turingTokenSource {
	if !cfg.TuringDeviceToken {
		return nil
	}
	if testing.Testing() && strings.TrimSpace(os.Getenv("BUDDY_TURING_TOKEN")) != "1" {
		return nil
	}
	return newTuringTokenSource(turingTokenOptions{
		sdkDir:         cfg.TuringSDKDir,
		nodeCmd:        cfg.TuringNode,
		channelID:      cfg.TuringChannelID,
		productVersion: cfg.TuringProductVersion,
		engine:         strings.TrimSpace(cfg.TuringEngine),
	})
}

// token 返回默认（安装级）桶的当前设备令牌；测试与匿名流程使用。
func (s *turingTokenSource) token() string {
	return s.tokenFor(DeviceBucket{})
}

// tokenFor 返回指定设备桶的当前可用设备令牌：桶内缓存命中直接返回，过期时同步取一次。
// 各桶独立缓存、独立退避，并按桶键错开刷新时刻，避免所有桶整点一起打 tmf。
func (s *turingTokenSource) tokenFor(bucket DeviceBucket) string {
	if s == nil {
		return ""
	}
	key := strings.TrimSpace(bucket.Key)
	if key == "" {
		key = "install"
	}
	state := s.bucketState(key)
	now := s.nowFn()
	refresh, maxAge := turingBucketWindows(key)
	if tok := state.cachedWithin(now, refresh); tok != "" {
		return tok
	}
	if !state.fetchMu.TryLock() {
		return state.cachedWithin(now, maxAge)
	}
	defer state.fetchMu.Unlock()
	// 持锁双检：他方刚刷新落缓存则直接复用。
	if tok := state.cachedWithin(now, refresh); tok != "" {
		return tok
	}
	state.mu.Lock()
	fail := state.lastFail
	state.mu.Unlock()
	if fail != nil {
		backoff := turingTransientBackoff
		if fail.structural {
			backoff = turingStructuralBackoff
		}
		if now.Sub(fail.at) < backoff {
			return state.cachedWithin(now, maxAge)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), turingFetchTimeout)
	defer cancel()
	bucket.Key = key
	tok, ferr := s.fetchFn(ctx, bucket)
	if ferr == nil && tok != "" {
		state.mu.Lock()
		state.cached, state.cachedAt = tok, now
		state.lastFail = nil
		recovered := state.lastResultFailed || !state.successLogged
		state.lastResultFailed = false
		state.successLogged = true
		state.mu.Unlock()
		if recovered {
			log.Printf("[buddy] 设备令牌：获取成功（%s len=%d，约每 4 分钟刷新，仅驻内存）", bucketLabel(key), len(tok))
		}
		return tok
	}
	message, structural := "未知原因", false
	if ferr != nil {
		message, structural = ferr.message, ferr.structural
	}
	state.mu.Lock()
	state.lastFail = &turingFailState{at: now, structural: structural, message: message}
	shouldLog := !state.lastResultFailed || now.Sub(state.lastFailLoggedAt) >= turingLogMinInterval
	if shouldLog {
		state.lastFailLoggedAt = now
	}
	state.lastResultFailed = true
	state.mu.Unlock()
	if shouldLog {
		log.Printf("[buddy] 设备令牌不可用（%s）——出站请求暂不附带 X-Device-Token，稍后自动重试", message)
	}
	return state.cachedWithin(now, maxAge)
}

func (s *turingTokenSource) bucketState(key string) *turingBucketState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.buckets == nil {
		s.buckets = map[string]*turingBucketState{}
	}
	state := s.buckets[key]
	if state == nil {
		state = &turingBucketState{}
		s.buckets[key] = state
	}
	return state
}

func (b *turingBucketState) cachedWithin(now time.Time, maxAge time.Duration) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cached == "" || now.Sub(b.cachedAt) >= maxAge {
		return ""
	}
	return b.cached
}

// turingBucketWindows 返回该桶的刷新周期与最长沿用时间：在基础窗口上按桶键加 0~60 秒抖动，
// 让各桶刷新时刻自然错开；安装级默认桶不加抖动，保持单测与匿名流程行为稳定。
func turingBucketWindows(key string) (refresh, maxAge time.Duration) {
	jitter := time.Duration(0)
	if key != "" && key != "install" {
		sum := sha256.Sum256([]byte("buddy-turing-jitter\x00" + key))
		ms := (uint32(sum[0])<<24 | uint32(sum[1])<<16 | uint32(sum[2])<<8 | uint32(sum[3])) % 60000
		jitter = time.Duration(ms) * time.Millisecond
	}
	return turingRefreshInterval + jitter, turingTokenMaxAge + jitter
}

// bucketLabel 返回日志里用的桶标签：只暴露桶键的短哈希，不输出完整号池标识。
func bucketLabel(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "桶#" + hex.EncodeToString(sum[:4])
}

// fetch 默认走纯 Go 链路签发令牌；只有显式配置 BUDDY_TURING_ENGINE=wine 才走旧的子进程链路。
func (s *turingTokenSource) fetch(ctx context.Context, bucket DeviceBucket) (string, *turingFetchError) {
	if strings.EqualFold(strings.TrimSpace(s.opts.engine), "wine") {
		return s.fetchWine(ctx)
	}
	return fetchNativeTuringToken(ctx, bucket)
}

// fetchWine 定位 SDK 与 Node，起短生命周期子进程取一次令牌并解析输出。
func (s *turingTokenSource) fetchWine(ctx context.Context) (string, *turingFetchError) {
	sdkDir := s.resolveSDKDir()
	if sdkDir == "" {
		return "", &turingFetchError{
			message:    "未找到本机 WorkBuddy turing-sdk（客户端未安装，或用 BUDDY_TURING_SDK_DIR 指定）",
			structural: true,
		}
	}
	channelID := strings.TrimSpace(s.opts.channelID)
	if channelID == "" {
		channelID = turingChannelIDOf(sdkDir)
	}
	if channelID == "" {
		channelID = turingDefaultChannelID
	}
	productVersion := strings.TrimSpace(s.opts.productVersion)
	if productVersion == "" {
		productVersion = turingProductVersionOf(sdkDir)
	}
	if productVersion == "" {
		productVersion = DefaultIDEVersion
	}
	productName := strings.TrimSpace(s.opts.productName)
	if productName == "" {
		productName = turingDefaultProduct
	}
	parts := strings.Fields(strings.TrimSpace(s.opts.nodeCmd))
	if len(parts) == 0 {
		parts = []string{"node"}
	}
	args := append(append([]string{}, parts[1:]...), "-e", turingWorkerScript)
	// Wine 下 Windows 版 Node 从管道写 stdout 会报 EBADF，令牌优先通过临时文件交回；
	// 直连本机 Windows 时文件与 stdout 都可，读文件失败再回退 stdout。
	outPath := ""
	if file, err := os.CreateTemp("", "buddy-turing-*.json"); err == nil {
		outPath = file.Name()
		_ = file.Close()
		_ = os.Remove(outPath)
		defer os.Remove(outPath)
	}
	cmd := exec.CommandContext(ctx, parts[0], args...)
	// Windows 下 DLL 搜索顺序中 CWD 优先，固定到 SDK 目录避免加载到同名 DLL。
	cmd.Dir = sdkDir
	cmd.WaitDelay = 2 * time.Second
	cmd.Env = append(os.Environ(),
		"TURING_SDK_DIR="+sdkDir,
		"TURING_CHANNEL_ID="+channelID,
		"TURING_PRODUCT_NAME="+productName,
		"TURING_PRODUCT_VERSION="+productVersion,
		"TURING_TIMEOUT_MS="+strconv.Itoa(int(turingFetchTimeout/time.Millisecond)),
		"TURING_OUT="+outPath,
	)
	stdout := &limitedBuffer{limit: turingPipeDrainLimit}
	stderr := &limitedBuffer{limit: turingPipeDrainLimit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	runErr := cmd.Run()
	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
	exitCode := 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else if !timedOut {
			return "", &turingFetchError{
				message:    "Node 子进程启动失败（PATH 无 node，或可用 BUDDY_TURING_NODE 指定）：" + sanitizeWorkerMessage(runErr.Error()),
				structural: true,
			}
		}
	}
	stdoutText := stdout.String()
	if outPath != "" {
		if raw, err := os.ReadFile(outPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
			stdoutText = string(raw)
		}
	}
	return parseTuringWorkerOutput(stdoutText, stderr.String(), timedOut, exitCode)
}

// resolveSDKDir 首次取数时定位并缓存 SDK 目录，避免每次刷新都扫描磁盘。
func (s *turingTokenSource) resolveSDKDir() string {
	s.mu.Lock()
	cached := s.resolvedSDKDir
	s.mu.Unlock()
	if cached != "" {
		return cached
	}
	dir := locateTuringSDKDir(s.opts.sdkDir)
	if dir == "" {
		return ""
	}
	s.mu.Lock()
	s.resolvedSDKDir = dir
	s.mu.Unlock()
	return dir
}

// parseTuringWorkerOutput 逐行反向找 worker JSON；退出码非零且无合法 JSON 视为结构性失败。
func parseTuringWorkerOutput(stdout, stderr string, timedOut bool, exitCode int) (string, *turingFetchError) {
	message := "Node 子进程未输出令牌"
	if timedOut {
		message = "看门狗超时（15 秒无响应，已终止子进程）"
	}
	reason := ""
	parsedAny := false
	lines := strings.Split(stdout, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		var payload struct {
			OK      bool   `json:"ok"`
			Token   string `json:"token"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(line), &payload) != nil {
			continue
		}
		parsedAny = true
		if payload.OK {
			tok := strings.TrimSpace(payload.Token)
			if isPlausibleDeviceToken(tok) {
				return tok, nil
			}
			message = "子进程返回空或形态异常的令牌"
			continue
		}
		reason = payload.Reason
		detail := payload.Message
		if detail == "" {
			if payload.Reason != "" {
				detail = payload.Reason
			} else {
				detail = "unknown"
			}
		}
		message = fmt.Sprintf("turing-sdk 取令牌失败（%s）", sanitizeWorkerMessage(detail))
	}
	hint := strings.TrimSpace(stderr)
	stderrHint := ""
	if hint != "" {
		stderrHint = "；stderr: " + sanitizeWorkerMessage(hint)
	}
	if !parsedAny && !timedOut && exitCode != 0 {
		return "", &turingFetchError{
			message:    fmt.Sprintf("Node 子进程异常退出（code=%d）%s", exitCode, stderrHint),
			structural: true,
		}
	}
	if !parsedAny && stderrHint != "" {
		message += stderrHint
	}
	structural := timedOut || reason == "load-failed" || reason == "unsupported"
	return "", &turingFetchError{message: message, structural: structural}
}

// isPlausibleDeviceToken 校验 turing-sdk 返回的令牌形态：v3: 前缀、长度合理、仅可见 ASCII，
// 顺带防 HTTP 头注入。
func isPlausibleDeviceToken(tok string) bool {
	if !strings.HasPrefix(tok, "v3:") || len(tok) < turingMinTokenLen || len(tok) > turingMaxTokenLen {
		return false
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] < 0x21 || tok[i] > 0x7e {
			return false
		}
	}
	return true
}

// isSignedDeviceToken 判断令牌是否为上游签发的真实令牌（v3:）。这类令牌不能按账号再派生，
// 否则会破坏签名；按原值发送。
func isSignedDeviceToken(tok string) bool {
	return strings.HasPrefix(tok, "v3:") && len(tok) >= turingMinTokenLen
}

func sanitizeWorkerMessage(raw string) string {
	raw = strings.ReplaceAll(raw, "\r", " ")
	raw = strings.ReplaceAll(raw, "\n", " ")
	raw = strings.TrimSpace(raw)
	if len(raw) > 240 {
		raw = raw[:240]
	}
	return raw
}

// limitedBuffer 只保留前 limit 字节；超过部分照常消费避免子进程管道阻塞。
type limitedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if remaining := b.limit - b.buf.Len(); remaining > 0 {
		if len(p) > remaining {
			b.buf.Write(p[:remaining])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// locateTuringSDKDir 定位 turing-sdk 目录：显式指定优先，Windows 下再自动发现已安装的官方客户端。
func locateTuringSDKDir(explicit string) string {
	explicit = strings.TrimSpace(explicit)
	if explicit != "" {
		if isUsableTuringSDKDir(explicit) {
			return explicit
		}
		if dir := turingSDKDirUnderRoot(explicit); dir != "" {
			return dir
		}
	}
	if runtime.GOOS != "windows" {
		return ""
	}
	var roots []string
	for _, envName := range []string{"ProgramFiles", "ProgramFiles(x86)"} {
		if base := strings.TrimSpace(os.Getenv(envName)); base != "" {
			roots = append(roots, filepath.Join(base, "WorkBuddy"))
		}
	}
	if base := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); base != "" {
		roots = append(roots, filepath.Join(base, "Programs", "WorkBuddy"), filepath.Join(base, "WorkBuddy"))
	}
	// 非默认安装根（例如 D:\Apps\WorkBuddy）：扫各盘符下的 Program Files* 目录。
	for _, drive := range windowsDriveRoots() {
		entries, err := os.ReadDir(drive)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			if strings.HasPrefix(strings.ToLower(entry.Name()), "program files") {
				roots = append(roots, filepath.Join(drive, entry.Name(), "WorkBuddy"))
			}
		}
	}
	seen := make(map[string]bool, len(roots))
	for _, root := range roots {
		root = filepath.Clean(root)
		if seen[root] {
			continue
		}
		seen[root] = true
		if dir := turingSDKDirUnderRoot(root); dir != "" {
			return dir
		}
	}
	return ""
}

// turingSDKDirUnderRoot 从客户端安装根或 resources 目录定位 turing-sdk：
// 兼容 5.13+ 的 versions\<ver>\resources\... 布局与旧的根布局，多版本取最高版本。
func turingSDKDirUnderRoot(root string) string {
	root = strings.TrimSpace(root)
	if root == "" {
		return ""
	}
	if dir := filepath.Join(root, "app.asar.unpacked", "native", "turing-sdk"); isUsableTuringSDKDir(dir) {
		return dir
	}
	if dir := filepath.Join(root, "resources", "app.asar.unpacked", "native", "turing-sdk"); isUsableTuringSDKDir(dir) {
		return dir
	}
	versionsDir := filepath.Join(root, "versions")
	entries, err := os.ReadDir(versionsDir)
	if err != nil {
		return ""
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	sort.Slice(names, func(i, j int) bool { return compareTuringVersions(names[i], names[j]) > 0 })
	for _, name := range names {
		dir := filepath.Join(versionsDir, name, "resources", "app.asar.unpacked", "native", "turing-sdk")
		if isUsableTuringSDKDir(dir) {
			return dir
		}
	}
	return ""
}

func isUsableTuringSDKDir(dir string) bool {
	if dir == "" {
		return false
	}
	if info, err := os.Stat(filepath.Join(dir, "index.cjs")); err != nil || info.IsDir() {
		return false
	}
	if info, err := os.Stat(filepath.Join(dir, "build", "Release", "turing_sdk.node")); err != nil || info.IsDir() {
		return false
	}
	return turingVariantAllows(dir)
}

// turingVariantAllows 是 variant 守卫：CN 端点只接受 domestic；variant 文件缺失或不可解析时
// 放行（兼容旧版 SDK），明确标注其他 variant 时拒绝，避免跨区令牌被风控。
func turingVariantAllows(sdkDir string) bool {
	raw, err := os.ReadFile(filepath.Join(sdkDir, "build", "Release", "turing-sdk-variant.json"))
	if err != nil {
		return true
	}
	var payload struct {
		Variant string `json:"variant"`
	}
	if json.Unmarshal(raw, &payload) != nil || payload.Variant == "" {
		return true
	}
	return payload.Variant == "domestic"
}

// turingResourcesDir 返回 SDK 目录向上三层的客户端 resources 目录。
func turingResourcesDir(sdkDir string) string {
	if strings.TrimSpace(sdkDir) == "" {
		return ""
	}
	dir := sdkDir
	for i := 0; i < 3; i++ {
		dir = filepath.Dir(dir)
	}
	if dir == "." || dir == string(filepath.Separator) {
		return ""
	}
	return dir
}

// turingProductVersionOf 从 resources/install-manifest.json 读取应用版本，用作 SDK configure 参数。
func turingProductVersionOf(sdkDir string) string {
	res := turingResourcesDir(sdkDir)
	if res == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(res, "install-manifest.json"))
	if err != nil {
		return ""
	}
	var manifest struct {
		AppVersion string `json:"appVersion"`
	}
	if json.Unmarshal(raw, &manifest) != nil {
		return ""
	}
	return strings.TrimSpace(manifest.AppVersion)
}

// turingChannelIDOf 从 cli/product.json 的 turingSdk.channelId 读取渠道号。
func turingChannelIDOf(sdkDir string) string {
	res := turingResourcesDir(sdkDir)
	if res == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(res, "app.asar.unpacked", "cli", "product.json"))
	if err != nil {
		return ""
	}
	var product struct {
		TuringSDK struct {
			ChannelID int64 `json:"channelId"`
		} `json:"turingSdk"`
	}
	if json.Unmarshal(raw, &product) != nil || product.TuringSDK.ChannelID <= 0 {
		return ""
	}
	return strconv.FormatInt(product.TuringSDK.ChannelID, 10)
}

func windowsDriveRoots() []string {
	var roots []string
	for letter := 'C'; letter <= 'Z'; letter++ {
		root := string(letter) + ":\\"
		if _, err := os.Stat(root); err == nil {
			roots = append(roots, root)
		}
	}
	return roots
}

func compareTuringVersions(a, b string) int {
	asegs := strings.Split(a, ".")
	bsegs := strings.Split(b, ".")
	for i := 0; i < len(asegs) || i < len(bsegs); i++ {
		av, bv := 0, 0
		if i < len(asegs) {
			av, _ = strconv.Atoi(asegs[i])
		}
		if i < len(bsegs) {
			bv, _ = strconv.Atoi(bsegs[i])
		}
		if av != bv {
			if av > bv {
				return 1
			}
			return -1
		}
	}
	return strings.Compare(a, b)
}
