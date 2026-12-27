package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy"
	"github.com/many-mouth/many-mouth/internal/backends/trae"
	"github.com/many-mouth/many-mouth/internal/backends/xhx"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

// backupSection 是备份 zip 里的一个 JSON 文件，格式与后台导出/导入一致。
type backupSection struct {
	name     string
	accounts any
}

// exportAccountsZip 把三个后端的全部账号导出为面板可导入的 JSON 并打包成 zip。
// 没有任何账号时不创建文件，返回 false。
func exportAccountsZip(ctx context.Context, cfg *config.Config, db *store.DB, zipPath string) (bool, error) {
	sections := make([]backupSection, 0, 3)

	if items, err := trae.ExportAllAccounts(ctx, cfg, db); err != nil {
		log.Printf("[backup] export trae accounts: %v", err)
	} else if len(items) > 0 {
		sections = append(sections, backupSection{name: "trae-accounts.json", accounts: items})
	}

	if items, err := xhx.ExportAllAccounts(ctx, cfg, db); err != nil {
		log.Printf("[backup] export xhx accounts: %v", err)
	} else if len(items) > 0 {
		sections = append(sections, backupSection{name: "xhx-accounts.json", accounts: items})
	}

	if items, err := buddy.ExportAllAccounts(ctx, cfg, db); err != nil {
		log.Printf("[backup] export buddy accounts: %v", err)
	} else if len(items) > 0 {
		sections = append(sections, backupSection{name: "buddy-accounts.json", accounts: items})
	}

	if len(sections) == 0 {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(zipPath), 0o755); err != nil {
		return false, err
	}
	f, err := os.Create(zipPath)
	if err != nil {
		return false, err
	}
	zw := zip.NewWriter(f)
	for _, sec := range sections {
		data, err := json.MarshalIndent(map[string]any{"accounts": sec.accounts}, "", "  ")
		if err != nil {
			zw.Close()
			f.Close()
			_ = os.Remove(zipPath)
			return false, err
		}
		hdr := &zip.FileHeader{Name: sec.name, Method: zip.Deflate}
		hdr.Modified = time.Now()
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			zw.Close()
			f.Close()
			_ = os.Remove(zipPath)
			return false, err
		}
		if _, err := w.Write(data); err != nil {
			zw.Close()
			f.Close()
			_ = os.Remove(zipPath)
			return false, err
		}
	}
	if err := zw.Close(); err != nil {
		f.Close()
		_ = os.Remove(zipPath)
		return false, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(zipPath)
		return false, err
	}
	return true, nil
}
