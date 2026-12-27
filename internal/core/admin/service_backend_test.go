package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
)

func TestNormalizeServiceBackend(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"", "", true},
		{"  xhx ", "xhx", true},
		{"TRAE", "trae", true},
		{"buddy", "buddy", true},
		{"unknown", "", false},
	}
	for _, c := range cases {
		got, ok := normalizeServiceBackend(c.in)
		if ok != c.ok || got != c.want {
			t.Fatalf("normalizeServiceBackend(%q) = (%q,%v), want (%q,%v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestGlobalKeysEndpointAcrossProviders(t *testing.T) {
	db := adminTestDB(t)
	a := &Admin{cfg: &config.Config{}, db: db}
	ctx := context.Background()
	xhxCtx := context.WithValue(ctx, adminProviderContextKey{}, "xhx")
	keyX, _, status, _ := a.createAPIKey(xhxCtx, createKeyBody{Name: "xhx-key", ServiceBackend: "xhx"}, "u1")
	if status != 0 || keyX == nil {
		t.Fatalf("create xhx key failed: status=%d key=%v", status, keyX)
	}
	keyT, _, status, _ := a.createAPIKey(ctx, createKeyBody{Name: "trae-key", ServiceBackend: "trae"}, "u1")
	if status != 0 || keyT == nil {
		t.Fatalf("create trae key failed: status=%d key=%v", status, keyT)
	}

	listReq := httptest.NewRequest(http.MethodGet, "/admin/api/keys", nil)
	listRec := httptest.NewRecorder()
	a.dispatchRequest(listRec, listReq, "/admin/api/keys", "u1")
	if listRec.Code != http.StatusOK {
		t.Fatalf("global list status=%d body=%s", listRec.Code, listRec.Body.String())
	}
	var list struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Keys) != 2 {
		t.Fatalf("global keys = %+v, want 2", list.Keys)
	}

	keyXID := asString(keyX["id"])
	patchReq := httptest.NewRequest(http.MethodPatch, "/admin/api/keys/"+keyXID, strings.NewReader(`{"service_backend":"buddy"}`))
	patchRec := httptest.NewRecorder()
	a.dispatchRequest(patchRec, patchReq, "/admin/api/keys/"+keyXID, "u1")
	if patchRec.Code != http.StatusOK || !strings.Contains(patchRec.Body.String(), `"service_backend":"buddy"`) {
		t.Fatalf("global patch status=%d body=%s", patchRec.Code, patchRec.Body.String())
	}

	// 带后端前缀的旧接口仍保持各自过滤。
	scopedReq := httptest.NewRequest(http.MethodGet, "/admin/api/trae/keys", nil)
	scopedRec := httptest.NewRecorder()
	a.dispatchRequest(scopedRec, scopedReq, "/admin/api/trae/keys", "u1")
	var scoped struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := json.Unmarshal(scopedRec.Body.Bytes(), &scoped); err != nil {
		t.Fatal(err)
	}
	if len(scoped.Keys) != 1 || asString(scoped.Keys[0]["name"]) != "trae-key" {
		t.Fatalf("scoped trae keys = %+v", scoped.Keys)
	}
}

func TestAPIKeyServiceBackendCreateAndPatch(t *testing.T) {
	db := adminTestDB(t)
	a := &Admin{cfg: &config.Config{}, db: db}
	ctx := context.Background()
	if _, _, status, _ := a.createAPIKey(ctx, createKeyBody{Name: "bad", ServiceBackend: "nope"}, "u1"); status != http.StatusBadRequest {
		t.Fatalf("invalid service_backend should return 400, got %d", status)
	}
	key, _, status, _ := a.createAPIKey(ctx, createKeyBody{Name: "ok", ServiceBackend: " XHX "}, "u1")
	if status != 0 || key == nil {
		t.Fatalf("create failed: status=%d key=%v", status, key)
	}
	if asString(key["service_backend"]) != "xhx" {
		t.Fatalf("created service_backend = %v", key["service_backend"])
	}
	keyID := asString(key["id"])
	req := httptest.NewRequest(http.MethodPatch, "/admin/api/keys/"+keyID, strings.NewReader(`{"service_backend":"buddy"}`))
	rec := httptest.NewRecorder()
	a.handleKeyPatch(rec, req, "u1", keyID)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Key map[string]any `json:"key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if asString(resp.Key["service_backend"]) != "buddy" {
		t.Fatalf("patched service_backend = %v", resp.Key["service_backend"])
	}
	req2 := httptest.NewRequest(http.MethodPatch, "/admin/api/keys/"+keyID, strings.NewReader(`{"service_backend":"invalid"}`))
	rec2 := httptest.NewRecorder()
	a.handleKeyPatch(rec2, req2, "u1", keyID)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("invalid patch status=%d body=%s", rec2.Code, rec2.Body.String())
	}
}

// TestPatchServiceBackendPromotesPoolIDs 断言全部后端的密钥改为指定后端时，
// pool_ids 里该后端的池会提升为 pool_id，避免界面显示与网关实际使用的池不一致。
func TestPatchServiceBackendPromotesPoolIDs(t *testing.T) {
	db := adminTestDB(t)
	a := &Admin{cfg: &config.Config{}, db: db}
	now := time.Now().Unix()
	if _, err := db.Write().Exec("INSERT INTO account_pools(id,name,provider,created_at,updated_at) VALUES(?,?,?,?,?)", "pool-x", "xhx池", "xhx", now, now); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	key, _, status, _ := a.createAPIKey(ctx, createKeyBody{Name: "all", PoolIDs: map[string]string{"xhx": "pool-x"}}, "u1")
	if status != 0 || key == nil {
		t.Fatalf("create failed: status=%d key=%v", status, key)
	}
	keyID := asString(key["id"])
	req := httptest.NewRequest(http.MethodPatch, "/admin/api/keys/"+keyID, strings.NewReader(`{"service_backend":"xhx"}`))
	rec := httptest.NewRecorder()
	a.handleKeyPatch(rec, req, "u1", keyID)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", rec.Code, rec.Body.String())
	}
	row, err := queryRowMap(db.Read(), "SELECT service_backend, pool_id, pool_ids FROM api_keys WHERE id = ?", keyID)
	if err != nil || row == nil {
		t.Fatalf("read key: %v", err)
	}
	if asString(row["service_backend"]) != "xhx" || asString(row["pool_id"]) != "pool-x" || len(parsePoolIDs(asString(row["pool_ids"]))) != 0 {
		t.Fatalf("pool should be promoted to pool_id: %+v", row)
	}
}
