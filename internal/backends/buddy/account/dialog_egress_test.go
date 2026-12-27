package account

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/egress"
)

var dialogEgressHex32 = regexp.MustCompile(`^[0-9a-f]{32}$`)

func decodeUserinfo(t *testing.T, raw string) map[string]string {
	t.Helper()
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		t.Fatalf("X-Userinfo is not base64: %v", err)
	}
	var out map[string]string
	if err := json.Unmarshal(decoded, &out); err != nil {
		t.Fatalf("X-Userinfo is not JSON: %v", err)
	}
	return out
}

// TestChatHeadersDialogEgressSanitize 覆盖对话出站脱敏开启后的对话头：会话 id 原样使用、请求级标识拆分随机、
// 条件头按需发送、追踪头随机 4 段 b3、Userinfo 与动态 Agent 默认值符合官方抓包。
func TestChatHeadersDialogEgressSanitize(t *testing.T) {
	c := NewClient(Config{Endpoint: "https://www.example.invalid"}, nil)
	in := ChatHeadersInput{
		AccessToken: "AT-fake", UID: "u-1", EnterpriseID: "ent-1", Domain: "www.workbuddy.cn",
		IDSource: "uid", AuthMethod: "bearer", ConversationID: "sess-raw-1",
		ParentConversationID: "sess-raw-1", DialogEgressSanitize: true,
	}
	first := headerMap(c.ChatHeaders(in))
	if first["X-Conversation-ID"] != "sess-raw-1" {
		t.Fatalf("X-Conversation-ID=%q, want raw session id", first["X-Conversation-ID"])
	}
	convRequestID := first["X-Conversation-Request-ID"]
	messageID := first["X-Conversation-Message-ID"]
	requestID := first["X-Request-ID"]
	rootRequestID := first["X-Root-Request-ID"]
	for _, id := range []string{convRequestID, messageID, requestID, rootRequestID} {
		if !dialogEgressHex32.MatchString(id) {
			t.Fatalf("request id %q must be 32 hex chars", id)
		}
	}
	// 官方语义：Request-ID == Conversation-Message-ID；主请求 Root == Conversation-Request-ID。
	if requestID != messageID {
		t.Fatalf("X-Request-ID=%q must equal X-Conversation-Message-ID=%q", requestID, messageID)
	}
	if convRequestID == messageID {
		t.Fatalf("X-Conversation-Request-ID must be independent from message id: %q", convRequestID)
	}
	if rootRequestID != convRequestID {
		t.Fatalf("X-Root-Request-ID=%q must equal X-Conversation-Request-ID=%q", rootRequestID, convRequestID)
	}
	// 辅助请求不发 X-Root-Request-ID。
	aux := headerMap(c.ChatHeaders(ChatHeadersInput{AccessToken: "AT", UID: "u-1", ConversationID: "sess-raw-1", DialogEgressSanitize: true, Auxiliary: true}))
	if _, ok := aux["X-Root-Request-ID"]; ok {
		t.Fatalf("auxiliary request must omit X-Root-Request-ID: %q", aux["X-Root-Request-ID"])
	}
	if aux["X-Request-ID"] != aux["X-Conversation-Message-ID"] || aux["X-Request-ID"] == aux["X-Conversation-Request-ID"] {
		t.Fatalf("auxiliary request ids mismatch: %v", aux)
	}
	if _, ok := first["X-Parent-Conversation-ID"]; ok {
		t.Fatalf("parent must be omitted when equal to current conversation: %q", first["X-Parent-Conversation-ID"])
	}
	if _, ok := first["X-Compaction"]; ok {
		t.Fatal("X-Compaction must be omitted outside compaction")
	}
	if _, ok := first["X-Context-Compacted"]; ok {
		t.Fatal("X-Context-Compacted must be omitted outside compaction")
	}
	userinfo := decodeUserinfo(t, first["X-Userinfo"])
	if len(userinfo) != 2 || userinfo["uin"] != "u-1" || userinfo["token_source"] != "bearer" {
		t.Fatalf("unexpected userinfo (want only uin + token_source): %+v", userinfo)
	}
	for name, want := range map[string]string{
		"X-Agent-Intent": DialogEgressAgentIntent, "X-Agent-Runtime": DialogEgressAgentRuntime,
		"X-Agent-Type": DialogEgressAgentType, "X-Agent-Purpose": DialogEgressAgentPurpose,
		"X-Agent-Core": DialogEgressAgentCore, "X-Feature-Module": DialogEgressFeatureModule,
		"X-Private-Data": DialogEgressPrivateData,
	} {
		if got := first[name]; got != want {
			t.Fatalf("%s=%q, want %q", name, got, want)
		}
	}
	b3 := strings.Split(first["b3"], "-")
	if len(b3) != 4 || len(b3[0]) != 32 || len(b3[1]) != 16 || len(b3[3]) != 16 || b3[3] == "0000000000000000" {
		t.Fatalf("b3=%q, want 4 segments with non-zero parent", first["b3"])
	}
	if first["X-B3-ParentSpanId"] != b3[3] || first["X-B3-ParentSpanId"] == "0000000000000000" {
		t.Fatalf("X-B3-ParentSpanId=%q, want non-zero b3 parent %q", first["X-B3-ParentSpanId"], b3[3])
	}
	if first["traceparent"] != "00-"+b3[0]+"-"+b3[1]+"-01" || first["X-B3-TraceId"] != b3[0] || first["X-Trace-ID"] != b3[0] {
		t.Fatalf("trace headers mismatch: %v", first)
	}

	// 同一会话的会话 id 保持稳定；每次请求的请求级标识与追踪标识都不同。
	second := headerMap(c.ChatHeaders(in))
	if second["X-Conversation-ID"] != first["X-Conversation-ID"] {
		t.Fatal("conversation id must stay stable within the same session")
	}
	for _, name := range []string{"X-Conversation-Request-ID", "X-Conversation-Message-ID", "X-Request-ID", "X-Root-Request-ID", "X-B3-TraceId", "X-B3-SpanId", "X-B3-ParentSpanId"} {
		if second[name] == first[name] {
			t.Fatalf("%s must be fresh per request, got %q twice", name, first[name])
		}
	}

	// 父会话有元数据且不等于当前会话时发送；压缩场景才发送压缩头。
	in.ParentConversationID = "parent-1"
	in.Compaction = "auto"
	in.ContextCompacted = "true"
	withMeta := headerMap(c.ChatHeaders(in))
	if withMeta["X-Parent-Conversation-ID"] != "parent-1" || withMeta["X-Compaction"] != "auto" || withMeta["X-Context-Compacted"] != "true" {
		t.Fatalf("conditional headers mismatch: %v", withMeta)
	}
}

