package trae

import (
	"strings"
	"unicode/utf8"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

const (
	// compressKeepRecentMessages 换号压缩时原样保留的最近消息条数（含当前轮）。
	compressKeepRecentMessages = 8
	// compressKeepRecentRunes 换号压缩时原样保留的最近消息字符上限。
	compressKeepRecentRunes = 12000
	// compressOldMessageRunes 被压缩的旧消息每条保留的字符数。
	compressOldMessageRunes = 160
	// compressOldToolRunes 被压缩的旧工具结果每条保留的字符数。
	compressOldToolRunes = 80
)

// compressReplayMessages 在换号后的全量重放前做网关侧压缩：
//   - system / developer 消息原样保留；
//   - 最后一条 user 消息及其之后的当前轮原样保留；
//   - 最近若干条消息原样保留（条数与字符数双上限）；
//   - 更早的消息只保留角色与开头片段并标注已压缩，去掉思考过程与工具调用参数，
//     避免整段历史在字节墙前被直接裁掉中间。
//
// 返回压缩后的消息与是否有改动；历史本来就短时原样返回（changed=false）。
func compressReplayMessages(messages []model.Message) ([]model.Message, bool) {
	if len(messages) == 0 {
		return messages, false
	}
	lastUser := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == model.RoleUser {
			lastUser = i
			break
		}
	}
	keepFrom := len(messages)
	if lastUser >= 0 {
		keepFrom = lastUser
	}
	recent, chars := 0, 0
	for i := len(messages) - 1; i >= 0; i-- {
		if i >= keepFrom {
			recent++
			chars += messageRunes(messages[i])
			continue
		}
		role := messages[i].Role
		if role == model.RoleSystem || role == model.RoleDeveloper {
			continue
		}
		if recent >= compressKeepRecentMessages || chars >= compressKeepRecentRunes {
			break
		}
		keepFrom = i
		recent++
		chars += messageRunes(messages[i])
	}
	out := make([]model.Message, 0, len(messages))
	changed := false
	for i, msg := range messages {
		if i >= keepFrom || msg.Role == model.RoleSystem || msg.Role == model.RoleDeveloper {
			out = append(out, msg)
			continue
		}
		compressed, ok := compressOldMessage(msg)
		if ok {
			changed = true
		}
		out = append(out, compressed)
	}
	if !changed {
		return messages, false
	}
	return out, true
}

// compressOldMessage 压缩单条旧消息：截短正文，丢弃思考过程与工具调用参数；
// 用户消息里的图片保留占位，否则渲染时的历史图片引用编号会错位。
func compressOldMessage(msg model.Message) (model.Message, bool) {
	limit := compressOldMessageRunes
	if msg.Role == model.RoleTool {
		limit = compressOldToolRunes
	}
	text := strings.TrimSpace(msg.Text())
	total := utf8.RuneCountInString(text)
	var images []model.ContentPart
	if msg.Role == model.RoleUser {
		for _, part := range msg.Content {
			if isImageContentType(part.Type) {
				images = append(images, part)
			}
		}
	}
	nonText := 0
	for _, part := range msg.Content {
		typ := strings.ToLower(part.Type)
		if typ == "text" || typ == "input_text" || typ == "output_text" || typ == "" || isImageContentType(part.Type) {
			continue
		}
		nonText++
	}
	if total <= limit && len(msg.Reasoning) == 0 && len(msg.ToolCalls) == 0 && nonText == 0 && len(images) == 0 {
		return msg, false
	}
	body := truncateRunes(text, limit)
	if total > limit {
		body += "…（已压缩）"
	}
	parts := make([]model.ContentPart, 0, len(images)+1)
	if body != "" {
		parts = append(parts, model.ContentPart{Type: "text", Text: body})
	}
	parts = append(parts, images...)
	if len(parts) == 0 {
		parts = append(parts, model.ContentPart{Type: "text", Text: "（内容已压缩）"})
	}
	return model.Message{
		Role:       msg.Role,
		Name:       msg.Name,
		ToolCallID: msg.ToolCallID,
		Content:    parts,
	}, true
}

func isImageContentType(typ string) bool {
	switch strings.ToLower(typ) {
	case "image_url", "image", "input_image":
		return true
	}
	return false
}

func truncateRunes(s string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit])
}

// messageRunes 估算一条消息占用的字符量；非文本块（图片等）按等效字符计，
// 避免带图消息被当成小消息留在最近窗口里。
func messageRunes(msg model.Message) int {
	n := utf8.RuneCountInString(msg.Text()) + utf8.RuneCountInString(msg.Reasoning)
	for _, call := range msg.ToolCalls {
		n += utf8.RuneCountInString(call.Function.Name) + utf8.RuneCountInString(call.Function.Arguments)
	}
	for _, part := range msg.Content {
		typ := strings.ToLower(part.Type)
		if typ != "text" && typ != "input_text" && typ != "output_text" && typ != "" {
			n += 4000
		}
	}
	return n
}
