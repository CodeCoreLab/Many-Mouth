package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/provider"
	"github.com/many-mouth/many-mouth/internal/core/security"
)

func TestServiceBackendFiltersModelsAndChat(t *testing.T) {
	cfg := testConfig()
	db := newTestDB(t)
	reg := provider.NewRegistry()
	mp := &mockProvider{id: "xhx", order: []string{"a1"}}
	if err := reg.Register(mp); err != nil {
		t.Fatal(err)
	}
	g := New(cfg, db, reg, nil)
	mux := http.NewServeMux()
	g.Routes(mux)

	now := time.Now().Unix()
	insertKey := func(id, token, serviceBackend string) {
		t.Helper()
		if _, err := db.Write().Exec(`INSERT INTO api_keys(id,name,key_hash,scopes,allowed_ips,service_backend,created_at,updated_at,disabled)
			VALUES(?,?,?,?,?,?,?,?,0)`, id, id, security.HashToken(token), "chat,models", "", serviceBackend, now, now); err != nil {
			t.Fatalf("insert key: %v", err)
		}
	}
	insertKey("kx", "sk-xhx-only", "xhx")
	insertKey("kb", "sk-buddy-only", "buddy")
	insertKey("ka", "sk-all", "")

	listModels := func(token string) []map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("models status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Data []map[string]any `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Data
	}

	models := listModels("sk-xhx-only")
	if len(models) == 0 {
		t.Fatal("xhx key should see xhx models")
	}
	for _, item := range models {
		if item["provider"] != "xhx" {
			t.Fatalf("xhx key saw other provider model: %+v", item)
		}
	}
	if got := listModels("sk-buddy-only"); len(got) != 0 {
		t.Fatalf("buddy key should see no models when only xhx is registered: %+v", got)
	}
	if got := listModels("sk-all"); len(got) == 0 || got[0]["provider"] != "xhx" {
		t.Fatalf("default key should see all provider models: %+v", got)
	}

	chat := func(token, model string) *httptest.ResponseRecorder {
		t.Helper()
		body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := chat("sk-xhx-only", "xhx/test"); rec.Code != http.StatusOK {
		t.Fatalf("xhx key chat should succeed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := chat("sk-buddy-only", "xhx/test"); rec.Code != http.StatusForbidden {
		t.Fatalf("buddy key calling xhx should be forbidden: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := chat("sk-all", "xhx/test"); rec.Code != http.StatusOK {
		t.Fatalf("default key chat should succeed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	post := func(path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	messagesBody := `{"model":"xhx/test","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	if rec := post("/v1/messages", "sk-buddy-only", messagesBody); rec.Code != http.StatusForbidden {
		t.Fatalf("buddy key calling anthropic xhx should be forbidden: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := post("/v1/messages", "sk-xhx-only", messagesBody); rec.Code != http.StatusOK {
		t.Fatalf("xhx key anthropic chat should succeed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	responsesBody := `{"model":"xhx/test","input":"hi"}`
	if rec := post("/v1/responses", "sk-buddy-only", responsesBody); rec.Code != http.StatusForbidden {
		t.Fatalf("buddy key calling responses xhx should be forbidden: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := post("/v1/responses", "sk-xhx-only", responsesBody); rec.Code != http.StatusOK {
		t.Fatalf("xhx key responses chat should succeed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	mediaBody := `{"model":"xhx/test","prompt":"cat"}`
	if rec := post("/v1/images/generations", "sk-xhx-only", mediaBody); rec.Code != http.StatusForbidden {
		t.Fatalf("xhx key calling trae-only media should be forbidden: status=%d body=%s", rec.Code, rec.Body.String())
	}
}
