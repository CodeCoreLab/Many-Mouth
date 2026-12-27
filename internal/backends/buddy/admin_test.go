package buddy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

func TestBuddyAdminHandlerConfig(t *testing.T) {
	t.Setenv("BUDDY_BASE_URL", "")
	t.Setenv("BUDDY_MODELS", "b0")
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	p := New(nil, db).(*Provider)
	h := p.AdminHandler(adminapi.Deps{DB: db})
	// 手填模型的 ID 不要以 buddy- 开头，否则会被当成已带前缀。
	req := httptest.NewRequest(http.MethodPatch, "/config", strings.NewReader(`{"base_url":"https://buddy.example","api_key":"k-buddy","models":["m-extra"]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH config status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["provider"] != "buddy" || body["configured"] != true {
		t.Fatalf("unexpected payload: %+v", body)
	}
	snap := p.ConfigSnapshot()
	if snap.BaseURL != "https://buddy.example" || snap.APIKey != "k-buddy" || len(snap.Models) != 1 || snap.Models[0] != "m-extra" {
		t.Fatalf("provider config mismatch: %+v", snap)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/models", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"id":"buddy-m-extra"`) {
		t.Fatalf("GET models status=%d body=%s", rec.Code, rec.Body.String())
	}
	// 手填模型之外，管理接口还要返回内置目录及其元数据。
	raw := rec.Body.String()
	for _, want := range []string{`"id":"buddy-glm-5.3"`, `"context_window":1000000`, `"max_output":64000`, `"usage_cost":0.69`} {
		if !strings.Contains(raw, want) {
			t.Fatalf("GET models missing %s: %s", want, raw)
		}
	}
}
