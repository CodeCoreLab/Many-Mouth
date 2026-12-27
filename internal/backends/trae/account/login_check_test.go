package account

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCheckLoginInvalidHFCode(t *testing.T) {
	var gotPath, gotToken string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotToken = r.Header.Get("x-cloudide-token")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ResponseMetadata":{"Error":{"Code":"20403","Message":"device not match"}},"Result":{"IsLogin":true}}`)
	}))
	defer srv.Close()
	res, err := CheckLogin(context.Background(), "tok-1", LoginCheckOptions{Host: srv.URL, IDEVersion: "3.4.38", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("CheckLogin: %v", err)
	}
	if res.Valid || res.ErrorCode != "20403" {
		t.Fatalf("result = %+v, want invalid 20403", res)
	}
	if gotPath != "/cloudide/api/v3/trae/CheckLogin" || gotToken != "tok-1" {
		t.Fatalf("path=%q token=%q", gotPath, gotToken)
	}
	if gotBody["IDEVersion"] != "3.4.38" || gotBody["ReqSource"] != "IDE" || gotBody["GetAIPayHost"] != true {
		t.Fatalf("body = %#v", gotBody)
	}
}

func TestCheckLoginIsLoginAndMigrate(t *testing.T) {
	cases := []struct {
		body        string
		valid       bool
		migrateToSG bool
	}{
		{`{"Result":{"IsLogin":false,"MigrateToSG":true}}`, false, true},
		{`{"Result":{"IsLogin":true,"MigrateToSG":true}}`, true, true},
		{`{"Result":{}}`, true, false},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, tc.body)
		}))
		res, err := CheckLogin(context.Background(), "tok", LoginCheckOptions{Host: srv.URL, HTTPClient: srv.Client()})
		srv.Close()
		if err != nil {
			t.Fatalf("CheckLogin(%s): %v", tc.body, err)
		}
		if res.Valid != tc.valid || res.MigrateToSG != tc.migrateToSG {
			t.Fatalf("body=%s result=%+v want valid=%v migrate=%v", tc.body, res, tc.valid, tc.migrateToSG)
		}
	}
}

func TestClearRefreshTokenRequest(t *testing.T) {
	var gotPath, gotToken string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotToken = r.Header.Get("x-cloudide-token")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0}`)
	}))
	defer srv.Close()
	err := ClearRefreshToken(context.Background(), "refresh-1", ClearRefreshTokenOptions{
		Host: srv.URL, DeviceID: "dev-1", MachineID: "machine-1", HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("ClearRefreshToken: %v", err)
	}
	if gotPath != "/cloudide/api/v3/trae/oauth/ClearRefreshToken" || gotToken != "refresh-1" {
		t.Fatalf("path=%q token=%q", gotPath, gotToken)
	}
	if gotBody["ClientID"] != DefaultClientID || gotBody["DeviceID"] != "dev-1" || gotBody["MachineID"] != "machine-1" || gotBody["PlatformCode"] != "TRAE" {
		t.Fatalf("body = %#v", gotBody)
	}
}

func TestClearRefreshTokenHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "denied", http.StatusUnauthorized)
	}))
	defer srv.Close()
	if err := ClearRefreshToken(context.Background(), "refresh-1", ClearRefreshTokenOptions{Host: srv.URL, HTTPClient: srv.Client()}); err == nil {
		t.Fatal("expected error for HTTP 401")
	}
}

func TestExchangeRefreshTokenNativeSendsCloudideHeader(t *testing.T) {
	device := BuildDevice("3.4.42", "3.4.42", "20250325", "web-1", "83DG")
	var gotPath, gotHeader string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotHeader = r.Header.Get("x-cloudide-token")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"Result":{"Token":"access-new","RefreshToken":"refresh-2","TokenExpireAt":1900000000,"RefreshExpireAt":1900000000}}`)
	}))
	defer srv.Close()
	res, err := ExchangeRefreshToken(context.Background(), "refresh-1", ExchangeOptions{
		ClientID: DefaultClientID, UserID: "u1", Host: srv.URL,
		Device: &device, PrivateKeyPEM: device.PrivateKeyPEM, IDEVersion: "3.4.42",
		UseDeviceInfo: true, HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("ExchangeRefreshToken: %v", err)
	}
	if gotPath != "/trae/api/v3/oauth/ExchangeToken" || gotHeader != "refresh-1" {
		t.Fatalf("path=%q x-cloudide-token=%q", gotPath, gotHeader)
	}
	if gotBody["RefreshToken"] != "refresh-1" || gotBody["ClientSecret"] != "" {
		t.Fatalf("body = %#v", gotBody)
	}
	proof, _ := gotBody["DeviceProof"].(map[string]any)
	if proof == nil || proof["Signature"] == "" || proof["Nonce"] == "" {
		t.Fatalf("DeviceProof = %#v", gotBody["DeviceProof"])
	}
	if res.Endpoint != "native" || res.Token != "access-new" || res.RefreshToken != "refresh-2" {
		t.Fatalf("result = %+v", res)
	}
}

