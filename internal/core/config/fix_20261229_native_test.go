package config

import "testing"

func TestNativeFixedDefaultsAndV5Toggle(t *testing.T) {
	t.Setenv("TRAE_MOUTH_NATIVE_V5", "")
	if cfgDef, err := Load(t.TempDir()); err != nil {
		t.Fatal(err)
	} else if cfgDef.NativeV5 {
		t.Fatalf("V5 must default to off (unstable channel): NativeV5=%v", cfgDef.NativeV5)
	}
	t.Setenv("TRAE_MOUTH_NATIVE_TOOLS", "0")
	t.Setenv("TRAE_REFRESH_DEVICE_INFO", "0")
	t.Setenv("TRAE_MOUTH_STRICT_TOOL_ARGS", "0")
	t.Setenv("TRAE_MOUTH_NATIVE_HISTORY_RATIO", "0.4")
	t.Setenv("TRAE_MOUTH_NATIVE_HISTORY_TTL", "10")
	t.Setenv("TRAE_MOUTH_NATIVE_HISTORY_CHARS", "1234")
	t.Setenv("TRAE_MOUTH_IMAGE_HISTORY_TTL", "10")
	t.Setenv("TRAE_MOUTH_NATIVE_V5", "1")
	cfg, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.NativeTools || !cfg.StrictToolArgs || !cfg.RefreshDeviceInfo || !cfg.NativeV5 ||
		cfg.NativeHistoryRatio != 1 || cfg.NativeHistoryChars != 0 ||
		cfg.NativeHistoryTTL != 2*SecondsPerDay || cfg.ImageHistoryTTL != 12*3600 {
		t.Fatalf("fixed native defaults not enforced: %+v", cfg)
	}
	t.Setenv("TRAE_MOUTH_NATIVE_V5", "0")
	cfgOff, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfgOff.NativeV5 || !cfgOff.NativeTools {
		t.Fatalf("V5 should be closable while V3 stays on: NativeV5=%v NativeTools=%v", cfgOff.NativeV5, cfgOff.NativeTools)
	}
}
