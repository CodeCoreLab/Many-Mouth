package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/config"
)

func TestStreamSmoothCommonSettingsPersistAndReload(t *testing.T) {
	db := adminTestDB(t)
	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.StreamSmooth {
		t.Fatal("stream_smooth must default to true")
	}
	a := &Admin{cfg: cfg, db: db}
	patch := func(v bool) map[string]any {
		body, _ := json.Marshal(map[string]any{"values": map[string]any{"stream_smooth": v}})
		req := httptest.NewRequest(http.MethodPatch, "/admin/api/common/settings", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		a.patchSettings(rec, req, "u1")
		if rec.Code != http.StatusOK {
			t.Fatalf("PATCH status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	out := patch(false)
	settings := out["settings"].(map[string]any)
	if settings["stream_smooth"] != false || cfg.StreamSmooth != false {
		t.Fatalf("expected applied false, got %#v cfg=%v", settings["stream_smooth"], cfg.StreamSmooth)
	}

	fresh, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !fresh.StreamSmooth {
		t.Fatal("fresh default should be true before ApplyPersistedSettings")
	}
	ApplyPersistedSettings(httptest.NewRequest(http.MethodGet, "/", nil).Context(), fresh, db)
	if fresh.StreamSmooth {
		t.Fatal("persisted stream_smooth=false was not reloaded")
	}

	out = patch(true)
	settings = out["settings"].(map[string]any)
	if settings["stream_smooth"] != true || cfg.StreamSmooth != true {
		t.Fatalf("expected applied true, got %#v", settings["stream_smooth"])
	}
}