func TestExchangeRefreshTokenDeviceMismatchFallsBackLegacy(t *testing.T) {
	device := BuildDevice("3.4.42", "3.4.42", "20250325", "web-2", "83DG")
	nativeHits, legacyHits := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cloudide/api/v3/trae/GetUserInfo" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Result":{"ScreenName":"user-ref","StoreRegion":"SG"}}`)
			return
		}
		if r.URL.Path == "/cloudide/api/v3/trae/oauth/ExchangeToken" {
			legacyHits++
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Result":{"Token":"legacy-token"}}`)
			return
		}
		nativeHits++
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"ResponseMetadata":{"Error":{"Code":"20403","Message":"Token device not match"}}}`)
	}))
	defer srv.Close()
	res, err := ExchangeRefreshToken(context.Background(), "refresh-1", ExchangeOptions{
		ClientID: DefaultClientID, UserID: "u1", Host: srv.URL,
		Device: &device, PrivateKeyPEM: device.PrivateKeyPEM, IDEVersion: "3.4.42",
		UseDeviceInfo: true, HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("ExchangeRefreshToken: %v", err)
	}
	if res.Endpoint != "legacy" || res.Token != "legacy-token" || res.NativeError != MismatchReason {
		t.Fatalf("result = %+v, want legacy fallback with mismatch note", res)
	}
	if nativeHits != 1 || legacyHits != 1 {
		t.Fatalf("nativeHits=%d legacyHits=%d, want 1 and 1", nativeHits, legacyHits)
	}
}

func TestExchangeRefreshTokenRouteMissingFallsBackLegacy(t *testing.T) {
	device := BuildDevice("3.4.42", "3.4.42", "20250325", "web-3", "83DG")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/cloudide/api/v3/trae/oauth/ExchangeToken" {
			_, _ = io.WriteString(w, `{"Result":{"Token":"legacy-token","RefreshToken":"legacy-refresh"}}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `not found`)
	}))
	defer srv.Close()
	res, err := ExchangeRefreshToken(context.Background(), "refresh-1", ExchangeOptions{
		ClientID: DefaultClientID, UserID: "u1", Host: srv.URL,
		Device: &device, PrivateKeyPEM: device.PrivateKeyPEM, IDEVersion: "3.4.42",
		UseDeviceInfo: true, HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("ExchangeRefreshToken: %v", err)
	}
	if res.Endpoint != "legacy" || res.Token != "legacy-token" {
		t.Fatalf("result = %+v", res)
	}
}

func TestRefresherDeviceMismatchFallsBackLegacy(t *testing.T) {
	st := round4Store(t)
	ctx := context.Background()
	device := BuildDevice("3.4.42", "3.4.42", "20250325", "web-4", "83DG")
	nativeHits, legacyHits := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cloudide/api/v3/trae/GetUserInfo" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Result":{"ScreenName":"user-ref","StoreRegion":"SG"}}`)
			return
		}
		if r.URL.Path == "/cloudide/api/v3/trae/oauth/ExchangeToken" {
			legacyHits++
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Result":{"Token":"legacy-token"}}`)
			return
		}
		nativeHits++
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"ResponseMetadata":{"Error":{"Code":"20403","Message":"Token device not match"}}}`)
	}))
	defer srv.Close()
	rec, _, err := st.AddManual(ctx, ManualAccount{
		UserID: "user-ref", Token: "old-token", RefreshToken: "refresh-1",
		Host: srv.URL, TokenExpiresAt: time.Now().Unix() - 10, Device: &device,
	})
	if err != nil {
		t.Fatalf("AddManual: %v", err)
	}
	// 模拟之前因设备不匹配被标成需要重登的状态。
	if err := st.SetStatus(ctx, rec.ID, StatusRelogin, MismatchReason, 0); err != nil {
		t.Fatalf("SetStatus: %v", err)
	}
	ref := NewRefresherWithOptions(st, RefresherOptions{
		HTTPClient: srv.Client(), Enabled: true, UseDeviceInfo: true,
		AppVersion: "3.4.42", ClientID: DefaultClientID,
	})
	res, err := ref.RefreshIgnoringEnabled(ctx, rec.ID, true)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if !res.OK || res.Endpoint != "legacy" {
		t.Fatalf("refresh result = %+v, want legacy success", res)
	}
	if nativeHits != 1 || legacyHits != 1 {
		t.Fatalf("nativeHits=%d legacyHits=%d, want 1 and 1", nativeHits, legacyHits)
	}
	got, err := st.Get(ctx, rec.ID)
	if err != nil || got == nil {
		t.Fatalf("Get: %v %v", got, err)
	}
	if got.Status != StatusActive {
		t.Fatalf("status = %q, want %q", got.Status, StatusActive)
	}
	// 设备不匹配过一次后记住 legacy，再次刷新不再尝试原生接口。
	if res, err = ref.RefreshIgnoringEnabled(ctx, rec.ID, true); err != nil || !res.OK {
		t.Fatalf("second refresh: res=%+v err=%v", res, err)
	}
	if nativeHits != 1 || legacyHits != 2 {
		t.Fatalf("second refresh nativeHits=%d legacyHits=%d, want 1 and 2", nativeHits, legacyHits)
	}
}

func TestClearRefreshTokenPrefersAccessTokenHeader(t *testing.T) {
	var gotToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get("x-cloudide-token")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0}`)
	}))
	defer srv.Close()
	if err := ClearRefreshToken(context.Background(), "refresh-1", ClearRefreshTokenOptions{
		Host: srv.URL, AccessToken: "access-1", HTTPClient: srv.Client(),
	}); err != nil {
		t.Fatalf("ClearRefreshToken: %v", err)
	}
	if gotToken != "access-1" {
		t.Fatalf("x-cloudide-token = %q, want access token access-1", gotToken)
	}
}
