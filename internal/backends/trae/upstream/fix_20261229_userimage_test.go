package upstream

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
)

func TestCheckImageContent(t *testing.T) {
	var gotBody map[string]any
	var gotHeaders http.Header
	status := http.StatusOK
	passBody := `{"pass":true}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/ide/v1/check_content" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		gotHeaders = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, passBody)
	}))
	defer srv.Close()

	ep := Endpoints{ModelGateway: srv.URL, IDEVersion: "3.4.46"}
	device := account.DeviceProfile{DeviceID: "dev-1", MachineID: "m-1"}
	uri := "tos-cn-i-zaeny81f73/cn/123/image/1798629900000_a1b2c3d4e5f_png_4x2"

	if !CheckImageContent(t.Context(), ep, "tok", "u123", device, uri, srv.Client()) {
		t.Fatal("expected pass=true to pass")
	}
	if gotBody["uri"] != uri || len(gotBody) != 1 {
		t.Fatalf("body = %#v", gotBody)
	}
	if gotHeaders.Get("Authorization") != "Cloud-IDE-JWT tok" || gotHeaders.Get("x-bridge-transport") != "aha" {
		t.Fatalf("headers mismatch: auth=%q bridge=%q", gotHeaders.Get("Authorization"), gotHeaders.Get("x-bridge-transport"))
	}

	passBody = `{"pass":false}`
	if CheckImageContent(t.Context(), ep, "tok", "u123", device, uri, srv.Client()) {
		t.Fatal("expected pass=false to fail")
	}
	passBody = `{}`
	if CheckImageContent(t.Context(), ep, "tok", "u123", device, uri, srv.Client()) {
		t.Fatal("expected missing pass field to fail")
	}
	passBody = `{"pass":true}`
	status = http.StatusForbidden
	if CheckImageContent(t.Context(), ep, "tok", "u123", device, uri, srv.Client()) {
		t.Fatal("expected HTTP 403 to fail")
	}
	if CheckImageContent(t.Context(), ep, "tok", "u123", device, "", srv.Client()) {
		t.Fatal("expected empty uri to fail")
	}
}
