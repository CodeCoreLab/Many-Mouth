package buddy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func adminJSON(t *testing.T, h http.Handler, method, target, body string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	h.ServeHTTP(rec, httptest.NewRequest(method, target, reader))
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestPoolsCRUDAndAccountMembership(t *testing.T) {
	p, db, deps := newAuthTestProvider(t, "http://example.invalid")
	ctx := context.Background()
	seedAccount(t, p, "u-pool", "http://example.invalid")
	h := p.AdminHandler(deps)

	if code, body := adminJSON(t, h, http.MethodGet, "/pools", ""); code != http.StatusOK || len(body["pools"].([]any)) != 0 {
		t.Fatalf("initial pools: code=%d body=%v", code, body)
	}
	code, body := adminJSON(t, h, http.MethodPost, "/pools", `{"name":"主池","note":"测试"}`)
	if code != http.StatusOK {
		t.Fatalf("create pool: code=%d body=%v", code, body)
	}
	pool := body["pool"].(map[string]any)
	poolID, _ := pool["id"].(string)
	// 新建的账号池默认参与自动签到，与 trae 一致。
	if poolID == "" || pool["provider"] != "buddy" || pool["name"] != "主池" || pool["checkin_enabled"] != true {
		t.Fatalf("unexpected pool payload: %v", pool)
	}
	// 自动签到开关：关掉后列表与单次响应都返回 false，重新打开后恢复。
	if code, body := adminJSON(t, h, http.MethodPatch, "/pools/"+poolID, `{"checkin_enabled":false}`); code != http.StatusOK {
		t.Fatalf("disable pool checkin: code=%d body=%v", code, body)
	} else if pool := body["pool"].(map[string]any); pool["checkin_enabled"] != false {
		t.Fatalf("pool checkin_enabled = %v", pool["checkin_enabled"])
	}
	if code, body := adminJSON(t, h, http.MethodGet, "/pools", ""); code != http.StatusOK {
		t.Fatalf("list pools: %d", code)
	} else if pool := body["pools"].([]any)[0].(map[string]any); pool["checkin_enabled"] != false {
		t.Fatalf("pool list checkin_enabled = %v", pool["checkin_enabled"])
	}
	if code, body := adminJSON(t, h, http.MethodPatch, "/pools/"+poolID, `{"checkin_enabled":true}`); code != http.StatusOK {
		t.Fatalf("enable pool checkin: code=%d body=%v", code, body)
	} else if pool := body["pool"].(map[string]any); pool["checkin_enabled"] != true {
		t.Fatalf("pool checkin_enabled = %v", pool["checkin_enabled"])
	}
	// 开关不是布尔值时整次修改都不生效。
	if code, _ := adminJSON(t, h, http.MethodPatch, "/pools/"+poolID, `{"checkin_enabled":"no","name":"不该改名"}`); code != http.StatusBadRequest {
		t.Fatalf("non-boolean checkin_enabled should be rejected, got %d", code)
	}
	if code, _ := adminJSON(t, h, http.MethodPost, "/pools", `{"name":"主池"}`); code != http.StatusBadRequest {
		t.Fatalf("duplicate name should be rejected, got %d", code)
	}
	if code, _ := adminJSON(t, h, http.MethodPost, "/pools", `{"name":"  "}`); code != http.StatusBadRequest {
		t.Fatalf("empty name should be rejected, got %d", code)
	}

	// 账号移入不存在的池会被拒绝；移入存在的池后，列表与账号页都能看到归属。
	if code, _ := adminJSON(t, h, http.MethodPatch, "/accounts/u-pool", `{"pool_id":"pool_missing"}`); code != http.StatusBadRequest {
		t.Fatalf("moving into a missing pool should be rejected, got %d", code)
	}
	if code, body := adminJSON(t, h, http.MethodPatch, "/accounts/u-pool", `{"pool_id":"`+poolID+`"}`); code != http.StatusOK {
		t.Fatalf("move account: code=%d body=%v", code, body)
	} else if account := body["account"].(map[string]any); account["pool_id"] != poolID {
		t.Fatalf("account pool_id = %v", account["pool_id"])
	}
	if code, body := adminJSON(t, h, http.MethodGet, "/pools", ""); code != http.StatusOK {
		t.Fatalf("list pools: %d", code)
	} else if pool := body["pools"].([]any)[0].(map[string]any); pool["account_count"] != float64(1) || pool["key_count"] != float64(0) {
		t.Fatalf("unexpected pool counts: %v", pool)
	}
	if rec, _ := p.accounts.Get(ctx, "u-pool"); rec == nil || rec.PoolID != poolID {
		t.Fatalf("account pool not persisted: %+v", rec)
	}

	// 仍有密钥引用这个池时不能删除。
	if _, err := db.Write().ExecContext(ctx,
		`INSERT INTO api_keys(id, name, key_hash, provider, service_backend, pool_id, created_at, updated_at)
		 VALUES('k-1', 'k', 'hash-k-1', 'buddy', 'buddy', ?, 1, 1)`, poolID); err != nil {
		t.Fatalf("insert key: %v", err)
	}
	if code, body := adminJSON(t, h, http.MethodGet, "/pools", ""); code != http.StatusOK {
		t.Fatalf("list pools: %d", code)
	} else if pool := body["pools"].([]any)[0].(map[string]any); pool["key_count"] != float64(1) {
		t.Fatalf("unexpected key count: %v", pool)
	}
	if code, _ := adminJSON(t, h, http.MethodDelete, "/pools/"+poolID, ""); code != http.StatusConflict {
		t.Fatalf("deleting a pool used by keys should conflict, got %d", code)
	}
	if _, err := db.Write().ExecContext(ctx, "DELETE FROM api_keys WHERE id = 'k-1'"); err != nil {
		t.Fatalf("delete key: %v", err)
	}

	// 改名后删除：池里的账号被移出，不会留下悬空的归属。
	if code, body := adminJSON(t, h, http.MethodPatch, "/pools/"+poolID, `{"name":"改名"}`); code != http.StatusOK {
		t.Fatalf("rename pool: code=%d body=%v", code, body)
	} else if pool := body["pool"].(map[string]any); pool["name"] != "改名" {
		t.Fatalf("pool name not updated: %v", pool)
	}
	if code, body := adminJSON(t, h, http.MethodDelete, "/pools/"+poolID, ""); code != http.StatusOK {
		t.Fatalf("delete pool: code=%d body=%v", code, body)
	}
	if rec, _ := p.accounts.Get(ctx, "u-pool"); rec == nil || rec.PoolID != "" {
		t.Fatalf("account should leave the deleted pool: %+v", rec)
	}
	if code, body := adminJSON(t, h, http.MethodGet, "/pools", ""); code != http.StatusOK || len(body["pools"].([]any)) != 0 {
		t.Fatalf("pools after delete: code=%d body=%v", code, body)
	}
	if code, _ := adminJSON(t, h, http.MethodPatch, "/pools/"+poolID, `{"name":"x"}`); code != http.StatusNotFound {
		t.Fatalf("patching a deleted pool should be 404, got %d", code)
	}
}
