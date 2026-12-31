package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHandlePoolOrderReordersTraePools(t *testing.T) {
	db := adminTestDB(t)
	now := time.Now().Unix()
	for i, id := range []string{"p1", "p2", "p3"} {
		if _, err := db.Write().Exec(
			"INSERT INTO account_pools(id,name,sort_order,created_at,updated_at,provider) VALUES(?,?,?,?,?,'trae')",
			id, id, i, now, now); err != nil {
			t.Fatal(err)
		}
	}
	a := &Admin{db: db}
	req := httptest.NewRequest(http.MethodPost, "/admin/api/pools/order", strings.NewReader(`{"ids":["p3","p1"]}`))
	rec := httptest.NewRecorder()
	a.handlePoolOrder(rec, req, "tester")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Order []string `json:"order"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	want := []string{"p3", "p1", "p2"}
	if strings.Join(resp.Order, ",") != strings.Join(want, ",") {
		t.Fatalf("order=%v want %v", resp.Order, want)
	}
	rows, err := queryRowsMap(db.Read(), "SELECT id FROM account_pools WHERE COALESCE(NULLIF(provider, ''), 'trae') = 'trae' ORDER BY sort_order ASC, created_at ASC")
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(rows))
	for _, row := range rows {
		got = append(got, asString(row["id"]))
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("db order=%v want %v", got, want)
	}
}

func TestPoolDisableMode(t *testing.T) {
	cases := []struct {
		row  map[string]any
		want string
	}{
		{map[string]any{"disabled": int64(0)}, ""},
		{map[string]any{"disabled": int64(1)}, "checkin_only"},
		{map[string]any{"disabled": int64(1), "disable_mode": "checkin_only"}, "checkin_only"},
		{map[string]any{"disabled": int64(1), "disable_mode": "full"}, "full"},
		{map[string]any{"disabled": int64(0), "disable_mode": "full"}, ""},
	}
	for _, c := range cases {
		if got := poolDisableMode(c.row); got != c.want {
			t.Fatalf("poolDisableMode(%v)=%q want %q", c.row, got, c.want)
		}
	}
}

func TestPoolDisabled(t *testing.T) {
	db := adminTestDB(t)
	now := time.Now().Unix()
	if _, err := db.Write().Exec(
		"INSERT INTO account_pools(id,name,sort_order,created_at,updated_at,provider,disabled) VALUES(?,?,?,?,?,'trae',1)",
		"p1", "p1", 0, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Write().Exec(
		"INSERT INTO account_pools(id,name,sort_order,created_at,updated_at,provider,disabled) VALUES(?,?,?,?,?,'trae',0)",
		"p2", "p2", 1, now, now); err != nil {
		t.Fatal(err)
	}
	a := &Admin{db: db}
	ctx := context.Background()
	if !a.poolDisabled(ctx, "p1") {
		t.Fatal("p1 should be disabled")
	}
	if a.poolDisabled(ctx, "p2") || a.poolDisabled(ctx, "") || a.poolDisabled(ctx, "missing") {
		t.Fatal("only p1 should be disabled")
	}
}
