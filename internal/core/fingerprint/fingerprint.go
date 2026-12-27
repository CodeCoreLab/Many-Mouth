package fingerprint

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/many-mouth/many-mouth/internal/core/store"
)

// 自定义规则配置的持久化键与限制。
const (
	SettingKey = "feature:fingerprint_rules"
	MaxEntries = 200
	MaxSource  = 80
	MaxTarget  = 200
	Neutral    = "the coding assistant"
)

// Rule 是一条自定义指纹规则。
type Rule struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	Disabled bool   `json:"disabled"`
}

// RulePair 是内置规则条目。
type RulePair struct {
	Source string `json:"source"`
	Target string `json:"target"`
}

// EffectiveRule 是合并后的生效规则，Origin 为 builtin 或 custom。
type EffectiveRule struct {
	Source string `json:"source"`
	Target string `json:"target"`
	Origin string `json:"origin"`
}

// RulesView 是规则页需要的三组数据。
type RulesView struct {
	Builtin   []RulePair      `json:"builtin"`
	Custom    []Rule          `json:"custom"`
	Effective []EffectiveRule `json:"effective"`
}

// RuleError 表示规则配置不合法。
type RuleError struct {
	Message string
}

func (e *RuleError) Error() string { return e.Message }

func ruleErr(format string, args ...any) error {
	return &RuleError{Message: fmt.Sprintf(format, args...)}
}

// 顺序即应用顺序：更具体的名称排在前面。
var builtinRules = []RulePair{
	{"Claude Code", Neutral},
	{"OpenAI Codex", Neutral},
	{"Codex CLI", Neutral},
	{"Codex", Neutral},
	{"Roo Code", Neutral},
	{"Roo Cline", Neutral},
	{"Kilo Code", Neutral},
	{"Cline", Neutral},
	{"Gemini CLI", Neutral},
	{"OpenCode", Neutral},
	{"opencode", Neutral},
	{"DeepSeek Harness", Neutral},
	{"Aider", Neutral},
	{"Kiro", Neutral},
	{"Qoder", Neutral},
	{"Goose", Neutral},
}

var systemRoles = map[string]bool{"system": true, "developer": true}

// BuiltinRules 返回内置规则副本。
func BuiltinRules() []RulePair {
	out := make([]RulePair, len(builtinRules))
	copy(out, builtinRules)
	return out
}

// Normalize 校验并规整自定义规则列表。
func Normalize(items []Rule) ([]Rule, error) {
	if len(items) > MaxEntries {
		return nil, ruleErr("规则最多 %d 条", MaxEntries)
	}
	result := make([]Rule, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, raw := range items {
		source := strings.TrimSpace(raw.Source)
		target := strings.TrimSpace(raw.Target)
		if source == "" {
			return nil, ruleErr("原文不能为空")
		}
		if utf8.RuneCountInString(source) > MaxSource {
			return nil, ruleErr("原文 %q 过长，最长 %d 字符", source, MaxSource)
		}
		if utf8.RuneCountInString(target) > MaxTarget {
			return nil, ruleErr("原文 %q 的改写过长，最长 %d 字符", source, MaxTarget)
		}
		if seen[source] {
			return nil, ruleErr("原文 %q 重复", source)
		}
		seen[source] = true
		result = append(result, Rule{Source: source, Target: target, Disabled: raw.Disabled})
	}
	return result, nil
}

// Manager 维护自定义规则缓存。
type Manager struct {
	mu      sync.Mutex
	db      *store.DB
	custom  []Rule
	lastRaw *string
}

// NewManager 创建独立的规则管理器。
func NewManager() *Manager {
	return &Manager{custom: []Rule{}}
}

var defaultManager = NewManager()

// Load 启动时载入自定义规则；存量数据不合法时按空配置处理。
func (m *Manager) Load(ctx context.Context, db *store.DB) {
	raw := ""
	if db != nil {
		if value, ok, err := db.GetSetting(ctx, SettingKey); err == nil && ok {
			raw = value
		}
	}
	items := []Rule{}
	if raw != "" {
		var parsed []Rule
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
			if normalized, nerr := Normalize(parsed); nerr == nil {
				items = normalized
			}
		}
	}
	rawCopy := raw
	m.mu.Lock()
	m.db = db
	m.lastRaw = &rawCopy
	m.custom = items
	m.mu.Unlock()
}

// Refresh 多 worker 同步：设置表内容变化时重新载入。
func (m *Manager) Refresh(ctx context.Context) {
	m.mu.Lock()
	db := m.db
	last := m.lastRaw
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
	if last == nil || raw != *last {
		m.Load(ctx, db)
	}
}

func (m *Manager) customCopy() []Rule {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Rule, len(m.custom))
	copy(out, m.custom)
	return out
}

