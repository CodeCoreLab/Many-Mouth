package trae

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestCompressReplayMessagesKeepsSystemCurrentTurnAndRecent(t *testing.T) {
	msgs := []model.Message{
		{Role: model.RoleSystem, Content: []model.ContentPart{{Type: "text", Text: "system prompt"}}},
	}
	for i := 0; i < 6; i++ {
		msgs = append(msgs,
			model.Message{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "question-" + string(rune('a'+i)) + " " + strings.Repeat("长", 300)}}},
			model.Message{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "answer-" + string(rune('a'+i)) + " " + strings.Repeat("答", 300)}}, Reasoning: strings.Repeat("想", 500)},
		)
	}
	msgs = append(msgs, model.Message{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "current question"}}})

	out, changed := compressReplayMessages(msgs)
	if !changed {
		t.Fatal("long history should be compressed")
	}
	if len(out) != len(msgs) {
		t.Fatalf("message count = %d, want %d (old messages are condensed, not dropped)", len(out), len(msgs))
	}
	if out[0].Text() != "system prompt" {
		t.Fatalf("system message changed: %q", out[0].Text())
	}
	last := out[len(out)-1]
	if last.Role != model.RoleUser || last.Text() != "current question" {
		t.Fatalf("current user turn must be kept verbatim, got %+v", last)
	}
	// 最早的旧消息被压缩：正文变短、标注已压缩、思考过程被丢弃。
	old := out[1]
	if !strings.Contains(old.Text(), "已压缩") {
		t.Fatalf("old message should be marked compressed, got %q", old.Text())
	}
	if n := utf8.RuneCountInString(old.Text()); n > compressOldMessageRunes+8 {
		t.Fatalf("old message text runes = %d, want <= %d", n, compressOldMessageRunes+8)
	}
	if old.Reasoning != "" {
		t.Fatalf("old message reasoning should be dropped, got %d runes", utf8.RuneCountInString(old.Reasoning))
	}
	// 最近的消息（含思考）原样保留。
	recent := out[len(out)-2]
	if recent.Reasoning == "" {
		t.Fatal("recent assistant message should keep its reasoning verbatim")
	}
	if !strings.Contains(recent.Text(), strings.Repeat("答", 300)) {
		t.Fatal("recent assistant message should keep its full text")
	}
}

func TestCompressReplayMessagesShortHistoryUnchanged(t *testing.T) {
	msgs := []model.Message{
		{Role: model.RoleSystem, Content: []model.ContentPart{{Type: "text", Text: "sys"}}},
		{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}},
	}
	out, changed := compressReplayMessages(msgs)
	if changed {
		t.Fatalf("short history should not be compressed: %+v", out)
	}
	if len(out) != 2 || out[1].Text() != "hi" {
		t.Fatalf("short history altered: %+v", out)
	}
}

func TestCompressReplayMessagesKeepsUserImageParts(t *testing.T) {
	msgs := []model.Message{
		{Role: model.RoleUser, Content: []model.ContentPart{
			{Type: "text", Text: strings.Repeat("长", 400)},
			{Type: "image_url", ImageURL: "data:image/png;base64,AAAA"},
		}},
	}
	// 图像消息后面接足够多的轮次，使它落到最近窗口之外、进入压缩区。
	for i := 0; i < compressKeepRecentMessages+2; i++ {
		msgs = append(msgs,
			model.Message{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "a"}}},
			model.Message{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "q"}}},
		)
	}
	msgs = append(msgs, model.Message{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "current"}}})
	out, changed := compressReplayMessages(msgs)
	if !changed {
		t.Fatal("history should be compressed")
	}
	foundImage := false
	for _, part := range out[0].Content {
		if part.Type == "image_url" {
			foundImage = true
		}
	}
	if !foundImage {
		t.Fatal("compressed user message must keep image parts so history image refs stay aligned")
	}
	if !strings.Contains(out[0].Text(), "已压缩") {
		t.Fatalf("old user message should be condensed, got %q", out[0].Text())
	}
}
