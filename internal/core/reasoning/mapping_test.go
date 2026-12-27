package reasoning

import "testing"

func TestTraeMapping(t *testing.T) {
	cases := map[string]string{
		"light":      "low",
		"high":       "high",
		"extra_high": "max",
	}
	for in, want := range cases {
		if got := ToOpenAI("trae", in); got != want {
			t.Fatalf("ToOpenAI(%q) = %q, want %q", in, got, want)
		}
	}
	if got := ToNative("trae", "low"); got != "light" {
		t.Fatalf("ToNative(low) = %q", got)
	}
	if got := ToNative("trae", "max"); got != "extra_high" {
		t.Fatalf("ToNative(max) = %q", got)
	}
	if got := ToNative("trae", "xhigh"); got != "extra_high" {
		t.Fatalf("ToNative(xhigh) = %q", got)
	}
}

func TestXhxMapping(t *testing.T) {
	if got := ToOpenAI("xhx", "level_1"); got != "low" {
		t.Fatalf("ToOpenAI(level_1) = %q", got)
	}
	if got := ToOpenAI("xhx", "level_4"); got != "high" {
		t.Fatalf("ToOpenAI(level_4) = %q", got)
	}
	if got := ToOpenAI("xhx", "level_5"); got != "max" {
		t.Fatalf("ToOpenAI(level_5) = %q", got)
	}
	if got := ToNative("xhx", "low"); got != "level_1" {
		t.Fatalf("ToNative(low) = %q", got)
	}
	if got := ToNative("xhx", "max"); got != "level_5" {
		t.Fatalf("ToNative(max) = %q", got)
	}
	if got := ToNative("xhx", "level_4"); got != "level_4" {
		t.Fatalf("ToNative(level_4) = %q", got)
	}
	raw := []string{"level_1", "level_4", "level_5"}
	mapped := MapLevels("xhx", raw, true)
	if len(mapped) != 3 || mapped[0] != "low" || mapped[1] != "high" || mapped[2] != "max" {
		t.Fatalf("xhx mapped levels = %v", mapped)
	}
	plain := MapLevels("xhx", raw, false)
	if len(plain) != 3 || plain[0] != "level_1" || plain[1] != "level_4" || plain[2] != "level_5" {
		t.Fatalf("xhx raw levels = %v", plain)
	}
	if def := MapDefault("xhx", "level_1", true); def != "low" {
		t.Fatalf("MapDefault enabled = %q", def)
	}
	if def := MapDefault("xhx", "level_1", false); def != "level_1" {
		t.Fatalf("MapDefault disabled = %q", def)
	}
}

func TestBuddyMapping(t *testing.T) {
	// buddy 的档位写法已经与标准写法一致，开启映射后也不能把 xhigh 并成 max、minimal 并成 low。
	raw := []string{"minimal", "low", "high", "xhigh"}
	mapped := MapLevels("buddy", raw, true)
	if len(mapped) != 4 || mapped[0] != "minimal" || mapped[3] != "xhigh" {
		t.Fatalf("buddy mapped levels = %v", mapped)
	}
	if got := ToNative("buddy", "xhigh"); got != "xhigh" {
		t.Fatalf("ToNative(xhigh) = %q", got)
	}
}

func TestMapLevelsToggle(t *testing.T) {
	raw := []string{"light", "high", "extra_high"}
	got := MapLevels("trae", raw, false)
	if len(got) != 3 || got[0] != "light" || got[1] != "high" || got[2] != "extra_high" {
		t.Fatalf("disabled map = %v", got)
	}
	got = MapLevels("trae", raw, true)
	if len(got) != 3 || got[0] != "low" || got[1] != "high" || got[2] != "max" {
		t.Fatalf("enabled map = %v", got)
	}
	if def := MapDefault("trae", "extra_high", true); def != "max" {
		t.Fatalf("MapDefault = %q", def)
	}
	if def := MapDefault("trae", "light", false); def != "light" {
		t.Fatalf("MapDefault disabled = %q", def)
	}
}
