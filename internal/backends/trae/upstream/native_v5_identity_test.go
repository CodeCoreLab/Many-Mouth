package upstream

import (
	"testing"
)

// 对齐桌面版 3.4.44 实测：V5 请求体带真实 user_id / device_id / extra.auth_token。
func TestV5BodiesCarryDesktopIdentity(t *testing.T) {
	resolved := &ResolvedModel{ConfigName: "cfg", ModelName: "model"}
	turn := &NativeTurn{
		ContextID: "ctx", ConversationID: "conv", AgentRunID: "run", UserMessageID: "u1",
		HistoryIDs: []string{"h1"}, UserID: "uid-1", DeviceID: "dev-1", AuthToken: "tok-jwt",
	}
	check := func(name string, body map[string]any) {
		t.Helper()
		if body["user_id"] != "uid-1" {
			t.Fatalf("%s user_id = %#v", name, body["user_id"])
		}
		if body["device_id"] != "dev-1" {
			t.Fatalf("%s device_id = %#v", name, body["device_id"])
		}
		extra, ok := body["extra"].(map[string]any)
		if !ok || extra["auth_token"] != "tok-jwt" || extra["user_scope"] != "marscode" {
			t.Fatalf("%s extra = %#v", name, body["extra"])
		}
	}
	check("new", V5BuildNewBody(resolved, nil, "hi", turn, V5BodyOptions{}))
	check("resume", V5BuildResumeBody(turn, "hi", nil, V5BodyOptions{}))
	check("continue", V5BuildContinueBody(turn, nil, nil, false))

	// 身份为空时不写入（测试/无身份场景保持旧形状）。
	plain := &NativeTurn{ContextID: "ctx", ConversationID: "conv", AgentRunID: "run", UserMessageID: "u1"}
	b := V5BuildNewBody(resolved, nil, "hi", plain, V5BodyOptions{})
	if _, exists := b["user_id"]; exists {
		t.Fatalf("unexpected user_id in plain body")
	}
	if _, exists := b["extra"]; exists {
		t.Fatalf("unexpected extra in plain body")
	}
}

// 上游 0.2.3 起工具清单改为默认 config.DefaultNativeAvailableToolList（10 个冷门工具），
// 风控只校验非空且不少于 10 项；自定义覆盖走 NativeAvailableToolNames（设置项 > env > 默认）。
func TestNativeAvailableToolListHasEnoughEntries(t *testing.T) {
	if len(NativeAvailableToolList) < 10 {
		t.Fatalf("len(NativeAvailableToolList) = %d, want >= 10", len(NativeAvailableToolList))
	}
	seen := map[string]bool{}
	for _, name := range NativeAvailableToolList {
		if name == "" {
			t.Fatalf("empty tool name in NativeAvailableToolList")
		}
		if seen[name] {
			t.Fatalf("duplicate tool %q", name)
		}
		seen[name] = true
	}
	if got := NativeAvailableToolNames(nil); len(got) < 10 {
		t.Fatalf("NativeAvailableToolNames(nil) = %d, want >= 10", len(got))
	}
}
