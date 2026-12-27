package features

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/many-mouth/many-mouth/internal/core/store"
)

// 模型别名配置的持久化键与限制，与 Python 版保持一致。
const (
	// SettingKey 是模型别名配置键；所有后端共用一份全局配置。
	SettingKey = "feature:model_aliases"
	MaxEntries = 200
	MaxAlias   = 64
	MaxTarget  = 128
	MaxNote    = 200
)

// legacyProviderKeys 是旧版按后端拆分的别名键，启动时合并进全局配置。
var legacyProviderKeys = []string{SettingKey + ":xhx", SettingKey + ":buddy"}

// Alias 是一条模型别名映射。
type Alias struct {
	Alias  string `json:"alias"`
	Target string `json:"target"`
	Note   string `json:"note"`
}

// AliasError 表示别名配置不合法。
type AliasError struct {
	Message string
}

func (e *AliasError) Error() string { return e.Message }

func aliasErr(format string, args ...any) error {
	return &AliasError{Message: fmt.Sprintf(format, args...)}
}

// Normalize 校验并规整别名列表，保持输入顺序。
func Normalize(items []Alias) ([]Alias, error) {
	if len(items) > MaxEntries {
		return nil, aliasErr("别名最多 %d 条", MaxEntries)
	}
	result := make([]Alias, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, raw := range items {
		alias := strings.TrimSpace(raw.Alias)
		target := strings.TrimSpace(raw.Target)
		note := strings.TrimSpace(raw.Note)
		if alias == "" {
			return nil, aliasErr("别名不能为空")
		}
		if !validAlias(alias) {
			return nil, aliasErr("别名 %q 含有空白或斜杠，最长 %d 字符", alias, MaxAlias)
		}
		if target == "" {
			return nil, aliasErr("别名 %q 没有目标模型", alias)
		}
		if utf8.RuneCountInString(target) > MaxTarget {
			return nil, aliasErr("别名 %q 的目标模型过长", alias)
		}
		if utf8.RuneCountInString(note) > MaxNote {
			return nil, aliasErr("别名 %q 的备注过长", alias)
		}
		key := strings.ToLower(alias)
		if seen[key] {
			return nil, aliasErr("别名 %q 重复", alias)
		}
		seen[key] = true
		result = append(result, Alias{Alias: alias, Target: target, Note: note})
	}
	return result, nil
}

// 别名会拼进模型名，不能带空白和斜杠：斜杠与通道前缀冲突。
func validAlias(alias string) bool {
	count := 0
	for _, r := range alias {
		count++
		if count > MaxAlias || r == '/' || unicode.IsSpace(r) {
			return false
		}
	}
	return count >= 1
}

// Manager 维护全局别名缓存，并负责与 settings 表同步。
type Manager struct {
	mu      sync.Mutex
	db      *store.DB
	entries []Alias
	lastRaw *string
}

// NewManager 创建独立的别名管理器。
func NewManager() *Manager {
	return &Manager{entries: []Alias{}}
}

var defaultManager = NewManager()

func parseAliases(raw string) []Alias {
	items := []Alias{}
	if raw == "" {
		return items
	}
	var parsed []Alias
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return items
	}
	normalized, err := Normalize(parsed)
	if err != nil {
		return items
	}
	return normalized
}

// Load 启动时载入全局别名；旧版按后端保存的别名会合并进来，避免已有配置丢失。
// 存量数据不合法时按空配置处理。
func (m *Manager) Load(ctx context.Context, db *store.DB) {
	raw := ""
	if db != nil {
		if value, ok, err := db.GetSetting(ctx, SettingKey); err == nil && ok {
			raw = value
		}
	}
	items := parseAliases(raw)
	merged := m.mergeLegacy(ctx, db, items)
	if len(merged) != len(items) && db != nil {
		if encoded, err := marshalNoEscape(merged); err == nil {
			_ = db.SetSetting(ctx, SettingKey, encoded)
			raw = encoded
		}
	}
	items = merged
	rawCopy := raw
	m.mu.Lock()
	m.db = db
	m.entries = items
	m.lastRaw = &rawCopy
	m.mu.Unlock()
}

// mergeLegacy 把旧版按后端拆分的别名合并进现有列表，同名别名保留已有条目。
func (m *Manager) mergeLegacy(ctx context.Context, db *store.DB, existing []Alias) []Alias {
	merged := append([]Alias{}, existing...)
	if db == nil {
		return merged
	}
	seen := map[string]bool{}
	for _, item := range merged {
		seen[strings.ToLower(item.Alias)] = true
	}
	for _, key := range legacyProviderKeys {
		value, ok, err := db.GetSetting(ctx, key)
		if err != nil || !ok || value == "" {
			continue
		}
		for _, item := range parseAliases(value) {
			name := strings.ToLower(item.Alias)
			if seen[name] {
				continue
			}
			seen[name] = true
			merged = append(merged, item)
			if len(merged) >= MaxEntries {
				return merged
			}
		}
	}
	return merged
}

// Refresh 多 worker 同步：设置表内容变化时重新载入。
func (m *Manager) Refresh(ctx context.Context) {
	m.mu.Lock()
	db := m.db
	last := ""
	if m.lastRaw != nil {
		last = *m.lastRaw
	}
	m.mu.Unlock()
	if db == nil {
		return
	}
	raw, ok, err := db.GetSetting(ctx, SettingKey)
	if err != nil {
		return
	}
	if !ok {
		raw = ""
	}
	if raw != last {
		m.Load(ctx, db)
	}
}

// List 返回全局别名列表的副本。
func (m *Manager) List() []Alias {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Alias, len(m.entries))
	copy(out, m.entries)
	return out
}

// Save 校验并保存全局别名，同时刷新缓存。
func (m *Manager) Save(ctx context.Context, db *store.DB, items []Alias) ([]Alias, error) {
	normalized, err := Normalize(items)
	if err != nil {
		return nil, err
	}
	raw, err := marshalNoEscape(normalized)
	if err != nil {
		return nil, err
	}
	if db == nil {
		return nil, fmt.Errorf("store: nil db")
	}
	if err := db.SetSetting(ctx, SettingKey, raw); err != nil {
		return nil, err
	}
	rawCopy := raw
	m.mu.Lock()
	m.db = db
	m.lastRaw = &rawCopy
	m.entries = append([]Alias(nil), normalized...)
	m.mu.Unlock()
	out := make([]Alias, len(normalized))
	copy(out, normalized)
	return out, nil
}

// Resolve 按全局别名查找目标模型；没有匹配时返回空串。
func (m *Manager) Resolve(model string) string {
	key := strings.ToLower(strings.TrimSpace(model))
	if key == "" {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, item := range m.entries {
		if strings.ToLower(item.Alias) == key {
			return item.Target
		}
	}
	return ""
}

// 包级函数对应 Python 模块级接口。

func Load(ctx context.Context, db *store.DB) { defaultManager.Load(ctx, db) }

func Refresh(ctx context.Context) { defaultManager.Refresh(ctx) }

func ListEntries() []Alias { return defaultManager.List() }

func Save(ctx context.Context, db *store.DB, items []Alias) ([]Alias, error) {
	return defaultManager.Save(ctx, db, items)
}

func Resolve(model string) string { return defaultManager.Resolve(model) }

// marshalNoEscape 等价于 Python json.dumps(ensure_ascii=False)。
func marshalNoEscape(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}
