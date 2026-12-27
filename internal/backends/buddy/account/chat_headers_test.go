package account

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

var compactUUIDShape = regexp.MustCompile(`^[0-9a-f]{32}$`)

func headerMap(headers []Header) map[string]string {
	out := make(map[string]string, len(headers))
	for _, h := range headers {
		out[h.Name] = h.Value
	}
	return out
}

// TestChatHeadersFollowOfficialOrder 覆盖 WorkBuddy 对话请求头的取值与动态抓包对齐：
// Accept: application/json、平台化默认值、X-Userinfo 只含 uin/token_source、请求级标识按动态拆分。
func TestChatHeadersFollowOfficialOrder(t *testing.T) {
	c := NewClient(Config{Endpoint: "https://www.example.invalid", DeviceToken: "fake-device-token"}, nil)
	headers := c.ChatHeaders(ChatHeadersInput{
		AccessToken: "AT-fake", UID: "u-1", UIN: "10001", EnterpriseID: "ent-1", Domain: "www.workbuddy.cn",
		DepartmentFullName: "Engineering", IDSource: "uid", AuthMethod: "password",
		Model: "deepseek-fake", ConversationID: "conv-1", MessageID: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
	})

	if len(headers) < 10 || headers[0].Name != "Content-Type" || headers[1].Name != "Accept" || headers[2].Name != "User-Agent" {
		t.Fatalf("unexpected leading headers: %+v", headers)
	}
	got := headerMap(headers)
	messageID := "aaaaaaaabbbb4ccc8dddeeeeeeeeeeee"
	want := map[string]string{
		"Content-Type": "application/json", "Accept": "application/json", "User-Agent": DefaultUserAgent,
		"X-IDE-Type": DefaultIDEType, "X-IDE-Name": DefaultIDEName, "X-IDE-Version": DefaultIDEVersion,
		"X-Product":        DefaultProduct,
		"X-Client-Version": DefaultIDEVersion, "X-Client-Product": DefaultWorkBuddyClientProduct,
		"X-Agent-Intent": DefaultAgentIntent, "X-Agent-Purpose": DefaultAgentPurpose,
		"X-Agent-Runtime": DefaultAgentRuntime, "X-Agent-Type": DefaultAgentType, "X-Agent-Core": DefaultAgentCore,
		"Authorization": "Bearer AT-fake",
		"X-User-Id":     "u-1", "X-Enterprise-Id": "ent-1", "X-Tenant-Id": "ent-1",
		"X-Department-Info": "Engineering", "X-Domain": "www.workbuddy.cn",
		"X-Auth-Method":             "password",
		"X-Conversation-ID":         ConversationHeaderID("conv-1"),
		"X-Conversation-Message-ID": messageID,
		"X-Request-ID":              messageID,
		"X-Feature-Module":          DefaultFeatureModule, "X-Private-Data": DefaultPrivateData,
	}
	for name, value := range want {
		if got[name] != value {
			t.Fatalf("%s=%q, want %q (all: %+v)", name, got[name], value, headers)
		}
	}
	if got["X-Client-Platform"] == "" {
		t.Fatal("X-Client-Platform must be set")
	}
	// 动态实测 0 次出现的头一律不发送。
	for _, name := range []string{
		"X-Product-Version", "X-WB-UA", "X-Language", "X-Id-Source", "X-Env-ID", "X-Request-Trace-Id",
		"X-Requested-With", "x-codebuddy-request", "X-Parent-Conversation-ID", "X-Compaction", "X-Context-Compacted",
	} {
		if value, ok := got[name]; ok {
			t.Fatalf("%s must not be sent on WorkBuddy chat requests, got %q", name, value)
		}
	}
	// 请求级标识：Conversation-Request-ID 独立随机，主请求 Root == Conversation-Request-ID。
	convRequestID := got["X-Conversation-Request-ID"]
	if !compactUUIDShape.MatchString(convRequestID) || convRequestID == messageID {
		t.Fatalf("X-Conversation-Request-ID=%q, want independent 32 hex", convRequestID)
	}
	if got["X-Root-Request-ID"] != convRequestID {
		t.Fatalf("X-Root-Request-ID=%q, want %q", got["X-Root-Request-ID"], convRequestID)
	}
	// X-Userinfo 是 Base64 JSON，只包含 uin 与 token_source。
	raw, err := base64.StdEncoding.DecodeString(got["X-Userinfo"])
	if err != nil {
		t.Fatalf("X-Userinfo is not base64: %v", err)
	}
	var userinfo map[string]string
	if err := json.Unmarshal(raw, &userinfo); err != nil {
		t.Fatalf("X-Userinfo is not JSON: %v", err)
	}
	if len(userinfo) != 2 || userinfo["uin"] != "10001" || userinfo["token_source"] != "password" {
		t.Fatalf("unexpected userinfo: %+v", userinfo)
	}
	// 追踪头：traceparent 与 b3 同源、b3 为 4 段且父 span 非零。
	b3 := strings.Split(got["b3"], "-")
	if len(b3) != 4 || len(b3[0]) != 32 || len(b3[1]) != 16 || len(b3[3]) != 16 || b3[3] == "0000000000000000" {
		t.Fatalf("b3=%q, want 4 segments with non-zero parent", got["b3"])
	}
	if got["traceparent"] != "00-"+b3[0]+"-"+b3[1]+"-01" || got["X-B3-TraceId"] != b3[0] || got["X-B3-SpanId"] != b3[1] ||
		got["X-B3-ParentSpanId"] != b3[3] || got["X-B3-Sampled"] != "1" || got["X-Trace-ID"] != b3[0] {
		t.Fatalf("trace headers mismatch: %v", got)
	}
	// 官方对话请求不再发送 X-Model-ID；设备令牌由传输层按来源决定，不在构造结果里。
	for _, name := range []string{"X-Model-ID", "X-Device-Token", "X-Device-Token-Error", "X-Custom-Channel-Id", "X-Device-Id"} {
		if value, ok := got[name]; ok {
			t.Fatalf("%s must not be sent on chat requests, got %q", name, value)
		}
	}
}

