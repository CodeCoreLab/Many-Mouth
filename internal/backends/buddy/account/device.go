package account

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/many-mouth/many-mouth/internal/core/egress"
)

// deviceTokenSource 提供设备令牌：账号专属文件 > 手工固定值/文件 > 运行时 turing-sdk 动态签发。
// 令牌由官方客户端的闭源 SDK 签发；任何路径都不记录令牌值。
type deviceTokenSource struct {
	fixed  string
	file   string
	turing *turingTokenSource // 运行时通过官方 turing-sdk 动态签发的真实设备令牌来源（可选）

	mu      sync.Mutex
	cached  string // 从文件里读到的令牌
	size    int64
	modTime int64
}

func newDeviceTokenSource(fixed, file string) deviceTokenSource {
	return deviceTokenSource{fixed: strings.TrimSpace(fixed), file: strings.TrimSpace(file)}
}

// hasSource 判断是否配置了设备令牌来源（固定值或文件）；两者都没有时无需等待。
func (s *deviceTokenSource) hasSource() bool {
	return s != nil && (strings.TrimSpace(s.fixed) != "" || strings.TrimSpace(s.file) != "")
}

// hasSourceFor 判断指定账号是否有可用的设备令牌来源（全局来源或账号专属文件）。
func (s *deviceTokenSource) hasSourceFor(accountID string) bool {
	if s == nil {
		return false
	}
	if s.hasSource() {
		return true
	}
	key := safeAccountTokenKey(accountID)
	return key != "" && s.file != "" && readDeviceTokenFile(s.file+"."+key) != ""
}

// getFor 返回设备令牌：账号专属文件 <file>.<accountID> 存在时优先使用（外部按账号签发的令牌）；
// 否则依次取手工来源与运行时动态签发（按设备桶共享，桶内账号用同一张令牌）；
// 上游签发的真实令牌（v3:）按原值发送，不再按账号派生（派生会破坏签名）；
// 其余手工来源仍按账号确定性派生，避免多账号共用同一值。
func (s *deviceTokenSource) getFor(accountID string, bucket DeviceBucket) string {
	if s == nil {
		return ""
	}
	key := safeAccountTokenKey(accountID)
	if key != "" && s.file != "" {
		if token := readDeviceTokenFile(s.file + "." + key); token != "" {
			return token
		}
	}
	base := s.get()
	if base == "" && s.turing != nil {
		base = s.turing.tokenFor(bucket)
	}
	if base == "" || key == "" {
		return base
	}
	if isSignedDeviceToken(base) {
		return base
	}
	return deriveDeviceToken(base, key)
}

// deriveDeviceToken 按账号确定性派生设备令牌，长度保持与来源令牌一致，且不再直接复用全局令牌。
func deriveDeviceToken(base, accountKey string) string {
	if base == "" {
		return ""
	}
	return deriveHex("buddy-device-token\x00"+accountKey, base, len(base))
}

// safeAccountTokenKey 把账号 ID 规整为可用于文件名后缀的安全串。
func safeAccountTokenKey(accountID string) string {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return ""
	}
	var b strings.Builder
	for i := 0; i < len(accountID); i++ {
		ch := accountID[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' {
			b.WriteByte(ch)
			continue
		}
		b.WriteByte('_')
		b.WriteString(hex.EncodeToString([]byte{ch}))
	}
	return b.String()
}

