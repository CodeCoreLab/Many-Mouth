package admin

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
)

func TestAdminLogsReturnsContextCompacted(t *testing.T) {
	db := adminTestDB(t)
	a := &Admin{cfg: &config.Config{}, db: db}
	now := time.Now().Unix()
	if _, err := db.Write().Exec("INSERT INTO usage_events(request_id, model, prompt_tokens, context_window, context_compacted, status, created_at) VALUES(?,?,?,?,?,?,?)",
		"req-cc-1", "ide-m1", 110983, 1000000, 1, 200, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Write().Exec("INSERT INTO usage_events(request_id, model, prompt_tokens, context_window, status, created_at) VALUES(?,?,?,?,?,?)",
		"req-cc-0", "ide-m1", 694154, 1000000, 200, now); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/admin/trae/logs?range=1d&limit=50", nil)
	a.handleLogs(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("json: %v", err)
	}
	seen := map[string]bool{}
	for _, it := range body.Items {
		rid, _ := it["request_id"].(string)
		if rid == "req-cc-1" || rid == "req-cc-0" {
			seen[rid] = true
			got, _ := it["context_compacted"].(bool)
			want := rid == "req-cc-1"
			if got != want {
				t.Fatalf("%s context_compacted=%v, want %v", rid, got, want)
			}
		}
	}
	if !seen["req-cc-1"] || !seen["req-cc-0"] {
		t.Fatalf("expected both log rows in response, seen=%v items=%d", seen, len(body.Items))
	}
}
