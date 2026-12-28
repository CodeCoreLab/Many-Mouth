package trae

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

func uniqueStrings(list []string) []string {
	out := make([]string, 0, len(list))
	seen := map[string]bool{}
	for _, item := range list {
		if item != "" && !seen[item] {
			seen[item] = true
			out = append(out, item)
		}
	}
	return out
}

// --- V5 历史签名与携带 ---

type assistantSig struct {
	text  string
	calls []string
}

func assistantMessageSignature(msg model.Message) assistantSig {
	var textParts []string
	for _, part := range msg.Content {
		if part.Type == "text" || part.Type == "input_text" || part.Type == "" {
			textParts = append(textParts, part.Text)
		}
	}
	sig := assistantSig{text: strings.TrimSpace(strings.Join(textParts, ""))}
	for _, call := range msg.ToolCalls {
		sig.calls = append(sig.calls, call.ID+"\x00"+call.Function.Name)
	}
	return sig
}

func sigEqual(a, b assistantSig) bool {
	if a.text != b.text || len(a.calls) != len(b.calls) {
		return false
	}
	for i := range a.calls {
		if a.calls[i] != b.calls[i] {
			return false
		}
	}
	return true
}

// plainHistoryView 返回用于读取消息的明文视图。
// 加密 history 只在内存中解密，绝不改写或回写原始持久化对象。
func plainHistoryView(history map[string]any) map[string]any {
	if history == nil || !upstream.IsEncryptedHistory(history) {
		return history
	}
	plain, err := upstream.DecryptEncryptedHistory(history)
	if err != nil || plain == nil {
		return nil
	}
	if _, ok := plain["history_id"]; !ok {
		if id := strValue(history["history_id"]); id != "" {
			plain["history_id"] = id
		}
	}
	if _, ok := plain["source"]; !ok {
		if source := strValue(history["source"]); source != "" {
			plain["source"] = source
		}
	}
	return plain
}

func historyMessages(history map[string]any) []any {
	history = plainHistoryView(history)
	if history == nil {
		return nil
	}
	raw := history["messages"]
	if s, ok := raw.(string); ok {
		var parsed map[string]any
		if json.Unmarshal([]byte(s), &parsed) == nil {
			raw = parsed
		}
	}
	holder, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	list, _ := holder["raw_messages"].([]any)
	return list
}

func v5LastAssistantSignature(session *upstream.NativeSession) (assistantSig, bool) {
	if session == nil {
		return assistantSig{}, false
	}
	var actual assistantSig
	found := false
	for _, history := range session.Histories {
		for _, rawMsg := range historyMessages(history) {
			item, ok := rawMsg.(map[string]any)
			if !ok || strings.ToLower(strValue(item["role"])) != "assistant" {
				continue
			}
			var textParts []string
			switch content := item["content"].(type) {
			case string:
				textParts = append(textParts, content)
			case []any:
				for _, p := range content {
					if pm, ok := p.(map[string]any); ok {
						if t, ok := pm["text"].(string); ok {
							textParts = append(textParts, t)
						}
					}
				}
			}
			sig := assistantSig{text: strings.TrimSpace(strings.Join(textParts, ""))}
			if calls, ok := item["tool_calls"].([]any); ok {
				for _, rawCall := range calls {
					call, ok := rawCall.(map[string]any)
					if !ok {
						continue
					}
					fn, _ := call["function_call"].(map[string]any)
					if fn == nil {
						fn, _ = call["function"].(map[string]any)
					}
					name := ""
					if fn != nil {
						name = strValue(fn["name"])
					}
					if name == "" {
						name = strValue(call["name"])
					}
					sig.calls = append(sig.calls, strValue(call["id"])+"\x00"+name)
				}
			}
			actual = sig
			found = true
		}
	}
	if !found || (actual.text == "" && len(actual.calls) == 0) {
		return assistantSig{}, false
	}
	return actual, true
}

func v5HistoryMatchesPayload(session *upstream.NativeSession, messages []model.Message) bool {
	if session == nil || len(session.Pending) > 0 {
		return false
	}
	var expected assistantSig
	found := false
	for _, msg := range messages {
		if msg.Role == model.RoleAssistant {
			expected = assistantMessageSignature(msg)
			found = true
		}
	}
	if !found {
		return false
	}
	actual, ok := v5LastAssistantSignature(session)
	return ok && sigEqual(actual, expected)
}

func v5FirstUserText(history map[string]any) string {
	for _, rawMsg := range historyMessages(history) {
		item, ok := rawMsg.(map[string]any)
		if !ok || strings.ToLower(strValue(item["role"])) != "user" {
			continue
		}
		switch content := item["content"].(type) {
		case string:
			return content
		case []any:
			var b strings.Builder
			for _, p := range content {
				if pm, ok := p.(map[string]any); ok {
					b.WriteString(strValue(pm["text"]))
				}
			}
			return b.String()
		}
		return ""
	}
	return ""
}

func v5CarryPlan(accountID string, sources []*upstream.NativeSession, messages []model.Message, load func(*upstream.NativeSession)) (*upstream.NativeSession, []model.Message) {
	sorted := append([]*upstream.NativeSession(nil), sources...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i] == nil {
			return false
		}
		if sorted[j] == nil {
			return true
		}
		return sorted[i].UpdatedAt > sorted[j].UpdatedAt
	})
	sources = sorted
	opening := ""
	for _, msg := range messages {
		if msg.Role == model.RoleUser {
			opening = strings.TrimSpace(upstreamTextOfMessage(msg))
			break
		}
	}
	for _, source := range sources {
		if source == nil || source.AccountID != accountID {
			continue
		}
		if load != nil {
			load(source)
		}
		if len(source.Histories) == 0 || len(source.HistoryIDs) == 0 {
			continue
		}
		pendingIDs := map[string]bool{}
		for _, item := range source.Pending {
			pendingIDs[strValue(item["id"])] = true
		}
		var sig assistantSig
		var hasSig bool
		if len(pendingIDs) == 0 {
			sig, hasSig = v5LastAssistantSignature(source)
			if !hasSig {
				continue
			}
		}
		if opening != "" {
			var firstEntry map[string]any
			for _, history := range source.Histories {
				if strValue(history["source"]) == "user_input" {
					firstEntry = history
					break
				}
			}
			prefix := opening
			if runes := []rune(prefix); len(runes) > 120 {
				prefix = string(runes[:120])
			}
			if firstEntry == nil || !strings.Contains(v5FirstUserText(firstEntry), prefix) {
				continue
			}
		}
		index := -1
		for pos, msg := range messages {
			if msg.Role != model.RoleAssistant {
				continue
			}
			if len(pendingIDs) > 0 {
				for _, call := range msg.ToolCalls {
					if pendingIDs[call.ID] {
						index = pos
						break
					}
				}
			} else if sigEqual(assistantMessageSignature(msg), sig) {
				index = pos
			}
		}
		if index < 0 {
			continue
		}
		return source, messages[index+1:]
	}
	return nil, nil
}
