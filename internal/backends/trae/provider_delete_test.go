package trae

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
)

func TestDeleteAccountRevokesRefreshToken(t *testing.T) {
	db := newTestDB(t)
	var gotPath, gotToken string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cloudide/api/v3/trae/oauth/ClearRefreshToken" {
			http.NotFound(w, r)
			return
		}
		gotPath = r.URL.Path
		gotToken = r.Header.Get("x-cloudide-token")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0}`)
	}))
	defer srv.Close()
	cfg := &config.Config{TraeAuthHost: srv.URL}
	p := newTestProvider(t, cfg, db)
	rec := addTestAccount(t, p, "user-del", 0)
	if _, err := db.Write().ExecContext(context.Background(), "UPDATE accounts SET host = ? WHERE id = ?", srv.URL, rec.ID); err != nil {
		t.Fatalf("update host: %v", err)
	}
	if err := p.DeleteAccount(context.Background(), rec.ID, "admin"); err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}
	if gotPath == "" || gotToken != "tok-user-del" {
		t.Fatalf("ClearRefreshToken not called: path=%q token=%q", gotPath, gotToken)
	}
	if gotBody["PlatformCode"] != "TRAE" || gotBody["ClientID"] != account.DefaultClientID {
		t.Fatalf("ClearRefreshToken body = %#v", gotBody)
	}
	if gone, err := p.GetAccount(context.Background(), rec.ID); err != nil || gone != nil {
		t.Fatalf("account still exists: %#v err=%v", gone, err)
	}
}