// TestDialogEgressUserinfoOfficialSemantics 覆盖个人账号/企业账号的 X-Userinfo 取值与条件发送。
func TestDialogEgressUserinfoOfficialSemantics(t *testing.T) {
	c := NewClient(Config{Endpoint: "https://www.example.invalid"}, nil)
	personal := headerMap(c.ChatHeaders(ChatHeadersInput{
		AccessToken: "AT", UID: "u-personal", AuthMethod: "bearer", ConversationID: "sess-1", DialogEgressSanitize: true,
	}))
	got := decodeUserinfo(t, personal["X-Userinfo"])
	if len(got) != 2 || got["uin"] != "u-personal" || got["token_source"] != "bearer" {
		t.Fatalf("personal userinfo=%v, want uin + token_source only", got)
	}
	if _, ok := personal["X-Userinfo"]; !ok {
		t.Fatal("X-Userinfo must be sent when uid and auth method exist")
	}
	noIdentity := headerMap(c.ChatHeaders(ChatHeadersInput{
		AccessToken: "AT", UID: "u-only", ConversationID: "sess-1", DialogEgressSanitize: true,
	}))
	only := decodeUserinfo(t, noIdentity["X-Userinfo"])
	if len(only) != 2 || only["uin"] != "u-only" || only["token_source"] != DefaultTokenSource {
		t.Fatalf("X-Userinfo without auth method must use default token_source: %v", only)
	}
}

// TestDialogEgressSessionIDPerAccount 覆盖会话标识按账号隔离、同账号会话内稳定。
func TestDialogEgressSessionIDPerAccount(t *testing.T) {
	a1 := DialogEgressSessionID("acct-a", "conv-1")
	a2 := DialogEgressSessionID("acct-a", "conv-1")
	b := DialogEgressSessionID("acct-b", "conv-1")
	otherConv := DialogEgressSessionID("acct-a", "conv-2")
	if a1 != a2 {
		t.Fatal("same account and conversation must keep the same session id")
	}
	if a1 == b || a1 == otherConv || b == otherConv {
		t.Fatalf("session ids must differ across accounts/conversations: %q %q %q", a1, b, otherConv)
	}
	if !uuidShape.MatchString(a1) {
		t.Fatalf("session id %q must be UUID shaped", a1)
	}
	if first, second := DialogEgressSessionID("acct-a", ""), DialogEgressSessionID("acct-a", ""); first == second {
		t.Fatal("empty conversation must get a fresh id per request")
	}
}

