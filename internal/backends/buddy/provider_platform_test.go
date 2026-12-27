package buddy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

func clearPlatformEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"PLATFORM", "ENDPOINT", "ENDPOINTS", "AUTH_TYPE", "UA", "IDE_VERSION", "IDE_TYPE", "IDE_NAME",
		"PRODUCT", "PRODUCT_VERSION", "CLIENT_PRODUCT", "CLIENT_VERSION", "ENV_ID", "QIMEI36", "CLICK_ID",
		"MEDIA_CODE", "DEVICE_NAME", "FALLBACK_IP", "HTTPDNS_TOKEN", "HTTPDNS_BOOTSTRAP_IPS",
		"TURING_CHANNEL_ID", "TURING_OVERSEA_CHANNEL_ID", "TURING_SERVER_URL",
		"DEVICE_WAIT_SCENARIO", "DEVICE_WAIT_DEFAULT", "DEVICE_INIT_WAIT", "DEVICE_TOTAL_WAIT",
		"ENTERPRISE_SKIP_DEVICE_TOKEN", "OPEN_CHAT", "BASE_URL", "API_KEY", "MODELS", "MODEL_PREFIX",
	} {
		t.Setenv("BUDDY_"+key, "")
	}
	t.Setenv("CODEBUDDY_QIMEI36", "")
}

// TestPlatformConfigFromEnv 覆盖平台默认值与环境变量覆盖：默认 WorkBuddy，BUDDY_PLATFORM=ide 切到 CodeBuddy CN。
func TestPlatformConfigFromEnv(t *testing.T) {
	clearPlatformEnv(t)
	wb := account.NewClient(accountConfigFromEnv(), nil)
	cfg := wb.Config()
	if cfg.Endpoint != account.DefaultEndpoint || cfg.Platform != account.DefaultPlatform ||
		cfg.AuthType != account.DefaultWorkBuddyAuthType ||
		cfg.UserAgent != "WorkBuddy/5.13.2 WorkBuddy/5.13.2 CLI/2.185.0" ||
		!reflect.DeepEqual(wb.Endpoints(), account.DefaultEndpoints) ||
		cfg.TuringChannelID != account.DefaultWorkBuddyTuringChannelID || cfg.DeviceWaitScenario != 2*time.Second ||
		cfg.DeviceWaitDefault != 3*time.Second || cfg.FallbackIP != account.DefaultFallbackIP {
		t.Fatalf("unexpected WorkBuddy config: %+v endpoints=%v", cfg, wb.Endpoints())
	}
	payload := (&Provider{}).nativeUpstreamPayload()
	if payload["platform_kind"] != "workbuddy" || payload["auth_type"] != account.DefaultWorkBuddyAuthType ||
		payload["turing_channel_id"] != account.DefaultWorkBuddyTuringChannelID {
		t.Fatalf("unexpected WorkBuddy native payload: %v", payload)
	}

	t.Setenv("BUDDY_PLATFORM", "ide")
	t.Setenv("BUDDY_QIMEI36", "q-env")
	t.Setenv("BUDDY_CLICK_ID", "click-env")
	t.Setenv("BUDDY_DEVICE_NAME", "Env Host")
	cb := account.NewClient(accountConfigFromEnv(), nil)
	cfg = cb.Config()
	if cb.PlatformKind() != account.PlatformCodeBuddy || cfg.Endpoint != account.DefaultCodeBuddyEndpoint ||
		cfg.Platform != account.DefaultCodeBuddyPlatform || cfg.AuthType != account.DefaultCodeBuddyAuthType ||
		cfg.UserAgent != account.DefaultCodeBuddyUserAgent || cfg.IDEVersion != account.DefaultCodeBuddyIDEVersion ||
		cfg.IDEType != account.DefaultCodeBuddyIDEType || cfg.TuringChannelID != account.DefaultCodeBuddyTuringChannelID ||
		cfg.TuringOverseaChannelID != account.DefaultCodeBuddyTuringOverseaChannelID ||
		cfg.TuringServerURL != account.DefaultCodeBuddyTuringServerURL ||
		cfg.DeviceInitWait != 11*time.Second || cfg.DeviceTotalWait != 22*time.Second ||
		cfg.Qimei36 != "q-env" || cfg.ClickID != "click-env" || cfg.DeviceName != "Env Host" || cfg.FallbackIP != "" ||
		!reflect.DeepEqual(cb.Endpoints(), account.DefaultCodeBuddyEndpoints) {
		t.Fatalf("unexpected CodeBuddy config: %+v endpoints=%v", cfg, cb.Endpoints())
	}
	payload = (&Provider{}).nativeUpstreamPayload()
	caps, _ := payload["capabilities"].(map[string]any)
	if payload["platform_kind"] != "codebuddy" || payload["auth_type"] != account.DefaultCodeBuddyAuthType ||
		payload["turing_channel_id"] != account.DefaultCodeBuddyTuringChannelID ||
		payload["turing_oversea_channel_id"] != account.DefaultCodeBuddyTuringOverseaChannelID ||
		payload["qimei36_set"] != true || caps["model_count"] != 36 || caps["tool_count"] != 47 ||
		caps["enterprise_skip_device_token"] != true {
		t.Fatalf("unexpected CodeBuddy native payload: %v", payload)
	}

	// CODEBUDDY_QIMEI36 是官方环境变量名，可回退作为 qimei36 来源。
	t.Setenv("BUDDY_QIMEI36", "")
	t.Setenv("CODEBUDDY_QIMEI36", "q-cb-env")
	if got := accountConfigFromEnv().Qimei36; got != "q-cb-env" {
		t.Fatalf("CODEBUDDY_QIMEI36 fallback=%q", got)
	}
}

