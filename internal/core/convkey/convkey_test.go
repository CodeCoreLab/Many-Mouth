package convkey

import (
	"regexp"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func textMsg(role, text string) model.Message {
	return model.Message{Role: model.Role(role), Content: []model.ContentPart{{Type: "text", Text: text}}}
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Key() 输出必须是稳定的 uuid5（URL 命名空间）字符串，格式与网关旧版会话键完全一致。
func TestMaterialKeyIsStableUUID(t *testing.T) {
	m := Material{Namespace: "ns-test", User: "u1", FirstUser: "hello", FirstAssistant: "hi"}
	a, b := m.Key(), m.Key()
	if a != b {
		t.Fatalf("Key() not stable: %s vs %s", a, b)
	}
	if !uuidPattern.MatchString(a) || len(a) != 36 {
		t.Fatalf("Key() = %q, want 36-char lowercase uuid", a)
	}
}

// 与旧版网关材料格式对齐：同一前缀 + 同一命名空间 + 同一分隔符，
// 用旧版含模型名的材料复现旧网关输出，证明 uuid5 / namespace 完全一致（便于回归比对）。
func TestKeyMatchesLegacyGatewayUUIDFormat(t *testing.T) {
	// 旧版材料：trae-mouth-conversation-v1\x1f<ns>\x1f<model>\x1f<user>\x1f<firstUser>\x1f<fallbackSystem>
	// 直接用相同规则手工拼出旧版材料，验证 UUID5 与命名空间没有变化（期望值为改动前网关 conversationKey 的实测输出）。
	got := legacyStyleKey("ns-legacy", "ide-deepseek-v4.1-flash-1214", "u1", "hello")
	const want = "979ad720-4db9-57d5-82ea-78409c34f549"
	if got != want {
		t.Fatalf("uuid5/namespace drifted from legacy gateway: got %s want %s", got, want)
	}
	if got2 := legacyStyleKey("ns-test", "m", "", "首条"); got2 != "3e9159a9-e289-5913-a175-d9813420af8d" {
		t.Fatalf("uuid5/namespace drifted from legacy gateway (2): got %s", got2)
	}
}

func legacyStyleKey(namespace, modelName, user, firstUser string) string {
	return KeyFromMaterial("trae-mouth-conversation-v1", namespace, modelName, user, firstUser, "")
}

// 首条助手回复为空 => 临时键；加入助手回复后 key 必须变化，且不同助手回复产生不同 key。
func TestFullKeyDiffersFromProvisionalAndByAssistant(t *testing.T) {
	provisional := Material{Namespace: "ns", User: "u", FirstUser: "q"}.Key()
	fullA := Material{Namespace: "ns", User: "u", FirstUser: "q", FirstAssistant: "a"}.Key()
	fullB := Material{Namespace: "ns", User: "u", FirstUser: "q", FirstAssistant: "b"}.Key()
	if provisional == fullA || fullA == fullB {
		t.Fatalf("keys must differ: provisional=%s fullA=%s fullB=%s", provisional, fullA, fullB)
	}
	if !(Material{FirstAssistant: "  "}).Provisional() {
		t.Fatalf("blank assistant text should count as provisional")
	}
}

// MaterialFromMessages：首条 user / 首条 assistant 的提取；无 user 时退回 system 文本；忽略后续轮次。
func TestMaterialFromMessages(t *testing.T) {
	msgs := []model.Message{
		textMsg("system", "sys"),
		textMsg("user", "q1"),
		textMsg("assistant", "a1"),
		textMsg("user", "q2"),
		textMsg("assistant", "a2"),
	}
	m := MaterialFromMessages("ns", "u", msgs)
	if m.FirstUser != "q1" || m.FirstAssistant != "a1" {
		t.Fatalf("got firstUser=%q firstAssistant=%q, want q1/a1", m.FirstUser, m.FirstAssistant)
	}
	// 追加更多轮次不改变材料
	more := append(append([]model.Message(nil), msgs...), textMsg("user", "q3"), textMsg("assistant", "a3"))
	if MaterialFromMessages("ns", "u", more).Key() != m.Key() {
		t.Fatalf("key must stay constant as turns are appended")
	}
	// 没有 user 时退回 system
	sysOnly := MaterialFromMessages("ns", "u", []model.Message{textMsg("system", "only-sys"), textMsg("assistant", "a")})
	if sysOnly.FirstUser != "only-sys" {
		t.Fatalf("no user message should fall back to system text, got %q", sysOnly.FirstUser)
	}
	// 多分段文本 + 图片 JSON 参与材料
	img := model.Message{Role: model.RoleUser, Content: []model.ContentPart{
		{Type: "input_text", Text: "part1"}, {Type: "image_url", ImageURL: "http://x/y.png"},
	}}
	if got := MessageText(img); !strings.Contains(got, "part1") || !strings.Contains(got, "http://x/y.png") {
		t.Fatalf("MessageText should include text and image url, got %q", got)
	}
}
