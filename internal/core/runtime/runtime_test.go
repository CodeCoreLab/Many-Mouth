package runtime

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadVersion(t *testing.T) {
	if Version != DefaultVersion {
		t.Fatalf("默认 Version = %q, want %q", Version, DefaultVersion)
	}
	if got := LoadVersion(""); got != DefaultVersion {
		t.Fatalf("空 root LoadVersion = %q, want %q", got, DefaultVersion)
	}
	root := t.TempDir()
	if got := LoadVersion(root); got != DefaultVersion {
		t.Fatalf("缺失 VERSION LoadVersion = %q, want %q", got, DefaultVersion)
	}
	if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte("  \r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := LoadVersion(root); got != DefaultVersion {
		t.Fatalf("空 VERSION LoadVersion = %q, want %q", got, DefaultVersion)
	}
	if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte(" v1.9.0 \r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := LoadVersion(root); got != "v1.9.0" {
		t.Fatalf("VERSION LoadVersion = %q, want v1.9.0", got)
	}
	// 只认 root/VERSION，不读 data/VERSION
	if err := os.Remove(filepath.Join(root, "VERSION")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "data", "VERSION"), []byte("9.9.9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := LoadVersion(root); got != DefaultVersion {
		t.Fatalf("data/VERSION 不应生效: %q", got)
	}
}
