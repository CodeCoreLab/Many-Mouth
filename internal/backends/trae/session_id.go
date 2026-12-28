package trae

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// textSessionUUID 按账号与会话键派生稳定的文本通道会话 ID：同一账号同一会话保持稳定（对齐官方客户端并保缓存命中），
// 不同账号互不相同（换号重试不跨账号复用会话）；无会话键时每请求随机。
func textSessionUUID(accountID, conversationKey string) string {
	conversationKey = strings.TrimSpace(conversationKey)
	if conversationKey == "" {
		return uuid4()
	}
	// 种子前缀沿用旧脱敏分支，保证切换后同一会话派生值不变、已有缓存不失效。
	return stableUUID("trae-dialog-egress-session\x00" + strings.TrimSpace(accountID) + "\x00" + conversationKey)
}

func stableUUID(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
