package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/config"
)

func TestCachedInferSettingsPatchAndReload(t *testing.T) {
	db := adminTestDB(t)
	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CachedInferPrecision != "high" || cfg.CachedInferMinCredits != 0 {
		t.Fatalf("defaults = %q %v, want high/0", cfg.CachedInferPrecision, cfg.CachedInferMinCredits)
	}
	a := &Admin{cfg: cfg, db: db}
	patch := func(values map[string]any) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"values": values})
		req := httptest.NewRequest(http.MethodPatch, "/admin/api/common/settings", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		a.patchSettings(rec, req, "u1")
		return rec
	}

	rec := patch(map[string]any{"cached_infer_precision": "standarD", "cached_infer_min_credits": 1.5})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH status=%d body=%s", rec.Code, rec.Body.String())
	}
	if cfg.CachedInferPrecision != "standard" || cfg.CachedInferMinCredits != 1.5 {
		t.Fatalf("applied = %q %v, want standard/1.5", cfg.CachedInferPrecision, cfg.CachedInferMinCredits)
	}

	fresh, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ApplyPersistedSettings(httptest.NewRequest(http.MethodGet, "/", nil).Context(), fresh, db)
	if fresh.CachedInferPrecision != "standard" || fresh.CachedInferMinCredits != 1.5 {
		t.Fatalf("reloaded = %q %v, want standard/1.5", fresh.CachedInferPrecision, fresh.CachedInferMinCredits)
	}

	if rec := patch(map[string]any{"cached_infer_precision": "fast"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid precision status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := patch(map[string]any{"cached_infer_min_credits": -1}); rec.Code != http.StatusBadRequest {
		t.Fatalf("negative min credits status=%d body=%s", rec.Code, rec.Body.String())
	}
}
