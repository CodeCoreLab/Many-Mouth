package trae

import (
	"encoding/json"
	"strings"

	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
)

// --- V5 历史签名与携带 ---

type assistantSig struct {
	text  string
	calls []string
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
