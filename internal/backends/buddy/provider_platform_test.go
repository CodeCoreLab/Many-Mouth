package buddy

import (
	"encoding/json"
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
		"ENTERPRISE_SKIP_DEVICE_TOKEN", "OPEN_CHAT",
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

	t.Setenv("BUDDY_PLATFORM", "ide")
	cb := account.NewClient(accountConfigFromEnv(), nil)
	cfg = cb.Config()
	if cb.PlatformKind() != account.PlatformCodeBuddy || cfg.Endpoint != account.DefaultCodeBuddyEndpoint ||
		cfg.Platform != account.DefaultCodeBuddyPlatform || cfg.AuthType != account.DefaultCodeBuddyAuthType ||
		cfg.UserAgent != account.DefaultCodeBuddyUserAgent || cfg.IDEVersion != account.DefaultCodeBuddyIDEVersion ||
		cfg.IDEType != account.DefaultCodeBuddyIDEType || cfg.TuringChannelID != account.DefaultCodeBuddyTuringChannelID ||
		cfg.TuringOverseaChannelID != account.DefaultCodeBuddyTuringOverseaChannelID ||
		cfg.TuringServerURL != account.DefaultCodeBuddyTuringServerURL ||
		cfg.DeviceInitWait != 11*time.Second || cfg.DeviceTotalWait != 22*time.Second ||
		cfg.Qimei36 != "" || cfg.ClickID != "" || cfg.FallbackIP != "" ||
		!reflect.DeepEqual(cb.Endpoints(), account.DefaultCodeBuddyEndpoints) {
		t.Fatalf("unexpected CodeBuddy config: %+v endpoints=%v", cfg, cb.Endpoints())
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
