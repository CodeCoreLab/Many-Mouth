package config

import "testing"

func containsName(list []string, want string) bool {
	for _, name := range list {
		if name == want {
			return true
		}
	}
	return false
}

func TestResolveNativeAvailableToolsThreeSources(t *testing.T) {
	t.Setenv(NativeAvailableToolsEnv, "")

	def := ResolveNativeAvailableTools("")
	if len(def) < MinAvailableToolCount {
		t.Fatalf("default list too short: %v", def)
	}
	for _, banned := range []string{"Shell", "Read", "Write", "Edit", "Glob", "Grep"} {
		if containsName(def, banned) {
			t.Fatalf("default list must not expose builtin %s: %v", banned, def)
		}
	}

	t.Setenv(NativeAvailableToolsEnv, "EnvToolOne, EnvToolTwo")
	fromEnv := ResolveNativeAvailableTools("")
	if !containsName(fromEnv, "EnvToolOne") || !containsName(fromEnv, "EnvToolTwo") {
		t.Fatalf("env tools missing: %v", fromEnv)
	}
	if len(fromEnv) < MinAvailableToolCount {
		t.Fatalf("env list must be padded to >=10: %v", fromEnv)
	}

	fromSetting := ResolveNativeAvailableTools(`["SettingToolA","SettingToolB"]`)
	if !containsName(fromSetting, "SettingToolA") || !containsName(fromSetting, "SettingToolB") {
		t.Fatalf("setting tools missing: %v", fromSetting)
	}
	if containsName(fromSetting, "EnvToolOne") {
		t.Fatalf("setting must override env, got %v", fromSetting)
	}
}
