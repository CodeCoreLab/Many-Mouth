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
	"github.com/many-mouth/many-mouth/internal/core/config"
)

func TestNativeBuildCommitBodyOfficialShape(t *testing.T) {
	body := NativeBuildCommitBody(CommitOptions{
		ConversationID: "c1", TaskID: "t1", WindowType: "SOLO",
		Pending: []map[string]any{
			{"id": "call-1", "name": "Read", "agent_run_id": "run-1"},
			{"id": "call-2", "name": "Shell", "agent_run_id": "run-1"},
		},
		Contents: map[string]string{"call-1": "plain file text", "call-2": "command failed"},
		Failed:   map[string]bool{"call-2": true},
		UserID:   "u1", DeviceID: "d1",
		Images: map[string][]map[string]any{
			"call-1": {{"url": "tos-cn-i-test/store.jpg", "size": map[string]any{"width": 1024, "height": 640}, "media_type": "image/jpeg"}},
		},
	})
	if len(body) != 9 {
		t.Fatalf("commit top keys count = %d, want 9: %#v", len(body), body)
	}
	if body["request_seq"] != 1 || body["access_type"] != 0 || body["permission_profile_id"] != "full_access" {
		t.Fatalf("commit scalars = %#v", body)
	}
	biz, _ := body["biz_context"].(map[string]any)
	if biz["window_type"] != "SOLO" {
		t.Fatalf("commit window_type = %#v", biz)
	}
	trs, ok := body["toolcall_results"].([]map[string]any)
	if !ok || len(trs) != 2 {
		t.Fatalf("toolcall_results type/len = %T", body["toolcall_results"])
	}
	tr0 := trs[0]
	if tr0["toolcall_resp"] != "plain file text" || tr0["toolcall_status"] != "success" {
		t.Fatalf("tr0 resp/status = %#v/%#v", tr0["toolcall_resp"], tr0["toolcall_status"])
	}
	planID, _ := tr0["plan_item_id"].(string)
	if !strings.HasPrefix(planID, "pi_") || len(planID) != 27 {
		t.Fatalf("plan_item_id = %q", planID)
	}
	data, _ := tr0["data"].(map[string]any)
	for _, k := range []string{"toolcall_start_time_ms", "toolcall_duration_ms", "pre_hook_start_time_ms", "post_hook_end_time_ms", "duration_with_hooks_ms"} {
		if _, ok := data[k].(int64); !ok {
			t.Fatalf("data[%s] = %#v, want int64", k, data[k])
		}
	}
	imgs, ok := tr0["images"].([]map[string]any)
	if !ok || len(imgs) != 1 {
		t.Fatalf("images = %#v", tr0["images"])
	}
	if imgs[0]["url"] != "tos-cn-i-test/store.jpg" || imgs[0]["detail"] != "auto" || imgs[0]["size"] == nil {
		t.Fatalf("image item = %#v", imgs[0])
	}
	if _, ok := imgs[0]["media_type"]; ok {
		t.Fatalf("image item should not carry media_type: %#v", imgs[0])
	}
	if trs[1]["toolcall_status"] != "failed" || trs[1]["toolcall_resp"] != "" || trs[1]["toolcall_error_message"] != "command failed" {
		t.Fatalf("failed tr = %#v", trs[1])
	}
}

func TestNativeCreateBodyWindowContext(t *testing.T) {
	cfg := &config.Config{IDEVersion: "3.4.46"}
	solo := NativeCreateBody(&ResolvedModel{ConfigName: "cfg", ModelName: "m", Channel: "solo"}, cfg, account.DeviceProfile{}, "c1", "hi", nil, "high", nil, "s1")
	if solo["is_solo_mode"] != true || solo["request_seq"] != 1 {
		t.Fatalf("solo create flags = %#v", solo)
	}
	if biz := solo["biz_context"].(map[string]any); biz["window_type"] != "SOLO" {
		t.Fatalf("solo window_type = %#v", biz)
	}
	ide := NativeCreateBody(&ResolvedModel{ConfigName: "cfg", ModelName: "m", Channel: "ide"}, cfg, account.DeviceProfile{}, "c1", "hi", nil, "high", nil, "s1")
	if ide["is_solo_mode"] != false || ide["biz_context"].(map[string]any)["window_type"] != "IDE" {
		t.Fatalf("ide create flags = %#v", ide)
	}
}

