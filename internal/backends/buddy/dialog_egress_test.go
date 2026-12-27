package buddy

import (
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

var buddyDialogEgressHex32 = regexp.MustCompile(`^[0-9a-f]{32}$`)

// TestBuildRequestBodyDialogEgressShape 覆盖对话出站脱敏开启后的请求体形状：cache_retention=long、
// extra_vars 使用 harnessMetadata 形状、不注入自造 extra_fields._meta，且消息内容与关闭时一致（缓存前缀不变）。
func TestBuildRequestBodyDialogEgressShape(t *testing.T) {
	t.Setenv("BUDDY_CACHE_RETENTION", "")
	t.Setenv("BUDDY_EXTRA_VARS", "")
	p := &Provider{}
	req := &model.ChatRequest{
		Model: "deepseek-v4.1-flash", Stream: true, ConversationID: "conv-1", RequestID: "req-1",
		Messages: []model.Message{
			{Role: model.RoleSystem, Content: []model.ContentPart{{Type: "text", Text: "system prompt"}}},
			{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "first"}}},
			{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "reply"}}},
			{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "second"}}},
		},
	}
	decode := func(body *openAIChatRequest) map[string]any {
		raw, _ := json.Marshal(body)
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		return out
	}
	legacy := decode(buildDialogEgressBody(t, p, req, false, "acct-a"))
	sanitized := decode(buildDialogEgressBody(t, p, req, true, "acct-a"))
	if sanitized["cache_retention"] != "long" {
		t.Fatalf("dialog egress cache_retention=%v, want long", sanitized["cache_retention"])
	}
	// 动态实测默认 cache_retention 也是 long（可用 BUDDY_CACHE_RETENTION 显式覆盖）。
	if legacy["cache_retention"] != "long" {
		t.Fatalf("default cache_retention=%v, want long", legacy["cache_retention"])
	}
	vars, _ := sanitized["extra_vars"].(map[string]any)
	for _, key := range []string{"harness", "model", "growthEvent"} {
		if _, ok := vars[key]; ok {
			t.Fatalf("dialog egress extra_vars must not contain %q: %v", key, vars)
		}
	}
	if vars["initiator"] != "user" || vars["interactionType"] != "prompt" {
		t.Fatalf("unexpected dialog egress extra_vars: %v", vars)
	}
	var harness map[string]any
	if err := json.Unmarshal([]byte(asStringValue(vars["harnessMetadata"])), &harness); err != nil {
		t.Fatalf("harnessMetadata is not JSON: %v (%v)", err, vars["harnessMetadata"])
	}
	if harness["schemaVersion"] != float64(1) || harness["harnessVersion"] != account.DialogEgressHarnessVersion || harness["contextWindowId"] == "" {
		t.Fatalf("unexpected harnessMetadata: %v", harness)
	}
	if agent, _ := harness["agent"].(map[string]any); agent["depth"] != float64(0) {
		t.Fatalf("unexpected harnessMetadata.agent: %v", harness)
	}
	// 不同账号的 contextWindowId 不得碰撞。
	other := decode(buildDialogEgressBody(t, p, req, true, "acct-b"))
	otherVars := other["extra_vars"].(map[string]any)
	var otherHarness map[string]any
	_ = json.Unmarshal([]byte(asStringValue(otherVars["harnessMetadata"])), &otherHarness)
	if harness["contextWindowId"] == otherHarness["contextWindowId"] {
		t.Fatalf("contextWindowId must be isolated per account: %v", harness["contextWindowId"])
	}
	// 动态实测 messages 不带 extra_fields/_meta；开关开/关都不再注入。
	for _, msg := range sanitized["messages"].([]any) {
		if _, ok := msg.(map[string]any)["extra_fields"]; ok {
			t.Fatalf("dialog egress body must not inject extra_fields: %v", msg)
		}
	}
	legacyMessages := legacy["messages"].([]any)
	for _, msg := range legacyMessages {
		if _, ok := msg.(map[string]any)["extra_fields"]; ok {
			t.Fatalf("default body must not inject extra_fields: %v", msg)
		}
	}
	// 缓存相关前缀（messages 内容与 tools）在开关两种状态下保持一致。
	legacyJSON, _ := json.Marshal(legacyMessages)
	sanitizedJSON, _ := json.Marshal(sanitized["messages"])
	if string(legacyJSON) != string(sanitizedJSON) {
		t.Fatalf("dialog egress must not alter message content:\nlegacy=%s\nsanitized=%s", legacyJSON, sanitizedJSON)
	}
}

