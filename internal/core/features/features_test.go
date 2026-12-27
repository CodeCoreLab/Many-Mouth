package features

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

func expectAliasError(t *testing.T, err error, contains string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", contains)
	}
	var target *AliasError
	if !errors.As(err, &target) {
		t.Fatalf("expected AliasError, got %T: %v", err, err)
	}
	if contains != "" && !strings.Contains(err.Error(), contains) {
		t.Fatalf("error %q does not contain %q", err.Error(), contains)
	}
}

func TestNormalize(t *testing.T) {
	got, err := Normalize([]Alias{{Alias: " gpt-4o ", Target: " real-model ", Note: " note "}})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if len(got) != 1 || got[0].Alias != "gpt-4o" || got[0].Target != "real-model" || got[0].Note != "note" {
		t.Fatalf("normalized = %+v", got)
	}

	cases := []struct {
		name     string
		items    []Alias
		contains string
	}{
		{"empty alias", []Alias{{Alias: "  ", Target: "x"}}, "别名不能为空"},
		{"slash alias", []Alias{{Alias: "a/b", Target: "x"}}, "空白或斜杠"},
		{"space alias", []Alias{{Alias: "a b", Target: "x"}}, "空白或斜杠"},
		{"long alias", []Alias{{Alias: strings.Repeat("a", 65), Target: "x"}}, "空白或斜杠"},
		{"empty target", []Alias{{Alias: "a", Target: " "}}, "没有目标模型"},
		{"long target", []Alias{{Alias: "a", Target: strings.Repeat("t", 129)}}, "目标模型过长"},
		{"long note", []Alias{{Alias: "a", Target: "x", Note: strings.Repeat("n", 201)}}, "备注过长"},
		{"duplicate", []Alias{{Alias: "GPT", Target: "x"}, {Alias: "gpt", Target: "y"}}, "重复"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Normalize(tc.items)
			expectAliasError(t, err, tc.contains)
		})
	}

	many := make([]Alias, 201)
	for i := range many {
		many[i] = Alias{Alias: "a" + strings.Repeat("x", i%5) + string(rune('A'+i%26)) + "-dummy-" + itoa(i), Target: "t"}
	}
	_, err = Normalize(many)
	expectAliasError(t, err, "最多 200 条")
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

func TestSaveListResolveLoadRefresh(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	manager := NewManager()
	manager.Load(ctx, db)
	if items := manager.List(); len(items) != 0 {
		t.Fatalf("initial list = %+v", items)
	}

	items := []Alias{
		{Alias: "GPT-4o", Target: "gpt-4o-real", Note: "main"},
		{Alias: "claude", Target: "claude-real"},
	}
	saved, err := manager.Save(ctx, db, items)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if len(saved) != 2 || saved[0].Alias != "GPT-4o" {
		t.Fatalf("saved = %+v", saved)
	}
	raw, ok, err := db.GetSetting(ctx, SettingKey)
	if err != nil || !ok {
		t.Fatalf("GetSetting = %q, %v, %v", raw, ok, err)
	}
	var decoded []Alias
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil || len(decoded) != 2 {
		t.Fatalf("setting json = %q, %v", raw, err)
	}

	listed := manager.List()
	listed[0].Target = "mutated"
	if manager.Resolve("gpt-4o") != "gpt-4o-real" {
		t.Fatalf("List 应返回副本")
	}
	if got := manager.Resolve("  GPT-4O "); got != "gpt-4o-real" {
		t.Fatalf("Resolve = %q", got)
	}
	if manager.Resolve("") != "" || manager.Resolve("missing") != "" {
		t.Fatalf("未知别名应返回空串")
	}

	// 模拟其他 worker 修改设置，Refresh 后应同步
	other := `[{"alias":"other","target":"other-real","note":""}]`
	if err := db.SetSetting(ctx, SettingKey, other); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	manager.Refresh(ctx)
	if got := manager.Resolve("other"); got != "other-real" {
		t.Fatalf("Refresh 后 Resolve = %q", got)
	}
	if manager.Resolve("gpt-4o") != "" {
		t.Fatalf("旧别名应被替换")
	}

	// 存量非法 JSON 按空配置处理
	if err := db.SetSetting(ctx, SettingKey, "{bad"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	manager.Refresh(ctx)
	if len(manager.List()) != 0 {
		t.Fatalf("非法设置应回退为空: %+v", manager.List())
	}

	// 保存校验失败不应写入
	if err := db.SetSetting(ctx, SettingKey, other); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	_, err = manager.Save(ctx, db, []Alias{{Alias: "bad/name", Target: "x"}})
	expectAliasError(t, err, "空白或斜杠")
	if raw2, _, _ := db.GetSetting(ctx, SettingKey); raw2 != other {
		t.Fatalf("校验失败不应写库: %q", raw2)
	}
}

func TestLoadInvalidStoredData(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	for _, raw := range []string{
		"not-json",
		`[{"alias":"dup","target":"a"},{"alias":"DUP","target":"b"}]`,
		`[{"alias":"","target":"x"}]`,
	} {
		if err := db.SetSetting(ctx, SettingKey, raw); err != nil {
			t.Fatalf("SetSetting: %v", err)
		}
		manager := NewManager()
		manager.Load(ctx, db)
		if len(manager.List()) != 0 {
			t.Fatalf("raw %q 应回退为空, got %+v", raw, manager.List())
		}
	}
}

func TestGlobalAliasesAndLegacyMerge(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	// 旧版按后端拆分的别名在启动时合并进全局配置
	legacy := `[{"alias":"old","target":"xhx-real","note":""}]`
	if err := db.SetSetting(ctx, SettingKey+":xhx", legacy); err != nil {
		t.Fatalf("SetSetting legacy: %v", err)
	}
	manager := NewManager()
	manager.Load(ctx, db)
	if got := manager.Resolve("old"); got != "xhx-real" {
		t.Fatalf("legacy alias = %q", got)
	}
	if raw, ok, err := db.GetSetting(ctx, SettingKey); err != nil || !ok || raw == "" {
		t.Fatalf("merged global setting = %q, %v, %v", raw, ok, err)
	}
	if _, err := manager.Save(ctx, db, []Alias{{Alias: "a", Target: "trae-real"}}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if got := manager.Resolve("a"); got != "trae-real" {
		t.Fatalf("alias = %q", got)
	}
	if len(manager.List()) != 1 {
		t.Fatalf("global list = %+v", manager.List())
	}
}

func TestPackageFunctions(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	Load(ctx, db)
	if _, err := Save(ctx, db, []Alias{{Alias: "pkg", Target: "pkg-real"}}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if got := Resolve("PKG"); got != "pkg-real" {
		t.Fatalf("Resolve = %q", got)
	}
	if len(ListEntries()) != 1 {
		t.Fatalf("ListEntries = %+v", ListEntries())
	}
	Refresh(ctx)
	if _, err := Save(ctx, db, []Alias{}); err != nil {
		t.Fatalf("Save empty: %v", err)
	}
	if Resolve("pkg") != "" {
		t.Fatalf("清空后仍能解析")
	}
}
