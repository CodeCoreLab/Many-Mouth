package gateway

import (
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

// 隐式会话 key（无 X-Conversation-Id）= namespace + user + 首条用户消息 + 首条助手回复（不再含模型名）。
// 旧规则只看「模型 + user + 首条用户消息」，同一 API key 下两个不相关对话只要开头相同（如「你好」）就会共用一个 key，
// 导致：① 第二个对话可能匹配到第一个对话的 native_sessions（cont_sig 对不上时放弃续聊，但会话表被串写）；
// ② 极端情况 cont_sig 碰巧一致时，把别人的服务端历史接到本对话。
// 新规则加入首条助手回复后，只要上游回复不同，两个对话就落在不同 key 上。
func TestImplicitConversationKeyCollision(t *testing.T) {
	g := &Gateway{}
	// 第 1 轮（无助手回复）仍为临时键：同 API key + 同开头 => 同一临时键。
	// 两个对话的第 1 轮会共用这个临时键，这是接受的边界：第 1 轮本身没有可区分的材料，
	// 且第 1 轮完成后各自会按回复落到不同的完整键下。
	a := keyOf(t, g, simTurn{model: "ide-deepseek-v4.1-flash-1214", msgs: []model.Message{textMsg("user", "你好")}})
	b := keyOf(t, g, simTurn{model: "ide-glm-5.3-flash", msgs: []model.Message{textMsg("user", "你好")}})
	if a != b {
		t.Fatalf("round-1 provisional key must be model-independent, got %s vs %s", a, b)
	}
	provisional := keyOf(t, g, simTurn{model: "ide-deepseek-v4.1-flash-1214", msgs: []model.Message{
		textMsg("user", "你好"), textMsg("assistant", ""), textMsg("user", "继续"),
	}})
	if provisional != a {
		t.Fatalf("empty assistant text should keep the provisional key, got %s vs %s", provisional, a)
	}

	// 完整键：相同首条用户消息 + 相同首条助手回复 => 仍然碰撞（接受的边界：材料完全一致，无法区分）。
	c := keyOf(t, g, simTurn{model: "ide-deepseek-v4.1-flash-1214", msgs: []model.Message{
		textMsg("user", "你好"), textMsg("assistant", "hi"), textMsg("user", "第二个对话的追问"),
	}})
	d := keyOf(t, g, simTurn{model: "ide-deepseek-v4.1-flash-1214", msgs: []model.Message{
		textMsg("user", "你好"), textMsg("assistant", "hi"), textMsg("user", "第一个对话的另一条追问"),
	}})
	t.Logf("A(provisional)=%s", a)
	t.Logf("C(same first-assistant)=%s", c)
	if c != d {
		t.Fatalf("same first-user + same first-assistant should still collide by design")
	}
	if c == a {
		t.Fatalf("full key (with first assistant) must differ from the provisional key")
	}

	// 相同首条用户消息 + 不同首条助手回复 => 不再碰撞。
	e := keyOf(t, g, simTurn{model: "ide-deepseek-v4.1-flash-1214", msgs: []model.Message{
		textMsg("user", "你好"), textMsg("assistant", "你好！我是另一个对话的回复。"), textMsg("user", "追问"),
	}})
	t.Logf("E(different first-assistant)=%s", e)
	if e == c || e == a {
		t.Fatalf("different first assistant must produce a different key (cross-talk)")
	}
	// 切换模型不影响完整键
	if f := keyOf(t, g, simTurn{model: "ide-glm-5.3-flash", msgs: []model.Message{
		textMsg("user", "你好"), textMsg("assistant", "hi"), textMsg("user", "第二个对话的追问"),
	}}); f != c {
		t.Fatalf("model switch must not change the implicit key: %s vs %s", f, c)
	}

	// 不同 namespace（不同 API key）不会串
	x := keyOfNS(t, g, "ns-other", simTurn{model: "ide-deepseek-v4.1-flash-1214", msgs: []model.Message{textMsg("user", "你好")}})
	if x == a {
		t.Fatalf("different namespace should isolate keys")
	}
	t.Logf("different API key (namespace) isolates: %v", x != a)

	// 不同 user 字段不会串
	y := keyOf(t, g, simTurn{model: "ide-deepseek-v4.1-flash-1214", user: "someone", msgs: []model.Message{textMsg("user", "你好")}})
	if y == a {
		t.Fatalf("different user field should isolate keys")
	}

	// 显式会话 ID 各自独立
	e1 := keyOf(t, g, simTurn{model: "m", msgs: []model.Message{textMsg("user", "你好")}, header: "sess-1"})
	e2 := keyOf(t, g, simTurn{model: "m", msgs: []model.Message{textMsg("user", "你好")}, header: "sess-2"})
	if e1 == e2 {
		t.Fatalf("explicit session ids must differ")
	}
	t.Logf("explicit X-Conversation-Id isolates: %v", e1 != e2)
}

func keyOfNS(t *testing.T, g *Gateway, ns string, turn simTurn) string {
	t.Helper()
	req := &model.ChatRequest{Model: turn.model, Messages: turn.msgs}
	r := newSimRequest(turn.header)
	k, _, _ := g.conversationKey(req, r, ns, map[string]any{})
	return k
}