func readDeviceTokenFile(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// get 返回当前可用的设备令牌；没有时返回空串。
func (s *deviceTokenSource) get() string {
	if s.fixed != "" {
		return s.fixed
	}
	if s.file == "" {
		return ""
	}
	info, err := os.Stat(s.file)
	if err != nil {
		// 文件被移走或不可读：不再发送上一次读到的令牌。
		s.mu.Lock()
		s.cached, s.size, s.modTime = "", 0, 0
		s.mu.Unlock()
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cached != "" && info.Size() == s.size && info.ModTime().UnixNano() == s.modTime {
		return s.cached
	}
	raw, err := os.ReadFile(s.file)
	if err != nil {
		// 读到一半失败：沿用上一次读到的令牌。
		return s.cached
	}
	s.size, s.modTime = info.Size(), info.ModTime().UnixNano()
	s.cached = strings.TrimSpace(string(raw))
	return s.cached
}

// DeviceID 返回本机的安装标识；取不到时为空串。它不是凭据，但也不写进日志。
func (c *Client) DeviceID() string { return c.device.get() }

// DeviceName 返回用于 X-Device-Name 的设备名：优先配置值，否则取主机名并做 URL 编码，最多 64 字符。
func (c *Client) DeviceName() string {
	if raw := strings.TrimSpace(c.cfg.DeviceName); raw != "" {
		return sanitizeDeviceName(raw)
	}
	host, err := os.Hostname()
	if err != nil {
		return ""
	}
	return sanitizeDeviceName(host)
}

// deviceName 是 DeviceName 的内部别名。
func (c *Client) deviceName() string { return c.DeviceName() }

// accountIDFromContext 返回请求上下文里标记的上游账号 ID；未绑定账号时为空。
func accountIDFromContext(ctx context.Context) string { return egress.AccountFrom(ctx) }

type deviceAccountCtxKey struct{}

// withDeviceAccount 为尚无上游账号 ID 的请求（如登录建态）绑定一个按登录会话隔离的设备账号键。
func withDeviceAccount(ctx context.Context, accountID string) context.Context {
	if accountID == "" {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, deviceAccountCtxKey{}, accountID)
}

// deviceAccountFrom 返回设备标识派生使用的账号键：优先上游账号 ID，其次登录会话种子。
func deviceAccountFrom(ctx context.Context) string {
	if id := egress.AccountFrom(ctx); id != "" {
		return id
	}
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(deviceAccountCtxKey{}).(string)
	return id
}

// deviceToken 返回请求上下文所属账号的设备令牌：按账号所属设备桶共享，账号为空时用安装级桶。
// 请求上下文直接标记了号池（登录建态等尚无账号的阶段）时，令牌签发也经该号池绑定的出口。
func (c *Client) deviceToken(ctx context.Context) string {
	if c == nil || c.tokens == nil {
		return ""
	}
	accountID := accountIDFromContext(ctx)
	bucket := c.deviceBucketFor(accountID)
	if bucket.PoolID == "" {
		bucket.PoolID = egress.PoolFrom(ctx)
	}
	return c.tokens.getFor(accountID, bucket)
}

// deviceBucketFor 返回账号所属的设备桶：配置了解析器时按号池/出口分桶（桶内共用画像与令牌）；
// 未配置或解析为空时退回按账号隔离（每账号一台虚拟机器）；匿名请求使用安装级桶。
func (c *Client) deviceBucketFor(accountID string) DeviceBucket {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return DeviceBucket{Key: "install"}
	}
	if c != nil && c.cfg.DeviceBucketOf != nil {
		if bucket := c.cfg.DeviceBucketOf(accountID); strings.TrimSpace(bucket.Key) != "" {
			bucket.Key = strings.TrimSpace(bucket.Key)
			bucket.PoolID = strings.TrimSpace(bucket.PoolID)
			return bucket
		}
	}
	return DeviceBucket{Key: "acct:" + accountID}
}

// hasDeviceTokenSource 判断请求上下文所属账号是否有设备令牌来源。
func (c *Client) hasDeviceTokenSource(ctx context.Context) bool {
	if c == nil || c.tokens == nil {
		return false
	}
	return c.tokens.hasSourceFor(accountIDFromContext(ctx))
}

// deviceIdentityForAccount 返回按账号稳定的设备标识：同一账号跨重启保持稳定，不同账号互不相同；
// 账号为空（登录前的匿名请求）沿用安装级标识，不再在每次建态时随机。
func (c *Client) deviceIdentityForAccount(accountID string) string {
	base := c.device.get()
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return base
	}
	if base == "" {
		base = "install"
	}
	return stableUUID("buddy-device-id\x00" + accountID + "\x00" + base)
}

// deviceNameForAccount 返回账号所属设备桶的主机名（与设备画像里的主机名一致）；
// 账号为空时沿用配置值或主机名。
func (c *Client) deviceNameForAccount(accountID string) string {
	if strings.TrimSpace(accountID) == "" {
		return c.DeviceName()
	}
	if name := sanitizeDeviceName(bucketHostnameFor(c.deviceBucketFor(accountID).Key)); name != "" {
		return name
	}
	id := c.deviceIdentityForAccount(accountID)
	short := strings.ToUpper(strings.ReplaceAll(id, "-", "")[:8])
	return "DESKTOP-" + short
}

