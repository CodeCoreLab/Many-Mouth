package xhx

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// dialogEgressSanitizeEnabled 返回对话出站脱敏开关是否开启。
func (p *Provider) dialogEgressSanitizeEnabled() bool {
	if p == nil {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.appCfg != nil && p.appCfg.DialogEgressSanitize
}

// xhxDialogEgressSessionID 按账号与会话键派生稳定的会话 ID（UUIDv7 形态），
// 同一账号同一会话保持不变（保证同会话缓存命中），不同账号互不相同；切号本身没有缓存命中，因此跨账号隔离不损失缓存。
func xhxDialogEgressSessionID(accountID, conversationKey string) string {
	accountID = strings.TrimSpace(accountID)
	conversationKey = strings.TrimSpace(conversationKey)
	if conversationKey == "" {
		return newUUIDv7()
	}
	return stableUUIDv7("xhx-dialog-egress-session\x00" + accountID + "\x00" + conversationKey)
}

// stableUUIDv7 用 sha256 派生 UUIDv7 形态的稳定标识。
func stableUUIDv7(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x70
	b[8] = (b[8] & 0x3f) | 0x80
	hexStr := hex.EncodeToString(b)
	return hexStr[0:8] + "-" + hexStr[8:12] + "-" + hexStr[12:16] + "-" + hexStr[16:20] + "-" + hexStr[20:32]
}

// xhxTurnIDFor 返回上游 turn_id：默认把账号混入派生，避免换号/重试时不同账号复用同一个 turn_id；
// 与脱敏分支一致；账号为空时退回旧版 xhxTurnID。dialogEgress 参数保留兼容调用方，账号混入已默认生效。
func xhxTurnIDFor(accountID, requestID string, dialogEgress bool) string {
	_ = dialogEgress
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return ""
	}
	accountID = strings.TrimSpace(accountID)
	if accountID != "" {
		return uuidV5WithNamespace(xhxTurnNamespace, "xhx-turn\n"+accountID+"\n"+requestID)
	}
	return xhxTurnID(requestID)
}