func buildDialogEgressBody(t *testing.T, p *Provider, req *model.ChatRequest, dialogEgress bool, accountID string) *openAIChatRequest {
	t.Helper()
	body, err := p.buildRequestBodyWithDialogEgress(req, true, "", dialogEgress, accountID)
	if err != nil {
		t.Fatalf("buildRequestBodyWithDialogEgress: %v", err)
	}
	return body
}

func asStringValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// TestNativeChatDialogEgressSanitizePerAccount 覆盖原生对话开启对话出站脱敏后的完整头/体：
// 同账号同会话会话 id 稳定，不同账号会话 id 不同，每请求标识与追踪标识随机且不折叠。
func TestNativeChatDialogEgressSanitizePerAccount(t *testing.T) {
	t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "1ms")
	t.Setenv("BUDDY_CACHE_RETENTION", "")
	t.Setenv("BUDDY_EXTRA_VARS", "")
	srv, requests := newNativeUpstream(t, nil)
	p, _, _ := newAuthTestProvider(t, srv.URL)
	p.ApplyConfig(&config.Config{DialogEgressSanitize: true})
	seedAccount(t, p, "u-a", srv.URL)
	seedAccount(t, p, "u-b", srv.URL)
	for _, accountID := range []string{"u-a", "u-a", "u-b"} {
		stream, err := openNative(p, accountID, "conv-1")
		if err != nil {
			t.Fatalf("chat %s: %v", accountID, err)
		}
		readNativeStream(t, stream)
	}
	seen := requests()
	if len(seen) != 3 {
		t.Fatalf("want 3 upstream requests, got %d", len(seen))
	}
	a1, a2, b := seen[0], seen[1], seen[2]
	convA := a1.Headers.Get("X-Conversation-ID")
	if convA == "" || convA != a2.Headers.Get("X-Conversation-ID") {
		t.Fatalf("same account/conversation must keep stable conversation id: %q / %q", convA, a2.Headers.Get("X-Conversation-ID"))
	}
	if convA == b.Headers.Get("X-Conversation-ID") {
		t.Fatalf("different accounts must not share conversation id: %q", convA)
	}
	if convA != account.DialogEgressSessionID("u-a", "conv-1") {
		t.Fatalf("X-Conversation-ID=%q, want raw per-account session id", convA)
	}
	seenIDs := map[string]bool{}
	for i, item := range seen {
		head := item.Headers
		if head.Get("X-Parent-Conversation-ID") != "" || head.Get("X-Compaction") != "" || head.Get("X-Context-Compacted") != "" {
			t.Fatalf("request %d must omit parent/compaction headers: %v", i, head)
		}
		convRequestID := head.Get("X-Conversation-Request-ID")
		messageID := head.Get("X-Conversation-Message-ID")
		requestID := head.Get("X-Request-ID")
		rootRequestID := head.Get("X-Root-Request-ID")
		local := map[string]bool{}
		for _, id := range []string{convRequestID, messageID, requestID, rootRequestID} {
			if !buddyDialogEgressHex32.MatchString(id) {
				t.Fatalf("request %d id %q must be 32 hex chars", i, id)
			}
			if local[id] {
				continue
			}
			local[id] = true
			if seenIDs[id] {
				t.Fatalf("request %d reused request id %q across requests", i, id)
			}
			seenIDs[id] = true
		}
		// 官方动态等式：Request-ID == Conversation-Message-ID，主请求 Root == Conversation-Request-ID。
		if requestID != messageID || rootRequestID != convRequestID || convRequestID == messageID {
			t.Fatalf("request %d ids mismatch official equations: conv=%q msg=%q req=%q root=%q", i, convRequestID, messageID, requestID, rootRequestID)
		}
		if head.Get("X-Agent-Runtime") != account.DialogEgressAgentRuntime || head.Get("X-Feature-Module") != account.DialogEgressFeatureModule || head.Get("X-Private-Data") != account.DialogEgressPrivateData {
			t.Fatalf("request %d dynamic headers mismatch: %v", i, head)
		}
		b3 := strings.Split(head.Get("b3"), "-")
		if len(b3) != 4 || b3[3] == "0000000000000000" || head.Get("X-B3-ParentSpanId") != b3[3] {
			t.Fatalf("request %d trace headers mismatch: b3=%q parent=%q", i, head.Get("b3"), head.Get("X-B3-ParentSpanId"))
		}
		raw, err := base64.StdEncoding.DecodeString(head.Get("X-Userinfo"))
		if err != nil {
			t.Fatalf("request %d X-Userinfo not base64: %v", i, err)
		}
		var userinfo map[string]string
		_ = json.Unmarshal(raw, &userinfo)
		wantUID := "u-a"
		if i == 2 {
			wantUID = "u-b"
		}
		if len(userinfo) != 2 || userinfo["uin"] != wantUID || userinfo["token_source"] != "password" {
			t.Fatalf("request %d userinfo=%v, want only uin/token_source for %s", i, userinfo, wantUID)
		}
	}
	// 同一会话两次请求的请求体消息一致（prompt cache 前缀不变），cache_retention 为 long。
	if a1.Body != a2.Body {
		// contextWindowId 按账号+会话稳定，请求体应完全一致。
		t.Fatalf("same conversation body must be stable for prompt cache:\n%s\n%s", a1.Body, a2.Body)
	}
	if !strings.Contains(a1.Body, `"cache_retention":"long"`) || !strings.Contains(a1.Body, `"harnessMetadata"`) {
		t.Fatalf("unexpected dialog egress body: %s", a1.Body)
	}
}