// deviceHeadersForAccount 构造登录建态的账号级设备标识头：
// X-Device-Id / X-Channel-Device-Id / X-Device-Name 默认按账号稳定派生，不再复用安装级全局值或每次随机；
// 平台门控：WorkBuddy 另带 X-Custom-Channel-Id 与（配置 qimei/click 时）X-Device-Id-List，CodeBuddy 只带设备标识与名称。
func (c *Client) deviceHeadersForAccount(accountID string) []Header {
	accountID = strings.TrimSpace(accountID)
	id := c.deviceIdentityForAccount(accountID)
	out := make([]Header, 0, 5)
	if c.PlatformKind() != PlatformCodeBuddy {
		out = append(out, Header{Name: headerCustomChannelID, Value: "unknown"})
	}
	if id != "" {
		out = append(out, Header{Name: headerDeviceID, Value: id}, Header{Name: headerChannelDeviceID, Value: id})
	}
	if c.PlatformKind() != PlatformCodeBuddy {
		seed := accountID
		if seed == "" {
			seed = id
		}
		if list := c.deviceIDListHeaderFor(accountID, seed); list != "" {
			out = append(out, Header{Name: headerDeviceIDList, Value: list})
		}
	}
	if name := c.deviceNameForAccount(accountID); name != "" {
		out = append(out, Header{Name: headerDeviceName, Value: name})
	}
	return out
}

// sanitizeDeviceName 清洗控制字符并做 URL 编码，结果截断到 64 字符且不留下不完整的百分号转义。
func sanitizeDeviceName(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	cleaned := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, raw)
	encoded := url.QueryEscape(cleaned)
	encoded = strings.ReplaceAll(encoded, "+", "%20")
	if len(encoded) > 64 {
		encoded = encoded[:64]
		// 去掉截断产生的不完整 %XX 转义。
		for strings.HasSuffix(encoded, "%") {
			encoded = encoded[:len(encoded)-1]
		}
		if n := len(encoded); n >= 2 && encoded[n-2] == '%' {
			encoded = encoded[:n-2]
		}
	}
	return encoded
}

// deviceIdentity 是本机的安装标识：Windows 取注册表里的 MachineGuid；
// 其它平台或读取失败时生成随机 UUID 并持久化，重启后保持不变。
type deviceIdentity struct {
	once       sync.Once
	id         string
	explicit   string
	file       string
	readMaster func() (string, error)
}

func newDeviceIdentity(explicit, file string) deviceIdentity {
	return deviceIdentity{explicit: strings.TrimSpace(explicit), file: strings.TrimSpace(file), readMaster: machineID}
}

// get 返回安装标识；取不到时为空串，调用方据此省略相关请求头。
func (d *deviceIdentity) get() string {
	d.once.Do(func() { d.id = d.resolve() })
	return d.id
}

func (d *deviceIdentity) resolve() string {
	// 显式配置优先；含控制字符或空格的值不能进请求头，一律忽略。
	if isSafeHeaderValue(d.explicit) {
		return d.explicit
	}
	if d.readMaster != nil {
		if id, err := d.readMaster(); err == nil {
			if id = strings.ToLower(strings.TrimSpace(id)); isSafeHeaderValue(id) {
				return id
			}
		}
	}
	if id := readDeviceIDFile(d.file); isSafeHeaderValue(id) {
		return id
	}
	id := newUUID()
	persistDeviceID(d.file, id)
	return id
}

// isSafeHeaderValue 判断值能否作为请求头：非空的可打印 ASCII，不含空白与控制字符。
func isSafeHeaderValue(value string) bool {
	if value == "" || len(value) > 256 {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x21 || value[i] > 0x7e {
			return false
		}
	}
	return true
}

func readDeviceIDFile(path string) string {
	if path == "" {
		return ""
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// persistDeviceID 把生成的安装标识落盘；写不进去时只是重启后会换一个标识，不影响运行。
func persistDeviceID(path, id string) {
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(id+"\n"), 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

// newUUID 生成随机 UUID（v4），格式与官方客户端的 randomUUID 一致。
// crypto/rand 读取失败时运行时会直接终止进程，这里无需再处理错误。
func newUUID() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	buf[6] = (buf[6] & 0x0f) | 0x40
	buf[8] = (buf[8] & 0x3f) | 0x80
	return formatUUID(buf[:])
}

// errNoMachineID 表示当前平台没有可读的机器标识。
var errNoMachineID = errors.New("buddy: machine id unavailable")
