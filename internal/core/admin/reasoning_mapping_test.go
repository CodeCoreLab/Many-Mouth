package admin

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestAdminModelReasoningMapping(t *testing.T) {
	m := model.Model{
		ID:                    "m",
		ReasoningLevels:       []string{"light", "high", "extra_high"},
		DefaultReasoningLevel: "extra_high",
	}
	mapped := adminModelFromModel("trae", "/", m, true)
	levels := mapped["reasoning_levels"].([]string)
	if len(levels) != 3 || levels[0] != "low" || levels[1] != "high" || levels[2] != "max" {
		t.Fatalf("mapped levels = %v", levels)
	}
	if mapped["default_reasoning_level"] != "max" {
		t.Fatalf("mapped default = %v", mapped["default_reasoning_level"])
	}
	raw := adminModelFromModel("trae", "/", m, false)
	rawLevels := raw["reasoning_levels"].([]string)
	if len(rawLevels) != 3 || rawLevels[0] != "light" || rawLevels[2] != "extra_high" {
		t.Fatalf("raw levels = %v", rawLevels)
	}
}

func TestAdminLogsReasoningMapping(t *testing.T) {
	db := adminTestDB(t)
	now := time.Now().Unix()
	for i, effort := range []string{"light", "high", "extra_high"} {
		if _, err := db.Write().Exec(`INSERT INTO usage_events(request_id,model,endpoint,status,reasoning_effort,created_at) VALUES(?,?,?,?,?,?)`,
			"r"+effort, "m", "/v1/chat/completions", 200, effort, now+int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	fetch := func(enabled bool) map[string]string {
		a := &Admin{cfg: &config.Config{ReasoningMapping: enabled}, db: db}
		req := httptest.NewRequest("GET", "/admin/api/logs?range=1d", nil)
		rec := httptest.NewRecorder()
		a.handleLogs(rec, req)
		if rec.Code != 200 {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var body struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, item := range body.Items {
			out[asString(item["request_id"])] = asString(item["reasoning_effort"])
		}
		return out
	}
	mapped := fetch(true)
	if mapped["rlight"] != "low" || mapped["rhigh"] != "high" || mapped["rextra_high"] != "max" {
		t.Fatalf("mapped logs = %v", mapped)
	}
	raw := fetch(false)
	if raw["rlight"] != "light" || raw["rextra_high"] != "extra_high" {
		t.Fatalf("raw logs = %v", raw)
	}
}
