package trae

import (
	"encoding/json"
	"strings"

	"github.com/many-mouth/many-mouth/internal/core/fingerprint"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// cleanRequestFingerprint 在上游转发前改写系统提示与工具描述中的客户端指纹。
func cleanRequestFingerprint(req *model.ChatRequest) *model.ChatRequest {
	if req == nil {
		return nil
	}
	rules := fingerprint.EffectiveRules(nil)
	if len(rules) == 0 {
		return req
	}
	changed := false
	copyReq := *req
	copyReq.Messages = make([]model.Message, len(req.Messages))
	for i, msg := range req.Messages {
		copyMsg := msg
		role := strings.ToLower(string(msg.Role))
		if role == "system" || role == "developer" {
			copyMsg.Content = make([]model.ContentPart, len(msg.Content))
			for j, part := range msg.Content {
				copyPart := part
				if part.Type == "text" || part.Type == "input_text" || part.Type == "" {
					text := fingerprint.Rewrite(part.Text, rules)
					if text != part.Text {
						copyPart.Text = text
						changed = true
					}
				}
				copyMsg.Content[j] = copyPart
			}
		}
		copyReq.Messages[i] = copyMsg
	}
	copyReq.Tools = make([]model.Tool, len(req.Tools))
	for i, tool := range req.Tools {
		copyTool := tool
		desc := fingerprint.Rewrite(tool.Function.Description, rules)
		if desc != tool.Function.Description {
			copyTool.Function.Description = desc
			changed = true
		}
		if len(tool.Function.Parameters) > 0 {
			var schema any
			if json.Unmarshal(tool.Function.Parameters, &schema) == nil {
				if rewriteFingerprintSchema(schema, rules) {
					if raw, err := json.Marshal(schema); err == nil {
						copyTool.Function.Parameters = raw
						changed = true
					}
				}
			}
		}
		copyReq.Tools[i] = copyTool
	}
	if !changed {
		return req
	}
	return &copyReq
}

func rewriteFingerprintSchema(node any, rules []fingerprint.EffectiveRule) bool {
	changed := false
	switch v := node.(type) {
	case map[string]any:
		if desc, ok := v["description"].(string); ok {
			rewritten := fingerprint.Rewrite(desc, rules)
			if rewritten != desc {
				v["description"] = rewritten
				changed = true
			}
		}
		for _, child := range v {
			if rewriteFingerprintSchema(child, rules) {
				changed = true
			}
		}
	case []any:
		for _, child := range v {
			if rewriteFingerprintSchema(child, rules) {
				changed = true
			}
		}
	}
	return changed
}

func messagesHaveImages(messages []model.Message) bool {
	for _, msg := range messages {
		for _, part := range msg.Content {
			switch strings.ToLower(part.Type) {
			case "image_url", "image", "input_image":
				return true
			}
		}
	}
	return false
}
