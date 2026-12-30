package account

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestExchangeRefreshTokenNativeUsesOldAccessTokenHeader(t *testing.T) {
	device := BuildDevice("3.4.42", "3.4.42", "20250325", "web-t2", "83DG")
	var gotHeader string
	var gotUA, gotAppVersion, gotNeptune string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("x-cloudide-token")
		gotUA = r.Header.Get("User-Agent")
		gotAppVersion = r.Header.Get("app-version")
		gotNeptune = r.Header.Get("x-neptune")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"Result":{"Token":"access-new","RefreshToken":"refresh-2","TokenExpireAt":1900000000,"RefreshExpireAt":1900000000}}`)
	}))
	defer srv.Close()
	res, err := ExchangeRefreshToken(context.Background(), "refresh-1", ExchangeOptions{
		ClientID: DefaultClientID, UserID: "u1", Host: srv.URL, AccessToken: "old-access",
		Device: &device, PrivateKeyPEM: device.PrivateKeyPEM, IDEVersion: "3.4.42",
		UseDeviceInfo: true, HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("ExchangeRefreshToken: %v", err)
	}
	if gotHeader != "old-access" {
		t.Fatalf("x-cloudide-token = %q, want old-access", gotHeader)
	}
	if gotBody["RefreshToken"] != "refresh-1" {
		t.Fatalf("body RefreshToken = %#v, want refresh-1", gotBody["RefreshToken"])
	}
	if gotUA != "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) TraeCN/1.107.1 Chrome/142.0.7444.235 Electron/39.2.7 Safari/537.36" || gotAppVersion != "3.4.42" || gotNeptune != "-11|50:51:59:00:09" {
		t.Fatalf("native refresh headers UA=%q app-version=%q x-neptune=%q", gotUA, gotAppVersion, gotNeptune)
	}
	if res.Endpoint != "native" || res.Token != "access-new" {
		t.Fatalf("result = %+v", res)
	}
}

func TestRefresherSyncsUserInfoAfterRefresh(t *testing.T) {
	st := round4Store(t)
	ctx := context.Background()
	device := BuildDevice("3.4.42", "3.4.42", "20250325", "web-sync", "83DG")
	var exchangeHeader string
	var userInfoHeader string
	var userInfoHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/trae/api/v3/oauth/ExchangeToken":
			exchangeHeader = r.Header.Get("x-cloudide-token")
			_, _ = io.WriteString(w, `{"Result":{"Token":"new-token","RefreshToken":"refresh-2","TokenExpireAt":1900000000,"RefreshExpireAt":1900000000}}`)
		case "/cloudide/api/v3/trae/GetUserInfo":
			userInfoHits.Add(1)
			userInfoHeader = r.Header.Get("x-cloudide-token")
			_, _ = io.WriteString(w, `{"Result":{"ScreenName":"alice","AvatarUrl":"https://example.com/a.png","Plan":"Pro","UserTag":"vip","StoreRegion":"SG"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	rec, _, err := st.AddManual(ctx, ManualAccount{
		UserID: "user-sync", Token: "old-token", RefreshToken: "refresh-1", Host: srv.URL,
		TokenExpiresAt: time.Now().Unix() - 10, Device: &device,
	})
	if err != nil {
		t.Fatalf("AddManual: %v", err)
	}
	ref := NewRefresherWithOptions(st, RefresherOptions{
		HTTPClient: srv.Client(), Enabled: true, UseDeviceInfo: true,
		AppVersion: "3.4.42", IDVersion: "3.4.42", ClientID: DefaultClientID,
	})
	res, err := ref.RefreshIgnoringEnabled(ctx, rec.ID, true)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if !res.OK || res.Endpoint != "native" {
		t.Fatalf("refresh result = %+v", res)
	}
	if exchangeHeader != "old-token" {
		t.Fatalf("ExchangeToken x-cloudide-token = %q, want old-token", exchangeHeader)
	}
	if userInfoHits.Load() != 1 || userInfoHeader != "new-token" {
		t.Fatalf("GetUserInfo hits=%d header=%q", userInfoHits.Load(), userInfoHeader)
	}
	got, err := st.Get(ctx, rec.ID)
	if err != nil || got == nil {
		t.Fatalf("Get: %v %v", got, err)
	}
	if got.Username != "alice" || got.AvatarURL != "https://example.com/a.png" || got.Plan != "Pro" {
		t.Fatalf("profile not updated: %+v", got)
	}
	if got.UserTag != "vip" || got.StoreRegion != "SG" {
		t.Fatalf("user meta not updated: %+v", got)
	}
	secrets, err := st.Secrets(ctx, rec.ID)
	if err != nil || secrets.Token != "new-token" {
		t.Fatalf("secrets = %+v err=%v", secrets, err)
	}
}

func TestRefresherIgnoresUserInfoFailure(t *testing.T) {
	st := round4Store(t)
	ctx := context.Background()
	device := BuildDevice("3.4.42", "3.4.42", "20250325", "web-fail", "83DG")
	var userInfoHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/trae/api/v3/oauth/ExchangeToken":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Result":{"Token":"new-token-2","RefreshToken":"refresh-3","TokenExpireAt":1900000000,"RefreshExpireAt":1900000000}}`)
		case "/cloudide/api/v3/trae/GetUserInfo":
			userInfoHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "boom")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	rec, _, err := st.AddManual(ctx, ManualAccount{
		UserID: "user-fail", Token: "old-token", RefreshToken: "refresh-1", Host: srv.URL,
		TokenExpiresAt: time.Now().Unix() - 10, Device: &device,
	})
	if err != nil {
		t.Fatalf("AddManual: %v", err)
	}
	ref := NewRefresherWithOptions(st, RefresherOptions{
		HTTPClient: srv.Client(), Enabled: true, UseDeviceInfo: true,
		AppVersion: "3.4.42", IDVersion: "3.4.42", ClientID: DefaultClientID,
	})
	res, err := ref.RefreshIgnoringEnabled(ctx, rec.ID, true)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if !res.OK || res.Endpoint != "native" {
		t.Fatalf("refresh must succeed when GetUserInfo fails: %+v", res)
	}
	if userInfoHits.Load() != 1 {
		t.Fatalf("GetUserInfo hits = %d, want 1", userInfoHits.Load())
	}
	secrets, err := st.Secrets(ctx, rec.ID)
	if err != nil || secrets.Token != "new-token-2" {
		t.Fatalf("secrets = %+v err=%v", secrets, err)
	}
	got, err := st.Get(ctx, rec.ID)
	if err != nil || got == nil || got.Status != StatusActive {
		t.Fatalf("account = %+v err=%v", got, err)
	}
}

func TestParseUserInfoProfileRegionFallback(t *testing.T) {
	p := parseUserInfoProfile(map[string]any{"MigrateToSG": true, "UserTag": "t1"})
	if p.StoreRegion != "SG" || p.UserTag != "t1" {
		t.Fatalf("MigrateToSG profile = %+v", p)
	}
	p2 := parseUserInfoProfile(map[string]any{"StoreCountry": "US", "UserInfo": map[string]any{"ScreenName": "bob"}})
	if p2.StoreRegion != "US" || p2.StoreCountry != "US" || p2.Username != "bob" {
		t.Fatalf("StoreCountry profile = %+v", p2)
	}
}
