package upstream

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
)

func TestUploadUserImageReportMultimodalShape(t *testing.T) {
	ClearUploadCache()
	calls := 0
	failMode := false
	var gotBody map[string]any
	var gotHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/ide/v1/report/multimodal" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		calls++
		gotHeaders = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		resp, _ := json.Marshal(map[string]any{"code": 0, "message": "success"})
		if failMode {
			resp, _ = json.Marshal(map[string]any{"code": 1001, "message": "fail"})
		}
		_, _ = w.Write(resp)
	}))
	defer srv.Close()

	img := image.NewRGBA(image.Rect(0, 0, 4, 2))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
	ep := Endpoints{ModelGateway: srv.URL, IDEVersion: "3.4.46"}
	device := account.DeviceProfile{DeviceID: "dev-1", MachineID: "m-1"}

	id := UploadUserImage(context.Background(), ep, "tok", "u123", device, dataURL, UploadOptions{AccountID: "acct-user-img-1", Client: srv.Client()})
	re := regexp.MustCompile("^ToB-u123_[0-9]{13}_[0-9a-z]{8}_png_4_2$")
	if !re.MatchString(id) {
		t.Fatalf("image_id = %q, want ToB-... format", id)
	}
	if len(gotBody) != 3 || gotBody["content_type"] != "Multimodal_Image" {
		t.Fatalf("body = %#v", gotBody)
	}
	if rb, _ := gotBody["raw_body"].(string); !strings.HasPrefix(rb, "data:image/png;base64,") {
		t.Fatalf("raw_body prefix wrong: %q", rb)
	}
	var disp map[string]any
	if err := json.Unmarshal([]byte(gotBody["content_disposition"].(string)), &disp); err != nil {
		t.Fatal(err)
	}
	if disp["image_id"] != id || disp["width"] != float64(4) || disp["height"] != float64(2) || len(disp) != 3 {
		t.Fatalf("content_disposition = %#v, id=%q", disp, id)
	}
	if gotHeaders.Get("Authorization") != "Cloud-IDE-JWT tok" {
		t.Fatalf("Authorization = %q", gotHeaders.Get("Authorization"))
	}

	// 同账号同图片命中缓存，不重复上传。
	again := UploadUserImage(context.Background(), ep, "tok", "u123", device, dataURL, UploadOptions{AccountID: "acct-user-img-1", Client: srv.Client()})
	if again != id || calls != 1 {
		t.Fatalf("cache miss: again=%q calls=%d", again, calls)
	}

	// 上游返回非 0 code 视为上传失败。
	failMode = true
	if failID := UploadUserImage(context.Background(), ep, "tok", "u123", device, dataURL, UploadOptions{AccountID: "acct-user-img-fail", Client: srv.Client()}); failID != "" {
		t.Fatalf("expected failure on code!=0, got %q", failID)
	}
}