// TestNativeChatDialogEgressOffDynamicShape 覆盖开关关闭时按动态实测形状发送：会话 id 仍做派生隔离，
// 请求级标识拆分（Request-ID==Message-ID、Conversation-Request-ID 独立、主请求 Root==Conversation-Request-ID），
// 不再发送父会话/压缩头，请求体带 stream_options 与动态默认字段且不注入 extra_fields._meta。
func TestNativeChatDialogEgressOffDynamicShape(t *testing.T) {
	t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "1ms")
	srv, requests := newNativeUpstream(t, nil)
	p, _, _ := newAuthTestProvider(t, srv.URL)
	seedAccount(t, p, "u-off", srv.URL)
	for i := 0; i < 2; i++ {
		stream, err := openNative(p, "u-off", "conv-1")
		if err != nil {
			t.Fatalf("chat %d: %v", i, err)
		}
		readNativeStream(t, stream)
	}
	seen := requests()
	head := seen[0].Headers
	messageID := head.Get("X-Conversation-Message-ID")
	convRequestID := head.Get("X-Conversation-Request-ID")
	if head.Get("X-Conversation-ID") != account.ConversationHeaderIDForAccount("u-off", "conv-1") {
		t.Fatalf("default conversation id=%q, want account-scoped sha256-derived", head.Get("X-Conversation-ID"))
	}
	if head.Get("X-Conversation-ID") == account.ConversationHeaderIDForAccount("u-other", "conv-1") {
		t.Fatalf("default conversation id must be isolated per upstream account: %q", head.Get("X-Conversation-ID"))
	}
	if messageID == "" || strings.Contains(messageID, "-") || convRequestID == "" || convRequestID == messageID ||
		head.Get("X-Request-ID") != messageID || head.Get("X-Root-Request-ID") != convRequestID {
		t.Fatalf("default request ids mismatch: message=%q conv=%q req=%q root=%q",
			messageID, convRequestID, head.Get("X-Request-ID"), head.Get("X-Root-Request-ID"))
	}
	if head.Get("X-Parent-Conversation-ID") != "" || head.Get("X-Compaction") != "" || head.Get("X-Context-Compacted") != "" {
		t.Fatalf("default parent/compaction headers must be omitted: %v", head)
	}
	if head.Get("X-Agent-Runtime") != account.DefaultAgentRuntime {
		t.Fatalf("default runtime=%q, want %q", head.Get("X-Agent-Runtime"), account.DefaultAgentRuntime)
	}
	if head.Get("X-Feature-Module") != account.DefaultFeatureModule || head.Get("X-Private-Data") != account.DefaultPrivateData {
		t.Fatalf("default feature/private headers mismatch: %v", head)
	}
	if seen[0].Body != seen[1].Body {
		t.Fatalf("same conversation body must be stable for prompt cache:\n%s\n%s", seen[0].Body, seen[1].Body)
	}
	body := seen[0].Body
	for _, field := range []string{
		`"stream":true`, `"stream_options":{"include_usage":true}`, `"cache_retention":"long"`,
		`"temperature":0.9`, `"max_tokens":64000`, `"verbosity":"high"`, `"reasoning_summary":"auto"`, `"harnessMetadata"`,
	} {
		if !strings.Contains(body, field) {
			t.Fatalf("default body missing %s: %s", field, body)
		}
	}
	if strings.Contains(body, `"extra_fields"`) || strings.Contains(body, `"_meta"`) {
		t.Fatalf("default body must not inject extra_fields/_meta: %s", body)
	}
}
