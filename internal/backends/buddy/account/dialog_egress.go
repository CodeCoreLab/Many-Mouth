package account

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// 对话出站脱敏开启时，按动态抓包确认的官方默认取值。
const (
	DialogEgressAgentRuntime   = "local-agent"
	DialogEgressAgentType      = "main"
	DialogEgressAgentPurpose   = "conversation"
	DialogEgressAgentIntent    = "craft"
	DialogEgressAgentCore      = "agent-cli"
	DialogEgressFeatureModule  = "local-task"
	DialogEgressPrivateData    = "false"
	DialogEgressHarnessVersion = "2.185.0"
)

// SetDialogEgressSanitize 热更新对话出站脱敏开关。
func (c *Client) SetDialogEgressSanitize(enabled bool) {
	if c != nil {
		c.dialogEgress.Store(enabled)
	}
}

// dialogEgressEnabled 返回当前是否开启对话出站脱敏。
func (c *Client) dialogEgressEnabled() bool {
	return c != nil && c.dialogEgress.Load()
}

// DialogEgressSessionID 按账号与会话键派生稳定的会话标识：同一账号同一会话保持不变，
// 保证同会话 prompt cache 命中；不同账号互不相同，而切号本身没有缓存命中，因此跨账号隔离不损失缓存。
func DialogEgressSessionID(accountID, conversationKey string) string {
	conversationKey = strings.TrimSpace(conversationKey)
	if conversationKey == "" {
		return newUUID()
	}
	return stableUUID("buddy-dialog-egress-session\x00" + strings.TrimSpace(accountID) + "\x00" + conversationKey)
}

// DialogEgressContextWindowID 返回 harnessMetadata 使用的上下文窗口标识，按账号与会话隔离。
func DialogEgressContextWindowID(accountID, conversationKey string) string {
	conversationKey = strings.TrimSpace(conversationKey)
	if conversationKey == "" {
		return stableUUID("buddy-dialog-egress-context\x00" + strings.TrimSpace(accountID) + "\x00" + newUUID())
	}
	return stableUUID("buddy-dialog-egress-context\x00" + strings.TrimSpace(accountID) + "\x00" + conversationKey)
}

func stableUUID(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return formatUUID(sum[:16])
}

// DialogEgressRandomHex32 返回每请求唯一的 32 位十六进制标识（与官方无连字符 UUID 形态一致）。
func DialogEgressRandomHex32() string {
	buf := make([]byte, 16)
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf)
}

// DialogEgressTraceIDs 返回每请求随机的 W3C/B3 追踪标识；父 span 非全零。
func DialogEgressTraceIDs() (traceID, spanID, parentSpanID string) {
	trace := make([]byte, 16)
	span := make([]byte, 8)
	parent := make([]byte, 8)
	_, _ = rand.Read(trace)
	_, _ = rand.Read(span)
	_, _ = rand.Read(parent)
	if isAllZero(parent) {
		parent[len(parent)-1] = 1
	}
	return hex.EncodeToString(trace), hex.EncodeToString(span), hex.EncodeToString(parent)
}

func isAllZero(buf []byte) bool {
	for _, b := range buf {
		if b != 0 {
			return false
		}
	}
	return true
}

// encodeDialogEgressUserinfo 生成动态实测形态的 X-Userinfo：只包含 uin 与 token_source。
func encodeDialogEgressUserinfo(uid, enterpriseID, idSource, authMethod string) string {
	_ = enterpriseID
	_ = idSource
	return encodeUserinfo(uid, "", firstNonEmpty(strings.TrimSpace(authMethod), DefaultTokenSource))
}

// deriveHex 用 sha256 按 seed 派生指定长度的十六进制串，保持与原始标识相近的形态。
func deriveHex(prefix, seed string, n int) string {
	out := ""
	current := prefix + "\x00" + seed
	for len(out) < n {
		sum := sha256.Sum256([]byte(current))
		out += hex.EncodeToString(sum[:])
		current = out
	}
	return out[:n]
}
