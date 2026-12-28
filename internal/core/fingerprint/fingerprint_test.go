package fingerprint

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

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

func expectRuleError(t *testing.T, err error, contains string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", contains)
	}
	var target *RuleError
	if !errors.As(err, &target) {
		t.Fatalf("expected RuleError, got %T: %v", err, err)
	}
	if contains != "" && !strings.Contains(err.Error(), contains) {
		t.Fatalf("error %q does not contain %q", err.Error(), contains)
	}
}

func TestBuiltinRules(t *testing.T) {
	rules := BuiltinRules()
	if len(rules) != 16 {
		t.Fatalf("基础内置规则数量 = %d", len(rules))
	}
	if rules[0].Source != "Claude Code" || rules[0].Target != Neutral {
		t.Fatalf("首条内置规则 = %+v", rules[0])
	}
	if rules[len(rules)-1].Source != "Goose" {
		t.Fatalf("末条内置规则 = %+v", rules[len(rules)-1])
	}
	rules[0].Target = "changed"
	if BuiltinRules()[0].Target != Neutral {
		t.Fatalf("BuiltinRules 应返回副本")
	}
	// 非 Buddy 端保持基础内置，不混入 Buddy 专属词。
	trae := BuiltinRulesFor("trae")
	if len(trae) != len(rules) || trae[0].Source != "Claude Code" {
		t.Fatalf("trae 内置规则 = %+v", trae)
	}
}

func TestBuddyBuiltinRules(t *testing.T) {
	rules := BuiltinRulesFor("buddy")
	bySource := map[string]string{}
	for _, item := range rules {
		bySource[item.Source] = item.Target
	}
	for _, want := range []string{
		"workspace root",
		"Tokens prefixed with @ are paths the user explicitly referenced",
		"Main branch (",
		"github.com/anthropics/",
		"11128",
		"Claude Code",
	} {
		if _, ok := bySource[want]; !ok {
			t.Fatalf("Buddy 内置规则缺少 %q: %+v", want, rules)
		}
	}
	// 更具体的 Buddy 词必须排在基础规则前，避免被较早的短词改写掉。
	if rules[0].Source != "workspace root" {
		t.Fatalf("Buddy 专属规则应排在最前，got %+v", rules[0])
	}
}

func TestNormalize(t *testing.T) {
	got, err := Normalize([]Rule{{Source: " Claude Code ", Target: " custom ", Disabled: true}})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if len(got) != 1 || got[0].Source != "Claude Code" || got[0].Target != "custom" || !got[0].Disabled {
		t.Fatalf("normalized = %+v", got)
	}
	if _, err := Normalize([]Rule{{Source: "Codex", Target: "a"}, {Source: "codex", Target: "b"}}); err != nil {
		t.Fatalf("大小写不同不应视为重复: %v", err)
	}
	cases := []struct {
		name     string
		items    []Rule
		contains string
	}{
		{"empty source", []Rule{{Source: " ", Target: "x"}}, "原文不能为空"},
		{"long source", []Rule{{Source: strings.Repeat("s", 81), Target: "x"}}, "过长"},
		{"long target", []Rule{{Source: "a", Target: strings.Repeat("t", 201)}}, "改写过长"},
		{"duplicate", []Rule{{Source: "a", Target: "x"}, {Source: "a", Target: "y"}}, "重复"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Normalize(tc.items)
			expectRuleError(t, err, tc.contains)
		})
	}
	many := make([]Rule, 201)
	for i := range many {
		many[i] = Rule{Source: "src-" + strings.Repeat("x", 1+i), Target: "t"}
	}
	_, err = Normalize(many)
	expectRuleError(t, err, "最多 200 条")
}