func TestSessionUsageHostsAndHeaders(t *testing.T) {
	bases := sessionUsageHosts("")
	if len(bases) != 2 || bases[0] != LegacyUsageAPIHost || bases[1] != DefaultUsageAPIHost {
		t.Fatalf("default sessionUsageHosts = %#v", bases)
	}
	if got := sessionUsageHosts(DefaultUsageAPIHost); len(got) != 2 || got[0] != LegacyUsageAPIHost {
		t.Fatalf("explicit default sessionUsageHosts = %#v", got)
	}
	if got := sessionUsageHosts("https://custom.example/"); len(got) != 2 || got[0] != "https://custom.example" {
		t.Fatalf("custom sessionUsageHosts = %#v", got)
	}

	var gotHeaders http.Header
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"user_usage_group_by_session":{"session_id":"turn-s1","credits_float":0.89,"extra_info":{"input_token":23591,"output_token":8,"cache_read_token":0}}}`)
	}))
	defer srv.Close()

	res := SessionUsage(context.Background(), srv.Client(), ActivityOptions{UsageAPIHost: srv.URL}, "tok", "turn-s1")
	if !res.OK || res.Data["credits"] != 0.89 || res.Data["input_tokens"] != 23591 {
		t.Fatalf("SessionUsage result = %+v", res)
	}
	if gotBody["session_id"] != "turn-s1" || len(gotBody) != 1 {
		t.Fatalf("SU body = %#v", gotBody)
	}
	if gotHeaders.Get("Authorization") != "Cloud-IDE-JWT tok" || gotHeaders.Get("Origin") != "vscode-file://vscode-app" || gotHeaders.Get("app-version") != "3.4.46" || gotHeaders.Get("x-ss-dp") != "787976" || gotHeaders.Get("package-type") != "stable_cn" {
		t.Fatalf("SU headers = %#v", gotHeaders)
	}
	if gotHeaders.Get("sec-fetch-mode") != "cors" || gotHeaders.Get("sec-fetch-site") != "cross-site" || len(gotHeaders.Get("x-request-id")) != 36 || gotHeaders.Get("accept-language") != "zh-CN" {
		t.Fatalf("SU browser/trace headers mismatch: %#v", gotHeaders)
	}
	if !strings.Contains(gotHeaders.Get("User-Agent"), "Electron/") {
		t.Fatalf("SU UA = %q", gotHeaders.Get("User-Agent"))
	}
}

func TestUploadImageOfficialPayloadShape(t *testing.T) {
	var urlBody, commitBody map[string]any
	var uploadHeaders http.Header
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/ide/v1/get_resource_upload_url":
			uploadHeaders = r.Header.Clone()
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &urlBody)
			w.Header().Set("Content-Type", "application/json")
			respRaw, _ := json.Marshal(map[string]any{
				"session_key":  "session-key-1",
				"store_infos":  []map[string]any{{"store_uri": "tos-cn-i-test/store.png", "auth": "upload-auth"}},
				"upload_hosts": []string{strings.TrimPrefix(srv.URL, "https://")},
			})
			_, _ = w.Write(respRaw)
		case r.Method == http.MethodPut:
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/api/ide/v1/commit_resource_upload_result":
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &commitBody)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	img := image.NewRGBA(image.Rect(0, 0, 4, 2))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
	id := UploadImage(context.Background(), Endpoints{ModelGateway: srv.URL, IDEVersion: "3.4.46"}, "tok", "u1", account.DeviceProfile{}, dataURL, UploadOptions{Client: srv.Client()})
	if id != "tos-cn-i-test/store.png" {
		t.Fatalf("UploadImage id = %q", id)
	}
	if uploadHeaders.Get("x-ide-token") != "" || uploadHeaders.Get("x-plugin-channel") != "" || uploadHeaders.Get("x-ide-function") != "" || uploadHeaders.Get("Accept") != "*/*" || uploadHeaders.Get("x-bridge-transport") != "aha" || !strings.HasPrefix(uploadHeaders.Get("X-Request-Id"), "req_") || len(uploadHeaders.Get("X-Request-Id")) != 40 {
		t.Fatalf("upload headers mismatch: %#v", uploadHeaders)
	}
	if len(urlBody) != 2 || urlBody["biz_type"] != "image" {
		t.Fatalf("get_resource_upload_url body = %#v", urlBody)
	}
	targets, _ := urlBody["targets"].([]any)
	if len(targets) != 1 {
		t.Fatalf("targets = %#v", urlBody["targets"])
	}
	re := regexp.MustCompile(`^\d{13}_[0-9a-f]{11}_png_4x2$`)
	if !re.MatchString(targets[0].(string)) {
		t.Fatalf("target = %q", targets[0])
	}
	if len(commitBody) != 3 || commitBody["session_key"] != "session-key-1" || commitBody["biz_type"] != "image" {
		t.Fatalf("commit_resource_upload_result body = %#v", commitBody)
	}
	oids, _ := commitBody["success_oids"].([]any)
	if len(oids) != 1 || oids[0] != "tos-cn-i-test/store.png" {
		t.Fatalf("success_oids = %#v", commitBody["success_oids"])
	}
}

func TestIDEUnifiedVersionCodeAndModelChannels(t *testing.T) {
	ep := DefaultEndpoints()
	ep.IDEVersionCode = "20261224"
	for _, ch := range []string{"ide", "solo", "agent", "chat_v3", "solo_agent"} {
		if got := ep.ChannelVersionCode("", ch); got != "20261224" {
			t.Fatalf("ChannelVersionCode(%q) = %q, want 20261224", ch, got)
		}
	}
	for _, pair := range [][2]string{{"ide-m", "ide"}, {"solo-m", "solo"}, {"work-m", ""}, {"remote-m", ""}} {
		ch, rest := SplitModelPrefix(pair[0])
		if ch != pair[1] {
			t.Fatalf("SplitModelPrefix(%q) channel=%q, want %q", pair[0], ch, pair[1])
		}
		if pair[1] == "" && rest != pair[0] {
			t.Fatalf("SplitModelPrefix(%q) rest=%q, want unchanged", pair[0], rest)
		}
	}
}
