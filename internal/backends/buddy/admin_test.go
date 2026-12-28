package buddy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/adminapi"
)

// TestBuddyAdminHandlerModels 覆盖 Buddy 管理接口：中转配置接口已删除（/config 返回 404），
// 模型接口在有原生账号时返回内置目录及其元数据。
func TestBuddyAdminHandlerModels(t *testing.T) {
	p, db := newStatsTestProvider(t)
	h := p.AdminHandler(adminapi.Deps{DB: db, Cfg: p.cfg})
	// 中转配置入口已删除。
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/config", strings.NewReader(`{"base_url":"https://buddy.example"}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("PATCH /config must be 404, got %d body=%s", rec.Code, rec.Body.String())
	}
	// 没有原生账号时模型列表为空。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /models status=%d body=%s", rec.Code, rec.Body.String())
	}
	var empty struct {
		OK     bool             `json:"ok"`
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &empty); err != nil || !empty.OK || len(empty.Models) != 0 {
		t.Fatalf("models without accounts = %+v (%v)", empty, err)
	}
	// 有原生账号后返回内置目录与元数据（模型 ID 带 buddy- 前缀）。
	seedAccount(t, p, "u-models", "http://example.invalid")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /models status=%d body=%s", rec.Code, rec.Body.String())
	}
	raw := rec.Body.String()
	for _, want := range []string{`"id":"buddy-glm-5.3"`, `"context_window":1000000`, `"max_output":64000`, `"usage_cost":0.69`} {
		if !strings.Contains(raw, want) {
			t.Fatalf("GET models missing %s: %s", want, raw)
		}
	}
}