// TestDialogEgressLoginStateDeviceHeadersIsolated 覆盖登录建态设备头默认按账号稳定隔离：
// 同一账号多次建态保持稳定，不同账号互不相同，不再复用安装级全局标识或每次随机。
func TestDialogEgressLoginStateDeviceHeadersIsolated(t *testing.T) {
	c := NewClient(Config{Endpoint: "https://www.example.invalid", DeviceID: "global-device", Qimei36: "qimei-global", ClickID: "click-global"}, nil)
	spec, _ := EndpointByID(EndpointLoginState)
	headersFor := func(client *Client, ctx context.Context) map[string]string {
		out := map[string]string{}
		for _, h := range client.extraHeadersForPath(ctx, spec, spec.Path()) {
			out[h.Name] = h.Value
		}
		return out
	}
	ctxA := egress.WithAccount(context.Background(), "buddy", "acct-a")
	ctxB := egress.WithAccount(context.Background(), "buddy", "acct-b")
	first := headersFor(c, ctxA)
	again := headersFor(c, ctxA)
	second := headersFor(c, ctxB)
	if first[headerDeviceID] == "" || first[headerDeviceID] == "global-device" {
		t.Fatalf("login state must use an account-scoped device id, got %q", first[headerDeviceID])
	}
	if first[headerDeviceID] != first[headerChannelDeviceID] {
		t.Fatalf("device id headers must match: %q / %q", first[headerDeviceID], first[headerChannelDeviceID])
	}
	if first[headerDeviceID] != again[headerDeviceID] || first[headerDeviceName] != again[headerDeviceName] {
		t.Fatalf("same account device id/name must stay stable: %q/%q vs %q/%q", first[headerDeviceID], first[headerDeviceName], again[headerDeviceID], again[headerDeviceName])
	}
	if first[headerDeviceID] == second[headerDeviceID] || first[headerDeviceName] == second[headerDeviceName] {
		t.Fatalf("different accounts must not share device id/name: %q / %q", first[headerDeviceID], second[headerDeviceID])
	}
	if first[headerCustomChannelID] != "unknown" {
		t.Fatalf("WorkBuddy login state X-Custom-Channel-Id=%q, want unknown", first[headerCustomChannelID])
	}
	if first[headerDeviceIDList] == "" || first[headerDeviceIDList] != again[headerDeviceIDList] || first[headerDeviceIDList] == second[headerDeviceIDList] {
		t.Fatalf("device id list must be stable per account and isolated: %q / %q / %q", first[headerDeviceIDList], again[headerDeviceIDList], second[headerDeviceIDList])
	}
	var list, listB map[string]string
	if err := json.Unmarshal([]byte(first[headerDeviceIDList]), &list); err != nil {
		t.Fatalf("X-Device-Id-List is not JSON: %v", err)
	}
	_ = json.Unmarshal([]byte(second[headerDeviceIDList]), &listB)
	if list["qimei36"] == "" || list["clickId"] == "" || list["mediaCode"] != DefaultMediaCode {
		t.Fatalf("unexpected account device id list: %v", list)
	}
	if list["qimei36"] == "qimei-global" || list["clickId"] == "click-global" {
		t.Fatalf("global device attribution must not be reused: %v", list)
	}
	if list["qimei36"] == listB["qimei36"] || list["clickId"] == listB["clickId"] {
		t.Fatalf("device attribution must be isolated per account: %v / %v", list, listB)
	}
	// 关闭脱敏开关时同样按账号稳定隔离。
	off := NewClient(Config{Endpoint: "https://www.example.invalid", DeviceID: "global-device"}, nil)
	gotOff := headersFor(off, ctxA)
	if gotOff[headerDeviceID] == "" || gotOff[headerDeviceID] == "global-device" || gotOff[headerDeviceID] != first[headerDeviceID] {
		t.Fatalf("dialog egress off must keep the same account-scoped device id, got %q want %q", gotOff[headerDeviceID], first[headerDeviceID])
	}
	// 未配置 qimei/click 时省略整个 X-Device-Id-List。
	if _, ok := gotOff[headerDeviceIDList]; ok {
		t.Fatalf("X-Device-Id-List must be omitted without qimei/click, got %q", gotOff[headerDeviceIDList])
	}
	// 登录建态尚无上游账号 ID 时按登录会话种子隔离设备标识，不同登录会话互不相同。
	loginA := headersFor(c, withDeviceAccount(context.Background(), "login-session-a"))
	loginB := headersFor(c, withDeviceAccount(context.Background(), "login-session-b"))
	if loginA[headerDeviceID] == "" || loginA[headerDeviceID] == "global-device" || loginA[headerDeviceID] == loginB[headerDeviceID] {
		t.Fatalf("login sessions must not share installation device id: %q / %q", loginA[headerDeviceID], loginB[headerDeviceID])
	}
	// CodeBuddy 不发渠道头与设备归因列表，只带设备标识与名称。
	cb := NewClient(Config{Endpoint: "https://www.example.invalid", Platform: "ide", DeviceID: "global-device", Qimei36: "qimei-global", ClickID: "click-global"}, nil)
	cbHeaders := headersFor(cb, ctxA)
	if _, ok := cbHeaders[headerCustomChannelID]; ok {
		t.Fatalf("CodeBuddy must not send X-Custom-Channel-Id: %q", cbHeaders[headerCustomChannelID])
	}
	if _, ok := cbHeaders[headerDeviceIDList]; ok {
		t.Fatalf("CodeBuddy must not send X-Device-Id-List: %q", cbHeaders[headerDeviceIDList])
	}
	if cbHeaders[headerDeviceID] == "" || cbHeaders[headerDeviceID] == "global-device" || cbHeaders[headerDeviceID] != cbHeaders[headerChannelDeviceID] {
		t.Fatalf("CodeBuddy login state must carry an account-scoped device id: %v", cbHeaders)
	}
}
