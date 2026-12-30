package gateway

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/protocol"
)

const historyImageTokens = 1600

// pythonEstimateTokens 对齐 ide_chat._estimate_tokens：CJK 约 1.8 字/token，其余约 4.3 字符/token。
func pythonEstimateTokens(text string) int {
	if text == "" {
		return 0
	}
	runes := utf8.RuneCountInString(text)
	bytesLen := len(text)
	cjk := (bytesLen - runes) / 2
	if cjk > runes {
		cjk = runes
	}
	if cjk < 0 {
		cjk = 0
	}
	other := runes - cjk
	return int(float64(cjk)/1.8+float64(other)/4.3) + 1
}

func historyContentText(m model.Message) string {
	var b strings.Builder
	for _, part := range m.Content {
		typ := strings.ToLower(strings.TrimSpace(part.Type))
		if typ == "tool_result" || typ == "tool_use" {
			continue
		}
		if part.Text != "" {
			b.WriteString(part.Text)
		}
	}
	return b.String()
}

func historyImageBlocks(m model.Message) int {
	count := 0
	for _, part := range m.Content {
		if strings.ToLower(strings.TrimSpace(part.Type)) == "image_url" {
			count++
		}
	}
	return count
}

func historyMessageTokens(m model.Message, countReasoning bool) int {
	tokens := pythonEstimateTokens(historyContentText(m)) + 4
	role := strings.ToLower(string(m.Role))
	if role == "tool" || role == "function" {
		tokens += 32
	}
	if countReasoning && m.Reasoning != "" {
		tokens += pythonEstimateTokens(m.Reasoning)
	}
	tokens += historyImageBlocks(m) * historyImageTokens
	return tokens
}

// requestInputFloor 对齐 openai_routes._request_input_floor：本次请求规模估算，
// 用作返回客户端与用量记录的 prompt_tokens 下限。
func requestInputFloor(req *model.ChatRequest) int {
	if req == nil {
		return 0
	}
	total := 0
	for _, msg := range req.Messages {
		total += historyMessageTokens(msg, false)
		for _, call := range msg.ToolCalls {
			total += pythonEstimateTokens(call.Function.Arguments) + 8
		}
	}
	for _, tool := range req.Tools {
		source := map[string]any{"name": tool.Function.Name}
		if tool.Function.Description != "" {
			source["description"] = tool.Function.Description
		}
		if len(tool.Function.Parameters) > 0 {
			var params any
			if json.Unmarshal(tool.Function.Parameters, &params) == nil {
				source["parameters"] = params
			}
		}
		total += pythonEstimateTokens(protocol.PythonJSONDumps(source))
	}
	return total
}

// applyInputFloor 在 skipFloor=true（上游已压缩上下文）时豁免下限，向客户端透传真实 token 用量。
func applyInputFloor(u *model.Usage, floor int, skipFloor bool) *model.Usage {
	if u == nil {
		return nil
	}
	out := *u
	if skipFloor || floor <= 0 || out.PromptTokens >= floor {
		return &out
	}
	out.PromptTokens = floor
	out.TotalTokens = floor + out.CompletionTokens
	if out.CachedTokens > floor {
		out.CachedTokens = floor
	}
	return &out
}

func modelContextWindow(entry map[string]any) int {
	if entry == nil {
		return 0
	}
	if v := anyInt(entry["max_context"]); v > 0 {
		return v
	}
	return anyInt(entry["context_window"])
}