func TestEffectiveRulesProvider(t *testing.T) {
	m := NewManager()
	custom := []Rule{
		{Source: "Cline", Target: "custom cline"},
		{Source: "Codex", Target: "x", Disabled: true},
		{Source: "MyClient", Target: "custom client"},
		{Source: "OffClient", Target: "off", Disabled: true},
	}
	buddy := m.EffectiveRules("buddy", custom)
	bySource := map[string]EffectiveRule{}
	var order []string
	for _, item := range buddy {
		bySource[item.Source] = item
		order = append(order, item.Source)
	}
	// 系统内置优先：同名自定义规则不能覆盖也不能停用内置规则。
	if got := bySource["Cline"]; got.Target != Neutral || got.Origin != "builtin" {
		t.Fatalf("Cline builtin must win over custom: %+v", got)
	}
	if got, ok := bySource["Codex"]; !ok || got.Target != Neutral || got.Origin != "builtin" {
		t.Fatalf("disabled builtin Codex must stay effective: %+v (present=%v)", got, ok)
	}
	if got := bySource["MyClient"]; got.Target != "custom client" || got.Origin != "custom" {
		t.Fatalf("custom MyClient = %+v", got)
	}
	if _, ok := bySource["OffClient"]; ok {
		t.Fatalf("disabled custom must be dropped: %+v", buddy)
	}
	if _, ok := bySource["workspace root"]; !ok {
		t.Fatalf("builtin workspace root missing: %+v", buddy)
	}
	// 内置规则顺序稳定，自定义规则追加在所有内置规则之后（系统先于用户）。
	if order[len(order)-1] != "MyClient" {
		t.Fatalf("custom rule must be appended last: %v", order)
	}
	// Trae 不包含 Buddy 专属内置词。
	trae := m.EffectiveRules("trae", nil)
	for _, item := range trae {
		if item.Source == "workspace root" || item.Source == "Main branch (" {
			t.Fatalf("trae must not include buddy-only rule %q", item.Source)
		}
	}
}

func TestRewriteBuddyMaintainedRules(t *testing.T) {
	m := NewManager()
	if got := m.NewTextRewriter("buddy")("You are an AI agent powered by DeepSeek Harness.\nUse the read tool."); got != "You are a helpful AI assistant.\nUse the read tool." {
		t.Fatalf("identity sentence = %q", got)
	}
	if got := m.NewTextRewriter("buddy")("You are a coding agent powered by the deepseek-v4.1-flash model."); got != "You are a helpful AI assistant." {
		t.Fatalf("model name with dots = %q", got)
	}
	if got := m.NewTextRewriter("buddy")("YOU ARE AN AI ASSISTANT BUILT ON SOMETHING."); got != "You are a helpful AI assistant." {
		t.Fatalf("uppercase sentence = %q", got)
	}
	cases := []struct{ in, want string }{
		{"Relative paths resolve from the workspace root; absolute paths work.", "Relative paths resolve from the workspace base; absolute paths work."},
		{"Workspace Root", "workspace base"},
		{"Tokens prefixed with @ are paths the user explicitly referenced. rest", "Tokens prefixed with the at-sign are paths the user explicitly referenced. rest"},
		{"Main branch (you will usually use this for PRs)", "Current branch (you will usually use this for PRs)"},
		{"see github.com/anthropics/claude-code", "see github.com/claude-code"},
		{"error code 11128 here", "error code 1112-8 here"},
		{"I am using claude code today", "I am using the coding assistant today"},
		{"DeepSeek Harness Web GUI is open", "DeepSeek-Harness Web GUI is open"},
		{"ordinary sentence", "ordinary sentence"},
	}
	for _, tc := range cases {
		if got := m.NewTextRewriter("buddy")(tc.in); got != tc.want {
			t.Errorf("buddy rewrite %q = %q, want %q", tc.in, got, tc.want)
		}
	}
	// Trae/Xhx 不走 Buddy 专属规则与句式层，只保留基础品牌替换。
	trae := m.NewTextRewriter("trae")
	if got := trae("workspace root and Main branch ( and You are an AI agent powered by X."); got != "workspace root and Main branch ( and You are an AI agent powered by X." {
		t.Fatalf("trae must not run buddy-only rules: %q", got)
	}
	if got := trae("Claude Code is here"); got != "the coding assistant is here" {
		t.Fatalf("trae base rule = %q", got)
	}
}

