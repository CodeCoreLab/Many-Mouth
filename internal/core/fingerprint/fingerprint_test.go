package fingerprint

import (
	"context"
	"encoding/json"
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
		t.Fatalf("内置规则数量 = %d", len(rules))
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
}

func TestNormalize(t *testing.T) {
	got, err := Normalize([]Rule{{Source: " Claude Code ", Target: " custom ", Disabled: true}})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if len(got) != 1 || got[0].Source != "Claude Code" || got[0].Target != "custom" || !got[0].Disabled {
		t.Fatalf("normalized = %+v", got)
	}
	// 原文比较区分大小写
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
		many[i] = Rule{Source: "src-" + string(rune('a'+i%26)) + "-" + itoa(i), Target: "t"}
	}
	_, err = Normalize(many)
	expectRuleError(t, err, "最多 200 条")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func TestEffectiveRules(t *testing.T) {
	custom := []Rule{
		{Source: "Cline", Target: "custom cline"},
		{Source: "Codex", Target: "x", Disabled: true},
		{Source: "MyClient", Target: "custom client"},
		{Source: "OffClient", Target: "off", Disabled: true},
	}
	effective := EffectiveRules(custom)
	bySource := map[string]EffectiveRule{}
	var order []string
	for _, item := range effective {
		bySource[item.Source] = item
		order = append(order, item.Source)
	}
	if _, exists := bySource["Codex"]; exists {
		t.Fatalf("停用的内置规则不应出现: %+v", effective)
	}
	if item := bySource["Cline"]; item.Target != "custom cline" || item.Origin != "custom" {
		t.Fatalf("覆盖规则 = %+v", item)
	}
	if item := bySource["Claude Code"]; item.Target != Neutral || item.Origin != "builtin" {
		t.Fatalf("未覆盖内置规则 = %+v", item)
	}
	if item := bySource["MyClient"]; item.Target != "custom client" || item.Origin != "custom" {
		t.Fatalf("追加规则 = %+v", item)
	}
	if _, exists := bySource["OffClient"]; exists {
		t.Fatalf("停用的自定义规则不应出现")
	}
	// 内置顺序保留：Claude Code 第一，追加规则在最后
	if order[0] != "Claude Code" || order[len(order)-1] != "MyClient" {
		t.Fatalf("规则顺序 = %v", order)
	}
	// 空列表只返回内置规则
	all := EffectiveRules([]Rule{})
	if len(all) != len(BuiltinRules()) {
		t.Fatalf("空自定义规则生效数 = %d", len(all))
	}
	for _, item := range all {
		if item.Origin != "builtin" {
			t.Fatalf("空自定义规则应全部为 builtin: %+v", item)
		}
	}
}

func TestRewrite(t *testing.T) {
	rules := []EffectiveRule{
		{Source: "A", Target: "B", Origin: "custom"},
		{Source: "B", Target: "C", Origin: "custom"},
	}
	if got := Rewrite("A", rules); got != "C" {
		t.Fatalf("顺序替换结果 = %q", got)
	}
	if got := Rewrite("hello", rules); got != "hello" {
		t.Fatalf("未命中应返回原文: %q", got)
	}
	builtins := EffectiveRules([]Rule{})
	if got := Rewrite("Cline and Claude Code", builtins); got != Neutral+" and "+Neutral {
		t.Fatalf("内置规则替换结果 = %q", got)
	}
	if got := Rewrite("OpenAI Codex", builtins); got != Neutral {
		t.Fatalf("更具体名称应优先替换: %q", got)
	}
	if got := Rewrite("Claude Code", []EffectiveRule{}); got != "Claude Code" {
		t.Fatalf("空规则不应修改: %q", got)
	}
}

