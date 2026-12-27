package importhandoff

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
)

func newConfig(t *testing.T) (*config.Config, string, string) {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "data")
	localDir := filepath.Join(t.TempDir(), "local")
	t.Setenv("LOCALAPPDATA", localDir)
	return &config.Config{DataDir: dataDir}, dataDir, localDir
}

func TestPathsWriteReadClear(t *testing.T) {
	cfg, dataDir, localDir := newConfig(t)
	paths := HandoffPaths(cfg)
	if len(paths) != 2 {
		t.Fatalf("paths = %v", paths)
	}
	wantData := filepath.Join(dataDir, Filename)
	wantLocal := filepath.Join(localDir, "TraeMouth", Filename)
	if paths[0] != wantData || paths[1] != wantLocal {
		t.Fatalf("paths = %v, want %q %q", paths, wantData, wantLocal)
	}

	expires := time.Now().Unix() + 600
	Write(cfg, "CODE1", expires, "http://relay")
	for _, path := range paths {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("文件未写入 %s: %v", path, err)
		}
		if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
			t.Fatalf("临时文件未清理: %s", path+".tmp")
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		var payload map[string]any
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatalf("json: %v", err)
		}
		if payload["code"] != "CODE1" || payload["relay"] != "http://relay" {
			t.Fatalf("payload = %+v", payload)
		}
	}

	got := Read(cfg)
	if got == nil || got.Code != "CODE1" || got.ExpiresAt != expires || got.Relay != "http://relay" || got.CreatedAt == 0 {
		t.Fatalf("Read = %+v", got)
	}

	// code 不匹配时不清理
	Write(cfg, "CODE2", expires, "http://relay")
	Clear(cfg, "CODE1")
	for _, path := range paths {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("不匹配的 code 不应删除 %s", path)
		}
	}
	if got := Read(cfg); got == nil || got.Code != "CODE2" {
		t.Fatalf("Read after mismatched clear = %+v", got)
	}

	Clear(cfg, "CODE2")
	for _, path := range paths {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("匹配 code 应删除 %s", path)
		}
	}
	if got := Read(cfg); got != nil {
		t.Fatalf("清理后 Read = %+v", got)
	}

	// 空 code 清理全部
	Write(cfg, "CODE3", expires, "http://relay")
	Clear(cfg, "")
	if got := Read(cfg); got != nil {
		t.Fatalf("Clear 全部后 Read = %+v", got)
	}
}

func TestExpiryAndFallback(t *testing.T) {
	cfg, dataDir, localDir := newConfig(t)
	paths := HandoffPaths(cfg)
	now := time.Now().Unix()
	Write(cfg, "EXPIRED", now-10, "http://relay")
	if got := Read(cfg); got != nil {
		t.Fatalf("过期记录不应返回: %+v", got)
	}
	ClearExpired(cfg)
	for _, path := range paths {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("过期文件应删除 %s", path)
		}
	}

	// 数据目录过期但 LOCALAPPDATA 有效时，Read 回退到第二个文件
	Write(cfg, "LOCAL", now+600, "http://relay")
	expiredBody, _ := json.Marshal(Handoff{Code: "OLD", ExpiresAt: now - 10, Relay: "r"})
	if err := os.WriteFile(filepath.Join(dataDir, Filename), expiredBody, 0o644); err != nil {
		t.Fatalf("write expired: %v", err)
	}
	if got := Read(cfg); got == nil || got.Code != "LOCAL" {
		t.Fatalf("应回退到有效文件: %+v", got)
	}
	ClearExpired(cfg)
	if _, err := os.Stat(filepath.Join(dataDir, Filename)); !os.IsNotExist(err) {
		t.Fatalf("过期文件应被清理")
	}
	if _, err := os.Stat(filepath.Join(localDir, "TraeMouth", Filename)); err != nil {
		t.Fatalf("未过期文件不应被清理: %v", err)
	}
	if got := Read(cfg); got == nil || got.Code != "LOCAL" {
		t.Fatalf("清理过期后应保留有效记录: %+v", got)
	}

	// 损坏的 JSON 被跳过
	if err := os.WriteFile(filepath.Join(dataDir, Filename), []byte("{bad"), 0o644); err != nil {
		t.Fatalf("write bad: %v", err)
	}
	if got := Read(cfg); got == nil || got.Code != "LOCAL" {
		t.Fatalf("损坏文件应被跳过: %+v", got)
	}
	Clear(cfg, "LOCAL")
	if _, err := os.Stat(filepath.Join(dataDir, Filename)); !os.IsNotExist(err) {
		t.Fatalf("损坏文件在 Clear 匹配 code 时应被删除")
	}
}
