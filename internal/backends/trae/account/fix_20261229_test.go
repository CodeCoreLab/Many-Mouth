package account

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestClearRefreshTokenOfficialHeaders(t *testing.T) {
	var gotHeaders http.Header
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"message":"success"}`)
	}))
	defer srv.Close()

	err := ClearRefreshToken(context.Background(), "refresh-1", ClearRefreshTokenOptions{
		Host: srv.URL, AccessToken: "access-1", ClientID: "ono9krqynydwx5",
		DeviceID: "dev-1", MachineID: "machine-1", PlatformCode: "TRAE", HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("ClearRefreshToken: %v", err)
	}
	if gotHeaders.Get("Authorization") != "Cloud-IDE-JWT" || gotHeaders.Get("x-cloudide-token") != "access-1" {
		t.Fatalf("auth headers = Authorization %q, x-cloudide-token %q", gotHeaders.Get("Authorization"), gotHeaders.Get("x-cloudide-token"))
	}
	if gotHeaders.Get("User-Agent") != config.TraeDefaultVSCodeUA || gotHeaders.Get("app-version") != "3.4.46" || gotHeaders.Get("package-type") != "stable_cn" {
		t.Fatalf("client headers = %#v", gotHeaders)
	}
	if gotHeaders.Get("sec-fetch-mode") != "no-cors" || len(gotHeaders.Get("x-request-id")) != 36 || len(gotHeaders.Get("x-tt-trace-id")) != 55 || gotHeaders.Get("x-user-region") != "CN" {
		t.Fatalf("logout trace headers mismatch: %#v", gotHeaders)
	}
	if len(gotBody) != 4 {
		t.Fatalf("body keys = %#v, want 4 keys", gotBody)
	}
	if _, ok := gotBody["RefreshToken"]; ok {
		t.Fatalf("body should not contain RefreshToken: %#v", gotBody)
	}
}

func TestExchangeAuthCodeOfficialHeaders(t *testing.T) {
	var gotHeaders http.Header
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"Result":{"Token":"access-new","RefreshToken":"refresh-2","TokenExpireAt":1900000000,"RefreshExpireAt":1900000000}}`)
	}))
	defer srv.Close()

	device := BuildDevice("3.4.46", "3.4.46", "20250325", "web-1", "82RC")
	res, err := ExchangeAuthCode(context.Background(), "auth-code-1", "verifier-1", ExchangeOptions{
		ClientID: "ono9krqynydwx5", IDEVersion: "3.4.46", Host: srv.URL, Device: &device, HTTPClient: srv.Client(),
	})
	if err != nil || res == nil || res.Token != "access-new" {
		t.Fatalf("ExchangeAuthCode = %+v, err=%v", res, err)
	}
	if vals := gotHeaders.Values("x-cloudide-token"); len(vals) != 0 {
		t.Fatalf("x-cloudide-token should be absent, got %q", vals)
	}
	if gotHeaders.Get("Authorization") != "" || !strings.Contains(gotHeaders.Get("User-Agent"), "Electron/") || gotHeaders.Get("app-version") != "3.4.46" {
		t.Fatalf("auth code headers = %#v", gotHeaders)
	}
	if len(gotHeaders.Get("x-tt-trace-id")) != 55 || len(gotHeaders.Get("x-request-id")) != 36 || gotHeaders.Get("x-user-region") != "" {
		t.Fatalf("authcode trace headers mismatch: %#v", gotHeaders)
	}
	if len(gotBody) != 5 || gotBody["AuthCode"] != "auth-code-1" || gotBody["CodeVerifier"] != "verifier-1" || gotBody["IDEVersion"] != "3.4.46" {
		t.Fatalf("auth code body = %#v", gotBody)
	}
	if _, ok := gotBody["RefreshToken"]; ok {
		t.Fatalf("auth code body should not contain RefreshToken: %#v", gotBody)
	}
	if _, ok := gotBody["DeviceProof"]; ok {
		t.Fatalf("auth code body should not contain DeviceProof: %#v", gotBody)
	}
}

func TestFetchUserInfoOfficialHeaders(t *testing.T) {
	var gotHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"Result":{"ScreenName":"u1"}}`)
	}))
	defer srv.Close()

	res, err := FetchUserInfo(context.Background(), srv.Client(), srv.URL, "access-1", "3.4.46")
	if err != nil || res == nil {
		t.Fatalf("FetchUserInfo = %+v, err=%v", res, err)
	}
	if gotHeaders.Get("x-cloudide-token") != "access-1" || gotHeaders.Get("Authorization") != "" {
		t.Fatalf("auth headers = x-cloudide-token %q, Authorization %q", gotHeaders.Get("x-cloudide-token"), gotHeaders.Get("Authorization"))
	}
	if !strings.Contains(gotHeaders.Get("User-Agent"), "Electron/") || gotHeaders.Get("app-version") != "3.4.46" || gotHeaders.Get("package-type") != "stable_cn" {
		t.Fatalf("client headers = %#v", gotHeaders)
	}
	if gotHeaders.Get("sec-fetch-mode") != "no-cors" || len(gotHeaders.Get("x-request-id")) != 36 || len(gotHeaders.Get("x-tt-trace-id")) != 55 || gotHeaders.Get("x-user-region") != "" {
		t.Fatalf("trace headers = %#v", gotHeaders)
	}
}

func TestMarkFailure4011U002DoesNotRequireRelogin(t *testing.T) {
	st := round4Store(t)
	ctx := context.Background()
	rec, _, err := st.AddManual(ctx, ManualAccount{UserID: "u4011", Token: "tok-valid"})
	if err != nil {
		t.Fatalf("AddManual: %v", err)
	}
	router := NewRouter(st, RouterOptions{CooldownSeconds: 60})
	defer router.Close()

	for _, e := range []error{
		model.NewAPIError(http.StatusForbidden, "4011", `native HTTP 403: {"code":4011,"message":"access_rejected [U002]"}`),
		model.NewAPIError(http.StatusForbidden, "", `native HTTP 403: {"code":4011,"message":"access_rejected [U002]"}`),
	} {
		router.MarkFailure(ctx, rec.ID, e)
		got, gerr := st.Get(ctx, rec.ID)
		if gerr != nil || got == nil {
			t.Fatalf("Get: %v", gerr)
		}
		if got.Status == StatusRelogin {
			t.Fatalf("4011/U002 must not mark relogin_required, got status=%s reason=%s", got.Status, got.StatusReason)
		}
	}
	// 真正的 401 未授权仍然要求重新登录。
	router.MarkFailure(ctx, rec.ID, model.NewAPIError(http.StatusUnauthorized, "1001", "token invalid"))
	got, _ := st.Get(ctx, rec.ID)
	if got == nil || got.Status != StatusRelogin {
		t.Fatalf("401 should mark relogin_required, got %+v", got)
	}
}
