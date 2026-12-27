// Package egress 管理网关的出站网络代理（IP 出口）：出口配置、账号池/后端绑定与按账号路由。
package egress

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

// 配置持久化键与取值范围；出口配置全局共用一份。
const (
	SettingKey  = "feature:network_egress"
	MaxProfiles = 100
	MaxName     = 40
	MaxHost     = 255

	TypeHTTP   = "http"
	TypeSOCKS5 = "socks5"

	// 伪账号池：与账号页的分组口径一致，全部账号 / 未分组也可单独绑定出口。
	PoolAll  = "all"
	PoolNone = "none"

	// PoolFailureThreshold：绑定出口的账号池连续这么多次出口报错后自动停用。
	PoolFailureThreshold = 10
)

// Profile 是一个网络出口（HTTP/HTTPS 代理或 SOCKS5 代理）。
// Password 仅在内存中使用明文，落库前用 master.key 加密，读取接口不返回明文。
type Profile struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Username    string `json:"username"`
	Password    string `json:"-"`
	HasPassword bool   `json:"has_password"`
	Enabled     bool   `json:"enabled"`
}

// Binding 把出口绑定到账号池（PoolID 非空）或整个后端（PoolID 为空，作为该后端默认出口）。
type Binding struct {
	Provider string `json:"provider"`
	PoolID   string `json:"pool_id"`
	EgressID string `json:"egress_id"`
}

// storedProfile 是落库结构，Password 为密文。
type storedProfile struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password,omitempty"`
	Enabled  bool   `json:"enabled"`
}

type storedConfig struct {
	Profiles []storedProfile `json:"profiles"`
	Bindings []Binding       `json:"bindings"`
}

// ErrUnavailable 表示绑定的网络出口不可用：出口被停用、不存在或经出口访问失败。
// 命中该错误时调用方必须直接报错，不得回退到直连、其他出口或继续换号。
var ErrUnavailable = errors.New("network egress unavailable")

// UnavailableError 携带具体出口名称与底层原因，支持 errors.Is(err, ErrUnavailable)。
type UnavailableError struct {
	Profile string
	Reason  string
	Err     error
}

func (e *UnavailableError) Error() string {
	name := e.Profile
	if name == "" {
		name = "unknown"
	}
	msg := fmt.Sprintf("network egress %q is unavailable", name)
	if e.Reason != "" {
		msg += ": " + e.Reason
	} else if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *UnavailableError) Unwrap() error { return e.Err }

func (e *UnavailableError) Is(target error) bool {
	if target == ErrUnavailable {
		return true
	}
	return e.Err != nil && errors.Is(e.Err, target)
}

// IsUnavailable 判断错误是否来自不可用的网络出口。
func IsUnavailable(err error) bool { return errors.Is(err, ErrUnavailable) }

// ValidationError 表示出口配置不合法。
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

func invalid(format string, args ...any) error {
	return &ValidationError{Message: fmt.Sprintf(format, args...)}
}

// Manager 维护出口配置的内存缓存并与 settings 表同步。
type Manager struct {
	mu          sync.RWMutex
	db          *store.DB
	box         *security.SecretBox
	profiles    []Profile
	bindings    []Binding
	poolBind    map[string]string
	backendBind map[string]string

	failMu       sync.Mutex
	poolFailures map[string]int
}

// NewManager 创建独立的出口管理器。
func NewManager() *Manager {
	return &Manager{
		bindings: []Binding{}, poolBind: map[string]string{}, backendBind: map[string]string{},
		poolFailures: map[string]int{},
	}
}

var defaultManager = NewManager()

// Default 返回进程内共享的出口管理器。
func Default() *Manager { return defaultManager }

// Load 启动时载入全局出口配置，供网关与各后端共享。
func Load(ctx context.Context, db *store.DB, box *security.SecretBox) {
	defaultManager.Load(ctx, db, box)
}

