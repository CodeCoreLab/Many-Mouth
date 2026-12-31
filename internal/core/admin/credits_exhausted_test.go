package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae"
	"github.com/many-mouth/many-mouth/internal/core/config"
)

// 积分用尽停用账号（面板显示「用尽·仅签到」）：/credits 仍返回缓存余额，
// 签到自动状态也把它计入参与账号（与真正自动签到的口径一致）；手动停用账号仍然不显示余额。
func TestCreditsAndCheckinAutoIncludeCreditExhaustedAccount(t *testing.T) {
	db := adminTestDB(t)
	cfg := &config.Config{MasterKey: make([]byte, 32), CheckinAuto: true, CheckinAutoTime: "09:00,21:00", CheckinUngrouped: true}
	p := trae.NewProvider(cfg, db)
	a := &Admin{cfg: cfg, db: db, trae: p}
	ctx := context.Background()
	now := time.Now()
	future := now.Unix() + 7*86400
	if _, err := db.Write().Exec(
		"INSERT INTO accounts(id,user_id,label,status,status_reason,cooldown_until,concurrency_limit,model_requests_enabled,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?)",
		"acc1", "u1", "A", "disabled", "积分用尽", future, 2, 1, now.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Write().Exec(
		"INSERT INTO credit_balance(account_id,balance,spent,updated_at) VALUES(?,?,?,?)",
		"acc1", 0.0, 0, now.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Write().Exec(
		"INSERT INTO accounts(id,user_id,label,status,status_reason,cooldown_until,concurrency_limit,model_requests_enabled,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?)",
		"acc2", "u2", "B", "disabled", "手动停用", nil, 2, 1, now.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}

	payload, status, detail := a.allCredits(ctx, false, "", "")
	if status != 0 {
		t.Fatalf("allCredits status=%d detail=%s", status, detail)
	}
	items, _ := payload["accounts"].([]map[string]any)
	seen := map[string]float64{}
	for _, item := range items {
		seen[asString(item["account_id"])] = asFloat(item["balance"])
	}
	if _, ok := seen["acc1"]; !ok {
		t.Fatalf("credit exhausted account missing from /credits: %+v", items)
	}
	if _, ok := seen["acc2"]; ok {
		t.Fatalf("manual disabled account should stay out of /credits: %+v", items)
	}

	if err := db.SetSetting(ctx, "checkin_auto_state", `{"day":"`+now.Format("2006-01-02")+`","done":false,"last":null}`); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	a.handleCheckinAuto(rec, httptest.NewRequest(http.MethodGet, "/checkin/auto", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["eligible"] != float64(1) {
		t.Fatalf("eligible = %v, want 1", body["eligible"])
	}
	pending, _ := body["pending"].([]any)
	if len(pending) != 1 || pending[0] != "acc1" {
		t.Fatalf("pending = %v, want [acc1]", body["pending"])
	}
}
