package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
)

// TestGlobalUsageEndpointsForBuddyProvider 固定 provider=buddy 时全局用量接口的按后端口径：
// 模型 / 密钥排行与合计只统计该后端，live.by_provider 始终带有 buddy 一项，趋势合计同样只看该后端。
func TestGlobalUsageEndpointsForBuddyProvider(t *testing.T) {
	db := adminTestDB(t)
	a := &Admin{cfg: &config.Config{}, db: db}
	now := time.Now().Unix()
	for _, spec := range []struct {
		provider, model string
		tokens          int64
	}{
		{"buddy", "buddy-fake-m1", 500},
		{"trae", "ide-fake-m1", 100},
	} {
		if _, err := db.Write().Exec(`INSERT INTO usage_events(request_id,api_key_id,provider,model,endpoint,status,prompt_tokens,completion_tokens,total_tokens,cached_tokens,credits,billing_ok,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			"req-"+spec.provider, "k-fake", spec.provider, spec.model, "/v1/chat/completions", 200, spec.tokens-200, 200, spec.tokens, 50, 1.0, 1, now); err != nil {
			t.Fatal(err)
		}
	}

	rec := httptest.NewRecorder()
	a.handleUsageOverview(rec, httptest.NewRequest(http.MethodGet, "/admin/api/usage/overview?range=day&provider=buddy", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("overview status=%d body=%s", rec.Code, rec.Body.String())
	}
	var overview struct {
		ByModel []map[string]any `json:"by_model"`
		ByKey   []map[string]any `json:"by_key"`
		Totals  map[string]any   `json:"breakdown_totals"`
		Live    struct {
			ByProvider map[string]map[string]any `json:"by_provider"`
		} `json:"live"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &overview); err != nil {
		t.Fatal(err)
	}
	// 用量页直接读取 live.by_provider["buddy"]，这一项必须始终存在且字段齐全。
	live, ok := overview.Live.ByProvider["buddy"]
	if !ok {
		t.Fatalf("live.by_provider has no buddy entry: %v", overview.Live.ByProvider)
	}
	for _, key := range []string{"active", "limit", "accounts", "models", "avg_tokens_per_second"} {
		if _, ok := live[key].(float64); !ok {
			t.Fatalf("live.by_provider.buddy.%s = %#v, want a number", key, live[key])
		}
	}
	if len(overview.ByModel) != 1 || overview.ByModel[0]["id"] != "buddy-fake-m1" || overview.ByModel[0]["tokens"] != float64(500) {
		t.Fatalf("by_model = %v, want only the buddy row", overview.ByModel)
	}
	if len(overview.ByKey) != 1 || overview.ByKey[0]["tokens"] != float64(500) {
		t.Fatalf("by_key = %v, want only the buddy row", overview.ByKey)
	}
	if overview.Totals["tokens"] != float64(500) || overview.Totals["requests"] != float64(1) {
		t.Fatalf("breakdown_totals = %v, want the buddy row only", overview.Totals)
	}

	rec = httptest.NewRecorder()
	a.handleUsageTrend(rec, httptest.NewRequest(http.MethodGet, "/admin/api/usage/trend?range=month&provider=buddy", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("trend status=%d body=%s", rec.Code, rec.Body.String())
	}
	var trend struct {
		Series []map[string]any `json:"series"`
		Totals map[string]any   `json:"totals"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &trend); err != nil {
		t.Fatal(err)
	}
	if trend.Totals["tokens"] != float64(500) || trend.Totals["prompt_tokens"] != float64(300) ||
		trend.Totals["completion_tokens"] != float64(200) || trend.Totals["requests"] != float64(1) || trend.Totals["billed_count"] != float64(1) {
		t.Fatalf("trend totals = %v, want the buddy row only", trend.Totals)
	}
	if len(trend.Series) == 0 {
		t.Fatalf("trend series is empty: %v", trend.Series)
	}
	if last := trend.Series[len(trend.Series)-1]; last["tokens"] != float64(500) {
		t.Fatalf("today's trend point = %v, want the buddy row", last)
	}
}