// TestProviderCodeBuddyRelayPathAndModels 覆盖 CodeBuddy 平台：中转路径 /v2/chat/completions，目录不套 WorkBuddy 静态表。
func TestProviderCodeBuddyRelayPathAndModels(t *testing.T) {
	clearPlatformEnv(t)
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BUDDY_PLATFORM", "ide")
	t.Setenv("BUDDY_BASE_URL", srv.URL)
	t.Setenv("BUDDY_API_KEY", "key-cb")
	t.Setenv("BUDDY_MODELS", "cb-model-a,cb-model-b")
	p := New(nil, nil)

	models, err := p.Models(context.Background())
	if err != nil || len(models) != 2 || models[0].ID != "cb-model-a" || models[1].ID != "cb-model-b" {
		t.Fatalf("CodeBuddy catalog must not reuse WorkBuddy models: %+v (%v)", models, err)
	}
	stream, err := p.OpenChat(context.Background(), &model.ChatRequest{
		Model: "cb-model-a", Stream: true, ReasoningEffort: "none",
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
	}, nil)
	if err != nil {
		t.Fatalf("OpenChat: %v", err)
	}
	defer stream.Close()
	for {
		_, err := stream.Next(context.Background())
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
	}
	if gotPath != "/v2/chat/completions" {
		t.Fatalf("CodeBuddy relay path=%q, want /v2/chat/completions", gotPath)
	}
	if gotBody["cache_retention"] != "long" || gotBody["reasoning_effort"] != "none" || gotBody["reasoning_summary"] != "auto" ||
		gotBody["verbosity"] != "high" || gotBody["max_tokens"] != float64(64000) || gotBody["temperature"] != 0.9 ||
		gotBody["extra_vars"] == nil {
		t.Fatalf("unexpected relay body: %v", gotBody)
	}
	if msgs, _ := gotBody["messages"].([]any); len(msgs) != 1 {
		t.Fatalf("unexpected messages: %v", gotBody["messages"])
	}
	if so, _ := gotBody["stream_options"].(map[string]any); so["include_usage"] != true {
		t.Fatalf("stream_options.include_usage must be true: %v", gotBody)
	}
	vars, _ := gotBody["extra_vars"].(map[string]any)
	harness, _ := vars["harnessMetadata"].(string)
	if vars["initiator"] != "user" || vars["interactionType"] != "prompt" || !strings.Contains(harness, `"harnessVersion":"2.191.3"`) {
		t.Fatalf("unexpected CodeBuddy extra_vars: %v", vars)
	}

	if got := relayChatURL("https://copilot.tencent.com", account.PlatformCodeBuddy); got != "https://copilot.tencent.com/v2/chat/completions" {
		t.Fatalf("relayChatURL codebuddy=%q", got)
	}
	if got := relayChatURL("https://copilot.tencent.com/v2", account.PlatformCodeBuddy); got != "https://copilot.tencent.com/v2/chat/completions" {
		t.Fatalf("relayChatURL codebuddy /v2=%q", got)
	}
	if got := relayChatURL("https://mirror.example.invalid/v1", account.PlatformWorkBuddy); got != "https://mirror.example.invalid/v1/chat/completions" {
		t.Fatalf("relayChatURL workbuddy=%q", got)
	}
}

