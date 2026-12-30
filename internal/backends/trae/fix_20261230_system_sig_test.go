package trae

import (
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func sigTextMsg(role model.Role, text string) model.Message {
	return model.Message{Role: role, Content: []model.ContentPart{{Type: "text", Text: text}}}
}

// system 提示词每轮变化（时间、情绪、记忆）不应导致历史链签名变化。
func TestHistoryChainSigIgnoresSystemPrompt(t *testing.T) {
	a := []model.Message{
		sigTextMsg(model.RoleSystem, "sys A 22:00"),
		sigTextMsg(model.RoleUser, "hello"),
		sigTextMsg(model.RoleAssistant, "hi"),
	}
	b := []model.Message{
		sigTextMsg(model.RoleSystem, "sys B 22:05 with mood change"),
		sigTextMsg(model.RoleUser, "hello"),
		sigTextMsg(model.RoleAssistant, "hi"),
	}
	if historyChainSig(a) == "" {
		t.Fatal("signature must not be empty")
	}
	if historyChainSig(a) != historyChainSig(b) {
		t.Fatal("system prompt change must not alter chain signature")
	}
	dev := []model.Message{
		sigTextMsg(model.Role("developer"), "dev B"),
		sigTextMsg(model.RoleUser, "hello"),
		sigTextMsg(model.RoleAssistant, "hi"),
	}
	if historyChainSig(a) != historyChainSig(dev) {
		t.Fatal("developer prompt change must not alter chain signature")
	}
}

// 其余消息变化仍必须改变签名，且只有 system 时返回空串。
func TestHistoryChainSigStillDetectsRealChanges(t *testing.T) {
	base := []model.Message{
		sigTextMsg(model.RoleSystem, "sys"),
		sigTextMsg(model.RoleUser, "hello"),
		sigTextMsg(model.RoleAssistant, "hi"),
	}
	changed := []model.Message{
		sigTextMsg(model.RoleSystem, "sys"),
		sigTextMsg(model.RoleUser, "hello!"),
		sigTextMsg(model.RoleAssistant, "hi"),
	}
	if historyChainSig(base) == historyChainSig(changed) {
		t.Fatal("user message change must alter chain signature")
	}
	if got := historyChainSig([]model.Message{sigTextMsg(model.RoleSystem, "sys")}); got != "" {
		t.Fatalf("system-only chain signature = %q, want empty", got)
	}
	if got := historyChainSig(nil); got != "" {
		t.Fatalf("nil chain signature = %q, want empty", got)
	}
}

// 端到端：system 变化后 continuationTail 仍应识别续聊尾段。
func TestContinuationTailMatchesWithChangedSystem(t *testing.T) {
	turn1 := []model.Message{
		sigTextMsg(model.RoleSystem, "sys 22:00"),
		sigTextMsg(model.RoleUser, "q1"),
	}
	contSig := assistantTextSig("a1")
	chainSig := historyChainSigWithReply(turn1, "a1")
	turn2 := []model.Message{
		sigTextMsg(model.RoleSystem, "sys 22:05 changed"),
		sigTextMsg(model.RoleUser, "q1"),
		sigTextMsg(model.RoleAssistant, "a1"),
		sigTextMsg(model.RoleUser, "q2"),
	}
	tail, ok := continuationTail(turn2, contSig, chainSig)
	if !ok || len(tail) != 1 || tail[0].Content[0].Text != "q2" {
		t.Fatalf("continuationTail = %v, %v; want tail [q2]", tail, ok)
	}
}
