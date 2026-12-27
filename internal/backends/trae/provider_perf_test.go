package trae

import (
	"context"
	"testing"

	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/config"
)

func TestLoadCatalogCacheTracksDBChanges(t *testing.T) {
	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{}, db)
	ctx := context.Background()

	empty, err := p.loadCatalog(ctx)
	if err != nil {
		t.Fatalf("loadCatalog initial: %v", err)
	}
	if groups, _ := empty["groups"].(map[string]any); len(groups) != 0 {
		t.Fatalf("initial catalog = %#v, want empty", empty)
	}

	payload1 := `{"groups":{"ide":{"models":[{"config_name":"m1","display_name":"M1"}],"model_count":1}}}`
	if _, err := db.Write().ExecContext(ctx,
		"INSERT INTO model_catalog_snapshot(scope, payload, fetched_at, account_id) VALUES('ide',?,?,?)",
		payload1, int64(100), "acct-1"); err != nil {
		t.Fatalf("insert snapshot: %v", err)
	}
	cat1, err := p.loadCatalog(ctx)
	if err != nil {
		t.Fatalf("loadCatalog inserted: %v", err)
	}
	groups, _ := cat1["groups"].(map[string]any)
	if _, ok := groups["ide"]; !ok {
		t.Fatalf("direct insert not visible through cache: %#v", cat1)
	}
	// 调用方修改返回的顶层 map 不能污染进程内缓存。
	cat1["injected"] = true
	delete(cat1, "groups")
	cat2, err := p.loadCatalog(ctx)
	if err != nil {
		t.Fatalf("loadCatalog cached: %v", err)
	}
	if cat2["injected"] != nil {
		t.Fatalf("cached catalog was mutated: %#v", cat2)
	}
	groups2, _ := cat2["groups"].(map[string]any)
	if _, ok := groups2["ide"]; !ok {
		t.Fatalf("cached catalog lost groups: %#v", cat2)
	}

	payload2 := `{"groups":{"ide":{"models":[{"config_name":"m2","display_name":"M2"}],"model_count":1}},"fetched_at":200}`
	if _, err := db.Write().ExecContext(ctx,
		"UPDATE model_catalog_snapshot SET payload = ?, fetched_at = ? WHERE scope = 'ide'",
		payload2, int64(200)); err != nil {
		t.Fatalf("update snapshot: %v", err)
	}
	cat3, err := p.loadCatalog(ctx)
	if err != nil {
		t.Fatalf("loadCatalog updated: %v", err)
	}
	if cat3["fetched_at"] != int64(200) {
		t.Fatalf("fetched_at = %#v, want 200", cat3["fetched_at"])
	}
	groups3, _ := cat3["groups"].(map[string]any)
	ideGroup, _ := groups3["ide"].(map[string]any)
	models, _ := ideGroup["models"].([]any)
	if len(models) != 1 {
		t.Fatalf("updated models = %#v, want one model", models)
	}
	model0, _ := models[0].(map[string]any)
	if model0["config_name"] != "m2" {
		t.Fatalf("updated model = %#v, want m2", model0)
	}

	if _, err := db.Write().ExecContext(ctx, "DELETE FROM model_catalog_snapshot"); err != nil {
		t.Fatalf("delete snapshot: %v", err)
	}
	cat4, err := p.loadCatalog(ctx)
	if err != nil {
		t.Fatalf("loadCatalog deleted: %v", err)
	}
	if groups4, _ := cat4["groups"].(map[string]any); len(groups4) != 0 || cat4["model_count"] != 0 {
		t.Fatalf("catalog after delete = %#v, want empty", cat4)
	}
}

func TestLoadCatalogSeesCatalogCachePut(t *testing.T) {
	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{}, db)
	ctx := context.Background()
	p.catalogCache.Put(ctx, upstream.IDEScope, map[string]any{
		"groups":     map[string]any{"ide": map[string]any{"models": []any{}, "model_count": 1}},
		"errors":     map[string]any{},
		"fetched_at": int64(100),
	}, "acct-1")
	first, err := p.loadCatalog(ctx)
	if err != nil || first["fetched_at"] != int64(100) {
		t.Fatalf("first catalog = %#v err=%v", first, err)
	}
	p.catalogCache.Put(ctx, upstream.IDEScope, map[string]any{
		"groups":     map[string]any{"ide": map[string]any{"models": []any{}, "model_count": 2}},
		"errors":     map[string]any{},
		"fetched_at": int64(200),
	}, "acct-1")
	second, err := p.loadCatalog(ctx)
	if err != nil || second["fetched_at"] != int64(200) || second["model_count"] != 2 {
		t.Fatalf("second catalog = %#v err=%v, want refreshed", second, err)
	}
}

func TestLoadCatalogSeesCatalogCachePutWithSameFetchedAt(t *testing.T) {
	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{}, db)
	ctx := context.Background()
	put := func(count int) {
		p.catalogCache.Put(ctx, upstream.IDEScope, map[string]any{
			"groups":     map[string]any{"ide": map[string]any{"models": []any{}, "model_count": count}},
			"errors":     map[string]any{},
			"fetched_at": int64(100),
		}, "acct-1")
	}
	put(1)
	if got, err := p.loadCatalog(ctx); err != nil || got["model_count"] != 1 {
		t.Fatalf("first catalog = %#v err=%v, want 1", got, err)
	}
	// fetched_at/account 未变化时，写入端失效回调也必须立即生效。
	put(2)
	if got, err := p.loadCatalog(ctx); err != nil || got["model_count"] != 2 {
		t.Fatalf("second catalog = %#v err=%v, want immediately refreshed 2", got, err)
	}
}