// Load 从 settings 表载入出口配置；存量数据不合法时按空配置处理。
func (m *Manager) Load(ctx context.Context, db *store.DB, box *security.SecretBox) {
	m.mu.Lock()
	m.db = db
	m.box = box
	m.profiles = []Profile{}
	m.bindings = []Binding{}
	m.poolBind = map[string]string{}
	m.backendBind = map[string]string{}
	m.mu.Unlock()
	m.failMu.Lock()
	m.poolFailures = map[string]int{}
	m.failMu.Unlock()
	if db == nil {
		return
	}
	raw, ok, err := db.GetSetting(ctx, SettingKey)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return
	}
	var stored storedConfig
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return
	}
	profiles := make([]Profile, 0, len(stored.Profiles))
	byID := map[string]bool{}
	for _, sp := range stored.Profiles {
		p := Profile{ID: sp.ID, Name: sp.Name, Type: sp.Type, Host: sp.Host, Port: sp.Port, Username: sp.Username, Enabled: sp.Enabled}
		if sp.Password != "" {
			plain, derr := decrypt(box, sp.Password)
			if derr != nil {
				plain = ""
			}
			p.Password = plain
		}
		p.HasPassword = p.Password != ""
		if normalized, verr := NormalizeProfile(p); verr == nil && !byID[normalized.ID] {
			byID[normalized.ID] = true
			profiles = append(profiles, normalized)
		}
	}
	bindings := make([]Binding, 0, len(stored.Bindings))
	for _, b := range stored.Bindings {
		b.Provider = strings.ToLower(strings.TrimSpace(b.Provider))
		b.PoolID = strings.TrimSpace(b.PoolID)
		b.EgressID = strings.TrimSpace(b.EgressID)
		if b.Provider == "" || !byID[b.EgressID] {
			continue
		}
		bindings = append(bindings, b)
	}
	bindings, _ = normalizeBindings(bindings, byID)
	m.mu.Lock()
	m.profiles = profiles
	m.applyBindingsLocked(bindings)
	m.mu.Unlock()
}

// NormalizeProfile 校验并规整单个出口配置；ID/Name/Type/Host 统一去空白，Type 使用小写。
func NormalizeProfile(p Profile) (Profile, error) {
	p.ID = strings.TrimSpace(p.ID)
	p.Name = strings.TrimSpace(p.Name)
	p.Type = strings.ToLower(strings.TrimSpace(p.Type))
	p.Host = strings.TrimSpace(p.Host)
	p.Username = strings.TrimSpace(p.Username)
	if p.Name == "" {
		return p, invalid("出口名称不能为空")
	}
	if len([]rune(p.Name)) > MaxName {
		return p, invalid("出口名称不能超过 %d 个字符", MaxName)
	}
	if p.Type != TypeHTTP && p.Type != TypeSOCKS5 {
		return p, invalid("出口类型只支持 http 或 socks5")
	}
	p.Host = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(p.Host, "http://"), "https://"), "/")
	if p.Host == "" || strings.ContainsAny(p.Host, " /\\@") {
		return p, invalid("出口地址必须是主机名或 IP（不含协议与端口）")
	}
	if len(p.Host) > MaxHost {
		return p, invalid("出口地址过长")
	}
	if p.Port <= 0 || p.Port > 65535 {
		return p, invalid("出口端口必须在 1-65535 之间")
	}
	if p.Username == "" && p.Password != "" {
		return p, invalid("设置密码时必须填写用户名")
	}
	p.HasPassword = p.Password != ""
	return p, nil
}

func newProfileID() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "eg_" + hex.EncodeToString(buf), nil
}

func bindingKey(provider, poolID string) string {
	return provider + "\x00" + poolID
}

func normalizeBindings(items []Binding, profileIDs map[string]bool) ([]Binding, error) {
	out := make([]Binding, 0, len(items))
	seen := map[string]bool{}
	for _, b := range items {
		b.Provider = strings.ToLower(strings.TrimSpace(b.Provider))
		b.PoolID = strings.TrimSpace(b.PoolID)
		b.EgressID = strings.TrimSpace(b.EgressID)
		if b.Provider == "" {
			return nil, invalid("绑定目标缺少后端")
		}
		if b.EgressID == "" {
			continue
		}
		if !profileIDs[b.EgressID] {
			return nil, invalid("绑定的网络出口不存在")
		}
		key := bindingKey(b.Provider, b.PoolID)
		if seen[key] {
			return nil, invalid("同一个绑定目标只能绑定一个网络出口")
		}
		seen[key] = true
		out = append(out, b)
	}
	return out, nil
}

// Profiles 返回当前出口列表副本。
func (m *Manager) Profiles() []Profile {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Profile, len(m.profiles))
	copy(out, m.profiles)
	return out
}

// Bindings 返回当前绑定列表副本。
func (m *Manager) Bindings() []Binding {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Binding, len(m.bindings))
	copy(out, m.bindings)
	return out
}

// Profile 按 ID 查找出口。
func (m *Manager) Profile(id string) (Profile, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, p := range m.profiles {
		if p.ID == id {
			return p, true
		}
	}
	return Profile{}, false
}