// TestRelayBodyOfficialFields 覆盖请求体动态实测字段：extra_vars（harnessMetadata+initiator+interactionType）、
// cache_retention=long、reasoning_summary=auto、verbosity=high、temperature=0.9、max_tokens=64000、
// stream_options.include_usage，以及不注入 extra_fields._meta、环境变量覆盖与关闭思考。
func TestRelayBodyOfficialFields(t *testing.T) {
	t.Setenv("BUDDY_CACHE_RETENTION", "")
	t.Setenv("BUDDY_EXTRA_VARS", "")
	p := &Provider{}
	req := &model.ChatRequest{
		Model: "deepseek-v4.1-flash", Stream: true, ConversationID: "conv-1", RequestID: "req-1",
		Messages: []model.Message{
			{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "first"}}},
			{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "reply"}}},
			{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "second"}}},
		},
	}
	body, err := p.buildRequestBody(req, true, "")
	if err != nil {
		t.Fatalf("buildRequestBody: %v", err)
	}
	raw, _ := json.Marshal(body)
	var decoded struct {
		CacheRetention   string               `json:"cache_retention"`
		ReasoningSummary string               `json:"reasoning_summary"`
		Verbosity        string               `json:"verbosity"`
		Temperature      *float64             `json:"temperature"`
		MaxTokens        int                  `json:"max_tokens"`
		StreamOptions    *openAIStreamOptions `json:"stream_options"`
		ExtraVars        map[string]string    `json:"extra_vars"`
		Messages         []map[string]any     `json:"messages"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if decoded.CacheRetention != "long" || decoded.ReasoningSummary != "auto" || decoded.Verbosity != "high" ||
		decoded.Temperature == nil || *decoded.Temperature != 0.9 || decoded.MaxTokens != 64000 ||
		decoded.StreamOptions == nil || !decoded.StreamOptions.IncludeUsage {
		t.Fatalf("unexpected default body fields: %s", raw)
	}
	if decoded.ExtraVars["interactionType"] != "prompt" || decoded.ExtraVars["initiator"] != "user" {
		t.Fatalf("unexpected extra_vars: %v", decoded.ExtraVars)
	}
	if _, ok := decoded.ExtraVars["harness"]; ok {
		t.Fatalf("extra_vars must not contain legacy harness key: %v", decoded.ExtraVars)
	}
	var harness map[string]any
	if err := json.Unmarshal([]byte(decoded.ExtraVars["harnessMetadata"]), &harness); err != nil {
		t.Fatalf("harnessMetadata is not JSON: %v", decoded.ExtraVars["harnessMetadata"])
	}
	if harness["schemaVersion"] != float64(1) || harness["harnessVersion"] != account.DefaultWorkBuddyHarnessVersion ||
		harness["contextWindowId"] == "" || harness["stepIndex"] != float64(0) {
		t.Fatalf("unexpected harnessMetadata: %v", harness)
	}
	if len(decoded.Messages) != 3 {
		t.Fatalf("messages=%d", len(decoded.Messages))
	}
	for _, msg := range decoded.Messages {
		if _, ok := msg["extra_fields"]; ok {
			t.Fatalf("messages must not inject extra_fields: %v", msg)
		}
	}
	if strings.Contains(string(raw), "X-Model-ID") {
		t.Fatalf("unexpected X-Model-ID in body: %s", raw)
	}

	// 环境变量覆盖 cache_retention 与 extra_vars。
	t.Setenv("BUDDY_CACHE_RETENTION", "short")
	t.Setenv("BUDDY_EXTRA_VARS", `{"foo":"bar"}`)
	body, err = p.buildRequestBody(req, false, "")
	if err != nil {
		t.Fatalf("buildRequestBody override: %v", err)
	}
	raw, _ = json.Marshal(body)
	decoded.StreamOptions = nil
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode override body: %v", err)
	}
	if decoded.CacheRetention != "short" || decoded.ExtraVars["foo"] != "bar" {
		t.Fatalf("env overrides not applied: cache=%q extra=%v", decoded.CacheRetention, decoded.ExtraVars)
	}
	if decoded.StreamOptions != nil {
		t.Fatalf("non-stream request must omit stream_options: %s", raw)
	}

	// 关闭思考：reasoning_effort=none；动态实测 reasoning_summary=auto 在 effort=none 时仍出现。
	req.ReasoningEffort = "none"
	body, err = p.buildRequestBody(req, false, "")
	if err != nil {
		t.Fatalf("buildRequestBody none: %v", err)
	}
	if body.ReasoningEffort != "none" || body.ReasoningSummary != "auto" {
		t.Fatalf("thinking off must send reasoning_effort=none with reasoning_summary=auto: %+v", body)
	}
}
