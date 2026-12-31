// Package convkey 提供隐式会话键（无 X-Conversation-Id 的客户端）的统一计算规则，
// 供网关（internal/core/gateway）与 Trae 后端（internal/backends/trae）共用，避免两边各写一份导致 key 漂移。
//
// 键材料 = namespace + user + 首条用户消息 + 首条助手回复（不再包含模型名，切换模型仍可续聊）。
// 第 1 轮请求里还没有助手回复，使用不含 FirstAssistant 的「临时键」；第 1 轮完成后后端再按完整材料补写一份会话，
// 使第 2 轮起（请求历史已包含助手回复）能用「完整键」接上同一服务端会话。
package convkey

import (
	"encoding/json"
	"strings"

	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/security"
)

// materialVersion 是键材料的版本前缀，与旧版网关一致（材料内容已变化：去掉模型名、加入首条助手回复）。
const materialVersion = "trae-mouth-conversation-v1"

// namespaceURL 是 UUID v5 的 URL 命名空间，与 Python uuid.NAMESPACE_URL 一致，
// 与网关 sessionHeaderID / explicitSessionKey 所用命名空间相同。
var namespaceURL = []byte{0x6b, 0xa7, 0xb8, 0x11, 0x9d, 0xad, 0x11, 0xd1, 0x80, 0xb4, 0x00, 0xc0, 0x4f, 0xd4, 0x30, 0xc8}

// Material 是隐式会话键的材料。FirstAssistant 为空表示临时键（第 1 轮，尚无助手回复）。
type Material struct {
	Namespace      string
	User           string
	FirstUser      string
	FirstAssistant string
}

// Provisional 返回材料是否为不含助手回复的临时键（第 1 轮）。
func (m Material) Provisional() bool { return strings.TrimSpace(m.FirstAssistant) == "" }

// Key 按材料派生 uuid5 会话键；同一材料恒定得到同一 UUID，格式与网关旧版输出一致。
func (m Material) Key() string {
	return KeyFromMaterial(materialVersion, m.Namespace, m.User, m.FirstUser, m.FirstAssistant)
}

// KeyFromMaterial 以 \x1f 拼接字段后做 uuid5(URL namespace)；分隔符与旧版网关保持一致。
func KeyFromMaterial(fields ...string) string {
	return security.UUID5(namespaceURL, strings.Join(fields, "\x1f"))
}

// MessageText 提取消息中用于会话键的文本：拼接 text / input_text / output_text 分段，
// 图片分段序列化为 JSON 参与计算，与历史网关 messageFingerprintText 的实现保持一致。
func MessageText(msg model.Message) string {
	var parts []string
	for _, part := range msg.Content {
		switch part.Type {
		case "text", "input_text", "output_text":
			parts = append(parts, part.Text)
		case "image_url", "image", "input_image":
			raw, _ := json.Marshal(map[string]any{"type": part.Type, "image_url": map[string]any{"url": part.ImageURL}})
			parts = append(parts, string(raw))
		}
	}
	return strings.Join(parts, "")
}

// FirstTexts 返回消息列表里首条 user、首条 assistant 与首条 system 的文本。
func FirstTexts(msgs []model.Message) (firstUser, firstAssistant, systemText string) {
	for _, msg := range msgs {
		role := strings.ToLower(string(msg.Role))
		text := MessageText(msg)
		switch role {
		case "system":
			if systemText == "" {
				systemText = text
			}
		case "user":
			if firstUser == "" {
				firstUser = text
			}
		case "assistant":
			if firstAssistant == "" {
				firstAssistant = text
			}
		}
	}
	return firstUser, firstAssistant, systemText
}

// MaterialFromMessages 从请求消息中提取会话键材料：
// FirstUser = 首条 user 文本，FirstAssistant = 首条 assistant 文本（没有则为空，即临时键）。
// 没有任何用户消息时退回用首条 system 文本充当 FirstUser，保持与旧版 fallbackSystem 行为一致。
func MaterialFromMessages(namespace, user string, msgs []model.Message) Material {
	firstUser, firstAssistant, systemText := FirstTexts(msgs)
	if firstUser == "" {
		firstUser = systemText
	}
	return Material{
		Namespace:      namespace,
		User:           user,
		FirstUser:      firstUser,
		FirstAssistant: firstAssistant,
	}
}

// KeyFromMessages 是 MaterialFromMessages + Key 的便捷组合。
func KeyFromMessages(namespace, user string, msgs []model.Message) string {
	return MaterialFromMessages(namespace, user, msgs).Key()
}
