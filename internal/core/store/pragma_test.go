package store

import (
	"path/filepath"
	"testing"
)

func TestOpenFilePragmas(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pragma.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	var cacheSize, tempStore, mmapSize int64
	if err := db.Write().QueryRow("PRAGMA cache_size").Scan(&cacheSize); err != nil || cacheSize != -20000 {
		t.Fatalf("write cache_size=%d err=%v", cacheSize, err)
	}
	if err := db.Write().QueryRow("PRAGMA temp_store").Scan(&tempStore); err != nil || tempStore != 2 {
		t.Fatalf("write temp_store=%d err=%v", tempStore, err)
	}
	if err := db.Write().QueryRow("PRAGMA mmap_size").Scan(&mmapSize); err != nil || mmapSize != 268435456 {
		t.Fatalf("write mmap_size=%d err=%v", mmapSize, err)
	}

	cacheSize, tempStore, mmapSize = 0, 0, 0
	if err := db.Read().QueryRow("PRAGMA cache_size").Scan(&cacheSize); err != nil || cacheSize != -20000 {
		t.Fatalf("read cache_size=%d err=%v", cacheSize, err)
	}
	if err := db.Read().QueryRow("PRAGMA temp_store").Scan(&tempStore); err != nil || tempStore != 2 {
		t.Fatalf("read temp_store=%d err=%v", tempStore, err)
	}
	if err := db.Read().QueryRow("PRAGMA mmap_size").Scan(&mmapSize); err != nil || mmapSize != 268435456 {
		t.Fatalf("read mmap_size=%d err=%v", mmapSize, err)
	}
}
