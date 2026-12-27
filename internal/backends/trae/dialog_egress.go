package trae

import (
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
)

// dialogEgressSanitizeEnabled 返回对话出站脱敏开关是否开启。
func (p *Provider) dialogEgressSanitizeEnabled() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cfg != nil && p.cfg.DialogEgressSanitize
}

// dialogEgressSessionUUID 按账号与会话键派生稳定的文本通道会话 ID：同一账号同一会话保持稳定（保证缓存命中），
// 不同账号互不相同（切号本身没有缓存命中，跨账号隔离不损失缓存）；无会话键时每请求随机。
func dialogEgressSessionUUID(accountID, conversationKey string) string {
	conversationKey = strings.TrimSpace(conversationKey)
	if conversationKey == "" {
		return uuid4()
	}
	return stableUUID("trae-dialog-egress-session\x00" + strings.TrimSpace(accountID) + "\x00" + conversationKey)
}

func stableUUID(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// isolateDialogEgressDevice 按账号隔离设备类标识（DeviceID/MachineID/WebID/DeviceName），
// 避免多个账号共用同一设备档案（例如从同一客户端导入的账号）时被上游关联。
func isolateDialogEgressDevice(accountID string, device account.DeviceProfile) account.DeviceProfile {
	return account.IsolateDevice(accountID, device)
}

// isolateDevice 在对话出站脱敏开启时返回按账号隔离后的设备副本；关闭时原样返回。
func (p *Provider) isolateDevice(accountID string, device *account.DeviceProfile) *account.DeviceProfile {
	if device == nil || !p.dialogEgressSanitizeEnabled() {
		return device
	}
	isolated := isolateDialogEgressDevice(accountID, *device)
	return &isolated
}
