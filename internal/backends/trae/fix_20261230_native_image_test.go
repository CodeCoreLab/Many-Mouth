package trae

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestPrepareNativeImagesTOSAndCheckContent(t *testing.T) {
	var checkCalls atomic.Int32
	var passOK atomic.Bool
	passOK.Store(true)

	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/ide/v1/get_resource_upload_url":
			host := strings.TrimPrefix(srv.URL, "https://")
			raw, _ := io.ReadAll(r.Body)
			var reqBody map[string]any
			_ = json.Unmarshal(raw, &reqBody)
			targets, _ := reqBody["targets"].([]any)
			target := "t"
			if len(targets) > 0 {
				target, _ = targets[0].(string)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"session_key":  "sk-1",
				"store_infos":  []map[string]any{{"store_uri": "tos-cn-i-test/" + target, "auth": "auth-1", "override_resource_id": "tos-cn-i-test/" + target}},
				"upload_hosts": []string{host},
			})
		case r.Method == http.MethodPut:
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/api/ide/v1/commit_resource_upload_result":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/ide/v1/check_content":
			checkCalls.Add(1)
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			if body["uri"] == nil || body["uri"] == "" {
				t.Errorf("check_content missing uri: %s", raw)
			}
			w.Header().Set("Content-Type", "application/json")
			if passOK.Load() {
				_, _ = io.WriteString(w, `{"pass":true}`)
			} else {
				_, _ = io.WriteString(w, `{"pass":false}`)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mkDataURL := func(c color.RGBA) string {
		img := image.NewRGBA(image.Rect(0, 0, 4, 2))
		for y := 0; y < 2; y++ {
			for x := 0; x < 4; x++ {
				img.SetRGBA(x, y, c)
			}
		}
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
	}

	p := &Provider{
		cfg:       &config.Config{},
		endpoints: upstream.Endpoints{ModelGateway: srv.URL, IDEVersion: "3.4.46"},
		client:    srv.Client(),
	}
	userURL := mkDataURL(color.RGBA{R: 255, A: 255})
	toolURL := mkDataURL(color.RGBA{B: 255, A: 255})

	msgs := []model.Message{
		{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "call-1", Type: "function"}}},
		{Role: model.RoleTool, ToolCallID: "call-1", Content: []model.ContentPart{{Type: "image_url", ImageURL: toolURL}}},
		{Role: model.RoleUser, Content: []model.ContentPart{{Type: "image_url", ImageURL: userURL}, {Type: "text", Text: "看图"}}},
	}
	req := &model.ChatRequest{Messages: msgs}

	// 本轮无 assistant 前的最后 user 带图 + 历史 tool 图：只上传最后用户图。
	imageIDs, _, _, err := p.prepareNativeImages(t.Context(), req, nil, "acct-img-t1", "tok", "u1", account.DeviceProfile{DeviceID: "d1"}, "key-t1", nil)
	if err != nil {
		t.Fatalf("prepareNativeImages: %v", err)
	}
	if len(imageIDs) != 1 || !strings.HasPrefix(imageIDs[0], "tos-cn-i-test/") {
		t.Fatalf("imageIDs = %#v, want single TOS store_uri", imageIDs)
	}
	if got := checkCalls.Load(); got != 1 {
		t.Fatalf("check_content calls = %d, want 1 (tool images must not be checked/attached)", got)
	}

	// 安检不通过时回退不可用。
	upstream.ClearUploadCache()
	passOK.Store(false)
	_, _, _, err = p.prepareNativeImages(t.Context(), req, nil, "acct-img-t2", "tok", "u1", account.DeviceProfile{DeviceID: "d1"}, "key-t2", nil)
	if err == nil {
		t.Fatal("expected error when check_content pass=false")
	}
}
