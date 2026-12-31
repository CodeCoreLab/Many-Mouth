package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae"
	"github.com/many-mouth/many-mouth/internal/core/provider"
)

func TestModelsListAgentAndMergeToggles(t *testing.T) {
	cfg := testConfig()
	cfg.ModelsListAgent = true
	db := newTestDB(t)
	now := time.Now().Unix()
	entry := func(name string) map[string]any {
		return map[string]any{"config_name": name, "display_name": name, "provider_models": []any{name}}
	}
	payload := map[string]any{"fetched_at": now, "groups": map[string]any{
		"ide":  map[string]any{"models": []any{entry("both"), entry("ide-only")}},
		"solo": map[string]any{"models": []any{entry("both"), entry("solo-only")}},
	}}
	raw, _ := json.Marshal(payload)
	if _, err := db.Write().Exec("INSERT INTO model_catalog_snapshot(scope,payload,fetched_at,account_id) VALUES(?,?,?,?)", "ide", string(raw), now, "a1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Write().Exec("INSERT INTO accounts(id,user_id,label,status,concurrency_limit,model_requests_enabled,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)", "a1", "u1", "A", "active", 2, 1, now, now); err != nil {
		t.Fatal(err)
	}
	reg := provider.NewRegistry()
	if err := reg.Register(trae.NewProvider(cfg, db)); err != nil {
		t.Fatal(err)
	}
	g := New(cfg, db, reg, nil)
	mux := http.NewServeMux()
	g.Routes(mux)
	listIDs := func() map[string]bool {
		req := httptest.NewRequest("GET", "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer sk-static")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
		}
		var body struct{ Data []map[string]any }
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, m := range body.Data {
			id := m["id"].(string)
			if out[id] {
				t.Fatalf("duplicate id %s", id)
			}
			out[id] = true
		}
		return out
	}
	hasPrefix := func(ids map[string]bool, prefix string) int {
		n := 0
		for id := range ids {
			if strings.HasPrefix(id, prefix) {
				n++
			}
		}
		return n
	}

	ids := listIDs()
	if len(ids) != 6 || hasPrefix(ids, "agent-") != 2 {
		t.Fatalf("default 3 channels expected 6 ids, got %v", ids)
	}
	cfg.ModelsListAgent = false
	ids = listIDs()
	if len(ids) != 4 || hasPrefix(ids, "agent-") != 0 {
		t.Fatalf("models_list_agent=false should hide agent-, got %v", ids)
	}
	cfg.ModelsListAgent = true
	cfg.ModelsMergeChannels = true
	ids = listIDs()
	want := map[string]bool{"trae-both": true, "ide-ide-only": true, "solo-solo-only": true}
	if len(ids) != len(want) {
		t.Fatalf("merge expected %v, got %v", want, ids)
	}
	for id := range want {
		if !ids[id] {
			t.Fatalf("merge missing %s in %v", id, ids)
		}
	}
	cfg.ModelsListIDE = false
	ids = listIDs()
	if ids["ide-ide-only"] || !ids["trae-both"] || !ids["solo-solo-only"] {
		t.Fatalf("merge with ModelsListIDE=false mismatch: %v", ids)
	}
}