// TestChatHeadersAuxiliary 覆盖辅助请求（如标题生成）：辅助用途、显式空 X-Feature-Module、不发 Root 请求 ID。
func TestChatHeadersAuxiliary(t *testing.T) {
	c := NewClient(Config{Endpoint: "https://www.example.invalid"}, nil)
	got := headerMap(c.ChatHeaders(ChatHeadersInput{AccessToken: "AT", UID: "u-1", ConversationID: "conv-1", Auxiliary: true}))
	if got["X-Agent-Type"] != DefaultAuxiliaryAgentType || got["X-Agent-Purpose"] != DefaultAuxiliaryAgentPurpose {
		t.Fatalf("unexpected auxiliary agent headers: %v", got)
	}
	if value, ok := got["X-Feature-Module"]; !ok || value != "" {
		t.Fatalf("auxiliary X-Feature-Module must be sent as empty, got %q (present=%v)", value, ok)
	}
	if _, ok := got["X-Root-Request-ID"]; ok {
		t.Fatalf("auxiliary requests must omit X-Root-Request-ID: %v", got)
	}
	if got["X-Request-ID"] == "" || got["X-Request-ID"] != got["X-Conversation-Message-ID"] {
		t.Fatalf("request id must equal conversation message id: %v", got)
	}
}

// TestChatHeadersCodeBuddyPlatform 覆盖 CodeBuddy CN 对话头：对话 UA/客户端标识、显式空 Feature-Module、无 W3C/B3。
func TestChatHeadersCodeBuddyPlatform(t *testing.T) {
	c := NewClient(Config{Platform: "ide"}, nil)
	if c.PlatformKind() != PlatformCodeBuddy || c.Config().Endpoint != DefaultCodeBuddyEndpoint ||
		c.Config().Platform != DefaultCodeBuddyPlatform || c.Config().AuthType != DefaultCodeBuddyAuthType ||
		c.Config().UserAgent != DefaultCodeBuddyUserAgent || c.Config().ChatUserAgent != DefaultCodeBuddyChatUserAgent {
		t.Fatalf("unexpected CodeBuddy config: %+v", c.Config())
	}
	headers := c.ChatHeaders(ChatHeadersInput{AccessToken: "AT-cb", UID: "u-cb", ConversationID: "conv-cb"})
	got := headerMap(headers)
	if got["X-IDE-Type"] != DefaultCodeBuddyIDEType || got["X-IDE-Name"] != DefaultCodeBuddyIDEType || got["X-IDE-Version"] != DefaultCodeBuddyIDEVersion {
		t.Fatalf("CodeBuddy must use CodeBuddyIDE identity: %v", got)
	}
	if got["User-Agent"] != DefaultCodeBuddyChatUserAgent {
		t.Fatalf("CodeBuddy chat UA=%q, want %q", got["User-Agent"], DefaultCodeBuddyChatUserAgent)
	}
	if got["X-Client-Version"] != DefaultCodeBuddyChatClientVersion || got["X-Client-Product"] != DefaultCodeBuddyChatClientProduct ||
		got["X-Agent-Runtime"] != DefaultCodeBuddyAgentRuntime || got["X-Requested-With"] != DefaultRequestedWith ||
		got["X-Private-Data"] != "false" || got["X-Product"] != DefaultProduct {
		t.Fatalf("unexpected CodeBuddy chat headers: %v", got)
	}
	if value, ok := got["X-Feature-Module"]; !ok || value != "" {
		t.Fatalf("CodeBuddy chat must send empty X-Feature-Module, got %q (present=%v)", value, ok)
	}
	for _, name := range []string{"X-Env-ID", "X-WB-UA", "X-Product-Version", "X-Language", "X-Request-Trace-Id", "x-codebuddy-request", "X-Id-Source"} {
		if value, ok := got[name]; ok {
			t.Fatalf("%s must not be sent on CodeBuddy chat requests, got %q", name, value)
		}
	}
	userinfo := decodeUserinfo(t, got["X-Userinfo"])
	if len(userinfo) != 2 || userinfo["uin"] != "u-cb" || userinfo["token_source"] != DefaultTokenSource {
		t.Fatalf("unexpected CodeBuddy userinfo: %v", userinfo)
	}
	caps := c.PlatformCapabilities()
	if caps.ModelCount != 36 || caps.ToolCount != 47 || caps.AgentCount != 24 ||
		caps.TuringChannelID != DefaultCodeBuddyTuringChannelID || caps.TuringOverseaChannelID != DefaultCodeBuddyTuringOverseaChannelID ||
		!caps.EnterpriseSkipDeviceToken || caps.DeviceInitWait != DefaultCodeBuddyInitWait || caps.DeviceTotalWait != DefaultCodeBuddyTotalWait {
		t.Fatalf("unexpected CodeBuddy capabilities: %+v", caps)
	}
}

