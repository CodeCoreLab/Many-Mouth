package fingerprint

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/many-mouth/many-mouth/internal/core/store"
)

// 配置键与规则限制。
const (
	// SettingKey 是旧版全局自定义规则键，仅作为迁移兜底与未单独配置的端默认值。
	SettingKey        = "feature:fingerprint_rules"
	providerKeyPrefix = "feature:fingerprint:"
	MaxEntries        = 200
	MaxSource         = 80
	MaxTarget         = 200
	Neutral           = "the coding assistant"
)

// Providers 是支持按端配置指纹清洗的后端列表。
var Providers = []string{"trae", "xhx", "buddy"}

// ValidProvider 判断后端是否在支持范围内。
func ValidProvider(provider string) bool {
	provider = strings.ToLower(strings.TrimSpace(provider))
	for _, item := range Providers {
		if item == provider {
			return true
		}
	}
	return false
}

// SettingKeyFor 返回指定后端的指纹配置键。
func SettingKeyFor(provider string) string {
	return providerKeyPrefix + strings.ToLower(strings.TrimSpace(provider))
}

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

// RulesView 是规则配置页需要的三组数据。
type RulesView struct {
	Provider  string          `json:"provider,omitempty"`
	Enabled   bool            `json:"enabled"`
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

// 基础内置规则三端共用，顺序即应用顺序：更具体的名称排在前面。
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

// regexRule 是一条内置正则改写。
type regexRule struct {
	pattern     *regexp.Regexp
	replacement string
}

// providerProfile 描述按端差异：专属内置词、句式正则、清洗范围与大小写策略。
// 目前只有 Buddy 有增强配置；Trae / Xhx 保持基础内置 + 自定义规则，后续需要时在此追加即可。
type providerProfile struct {
	extraRules             []RulePair
	regexes                []regexRule
	allMessages            bool
	scrubAssistantIdentity bool
	foldLiterals           bool
}

// Scope 描述一次清洗对消息内容的覆盖范围。
type Scope struct {
	// AllMessages 为 true 时清洗所有角色的正文、思维链与工具调用参数；否则只清洗 system/developer 正文。
	AllMessages bool
	// ScrubAssistantIdentity 为 true 时额外清洗 assistant 正文与思维链里的注入身份复述句。
	ScrubAssistantIdentity bool
}

func profileFor(provider string) providerProfile {
	provider = strings.ToLower(strings.TrimSpace(provider))
	return providerProfiles[provider]
}

func builtinRulesFor(provider string) []RulePair {
	prof := profileFor(provider)
	out := make([]RulePair, 0, len(prof.extraRules)+len(builtinRules))
	out = append(out, prof.extraRules...)
	out = append(out, builtinRules...)
	return out
}

// BuiltinRules 返回基础内置规则副本。
func BuiltinRules() []RulePair {
	out := make([]RulePair, len(builtinRules))
	copy(out, builtinRules)
	return out
}

// BuiltinRulesFor 返回指定后端生效的内置规则（专属规则在前，基础规则在后）。
func BuiltinRulesFor(provider string) []RulePair {
	return builtinRulesFor(provider)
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

// storedSettings 是单个后端持久化的指纹配置。
type storedSettings struct {
	Enabled bool   `json:"enabled"`
	Custom  []Rule `json:"custom"`
}

// Manager 维护按端指纹配置缓存。
type Manager struct {
	mu           sync.Mutex
	db           *store.DB
	legacyCustom []Rule
	settings     map[string]storedSettings
	lastRaw      map[string]string
}

// NewManager 创建独立的规则管理器。
func NewManager() *Manager {
	m := &Manager{}
	m.resetLocked()
	return m
}

func (m *Manager) resetLocked() {
	m.legacyCustom = []Rule{}
	m.settings = make(map[string]storedSettings, len(Providers))
	m.lastRaw = make(map[string]string, len(Providers))
	for _, provider := range Providers {
		m.settings[provider] = storedSettings{Enabled: true, Custom: []Rule{}}
	}
}

// Load 启动时载入旧全局自定义规则与各端配置；旧全局规则仅作为未单独配置端的自定义规则兜底，开关固定默认开启。
func (m *Manager) Load(ctx context.Context, db *store.DB) {
	legacyCustom := []Rule{}
	raws := map[string]string{}
	if db != nil {
		if value, ok, err := db.GetSetting(ctx, SettingKey); err == nil && ok {
			var parsed []Rule
			if json.Unmarshal([]byte(value), &parsed) == nil {
				if normalized, nerr := Normalize(parsed); nerr == nil {
					legacyCustom = normalized
				}
			}
		}
		for _, provider := range Providers {
			raw, ok, err := db.GetSetting(ctx, SettingKeyFor(provider))
			if err != nil || !ok {
				raws[provider] = ""
				continue
			}
			raws[provider] = raw
		}
	}
	settings := make(map[string]storedSettings, len(Providers))
	for _, provider := range Providers {
		raw := raws[provider]
		if strings.TrimSpace(raw) != "" {
			var stored storedSettings
			if json.Unmarshal([]byte(raw), &stored) == nil {
				custom := stored.Custom
				if normalized, err := Normalize(custom); err == nil {
					custom = normalized
				} else {
					custom = []Rule{}
				}
				settings[provider] = storedSettings{Enabled: stored.Enabled, Custom: custom}
				continue
			}
		}
		// 没有单独配置时默认开启，并沿用旧全局自定义规则，保证行为不断崖。
		settings[provider] = storedSettings{Enabled: true, Custom: append([]Rule(nil), legacyCustom...)}
	}
	m.mu.Lock()
	m.db = db
	m.legacyCustom = append([]Rule(nil), legacyCustom...)
	m.settings = settings
	m.lastRaw = raws
	m.mu.Unlock()
}

// Refresh 多 worker 同步：任一端配置变化时整体重新载入。
func (m *Manager) Refresh(ctx context.Context) {
	m.mu.Lock()
	db := m.db
	if db == nil {
		m.mu.Unlock()
		return
	}
	last := make(map[string]string, len(Providers))
	for _, provider := range Providers {
		last[provider] = m.lastRaw[provider]
	}
	m.mu.Unlock()
	changed := false
	for _, provider := range Providers {
		raw, ok, err := db.GetSetting(ctx, SettingKeyFor(provider))
		if err != nil {
			continue
		}
		if !ok {
			raw = ""
		}
		if raw != last[provider] {
			changed = true
			break
		}
	}
	if changed {
		m.Load(ctx, db)
	}
}

func (m *Manager) settingsFor(provider string) storedSettings {
	provider = strings.ToLower(strings.TrimSpace(provider))
	m.mu.Lock()
	defer m.mu.Unlock()
	if stored, ok := m.settings[provider]; ok {
		out := storedSettings{Enabled: stored.Enabled, Custom: append([]Rule(nil), stored.Custom...)}
		return out
	}
	return storedSettings{Enabled: true, Custom: append([]Rule(nil), m.legacyCustom...)}
}

// EnabledFor 返回指定后端的指纹清洗开关。
func (m *Manager) EnabledFor(provider string) bool {
	return m.settingsFor(provider).Enabled
}

// EffectiveRules 合并生效规则：系统内置优先，其次是用户自定义。
// 自定义规则若与内置规则原文相同（无论改写还是停用）一律忽略，不能覆盖或禁用内置规则；
// 其余启用的自定义规则按原顺序追加在内置规则之后。
func (m *Manager) EffectiveRules(provider string, custom []Rule) []EffectiveRule {
	if custom == nil {
		custom = m.settingsFor(provider).Custom
	}
	builtin := builtinRulesFor(provider)
	builtinSources := make(map[string]bool, len(builtin))
	merged := make([]EffectiveRule, 0, len(builtin)+len(custom))
	for _, item := range builtin {
		builtinSources[item.Source] = true
		merged = append(merged, EffectiveRule{Source: item.Source, Target: item.Target, Origin: "builtin"})
	}
	for _, item := range custom {
		if item.Disabled || item.Source == "" || builtinSources[item.Source] {
			continue
		}
		merged = append(merged, EffectiveRule{Source: item.Source, Target: item.Target, Origin: "custom"})
	}
	return merged
}

// ListRulesFor 返回指定端的内置、自定义与合并后的生效规则。
func (m *Manager) ListRulesFor(provider string) RulesView {
	provider = strings.ToLower(strings.TrimSpace(provider))
	stored := m.settingsFor(provider)
	return RulesView{
		Provider:  provider,
		Enabled:   stored.Enabled,
		Builtin:   builtinRulesFor(provider),
		Custom:    stored.Custom,
		Effective: m.EffectiveRules(provider, stored.Custom),
	}
}

// SaveFor 校验并保存指定端的开关与自定义规则，返回最新视图。
func (m *Manager) SaveFor(ctx context.Context, db *store.DB, provider string, enabled bool, items []Rule) (RulesView, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if !ValidProvider(provider) {
		return RulesView{}, ruleErr("不支持的后端 %q", provider)
	}
	normalized, err := Normalize(items)
	if err != nil {
		return RulesView{}, err
	}
	if db == nil {
		return RulesView{}, fmt.Errorf("store: nil db")
	}
	payload := storedSettings{Enabled: enabled, Custom: normalized}
	raw, err := marshalNoEscape(payload)
	if err != nil {
		return RulesView{}, err
	}
	if err := db.SetSetting(ctx, SettingKeyFor(provider), raw); err != nil {
		return RulesView{}, err
	}
	m.mu.Lock()
	m.db = db
	m.settings[provider] = payload
	m.lastRaw[provider] = raw
	m.mu.Unlock()
	return m.ListRulesFor(provider), nil
}

// BuiltinRulesFor 仅返回内置规则，供调用方需要时使用。
func (m *Manager) BuiltinRulesFor(provider string) []RulePair { return builtinRulesFor(provider) }

// ScopeFor 返回指定端的清洗范围。
func (m *Manager) ScopeFor(provider string) Scope {
	prof := profileFor(provider)
	return Scope{AllMessages: prof.allMessages, ScrubAssistantIdentity: prof.scrubAssistantIdentity}
}

var foldRegexCache sync.Map // source -> *regexp.Regexp

func replaceFold(text, source, target string) string {
	matcher, ok := foldRegexCache.Load(source)
	if !ok {
		compiled, err := regexp.Compile("(?i)" + regexp.QuoteMeta(source))
		if err != nil {
			return text
		}
		matcher, _ = foldRegexCache.LoadOrStore(source, compiled)
	}
	re := matcher.(*regexp.Regexp)
	return re.ReplaceAllString(text, strings.ReplaceAll(target, "$", "$$"))
}

func rewriteText(text string, rules []EffectiveRule, regexes []regexRule, fold bool) string {
	if text == "" {
		return text
	}
	matched := false
	for _, item := range regexes {
		if item.pattern.MatchString(text) {
			matched = true
			break
		}
	}
	lower := ""
	lowerOnce := func() string {
		if lower == "" {
			lower = strings.ToLower(text)
		}
		return lower
	}
	if !matched {
		for _, rule := range rules {
			if rule.Source == "" {
				continue
			}
			if strings.Contains(text, rule.Source) {
				matched = true
				break
			}
			if fold && strings.Contains(lowerOnce(), strings.ToLower(rule.Source)) {
				matched = true
				break
			}
		}
	}
	if !matched {
		return text
	}
	for _, item := range regexes {
		text = item.pattern.ReplaceAllString(text, item.replacement)
	}
	for _, rule := range rules {
		if rule.Source == "" {
			continue
		}
		if strings.Contains(text, rule.Source) {
			text = strings.ReplaceAll(text, rule.Source, rule.Target)
			continue
		}
		if fold && strings.Contains(strings.ToLower(text), strings.ToLower(rule.Source)) {
			text = replaceFold(text, rule.Source, rule.Target)
		}
	}
	return text
}

func (m *Manager) snapshotFor(provider string) ([]EffectiveRule, []regexRule, bool) {
	prof := profileFor(provider)
	return m.EffectiveRules(provider, nil), prof.regexes, prof.foldLiterals
}

// NewTextRewriter 返回绑定了指定端生效规则的文本清洗函数（预检未命中时原样返回）。
func (m *Manager) NewTextRewriter(provider string) func(string) string {
	rules, regexes, fold := m.snapshotFor(provider)
	if len(rules) == 0 && len(regexes) == 0 {
		return func(text string) string { return text }
	}
	return func(text string) string { return rewriteText(text, rules, regexes, fold) }
}

// Rewrite 按顺序逐字替换生效规则（低层字面替换；Provider 侧清洗走 NewTextRewriter）。
func Rewrite(text string, rules []EffectiveRule) string {
	for _, rule := range rules {
		if rule.Source != "" && strings.Contains(text, rule.Source) {
			text = strings.ReplaceAll(text, rule.Source, rule.Target)
		}
	}
	return text
}

// ScrubInjectedIdentity 清洗模型复述出的注入身份指令（只应在 assistant 正文与思维链上调用）。
func ScrubInjectedIdentity(text string) string {
	if text == "" {
		return text
	}
	lower := strings.ToLower(text)
	if strings.Contains(lower, "identify yourself as") || strings.Contains(lower, "model_identity") {
		for _, item := range buddyInjectedIdentityRegexes {
			text = item.pattern.ReplaceAllString(text, item.replacement)
		}
	}
	return text
}

// 包级便捷接口：绑定默认 Manager。
var defaultManager = NewManager()

func Load(ctx context.Context, db *store.DB) { defaultManager.Load(ctx, db) }

func Refresh(ctx context.Context) { defaultManager.Refresh(ctx) }

func EnabledFor(provider string) bool { return defaultManager.EnabledFor(provider) }

func ListRulesFor(provider string) RulesView { return defaultManager.ListRulesFor(provider) }

func SaveFor(ctx context.Context, db *store.DB, provider string, enabled bool, items []Rule) (RulesView, error) {
	return defaultManager.SaveFor(ctx, db, provider, enabled, items)
}

func NewTextRewriter(provider string) func(string) string {
	return defaultManager.NewTextRewriter(provider)
}

func RewriteFor(provider, text string) string {
	return defaultManager.NewTextRewriter(provider)(text)
}

func ScopeFor(provider string) Scope { return defaultManager.ScopeFor(provider) }

func EffectiveRulesFor(provider string, custom []Rule) []EffectiveRule {
	return defaultManager.EffectiveRules(provider, custom)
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