// EffectiveRules 合并生效规则：custom 为 nil 时使用缓存，非 nil 时使用给定列表。
func (m *Manager) EffectiveRules(custom []Rule) []EffectiveRule {
	if custom == nil {
		custom = m.customCopy()
	}
	bySource := make(map[string]Rule, len(custom))
	for _, item := range custom {
		bySource[item.Source] = item
	}
	builtinSources := make(map[string]bool, len(builtinRules))
	for _, item := range builtinRules {
		builtinSources[item.Source] = true
	}
	merged := make([]EffectiveRule, 0, len(builtinRules)+len(custom))
	for _, builtin := range builtinRules {
		item, ok := bySource[builtin.Source]
		if ok && item.Disabled {
			continue
		}
		if !ok {
			merged = append(merged, EffectiveRule{Source: builtin.Source, Target: builtin.Target, Origin: "builtin"})
		} else {
			merged = append(merged, EffectiveRule{Source: builtin.Source, Target: item.Target, Origin: "custom"})
		}
	}
	for _, item := range custom {
		if item.Disabled || builtinSources[item.Source] {
			continue
		}
		merged = append(merged, EffectiveRule{Source: item.Source, Target: item.Target, Origin: "custom"})
	}
	return merged
}

// ListRules 返回内置、自定义与合并后的生效规则。
func (m *Manager) ListRules() RulesView {
	custom := m.customCopy()
	return RulesView{
		Builtin:   BuiltinRules(),
		Custom:    custom,
		Effective: m.EffectiveRules(custom),
	}
}

// Save 校验并保存自定义规则，返回最新的三组视图。
func (m *Manager) Save(ctx context.Context, db *store.DB, items []Rule) (RulesView, error) {
	normalized, err := Normalize(items)
	if err != nil {
		return RulesView{}, err
	}
	raw, err := marshalNoEscape(normalized)
	if err != nil {
		return RulesView{}, err
	}
	if db == nil {
		return RulesView{}, fmt.Errorf("store: nil db")
	}
	if err := db.SetSetting(ctx, SettingKey, raw); err != nil {
		return RulesView{}, err
	}
	rawCopy := raw
	m.mu.Lock()
	m.db = db
	m.lastRaw = &rawCopy
	m.custom = append([]Rule(nil), normalized...)
	m.mu.Unlock()
	return m.ListRules(), nil
}

// Rewrite 按顺序逐字替换；rules 为 nil 时使用当前生效规则。
func Rewrite(text string, rules []EffectiveRule) string {
	pairs := rules
	if pairs == nil {
		pairs = defaultManager.EffectiveRules(nil)
	}
	for _, rule := range pairs {
		if rule.Source != "" && strings.Contains(text, rule.Source) {
			text = strings.ReplaceAll(text, rule.Source, rule.Target)
		}
	}
	return text
}

func rewriteSchema(node any, rules []EffectiveRule) {
	switch n := node.(type) {
	case map[string]any:
		if desc, ok := n["description"].(string); ok {
			n["description"] = Rewrite(desc, rules)
		}
		for _, value := range n {
			rewriteSchema(value, rules)
		}
	case []any:
		for _, value := range n {
			rewriteSchema(value, rules)
		}
	case []map[string]any:
		for _, value := range n {
			rewriteSchema(value, rules)
		}
	}
}

// CleanRequest 就地改写系统提示和工具描述，返回改写的字段数。
// messages 与 tools 支持 []map[string]any 或 []any（元素为 map[string]any）。
func CleanRequest(messages any, tools any, rules []EffectiveRule) int {
	pairs := rules
	if pairs == nil {
		pairs = defaultManager.EffectiveRules(nil)
	}
	if len(pairs) == 0 {
		return 0
	}
	changed := 0
	for _, message := range asMapSlice(messages) {
		role := strings.ToLower(toString(message["role"]))
		if !systemRoles[role] {
			continue
		}
		switch content := message["content"].(type) {
		case string:
			text := Rewrite(content, pairs)
			if text != content {
				message["content"] = text
				changed++
			}
		case []any:
			for _, part := range content {
				item, ok := part.(map[string]any)
				if !ok {
					continue
				}
				original, ok := item["text"].(string)
				if !ok {
					continue
				}
				text := Rewrite(original, pairs)
				if text != original {
					item["text"] = text
					changed++
				}
			}
		case []map[string]any:
			for _, item := range content {
				original, ok := item["text"].(string)
				if !ok {
					continue
				}
				text := Rewrite(original, pairs)
				if text != original {
					item["text"] = text
					changed++
				}
			}
		}
	}
	for _, tool := range asMapSlice(tools) {
		function := tool
		if fn, ok := tool["function"].(map[string]any); ok {
			function = fn
		}
		if original, ok := function["description"].(string); ok {
			text := Rewrite(original, pairs)
			if text != original {
				function["description"] = text
				changed++
			}
		}
		rewriteSchema(function["parameters"], pairs)
	}
	return changed
}

func asMapSlice(value any) []map[string]any {
	switch v := value.(type) {
	case nil:
		return nil
	case []map[string]any:
		return v
	case []any:
		out := make([]map[string]any, 0, len(v))
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	default:
		return nil
	}
}

func toString(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case nil:
		return ""
	default:
		return fmt.Sprint(v)
	}
}

// 包级函数对应 Python 模块级接口。

func Load(ctx context.Context, db *store.DB) { defaultManager.Load(ctx, db) }

func Refresh(ctx context.Context) { defaultManager.Refresh(ctx) }

func ListRules() RulesView { return defaultManager.ListRules() }

func Save(ctx context.Context, db *store.DB, items []Rule) (RulesView, error) {
	return defaultManager.Save(ctx, db, items)
}

func EffectiveRules(custom []Rule) []EffectiveRule {
	return defaultManager.EffectiveRules(custom)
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