// Resolve 解析指定后端与账号池应使用的出口：
// 池绑定（具体池；未分组账号查 none）> 全部账号（all）> 后端默认。
// 没有命中任何绑定时返回 found=false（保持原有直连或环境变量代理行为）；
// 命中绑定但出口不存在或已停用时返回 found=true 与错误，由调用方直接报错而不回退到直连。
func (m *Manager) Resolve(providerID, poolID string) (Profile, bool, error) {
	providerID = strings.ToLower(strings.TrimSpace(providerID))
	poolID = strings.TrimSpace(poolID)
	m.mu.RLock()
	id := ""
	if poolID != "" {
		id = m.poolBind[bindingKey(providerID, poolID)]
	} else {
		id = m.poolBind[bindingKey(providerID, PoolNone)]
	}
	if id == "" {
		id = m.poolBind[bindingKey(providerID, PoolAll)]
	}
	if id == "" {
		id = m.backendBind[providerID]
	}
	if id == "" {
		m.mu.RUnlock()
		return Profile{}, false, nil
	}
	for _, p := range m.profiles {
		if p.ID == id {
			m.mu.RUnlock()
			if !p.Enabled {
				return Profile{}, true, &UnavailableError{Profile: p.Name, Reason: "disabled"}
			}
			return p, true, nil
		}
	}
	m.mu.RUnlock()
	return Profile{}, true, &UnavailableError{Profile: id, Reason: "profile not found"}
}

// DisabledPools 返回所有已停用的账号池 ID 集合；数据面选号时据此过滤。
func DisabledPools(ctx context.Context, db *store.DB) map[string]bool {
	out := map[string]bool{}
	if db == nil || db.Read() == nil {
		return out
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rows, err := db.Read().QueryContext(ctx, "SELECT id FROM account_pools WHERE disabled = 1")
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil && id != "" {
			out[id] = true
		}
	}
	return out
}

func failureKey(providerID, poolID string) string {
	return providerID + "\x00" + poolID
}

func realPool(poolID string) bool {
	return poolID != "" && poolID != PoolAll && poolID != PoolNone
}

// recordPoolSuccess 清空该账号池的连续出口失败计数。
func (m *Manager) recordPoolSuccess(providerID, poolID string) {
	if m == nil || !realPool(poolID) {
		return
	}
	m.failMu.Lock()
	delete(m.poolFailures, failureKey(providerID, poolID))
	m.failMu.Unlock()
}

// recordPoolFailure 累加该账号池的连续出口失败计数；达到阈值后自动停用该账号池。
func (m *Manager) recordPoolFailure(providerID, poolID, egressName string) {
	if m == nil || !realPool(poolID) {
		return
	}
	key := failureKey(providerID, poolID)
	m.failMu.Lock()
	m.poolFailures[key]++
	count := m.poolFailures[key]
	if count >= PoolFailureThreshold {
		delete(m.poolFailures, key)
	}
	m.failMu.Unlock()
	if count >= PoolFailureThreshold {
		m.disablePool(providerID, poolID, egressName)
	}
}

func (m *Manager) disablePool(providerID, poolID, egressName string) {
	m.mu.RLock()
	db := m.db
	m.mu.RUnlock()
	if db == nil || db.Write() == nil {
		return
	}
	res, err := db.Write().ExecContext(context.Background(),
		"UPDATE account_pools SET disabled = 1, updated_at = ? WHERE id = ? AND COALESCE(NULLIF(provider, ''), 'trae') = ?",
		time.Now().Unix(), poolID, providerID)
	if err != nil {
		log.Printf("[egress] auto-disable pool %s (%s) failed: %v", poolID, providerID, err)
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("[egress] pool %s (%s) auto-disabled after %d consecutive failures on egress %q", poolID, providerID, PoolFailureThreshold, egressName)
	}
}

// ResetPoolFailures 清空某账号池的连续出口失败计数；管理员重新启用账号池时调用。
func ResetPoolFailures(providerID, poolID string) {
	defaultManager.resetPoolFailures(providerID, poolID)
}

func (m *Manager) resetPoolFailures(providerID, poolID string) {
	if m == nil || poolID == "" {
		return
	}
	key := failureKey(strings.ToLower(strings.TrimSpace(providerID)), poolID)
	m.failMu.Lock()
	delete(m.poolFailures, key)
	m.failMu.Unlock()
}