func TestCleanRequest(t *testing.T) {
	messages := []map[string]any{
		{"role": "system", "content": "You are Claude Code."},
		{"role": "developer", "content": []any{
			map[string]any{"type": "text", "text": "Use Codex CLI now"},
			map[string]any{"type": "text", "text": "unchanged"},
		}},
		{"role": "user", "content": "Claude Code"},
	}
	tools := []map[string]any{
		{
			"type": "function",
			"function": map[string]any{
				"name":        "tool1",
				"description": "Cline tool",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"x": map[string]any{"type": "string", "description": "Kilo Code param"},
					},
				},
			},
		},
		{
			"name":        "flat",
			"description": "Goose flat",
			"parameters": []any{
				map[string]any{"description": "Aider nested"},
			},
		},
	}
	rules := EffectiveRules([]Rule{})
	changed := CleanRequest(messages, tools, rules)
	// schema 内的 description 会被改写，但按 Python 行为不计入 changed
	if changed != 4 {
		t.Fatalf("changed = %d, want 4", changed)
	}
	if messages[0]["content"] != "You are "+Neutral+"." {
		t.Fatalf("system content = %q", messages[0]["content"])
	}
	parts := messages[1]["content"].([]any)
	if parts[0].(map[string]any)["text"] != "Use "+Neutral+" now" {
		t.Fatalf("developer part = %q", parts[0].(map[string]any)["text"])
	}
	if parts[1].(map[string]any)["text"] != "unchanged" {
		t.Fatalf("未命中片段被修改")
	}
	if messages[2]["content"] != "Claude Code" {
		t.Fatalf("用户消息不应修改: %q", messages[2]["content"])
	}
	fn := tools[0]["function"].(map[string]any)
	if fn["description"] != Neutral+" tool" {
		t.Fatalf("工具描述 = %q", fn["description"])
	}
	param := fn["parameters"].(map[string]any)["properties"].(map[string]any)["x"].(map[string]any)
	if param["description"] != Neutral+" param" {
		t.Fatalf("schema 描述 = %q", param["description"])
	}
	if tools[1]["description"] != Neutral+" flat" {
		t.Fatalf("扁平工具描述 = %q", tools[1]["description"])
	}
	nested := tools[1]["parameters"].([]any)[0].(map[string]any)
	if nested["description"] != Neutral+" nested" {
		t.Fatalf("数组 schema 描述 = %q", nested["description"])
	}

	// 空规则不修改
	messages2 := []map[string]any{{"role": "system", "content": "Claude Code"}}
	if n := CleanRequest(messages2, nil, []EffectiveRule{}); n != 0 || messages2[0]["content"] != "Claude Code" {
		t.Fatalf("空规则应无改动: n=%d content=%q", n, messages2[0]["content"])
	}
}

func TestManagerSaveLoadRefresh(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	manager := NewManager()
	manager.Load(ctx, db)
	if len(manager.ListRules().Custom) != 0 {
		t.Fatalf("初始自定义规则应为空")
	}
	view, err := manager.Save(ctx, db, []Rule{{Source: "Claude Code", Target: "X"}, {Source: "Mine", Target: "Y"}})
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if len(view.Custom) != 2 || len(view.Builtin) != 16 {
		t.Fatalf("view = %+v", view)
	}
	raw, ok, err := db.GetSetting(ctx, SettingKey)
	if err != nil || !ok {
		t.Fatalf("GetSetting = %q, %v, %v", raw, ok, err)
	}
	var decoded []Rule
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil || len(decoded) != 2 {
		t.Fatalf("setting json = %q, %v", raw, err)
	}
	if got := Rewrite("Claude Code", manager.EffectiveRules(nil)); got != "X" {
		t.Fatalf("缓存规则未生效: %q", got)
	}

	// 多 worker 同步
	other := `[{"source":"Remote","target":"Z","disabled":false}]`
	if err := db.SetSetting(ctx, SettingKey, other); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	manager.Refresh(ctx)
	custom := manager.ListRules().Custom
	if len(custom) != 1 || custom[0].Source != "Remote" {
		t.Fatalf("Refresh 后 custom = %+v", custom)
	}

	// 存量非法数据回退为空
	if err := db.SetSetting(ctx, SettingKey, `{"bad":true}`); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	manager.Refresh(ctx)
	if len(manager.ListRules().Custom) != 0 {
		t.Fatalf("非法存量数据应回退为空")
	}

	// 包级函数使用默认缓存
	if _, err := Save(ctx, db, []Rule{{Source: "Claude Code", Target: "Pkg"}}); err != nil {
		t.Fatalf("package Save: %v", err)
	}
	if got := Rewrite("Claude Code", nil); got != "Pkg" {
		t.Fatalf("package Rewrite = %q", got)
	}
	if _, err := Save(ctx, db, []Rule{}); err != nil {
		t.Fatalf("package Save reset: %v", err)
	}
}
