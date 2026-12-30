package gateway

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

// 模拟「不带会话 ID 的客户端」（部分 harness 不发 X-Conversation-Id）：
// 网关按 namespace+user+首条用户消息+首条助手回复 生成稳定 key（不再含模型名，切换模型也能续聊），多轮对话靠它续聊。
// 第 1 轮请求里没有助手回复，得到的是「临时键」；第 1 轮完成后后端会把会话同时落到「完整键」下。
// 批量模拟 500 组多轮请求，验证同一对话各轮 key 一致、不同对话 key 不同，
// 并列出哪些真实场景会让 key 漂移（这些场景下续聊必然失效，只能全量重放）。

type simTurn struct {
	model  string
	user   string
	msgs   []model.Message
	header string
}

func textMsg(role, text string) model.Message {
	return model.Message{Role: model.Role(role), Content: []model.ContentPart{{Type: "text", Text: text}}}
}

func keyOf(t *testing.T, g *Gateway, turn simTurn) string {
	t.Helper()
	req := &model.ChatRequest{Model: turn.model, Messages: turn.msgs}
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	if turn.header != "" {
		r.Header.Set("X-Conversation-Id", turn.header)
	}
	extras := map[string]any{}
	if turn.user != "" {
		extras["user"] = turn.user
	}
	k, _, _ := g.conversationKey(req, r, "ns-test", extras)
	return k
}

func TestImplicitConversationKeyStability500(t *testing.T) {
	g := &Gateway{}
	const dialogues = 100
	const rounds = 5
	stable := 0

	for d := 0; d < dialogues; d++ {
		modelName := "ide-deepseek-v4.1-flash-1214"
		if d%10 == 3 {
			modelName = "ide-glm-5.3-flash"
		}
		user := ""
		if d%7 == 0 {
			user = fmt.Sprintf("u%d", d)
		}
		first := fmt.Sprintf("对话 %d 的第一条消息：帮我看看这个函数", d)
		history := []model.Message{textMsg("system", "你是一个编码助手"), textMsg("user", first)}
		var firstKey string
		for i := 0; i < rounds; i++ {
			history = append(history,
				textMsg("assistant", fmt.Sprintf("第%d轮回复", i+1)),
				textMsg("user", fmt.Sprintf("第%d轮追问", i+1)))
			k := keyOf(t, g, simTurn{model: modelName, user: user, msgs: append([]model.Message(nil), history...)})
			if i == 0 {
				firstKey = k
			} else if k != firstKey {
				t.Fatalf("dialogue %d round %d: implicit key drifted (%s -> %s)", d, i+1, firstKey, k)
			}
		}
		stable++
	}
	if stable != dialogues {
		t.Fatalf("stable=%d/%d", stable, dialogues)
	}

	seen := map[string]bool{}
	for d := 0; d < 50; d++ {
		k := keyOf(t, g, simTurn{model: "m", msgs: []model.Message{textMsg("user", fmt.Sprintf("unique %d", d))}})
		if seen[k] {
			t.Fatalf("two dialogues collapsed to same key %s", k)
		}
		seen[k] = true
	}

	base := []model.Message{textMsg("user", "首条"), textMsg("assistant", "答"), textMsg("user", "追问")}
	baseKey := keyOf(t, g, simTurn{model: "m", msgs: base})

	driftCases := []struct {
		name string
		turn simTurn
	}{
		{"change_user_field", simTurn{model: "m", user: "someone", msgs: base}},
		{"rewrite_first_message", simTurn{model: "m", msgs: []model.Message{textMsg("user", "首条改了"), textMsg("assistant", "答"), textMsg("user", "追问")}}},
		{"drop_first_message", simTurn{model: "m", msgs: []model.Message{textMsg("assistant", "答"), textMsg("user", "追问")}}},
		{"different_first_assistant", simTurn{model: "m", msgs: []model.Message{textMsg("user", "首条"), textMsg("assistant", "别的回答"), textMsg("user", "追问")}}},
	}
	t.Logf("base key=%s", baseKey)
	for _, c := range driftCases {
		k := keyOf(t, g, c.turn)
		if k == baseKey {
			t.Fatalf("drift case %s: expected a different key, got same %s", c.name, k)
		}
		t.Logf("drift case %-26s -> %s (drifted=%v)", c.name, k, k != baseKey)
	}

	noDrift := []struct {
		name string
		turn simTurn
	}{
		{"switch_model", simTurn{model: "other-model", msgs: base}},
		{"change_system_only", simTurn{model: "m", msgs: []model.Message{textMsg("system", "新系统提示"), textMsg("user", "首条"), textMsg("assistant", "答"), textMsg("user", "追问")}}},
		{"same_first_assistant_appended_turns", simTurn{model: "m", msgs: append(append([]model.Message(nil), base...), textMsg("assistant", "答2"), textMsg("user", "再问"))}},
	}
	for _, c := range noDrift {
		k := keyOf(t, g, c.turn)
		if k != baseKey {
			t.Fatalf("stable case %s: key drifted (%s -> %s)", c.name, baseKey, k)
		}
		t.Logf("stable case %-26s -> %s (same=%v)", c.name, k, k == baseKey)
	}

	// 第 1 轮（无助手回复）为临时键；第 1 轮完成后第 2 轮请求带上助手回复，得到完整键（与临时键不同，由后端补写会话衔接）。
	provisional := keyOf(t, g, simTurn{model: "m", msgs: []model.Message{textMsg("user", "首条")}})
	if provisional == baseKey {
		t.Fatalf("round-1 provisional key should differ from full key")
	}
	// 临时键也不含模型名
	if p2 := keyOf(t, g, simTurn{model: "other-model", msgs: []model.Message{textMsg("user", "首条")}}); p2 != provisional {
		t.Fatalf("provisional key must not depend on model name")
	}
	t.Logf("round-1 provisional key=%s (full key=%s)", provisional, baseKey)

	// 显式 X-Conversation-Id 路径不受本次改动影响：同一外部 ID 得到同一作用域键，与消息内容 / 模型无关。
	e1 := keyOf(t, g, simTurn{model: "m", msgs: base, header: "sess-1"})
	e2 := keyOf(t, g, simTurn{model: "other-model", msgs: []model.Message{textMsg("user", "完全不同的消息")}, header: "sess-1"})
	if e1 != e2 {
		t.Fatalf("explicit session key must depend only on the external id: %s vs %s", e1, e2)
	}
	if e1 == baseKey {
		t.Fatalf("explicit key must not collide with an implicit key")
	}
}

func newSimRequest(header string) *http.Request {
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	if header != "" {
		r.Header.Set("X-Conversation-Id", header)
	}
	return r
}