// UpsertProfile 新增或更新一个出口，返回持久化后的配置。password 为明文；更新时传空表示保持原密码不变。
func (m *Manager) UpsertProfile(ctx context.Context, p Profile) (Profile, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p.ID == "" {
		if len(m.profiles) >= MaxProfiles {
			return Profile{}, invalid("网络出口最多 %d 个", MaxProfiles)
		}
		id, err := newProfileID()
		if err != nil {
			return Profile{}, err
		}
		p.ID = id
	}
	for _, existing := range m.profiles {
		if existing.ID != p.ID && strings.EqualFold(existing.Name, strings.TrimSpace(p.Name)) {
			return Profile{}, invalid("出口名称 %q 已存在", strings.TrimSpace(p.Name))
		}
	}
	normalized, err := NormalizeProfile(p)
	if err != nil {
		return Profile{}, err
	}
	next := make([]Profile, 0, len(m.profiles)+1)
	replaced := false
	for _, existing := range m.profiles {
		if existing.ID == normalized.ID {
			next = append(next, normalized)
			replaced = true
			continue
		}
		next = append(next, existing)
	}
	if !replaced {
		next = append(next, normalized)
	}
	if err := m.persistLocked(ctx, next, m.bindings); err != nil {
		return Profile{}, err
	}
	m.profiles = next
	return normalized, nil
}

// DeleteProfile 删除出口，同时移除引用它的绑定。
func (m *Manager) DeleteProfile(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := make([]Profile, 0, len(m.profiles))
	found := false
	for _, p := range m.profiles {
		if p.ID == id {
			found = true
			continue
		}
		next = append(next, p)
	}
	if !found {
		return invalid("网络出口不存在")
	}
	bindings := make([]Binding, 0, len(m.bindings))
	for _, b := range m.bindings {
		if b.EgressID != id {
			bindings = append(bindings, b)
		}
	}
	if err := m.persistLocked(ctx, next, bindings); err != nil {
		return err
	}
	m.profiles = next
	m.applyBindingsLocked(bindings)
	return nil
}

// SetBindings 整体替换绑定关系；绑定的出口必须存在。
func (m *Manager) SetBindings(ctx context.Context, items []Binding) ([]Binding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make(map[string]bool, len(m.profiles))
	for _, p := range m.profiles {
		ids[p.ID] = true
	}
	normalized, err := normalizeBindings(items, ids)
	if err != nil {
		return nil, err
	}
	if err := m.persistLocked(ctx, m.profiles, normalized); err != nil {
		return nil, err
	}
	m.applyBindingsLocked(normalized)
	return normalized, nil
}

func (m *Manager) applyBindingsLocked(bindings []Binding) {
	m.bindings = bindings
	m.poolBind = map[string]string{}
	m.backendBind = map[string]string{}
	for _, b := range bindings {
		if b.PoolID == "" {
			m.backendBind[b.Provider] = b.EgressID
			continue
		}
		m.poolBind[bindingKey(b.Provider, b.PoolID)] = b.EgressID
	}
}

// persistLocked 把配置加密后写入 settings 表；失败时内存不变。
func (m *Manager) persistLocked(ctx context.Context, profiles []Profile, bindings []Binding) error {
	if m.db == nil {
		return nil
	}
	stored := storedConfig{Profiles: make([]storedProfile, 0, len(profiles)), Bindings: append([]Binding{}, bindings...)}
	for _, p := range profiles {
		sp := storedProfile{ID: p.ID, Name: p.Name, Type: p.Type, Host: p.Host, Port: p.Port, Username: p.Username, Enabled: p.Enabled}
		if p.Password != "" {
			enc, err := encrypt(m.box, p.Password)
			if err != nil {
				return err
			}
			sp.Password = enc
		}
		stored.Profiles = append(stored.Profiles, sp)
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	return m.db.SetSetting(ctx, SettingKey, string(raw))
}

func encrypt(box *security.SecretBox, plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if box == nil {
		return plaintext, nil
	}
	return box.Encrypt(plaintext)
}

func decrypt(box *security.SecretBox, blob string) (string, error) {
	if blob == "" {
		return "", nil
	}
	if box == nil || !strings.HasPrefix(blob, "v1.") {
		return blob, nil
	}
	return box.Decrypt(blob)
}

// CachedPoolResolver 给账号→账号池查询加短 TTL 缓存，避免数据面每个上游请求都查数据库。
func CachedPoolResolver(fn func(accountID string) string) func(accountID string) string {
	if fn == nil {
		return nil
	}
	type entry struct {
		pool string
		at   int64
	}
	var mu sync.Mutex
	cache := map[string]entry{}
	return func(accountID string) string {
		if accountID == "" {
			return ""
		}
		now := time.Now().Unix()
		mu.Lock()
		if e, ok := cache[accountID]; ok && now-e.at < 10 {
			mu.Unlock()
			return e.pool
		}
		mu.Unlock()
		pool := fn(accountID)
		mu.Lock()
		cache[accountID] = entry{pool: pool, at: now}
		mu.Unlock()
		return pool
	}
}

// Addr 返回 host:port 形式的上游代理地址。
func (p Profile) Addr() string {
	return net.JoinHostPort(p.Host, strconv.Itoa(p.Port))
}
