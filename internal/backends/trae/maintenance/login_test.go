package maintenance

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
)

func TestLoginMaintenanceJobMarksInvalidAndLogs(t *testing.T) {
	db := newMaintTestDB(t)
	accounts, okRec := addMaintAccount(t, db, "user-ok")
	_, badRec := addMaintAccount(t, db, "user-bad")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cloudide/api/v3/trae/CheckLogin" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("x-cloudide-token") == "tok-user-bad" {
			_, _ = io.WriteString(w, `{"ResponseMetadata":{"Error":{"Code":"20101","Message":"refresh token invalid"}},"Result":{"IsLogin":true}}`)
			return
		}
		_, _ = io.WriteString(w, `{"Result":{"IsLogin":true}}`)
	}))
	defer server.Close()
	for _, id := range []string{okRec.ID, badRec.ID} {
		if _, err := db.Write().ExecContext(context.Background(), "UPDATE accounts SET host = ? WHERE id = ?", server.URL, id); err != nil {
			t.Fatalf("update host: %v", err)
		}
	}
	cfg := &config.Config{TraeAuthHost: server.URL, IDEVersion: "3.4.38"}
	m := NewAccountMaintenance(cfg, db, accounts, nil, server.Client())
	summary := m.Run(context.Background(), "login", "manual", nil)
	if summary["total"] != 2 || summary["ok"] != 1 || summary["failed"] != 1 {
		t.Fatalf("summary = %#v", summary)
	}
	okLatest, _ := accounts.Get(context.Background(), okRec.ID)
	if okLatest == nil || okLatest.Status != account.StatusActive {
		t.Fatalf("ok account status = %#v", okLatest)
	}
	badLatest, _ := accounts.Get(context.Background(), badRec.ID)
	if badLatest == nil || badLatest.Status != account.StatusRelogin {
		t.Fatalf("bad account status = %#v", badLatest)
	}
	events, err := accounts.Events(context.Background(), badRec.ID, 10, 0, "")
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	found := false
	for _, ev := range events {
		if ev.Event == "login_check_failed" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing login_check_failed event: %#v", events)
	}
	slots := m.Slots(context.Background(), "login")
	if len(slots) != 1 || slots[0] != "09:30" {
		t.Fatalf("login slots = %#v", slots)
	}
}
