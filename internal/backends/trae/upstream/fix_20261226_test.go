package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

var (
	traceparentRe     = regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-01$`)
	requestIDUUIDRe   = regexp.MustCompile(`^req_[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	traeRequestID24Re = regexp.MustCompile(`^req_[0-9a-f]{24}$`)
)

func TestV3NativeHeadersMatchRound3Capture(t *testing.T) {
	clearHeaderEnv(t)
	cfg := &config.Config{IDEVersion: "3.4.44"}
	ep := DefaultEndpoints()
	device := account.DeviceProfile{DeviceID: "dev", MachineID: "machine", DeviceModel: "82RC", OSName: "windows"}
	headers := nativeHeadersForPath(context.Background(), cfg, ep, "tok", "uid", device, "pin", 100, 100000, NativeCreatePath)
	checks := map[string]string{
		"accept":                        "*/*",
		"x-bridge-transport":            "aha",
		"x-trae-exec-review-capability": "exec_review_v1",
		"referer":                       "https://trae-api-cn.mchost.guru/api/agent/v3/create_agent_task",
		"x-ahanet-timeout":              "86400",
		"x-app-version":                 "3.4.44",
		"x-ide-version-code":            "20261222",
		"x-app-version-code":            "20261222",
		"package-type":                  "stable_cn",
		"x-lgw-req-sdk-type":            "3",
		"x-lscbd-aid":                   "787976",
		"x-lscbd-platform":              "windows",
		"x-ss-dp":                       "787976",
		"x-user-region":                 "CN",
		"x-harness":                     "1",
		"x-agent-host-type":             "0",
		"user-agent":                    "TraeClient/TTNet",
	}
	for key, want := range checks {
		if headers[key] != want {
			t.Fatalf("V3 header %s = %q, want %q", key, headers[key], want)
		}
	}
	for _, removed := range []string{"x-ide-function", "x-plugin-channel", "request-traffic-type"} {
		if v, ok := headers[removed]; ok {
			t.Fatalf("V3 header %s should be absent, got %q", removed, v)
		}
	}
	if !traceparentRe.MatchString(headers["traceparent"]) {
		t.Fatalf("traceparent = %q", headers["traceparent"])
	}
	reqID := headers["x-request-id"]
	if len(reqID) != 40 || !requestIDUUIDRe.MatchString(reqID) {
		t.Fatalf("x-request-id = %q (len %d), want req_+UUID len 40", reqID, len(reqID))
	}
	traeReqID := headers["x-trae-request-id"]
	if len(traeReqID) != 28 || !traeRequestID24Re.MatchString(traeReqID) {
		t.Fatalf("x-trae-request-id = %q (len %d), want req_+24hex len 28", traeReqID, len(traeReqID))
	}

	commit := nativeHeadersForPath(context.Background(), cfg, ep, "tok", "uid", device, "pin", 100, 100000, NativeCommitPath)
	if commit["x-ahanet-timeout"] != "86400" {
		t.Fatalf("commit x-ahanet-timeout = %q, want 86400", commit["x-ahanet-timeout"])
	}
	// round4 工具轮动态实测：commit_toolcall_result 也携带 req_+24hex。
	if got := commit["x-trae-request-id"]; len(got) != 28 || !traeRequestID24Re.MatchString(got) {
		t.Fatalf("commit x-trae-request-id = %q (len %d), want req_+24hex len 28", got, len(got))
	}
	llmUtils := nativeHeadersForPath(context.Background(), cfg, ep, "tok", "uid", device, "pin", 100, 100000, "/api/agent/v3/llm_utils_chat")
	if llmUtils["x-ahanet-timeout"] != "86400" {
		t.Fatalf("llm_utils_chat x-ahanet-timeout = %q, want 86400", llmUtils["x-ahanet-timeout"])
	}
	if v, ok := llmUtils["x-trae-request-id"]; ok {
		t.Fatalf("llm_utils_chat should not send x-trae-request-id, got %q", v)
	}

	query := nativeHeadersForPath(context.Background(), cfg, ep, "tok", "uid", device, "pin", 100, 100000, "/api/agent/v3/query_history_state")
	if v, ok := query["x-ahanet-timeout"]; ok {
		t.Fatalf("query_history_state should not send x-ahanet-timeout, got %q", v)
	}
	if v, ok := query["x-trae-request-id"]; ok {
		t.Fatalf("query_history_state should not send x-trae-request-id, got %q", v)
	}
}

func TestV5NativeHeadersKeepExistingBehavior(t *testing.T) {
	clearHeaderEnv(t)
	cfg := &config.Config{IDEVersion: "3.4.44"}
	ep := DefaultEndpoints()
	device := account.DeviceProfile{DeviceID: "dev", MachineID: "machine"}
	headers := nativeHeadersForPath(context.Background(), cfg, ep, "tok", "uid", device, "pin", 100, 100000, "/api/agent/v5/new_task")
	checks := map[string]string{
		"accept":               "text/event-stream",
		"x-bridge-transport":   "http",
		"x-ide-function":       "chat_v3",
		"x-plugin-channel":     "desktop",
		"request-traffic-type": "prod",
		"x-ahanet-timeout":     "86400",
	}
	for key, want := range checks {
		if headers[key] != want {
			t.Fatalf("V5 header %s = %q, want %q", key, headers[key], want)
		}
	}
	if got := headers["x-request-id"]; len(got) != 36 || !strings.HasPrefix(got, "req_") {
		t.Fatalf("V5 x-request-id = %q (len %d), want req_+32hex len 36", got, len(got))
	}
	if v, ok := headers["traceparent"]; ok {
		t.Fatalf("V5 should keep traceparent absent, got %q", v)
	}
}

func TestModelCatalogEndpointHeaders(t *testing.T) {
	clearHeaderEnv(t)
	ep := DefaultEndpoints()
	device := account.DeviceProfile{DeviceID: "dev", MachineID: "machine", DeviceModel: "82RC", CPU: "Intel", OSName: "windows"}

	detail := detailParamHeaders(ep, "tok", "uid", device, "cue_builder")
	if detail["X-Ide-Version-Code"] != "20260212" {
		t.Fatalf("detail X-Ide-Version-Code = %q, want 20260212", detail["X-Ide-Version-Code"])
	}
	if v, ok := detail["X-App-Version-Code"]; ok {
		t.Fatalf("detail should not send X-App-Version-Code, got %q", v)
	}
	if detail["X-Plugin-Channel"] != "icube-ai" || detail["Accept"] != "*/*" {
		t.Fatalf("detail plugin/accept = %q/%q", detail["X-Plugin-Channel"], detail["Accept"])
	}
	if detail["User-Agent"] != DesktopUA {
		t.Fatalf("detail UA = %q, want Electron %q", detail["User-Agent"], DesktopUA)
	}
	for _, removed := range []string{"X-Ide-Function", "request-traffic-type"} {
		if v, ok := detail[removed]; ok {
			t.Fatalf("detail header %s should be absent, got %q", removed, v)
		}
	}
	if detail["x-ss-dp"] != "787976" || detail["package-type"] != "stable_cn" {
		t.Fatalf("detail sdk headers = %#v", detail)
	}

	batch := batchDetailHeaders(ep, "tok", "uid", device)
	if batch["X-App-Version-Code"] != "20261222" || batch["X-Ide-Version-Code"] != "20261222" {
		t.Fatalf("batch version codes = %q/%q", batch["X-App-Version-Code"], batch["X-Ide-Version-Code"])
	}
	if batch["x-harness"] != "1" || batch["x-agent-host-type"] != "0" || batch["x-bridge-transport"] != "aha" || batch["x-user-region"] != "CN" || batch["x-ss-dp"] != "787976" {
		t.Fatalf("batch headers = %#v", batch)
	}
	if batch["User-Agent"] != DefaultCloudUA {
		t.Fatalf("batch UA = %q, want %q", batch["User-Agent"], DefaultCloudUA)
	}
	for _, removed := range []string{"X-Ide-Function", "X-Plugin-Channel", "request-traffic-type"} {
		if v, ok := batch[removed]; ok {
			t.Fatalf("batch header %s should be absent, got %q", removed, v)
		}
	}
	if got := batch["X-Request-Id"]; len(got) != 40 || !requestIDUUIDRe.MatchString(got) {
		t.Fatalf("batch X-Request-Id = %q (len %d)", got, len(got))
	}
	if batch["x-requested-at-ms"] == "" {
		t.Fatal("batch x-requested-at-ms missing")
	}
}

func TestModeInfoAndUserPayStatusRequests(t *testing.T) {
	clearHeaderEnv(t)
	type recorded struct {
		path    string
		body    map[string]any
		headers http.Header
	}
	var got []recorded
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := map[string]any{}
		_ = json.Unmarshal(raw, &body)
		got = append(got, recorded{path: r.URL.Path, body: body, headers: r.Header.Clone()})
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"data":{}}`)
	}))
	defer srv.Close()
	opts := ActivityOptions{AuthHost: srv.URL, UsageAPIHost: srv.URL, IDEVersion: "3.4.44"}
	device := &account.DeviceProfile{DeviceID: "dev-1", DeviceModel: "82RC", CPU: "Intel", OSName: "windows", MachineID: "machine-1"}

	if res := GetModeInfo(context.Background(), srv.Client(), opts, "tok", device, nil); !res.OK {
		t.Fatalf("GetModeInfo = %+v", res)
	}
	mode := got[0]
	if mode.path != "/api/v1/commercial/get_mode_info" {
		t.Fatalf("get_mode_info path = %q", mode.path)
	}
	if mode.body["function"] != "chat_v3" || mode.body["mode_type"] != float64(1) || mode.body["access_type"] != float64(0) {
		t.Fatalf("get_mode_info body = %#v", mode.body)
	}
	if mode.headers.Get("X-App-Id") != DefaultAppID || mode.headers.Get("X-Ide-Version") != "3.4.44" || mode.headers.Get("X-Ide-Version-Code") != "20261222" || mode.headers.Get("Cache-Control") != "no-store" || mode.headers.Get("Package-Type") != "stable_cn" || mode.headers.Get("X-Ss-Dp") != "787976" {
		t.Fatalf("get_mode_info headers = %#v", mode.headers)
	}
	if !strings.Contains(mode.headers.Get("User-Agent"), "Electron/39.2.7") {
		t.Fatalf("get_mode_info UA = %q", mode.headers.Get("User-Agent"))
	}
	if mode.headers.Get("X-Bridge-Transport") != "" || mode.headers.Get("X-Harness") != "" {
		t.Fatalf("get_mode_info should not send bridge/harness: %#v", mode.headers)
	}

	if res := UserPayStatus(context.Background(), srv.Client(), opts, "tok", device); !res.OK {
		t.Fatalf("UserPayStatus = %+v", res)
	}
	pay := got[1]
	if pay.path != UserPayStatusPath || pay.body["trae_client"] != "IDE" || pay.body["device_id"] != "dev-1" {
		t.Fatalf("UserPayStatus path/body = %q/%#v", pay.path, pay.body)
	}
	for _, absent := range []string{"X-Device-Id", "X-Device-Brand", "X-Device-Type", "X-Os-Version"} {
		if v := pay.headers.Get(absent); v != "" {
			t.Fatalf("UserPayStatus should not send %s, got %q", absent, v)
		}
	}
	if pay.headers.Get("X-User-Region") != "CN" {
		t.Fatalf("UserPayStatus X-User-Region = %q", pay.headers.Get("X-User-Region"))
	}

	if res := CreditUsage(context.Background(), srv.Client(), opts, "tok", device); !res.OK {
		t.Fatalf("CreditUsage = %+v", res)
	}
	credit := got[2]
	if credit.headers.Get("X-Device-Id") != "" || credit.headers.Get("X-User-Region") != "CN" {
		t.Fatalf("CreditUsage headers = %#v", credit.headers)
	}
	if credit.body["require_usage"] != true || credit.body["req_source"] != float64(1) {
		t.Fatalf("CreditUsage body = %#v", credit.body)
	}
}

// TestStreamRawRequestCancelledReturns499 覆盖请求还没拿到响应头时下游取消：
// 上游请求被取消应归 499 client_disconnected，而不是 502 upstream_error。
func TestStreamRawRequestCancelledReturns499(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-started
		cancel()
	}()

	ep := DefaultEndpoints()
	ep.ModelGateway = srv.URL
	resolved := &model.ResolvedModel{RawChatFunction: "chat_v3"}
	_, err := StreamRawWithTranslatorOptions(ctx, srv.Client(), ep, "tok", "uid", account.DeviceProfile{},
		resolved, map[string]any{"session_id": "s"}, nil, "", nil, TranslatorOptions{})
	var ue *UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("want *UpstreamError, got %T: %v", err, err)
	}
	if ue.Status != model.StatusClientClosedRequest || ue.ErrorCode() != "client_disconnected" {
		t.Fatalf("status=%d code=%q message=%q, want 499 client_disconnected", ue.Status, ue.ErrorCode(), ue.Message)
	}
}
