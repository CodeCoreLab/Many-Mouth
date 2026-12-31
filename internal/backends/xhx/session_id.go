package xhx

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// xhxSessionIDFor 按账号与会话键派生稳定的会话 ID（UUIDv7 形态），
// 同一账号同一会话保持不变（对齐官方客户端并保同会话缓存命中），不同账号互不相同；
// 无会话键时每请求随机。
func xhxSessionIDFor(accountID, conversationKey string) string {
	accountID = strings.TrimSpace(accountID)
	conversationKey = strings.TrimSpace(conversationKey)
	if conversationKey == "" {
		return newUUIDv7()
	}
	// 种子前缀沿用旧脱敏分支，保证切换后同一会话派生值不变、已有缓存不失效。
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

// xhxFallbackSessionIDFor 在网关未给会话键时按账号 + 首条用户消息派生稳定 UUIDv4 形态 ID
// （与插件 conversationStamp / uuidish 一致），后续轮次重复首条消息即可复用同一会话。
func xhxFallbackSessionIDFor(accountID, firstUserText string) string {
	accountID = strings.TrimSpace(accountID)
	firstUserText = strings.TrimSpace(firstUserText)
	if accountID == "" || firstUserText == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("raccoon-session|" + accountID + "\x00" + firstUserText))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return formatUUIDBytes(b)
}

// xhxTurnIDForUserCount 对齐桌面端 box-agent / 插件：<session>-turn-<用户消息数>，
// 同一用户消息下的多步工具调用复用同一个 Turn-ID，下一条用户消息递增。
func xhxTurnIDForUserCount(sessionID string, userCount int) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || userCount <= 0 {
		return ""
	}
	return fmt.Sprintf("%s-turn-%d", sessionID, userCount)
}

func formatUUIDBytes(b []byte) string {
	hexStr := hex.EncodeToString(b)
	return hexStr[0:8] + "-" + hexStr[8:12] + "-" + hexStr[12:16] + "-" + hexStr[16:20] + "-" + hexStr[20:32]
}

// xhxTurnIDFor 返回上游 turn_id：始终把账号混入派生，避免换号/重试时不同账号复用同一个 turn_id；
// 账号为空时退回旧版 xhxTurnID。
func xhxTurnIDFor(accountID, requestID string) string {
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
