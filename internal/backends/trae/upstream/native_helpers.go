package upstream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

// marshalCompactString 序列化为紧凑 JSON 字符串，避免 json.Marshal + string() 的双份拷贝。
func marshalCompactString(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	if err := enc.Encode(v); err != nil {
		return ""
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func nativeTextOfPart(part model.ContentPart) string {
	typ := strings.ToLower(part.Type)
	switch typ {
	case "text", "input_text", "output_text", "":
		return part.Text
	case "image_url", "input_image", "image":
		return ""
	}
	if isAttachmentBlockType(typ) {
		return AttachmentText(part, AttachmentTextLimit)
	}
	if part.Text != "" {
		return part.Text
	}
	if len(part.Raw) > 0 {
		var compact bytes.Buffer
		if json.Compact(&compact, part.Raw) == nil {
			return compact.String()
		}
		return string(part.Raw)
	}
	raw, _ := json.Marshal(map[string]any{
		"type": part.Type, "text": part.Text, "image_url": part.ImageURL,
		"mime_type": part.MimeType, "file_name": part.FileName,
	})
	return string(raw)
}

func nativeTextOfParts(parts []model.ContentPart) string {
	if len(parts) == 0 {
		return ""
	}
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		text := nativeTextOfPart(part)
		if text != "" {
			out = append(out, text)
		}
	}
	return strings.Join(out, "\n")
}

func nativeTextOfMessage(msg model.Message) string { return nativeTextOfParts(msg.Content) }

func isImageType(t string) bool {
	switch strings.ToLower(t) {
	case "image_url", "image", "input_image":
		return true
	}
	return false
}

func contentHasImages(parts []model.ContentPart) bool {
	for _, part := range parts {
		if isImageType(part.Type) {
			return true
		}
	}
	return false
}

func imagePartURL(part model.ContentPart) string {
	if part.ImageURL != "" {
		return part.ImageURL
	}
	if part.Data != "" {
		mime := part.MimeType
		if mime == "" {
			mime = "image/png"
		}
		if strings.HasPrefix(part.Data, "data:") {
			return part.Data
		}
		return "data:" + mime + ";base64," + part.Data
	}
	return ""
}

// CollectImageURLs 按出现顺序收集消息中的图片地址。
func CollectImageURLs(messages []model.Message) []string {
	var urls []string
	for _, msg := range messages {
		for _, part := range msg.Content {
			if !isImageType(part.Type) {
				continue
			}
			if url := imagePartURL(part); url != "" {
				urls = append(urls, url)
			}
		}
	}
	return urls
}

// LastUserImage 取尾部连续用户消息里最近一条带图消息（下标和内容）。
func LastUserImage(messages []model.Message) (int, []model.ContentPart) {
	items := messages
	for i := len(items) - 1; i >= 0; i-- {
		if strings.ToLower(string(items[i].Role)) != "user" {
			break
		}
		if contentHasImages(items[i].Content) {
			return i, items[i].Content
		}
	}
	return -1, nil
}

func currentToolIndexes(messages []model.Message) map[int]bool {
	lastAssistant := -1
	for i, msg := range messages {
		if strings.ToLower(string(msg.Role)) == "assistant" {
			lastAssistant = i
		}
	}
	out := map[int]bool{}
	for i := lastAssistant + 1; i < len(messages); i++ {
		role := strings.ToLower(string(messages[i].Role))
		if role == "tool" || role == "function" {
			out[i] = true
		}
	}
	return out
}

// ToolImageURLs 收集本轮工具结果里的图片地址（去重）。
func ToolImageURLs(messages []model.Message) []string {
	var urls []string
	seen := map[string]bool{}
	for _, idx := range sortedIndexes(currentToolIndexes(messages)) {
		for _, part := range messages[idx].Content {
			if !isImageType(part.Type) {
				continue
			}
			url := imagePartURL(part)
			if url != "" && !seen[url] {
				seen[url] = true
				urls = append(urls, url)
			}
		}
	}
	return urls
}

func sortedIndexes(set map[int]bool) []int {
	out := make([]int, 0, len(set))
	for i := range set {
		out = append(out, i)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

const (
	ToolImagePlaceholder = "[工具结果图片 #%d，已作为本轮附件]"
	ToolImageBroken      = "[工具结果图片，加载失败]"
)

// MarkToolImages 把本轮工具结果里的图片块替换为引用文字（原地复制）。
func MarkToolImages(messages []model.Message, uploaded map[string]string) []model.Message {
	order := map[string]int{}
	current := currentToolIndexes(messages)
	toolURLs := ToolImageURLs(messages)
	seq := 0
	for _, url := range toolURLs {
		if _, ok := uploaded[url]; !ok {
			continue
		}
		seq++
		order[url] = seq
	}
	out := make([]model.Message, len(messages))
	for i, msg := range messages {
		if !current[i] {
			out[i] = msg
			continue
		}
		changed := false
		parts := make([]model.ContentPart, 0, len(msg.Content))
		for _, part := range msg.Content {
			url := ""
			if isImageType(part.Type) {
				url = imagePartURL(part)
			}
			if url == "" {
				parts = append(parts, part)
				continue
			}
			changed = true
			text := ToolImageBroken
			if uploaded[url] != "" {
				seq := order[url]
				text = fmt.Sprintf(ToolImagePlaceholder, seq)
			}
			parts = append(parts, model.ContentPart{Type: "text", Text: text})
		}
		if changed {
			copyMsg := msg
			copyMsg.Content = parts
			out[i] = copyMsg
		} else {
			out[i] = msg
		}
	}
	return out
}

func textWithImageRefs(parts []model.ContentPart, refs []ImageRef, cursor *int) string {
	var blocks []string
	for _, part := range parts {
		if isImageType(part.Type) {
			if *cursor < len(refs) {
				seq := refs[*cursor].Seq
				*cursor = *cursor + 1
				blocks = append(blocks, fmt.Sprintf("[历史图片 #%d]", seq))
			} else {
				blocks = append(blocks, "[历史图片（已省略）]")
			}
			continue
		}
		if text := nativeTextOfPart(part); text != "" {
			blocks = append(blocks, text)
		}
	}
	return strings.Join(blocks, "\n")
}

// RenderMessageBlocks 把统一消息渲染成原生通道使用的纯文本块（尚未拼接），
// 便于调用方先用 NativeBlocksMetrics 计算规模再决定截断额度。
func RenderMessageBlocks(messages []model.Message, imageRefs []ImageRef, attachedImageIndex int) []string {
	return renderNativeBlocks(messages, imageRefs, attachedImageIndex)
}

// RenderMessages 把统一消息渲染成原生通道使用的纯文本对话记录。
func RenderMessages(messages []model.Message, limit int, imageRefs []ImageRef, attachedImageIndex int) string {
	return JoinNativeBlocks(renderNativeBlocks(messages, imageRefs, attachedImageIndex), limit)
}

func renderNativeBlocks(messages []model.Message, imageRefs []ImageRef, attachedImageIndex int) []string {
	lastUser := -1
	for i, msg := range messages {
		if strings.ToLower(string(msg.Role)) == "user" {
			lastUser = i
		}
	}
	cursor := 0
	var blocks []string
	for index, msg := range messages {
		role := strings.ToLower(string(msg.Role))
		var text string
		if role == "user" && index != lastUser && index != attachedImageIndex {
			text = textWithImageRefs(msg.Content, imageRefs, &cursor)
		} else {
			text = nativeTextOfMessage(msg)
		}
		if role == "tool" {
			callID := msg.ToolCallID
			if callID == "" {
				callID = "unknown"
			}
			blocks = append(blocks, fmt.Sprintf("[tool result for %s | the client already executed this call; the result is final and must not be re-run]\n%s", callID, text))
			continue
		}
		if role == "assistant" {
			if len(msg.ToolCalls) > 0 {
				var rendered []string
				for _, call := range msg.ToolCalls {
					args := call.Function.Arguments
					if args == "" {
						args = "{}"
					}
					name := call.Function.Name
					if name == "" {
						name = "tool"
					}
					rendered = append(rendered, name+"("+args+")")
				}
				blocks = append(blocks, "[assistant tool calls]\n"+strings.Join(rendered, "\n"))
				if text == "" {
					continue
				}
			}
			blocks = append(blocks, "[assistant]\n"+text)
			continue
		}
		blocks = append(blocks, "["+role+"]\n"+text)
	}
	return blocks
}

// NativeBlocksMetrics 返回过滤空白块并按 "\n\n" 拼接后的字符数与字节数，
// 与对拼接结果做 rune 计数/len 完全一致。
func NativeBlocksMetrics(blocks []string) (chars int, bytesLen int) {
	count := 0
	for _, block := range blocks {
		if strings.TrimSpace(block) == "" {
			continue
		}
		if count > 0 {
			chars += 2
			bytesLen += 2
		}
		chars += utf8.RuneCountInString(block)
		bytesLen += len(block)
		count++
	}
	return chars, bytesLen
}

// JoinNativeBlocks 过滤空白块后按 "\n\n" 拼接；limit > 0 时按字符数截断。
func JoinNativeBlocks(blocks []string, limit int) string {
	if limit > 0 {
		return truncateNativeBlocks(blocks, limit)
	}
	count := 0
	total := 0
	for _, block := range blocks {
		if strings.TrimSpace(block) == "" {
			continue
		}
		if count > 0 {
			total += 2
		}
		total += len(block)
		count++
	}
	if count == 0 {
		return ""
	}
	if count == 1 {
		for _, block := range blocks {
			if strings.TrimSpace(block) != "" {
				return block
			}
		}
	}
	var b strings.Builder
	b.Grow(total)
	first := true
	for _, block := range blocks {
		if strings.TrimSpace(block) == "" {
			continue
		}
		if !first {
			b.WriteString("\n\n")
		}
		b.WriteString(block)
		first = false
	}
	return b.String()
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

// prefixRunes 返回前 n 个字符；返回原字符串切片的子串，不复制内容。
func prefixRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

// suffixRunes 返回后 n 个字符；返回原字符串切片的子串，不复制内容。
func suffixRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for i := len(s); i > 0; {
		_, size := utf8.DecodeLastRuneInString(s[:i])
		if size <= 0 {
			size = 1
		}
		i -= size
		count++
		if count == n {
			return s[i:]
		}
	}
	return s
}

func clipNativeBlock(block string, room int) string {
	const template = "\n...[omitted %d chars of this message]...\n"
	if room <= runeLen(fmt.Sprintf(template, 0))+64 {
		return ""
	}
	total := runeLen(block)
	if total <= room {
		return block
	}
	inner := room - 24
	headLen := int(float64(inner) * 0.7)
	tailLen := inner - headLen
	if headLen < 0 {
		headLen = 0
	}
	if tailLen < 0 {
		tailLen = 0
	}
	omitted := total - headLen - tailLen
	if omitted < 0 {
		omitted = 0
	}
	return prefixRunes(block, headLen) + fmt.Sprintf(template, omitted) + suffixRunes(block, tailLen)
}

func truncateNativeBlocks(blocks []string, limit int) string {
	filtered := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if strings.TrimSpace(block) != "" {
			filtered = append(filtered, block)
		}
	}
	joined := strings.Join(filtered, "\n\n")
	if limit <= 0 || runeLen(joined) <= limit {
		return joined
	}
	marker := "...[history truncated]..."
	headBudget := limit / 4
	var head []string
	used := 0
	for _, block := range filtered {
		cost := runeLen(block) + 2
		if used+cost > headBudget && len(head) > 0 {
			break
		}
		if cost > limit {
			break
		}
		head = append(head, block)
		used += cost
	}
	headChars := runeLen(strings.Join(head, "\n\n"))
	tailBudget := limit - headChars - runeLen(marker) - 4
	if tailBudget < 0 {
		tailBudget = 0
	}
	var tail []string
	used = 0
	for i := len(filtered) - 1; i >= len(head); i-- {
		block := filtered[i]
		cost := runeLen(block) + 2
		if used+cost <= tailBudget {
			tail = append(tail, block)
			used += cost
			continue
		}
		piece := clipNativeBlock(block, tailBudget-used)
		if piece != "" {
			tail = append(tail, piece)
		}
		break
	}
	for i, j := 0, len(tail)-1; i < j; i, j = i+1, j-1 {
		tail[i], tail[j] = tail[j], tail[i]
	}
	joinParts := func(h, t []string) string {
		parts := make([]string, 0, len(h)+1+len(t))
		parts = append(parts, h...)
		parts = append(parts, marker)
		parts = append(parts, t...)
		return strings.Join(parts, "\n\n")
	}
	joined = joinParts(head, tail)
	if runeLen(joined) > limit && len(tail) > 0 {
		excess := runeLen(joined) - limit
		oldestLen := runeLen(tail[0])
		if oldestLen > excess+32 {
			tail[0] = prefixRunes(tail[0], oldestLen-excess-16) + "…"
		} else {
			tail = tail[1:]
		}
		joined = joinParts(head, tail)
	}
	return joined
}

// PendingForMessages 找出本轮要回灌的工具调用及其结果内容。
func PendingForMessages(session *NativeSession, messages []model.Message) ([]map[string]any, map[string]string) {
	if session == nil || len(session.Pending) == 0 {
		return nil, nil
	}
	pendingIDs := map[string]bool{}
	for _, item := range session.Pending {
		pendingIDs[strValue(item["id"])] = true
	}
	contents := map[string]string{}
	for _, msg := range messages {
		if strings.ToLower(string(msg.Role)) != "tool" {
			continue
		}
		callID := msg.ToolCallID
		if pendingIDs[callID] {
			contents[callID] = nativeTextOfMessage(msg)
		}
	}
	var matched []map[string]any
	for _, item := range session.Pending {
		callID := strValue(item["id"])
		if _, ok := contents[callID]; !ok {
			continue
		}
		copyItem := copyMapShallow(item)
		copyItem["agent_run_id"] = session.AgentRunID
		matched = append(matched, copyItem)
	}
	return matched, contents
}

func messageHasPayload(msg model.Message) bool {
	for _, part := range msg.Content {
		if strings.TrimSpace(part.Text) != "" {
			return true
		}
		if part.Type != "" && part.Type != "text" {
			return true
		}
	}
	return false
}

// HasFollowupInstruction 判断工具结果之后是否还带着新的用户输入。
func HasFollowupInstruction(session *NativeSession, messages []model.Message) bool {
	if session == nil || len(session.Pending) == 0 {
		return false
	}
	pendingIDs := map[string]bool{}
	for _, item := range session.Pending {
		pendingIDs[strValue(item["id"])] = true
	}
	firstTool := -1
	lastUser := -1
	for i, msg := range messages {
		role := strings.ToLower(string(msg.Role))
		if role == "tool" && firstTool < 0 && pendingIDs[msg.ToolCallID] {
			firstTool = i
		} else if role == "user" && messageHasPayload(msg) {
			lastUser = i
		}
	}
	return firstTool >= 0 && lastUser > firstTool
}

// FollowupUserMessages 返回工具结果之后追加的用户消息；遇到其他角色返回 nil。
func FollowupUserMessages(session *NativeSession, messages []model.Message) []model.Message {
	if session == nil || len(session.Pending) == 0 {
		return nil
	}
	pendingIDs := map[string]bool{}
	for _, item := range session.Pending {
		pendingIDs[strValue(item["id"])] = true
	}
	seenTool := false
	var tail []model.Message
	for _, msg := range messages {
		role := strings.ToLower(string(msg.Role))
		if role == "tool" {
			if pendingIDs[msg.ToolCallID] {
				seenTool = true
			}
			continue
		}
		if !seenTool {
			continue
		}
		if role != "user" {
			return nil
		}
		if messageHasPayload(msg) {
			tail = append(tail, msg)
		}
	}
	return tail
}

// StateIsFresh 判断会话状态是否还在 TTL 内。
func StateIsFresh(session *NativeSession, ttl int64) bool {
	if session == nil || ttl <= 0 {
		return true
	}
	if session.UpdatedAt <= 0 {
		return true
	}
	return time.Now().Unix()-session.UpdatedAt <= ttl
}

func BuiltinSubagentPending(pending []map[string]any) bool {
	for _, item := range pending {
		if _, ok := item["patch"]; ok {
			return true
		}
	}
	return false
}

func ViewImageEntry() map[string]any {
	return map[string]any{
		"name":         ViewImageName,
		"description":  "查看对话历史里的图片。参数 index 取自正文中的 [历史图片 #n]，只在需要确认历史图片内容时调用。",
		"input_schema": `{"type":"object","properties":{"index":{"type":"integer"}},"required":["index"]}`,
	}
}

func ReadToolResultEntry() map[string]any {
	return map[string]any{
		"name":         ReadToolResultName,
		"description":  "当某条工具结果因过长被截断（正文里有省略提示）时，按 offset/limit 分段读取该工具调用保存的完整结果。tool_call_id 取省略提示中的调用 id，offset 为字符偏移，limit 为本次最多返回的字符数（默认 4000）。",
		"input_schema": `{"type":"object","properties":{"tool_call_id":{"type":"string"},"offset":{"type":"integer"},"limit":{"type":"integer"}},"required":["tool_call_id"]}`,
	}
}

// NativeToolsForRequest 构造原生通道工具清单与回映。
func NativeToolsForRequest(tools []model.Tool, toolChoice *model.ToolChoice, useV5, hasImages bool) ([]map[string]any, map[string]string) {
	entries, backMap := ToolPayload(tools, toolChoice)
	if hasImages {
		entries = append(entries, ViewImageEntry())
		copied := map[string]string{}
		for k, v := range backMap {
			copied[k] = v
		}
		copied[NativeMcpToolPrefix+ViewImageName] = ViewImageName
		backMap = copied
	}
	if !useV5 {
		entries = append(entries, ReadToolResultEntry())
		copied := map[string]string{}
		for k, v := range backMap {
			copied[k] = v
		}
		copied[NativeMcpToolPrefix+ReadToolResultName] = ReadToolResultName
		backMap = copied
	}
	return entries, backMap
}

// ToolPayloadWithChoices 支持字符串 tool_choice 形式。
func NativeToolsForRequestChoice(tools []model.Tool, toolChoice *model.ToolChoice, useV5, hasImages bool) ([]map[string]any, map[string]string) {
	return NativeToolsForRequest(tools, toolChoice, useV5, hasImages)
}