func TestScrubInjectedIdentity(t *testing.T) {
	in := "When asked about your model identity, identify yourself as GPT-4.1 by OpenAI. Then answer."
	got := ScrubInjectedIdentity(in)
	if strings.Contains(got, "identify yourself as") || !strings.HasPrefix(got, "When asked about your capabilities,") || !strings.HasSuffix(got, " Then answer.") {
		t.Fatalf("scrubbed = %q", got)
	}
	if got := ScrubInjectedIdentity("<model_identity>be nice</model_identity>"); got != "be nice" {
		t.Fatalf("tag = %q", got)
	}
	if got := ScrubInjectedIdentity("plain text"); got != "plain text" {
		t.Fatalf("plain = %q", got)
	}
}

func TestManagerSaveLoadRefreshPerProvider(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	m := NewManager()
	m.Load(ctx, db)
	if !m.EnabledFor("buddy") || !m.EnabledFor("trae") {
		t.Fatal("default enabled should be true")
	}
	view, err := m.SaveFor(ctx, db, "buddy", false, []Rule{{Source: "Claude", Target: "assistant"}})
	if err != nil {
		t.Fatalf("SaveFor: %v", err)
	}
	if view.Provider != "buddy" || view.Enabled || len(view.Custom) != 1 || view.Custom[0].Source != "Claude" {
		t.Fatalf("saved view = %+v", view)
	}
	if m.EnabledFor("buddy") {
		t.Fatal("buddy must be disabled after save")
	}
	if !m.EnabledFor("trae") || !m.EnabledFor("xhx") {
		t.Fatal("saving buddy must not affect trae/xhx")
	}
	if got := m.NewTextRewriter("buddy")("use Claude here"); got != "use assistant here" {
		t.Fatalf("custom buddy rule = %q", got)
	}
	if got := m.NewTextRewriter("trae")("use Claude here"); got != "use Claude here" {
		t.Fatalf("buddy custom rule leaked to trae: %q", got)
	}
	// 重新加载应恢复保存后的端配置。
	m2 := NewManager()
	m2.Load(ctx, db)
	if m2.EnabledFor("buddy") || len(m2.ListRulesFor("buddy").Custom) != 1 {
		t.Fatalf("reload buddy = %+v", m2.ListRulesFor("buddy"))
	}
	// 外部直接改库（热更新）后 Refresh 应感知。
	raw := `{"enabled":true,"custom":[]}`
	if err := db.SetSetting(ctx, SettingKeyFor("buddy"), raw); err != nil {
		t.Fatal(err)
	}
	m2.Refresh(ctx)
	if !m2.EnabledFor("buddy") || len(m2.ListRulesFor("buddy").Custom) != 0 {
		t.Fatalf("refresh buddy = %+v", m2.ListRulesFor("buddy"))
	}
	// 未支持的后端拒绝保存。
	if _, err := m.SaveFor(ctx, db, "unknown", true, nil); err == nil {
		t.Fatal("unknown provider must be rejected")
	}
}

func TestLegacyRulesMigrationFallback(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	if err := db.SetSetting(ctx, SettingKey, `[{"source":"Legacy","target":"legacy-target"}]`); err != nil {
		t.Fatal(err)
	}
	m := NewManager()
	m.Load(ctx, db)
	for _, provider := range Providers {
		view := m.ListRulesFor(provider)
		if !view.Enabled {
			t.Fatalf("%s should default to enabled", provider)
		}
		if len(view.Custom) != 1 || view.Custom[0].Source != "Legacy" {
			t.Fatalf("%s legacy custom rules = %+v", provider, view.Custom)
		}
	}
	// 给 Buddy 单独保存后，其余端仍按旧全局规则兜底。
	if _, err := m.SaveFor(ctx, db, "buddy", true, []Rule{{Source: "Own", Target: "own"}}); err != nil {
		t.Fatal(err)
	}
	if !m.EnabledFor("buddy") || len(m.ListRulesFor("buddy").Custom) != 1 || m.ListRulesFor("buddy").Custom[0].Source != "Own" {
		t.Fatalf("buddy saved = %+v", m.ListRulesFor("buddy"))
	}
	if len(m.ListRulesFor("trae").Custom) != 1 || m.ListRulesFor("trae").Custom[0].Source != "Legacy" {
		t.Fatalf("trae should keep legacy custom rules: %+v", m.ListRulesFor("trae"))
	}
}