// TestChatHeadersOmitEmptyValues 覆盖：账号没有企业 ID、部门或会话标识时的请求头。
func TestChatHeadersOmitEmptyValues(t *testing.T) {
	c := NewClient(Config{Endpoint: "https://www.example.invalid"}, nil)
	headers := c.ChatHeaders(ChatHeadersInput{AccessToken: "AT-fake", UID: "u-1", ConversationID: "conv-with-raw-id"})

	var names []string
	for _, h := range headers {
		names = append(names, h.Name)
		if h.Value == "" {
			t.Fatalf("%s must be omitted when its value is empty", h.Name)
		}
	}
	joined := strings.Join(names, ",")
	if strings.Contains(joined, "X-Enterprise-Id") || strings.Contains(joined, "X-Tenant-Id") ||
		strings.Contains(joined, "X-Department-Info") || strings.Contains(joined, "X-Model-ID") || !strings.Contains(joined, "X-Conversation-ID") {
		t.Fatalf("unexpected headers: %s", joined)
	}
	// 没有传域名时使用接口地址的主机名。
	for _, h := range headers {
		if h.Name == headerDomain && h.Value != "www.example.invalid" {
			t.Fatalf("X-Domain=%q", h.Value)
		}
	}
}

// TestConversationAndMessageIDs 覆盖会话标识的稳定性与请求标识的唯一性。
func TestConversationAndMessageIDs(t *testing.T) {
	if ConversationHeaderID("conv-1") != ConversationHeaderID(" conv-1 ") {
		t.Fatal("the same conversation must map to the same id")
	}
	if ConversationHeaderID("conv-1") == ConversationHeaderID("conv-2") || strings.Contains(ConversationHeaderID("conv-1"), "conv-1") {
		t.Fatal("conversation ids must be derived, not passed through")
	}
	if !uuidShape.MatchString(ConversationHeaderID("conv-1")) {
		t.Fatal("conversation ids must be UUID shaped")
	}
	if ConversationHeaderID("") == ConversationHeaderID("") {
		t.Fatal("a request without a conversation must get a fresh id")
	}
	first, second := MessageHeaderID(""), MessageHeaderID("")
	if first == second || !compactUUIDShape.MatchString(first) {
		t.Fatalf("message ids must be unique dash-less UUIDs: %q %q", first, second)
	}
	if got := MessageHeaderID("AAAAAAAA-BBBB-CCCC-DDDD-EEEEFFFF0000"); got != "AAAAAAAABBBBCCCCDDDDEEEEFFFF0000" {
		t.Fatalf("caller-provided ids keep their content without dashes, got %q", got)
	}
	if got := MessageHeaderID("unsafe id\r\n"); !compactUUIDShape.MatchString(got) {
		t.Fatalf("unsafe ids must be replaced by a generated UUID, got %q", got)
	}
}

// TestChatExchangeCarriesHeadersAndToken 覆盖对话请求经统一通道发出：请求头与构造结果一致，设备令牌只来自配置。
func TestChatExchangeCarriesHeadersAndToken(t *testing.T) {
	var header http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header = r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(srv.Close)
	c := NewClient(Config{Endpoint: srv.URL, DeviceToken: "fake-device-token"}, srv.Client())

	headers := c.ChatHeaders(ChatHeadersInput{AccessToken: "AT-fake", UID: "u-1", ConversationID: "conv-1"})
	resp, attempts, err := c.Exchange(context.Background(), EndpointChat, http.MethodPost, srv.URL+"/v2/chat/completions", []byte(`{"stream":true}`), headers)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	_ = resp.Body.Close()
	if len(attempts) != 1 || attempts[0].Status != http.StatusOK || attempts[0].Origin != srv.URL {
		t.Fatalf("unexpected attempts: %+v", attempts)
	}
	for i, h := range headers {
		if got := header.Values(h.Name); len(got) != 1 || got[0] != h.Value {
			t.Fatalf("header %d (%s) mismatch: %v", i, h.Name, got)
		}
	}
	if header.Get("X-Device-Token") != "fake-device-token" {
		t.Fatalf("X-Device-Token=%q, want the configured token", header.Get("X-Device-Token"))
	}
	if _, _, err := c.Exchange(context.Background(), EndpointID("nope"), http.MethodPost, srv.URL+"/x", nil, nil); err == nil {
		t.Fatal("an unknown endpoint must fail before sending")
	}
}
