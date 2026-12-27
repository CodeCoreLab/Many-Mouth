package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/config"
)

func TestAccessTokenServiceBackend(t *testing.T) {
	db := adminTestDB(t)
	a := &Admin{cfg: &config.Config{}, db: db}
	ctx := context.Background()
	record, token, err := a.createAdminToken(ctx, "ci", "readonly", " XHX ", nil, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if asString(record["service_backend"]) != "xhx" {
		t.Fatalf("token service_backend = %v", record["service_backend"])
	}
	id := asInt64(record["id"])

	req := httptest.NewRequest(http.MethodGet, "/admin/api/access-tokens", nil)
	rec := httptest.NewRecorder()
	a.handleAccessTokens(rec, req, "u1")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"service_backend":"xhx"`) {
		t.Fatalf("list tokens status=%d body=%s", rec.Code, rec.Body.String())
	}

	patch := httptest.NewRequest(http.MethodPatch, "/admin/api/access-tokens/1", strings.NewReader(`{"service_backend":"buddy"}`))
	pr := httptest.NewRecorder()
	a.handleAccessTokenPatch(pr, patch, "u1", strconv.FormatInt(id, 10))
	if pr.Code != http.StatusOK || !strings.Contains(pr.Body.String(), `"service_backend":"buddy"`) {
		t.Fatalf("patch token status=%d body=%s", pr.Code, pr.Body.String())
	}
	bad := httptest.NewRequest(http.MethodPatch, "/admin/api/access-tokens/1", strings.NewReader(`{"service_backend":"invalid"}`))
	badRec := httptest.NewRecorder()
	a.handleAccessTokenPatch(badRec, bad, "u1", strconv.FormatInt(id, 10))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid token backend status=%d body=%s", badRec.Code, badRec.Body.String())
	}

	forbidden := httptest.NewRequest(http.MethodGet, "/admin/api/trae/keys", nil)
	forbidden.Header.Set("Authorization", "Bearer "+token)
	fr := httptest.NewRecorder()
	a.serveAPI(fr, forbidden)
	if fr.Code != http.StatusForbidden {
		t.Fatalf("restricted token visiting other backend status=%d body=%s", fr.Code, fr.Body.String())
	}
}

func TestAccessTokenCompatKeysProviderScope(t *testing.T) {
	db := adminTestDB(t)
	a := &Admin{cfg: &config.Config{}, db: db}
	ctx := context.Background()
	xhxCtx := context.WithValue(ctx, adminProviderContextKey{}, "xhx")
	if _, _, status, detail := a.createAPIKey(xhxCtx, createKeyBody{Name: "xhx-key"}, "u1"); status != 0 {
		t.Fatalf("create xhx key failed: %d %s", status, detail)
	}
	if _, _, status, detail := a.createAPIKey(ctx, createKeyBody{Name: "trae-key"}, "u1"); status != 0 {
		t.Fatalf("create trae key failed: %d %s", status, detail)
	}
	_, token, err := a.createAdminToken(ctx, "xhx-token", "admin", "xhx", nil, "u1")
	if err != nil {
		t.Fatal(err)
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/keys", nil)
	listReq.Header.Set("Authorization", "Bearer "+token)
	listRec := httptest.NewRecorder()
	a.handleCompatKeys(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("compat list status=%d body=%s", listRec.Code, listRec.Body.String())
	}
	var items []map[string]any
	if err := json.Unmarshal(listRec.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || asString(items[0]["name"]) != "xhx-key" {
		t.Fatalf("scoped compat list = %+v", items)
	}

	createReq := httptest.NewRequest(http.MethodPost, "/api/keys", strings.NewReader(`{"name":"new-key"}`))
	createReq.Header.Set("Authorization", "Bearer "+token)
	createRec := httptest.NewRecorder()
	a.handleCompatKeys(createRec, createReq)
	if createRec.Code != http.StatusOK {
		t.Fatalf("compat create status=%d body=%s", createRec.Code, createRec.Body.String())
	}
	row, err := queryRowMap(db.Read(), "SELECT provider, service_backend FROM api_keys WHERE name = 'new-key'")
	if err != nil || row == nil {
		t.Fatalf("created key missing: %v", err)
	}
	if asString(row["provider"]) != "xhx" || asString(row["service_backend"]) != "xhx" {
		t.Fatalf("created key scope = %+v", row)
	}
}
