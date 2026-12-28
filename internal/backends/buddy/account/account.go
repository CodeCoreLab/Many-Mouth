// Package account 负责 buddy（WorkBuddy）原生账号的登录、持久化、令牌续期与凭据加解密。
//
// 覆盖：建态 → 浏览器 SSO → 轮询令牌 → 拉当前账号 → 落盘，以及单飞换票、
// 账号状态（停用 / 冷却 / 需重登 / 风控）与账号日志；选号与对话链路在后续步骤接入。
package account

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// ProviderID 是账号池所属的后端标识，同时是通用凭据表的 provider 值。
const ProviderID = "buddy"

// 账号状态。
const (
	StatusActive   = "active"
	StatusDisabled = "disabled"
	StatusCooldown = "cooldown"
	StatusRelogin  = "relogin_required"
	StatusRisk     = "risk_blocked"
)

// 登录态会话状态。
const (
	SessionPending = "pending"
	SessionDone    = "completed"
	SessionFailed  = "failed"
	SessionExpired = "expired"
)

// pendingIDPrefix 是导入时「已换票但尚未向上游确认身份」的临时账号主键前缀。
const pendingIDPrefix = "pending-"

// PendingAccountID 由刷新令牌推导临时账号主键：同一条凭据重复导入时落到同一行，不会越积越多。
func PendingAccountID(refreshToken string) string {
	sum := sha256.Sum256([]byte(refreshToken))
	return pendingIDPrefix + hex.EncodeToString(sum[:8])
}

// PendingAccount 判断账号是否为导入后尚未确认身份的临时记录。
func PendingAccount(accountID string) bool {
	return strings.HasPrefix(accountID, pendingIDPrefix)
}

// EffectiveStatus 返回账号当前的状态：冷却期已结束的账号重新视为可用。
// 积分耗尽按停用保存并带冷却到期时间，到期后同样视为可用；手动停用没有到期时间。
func (r Record) EffectiveStatus() string {
	if r.CooldownUntil > 0 && r.CooldownUntil <= time.Now().Unix() {
		if r.Status == StatusCooldown || r.Status == StatusDisabled {
			return StatusActive
		}
	}
	return r.Status
}
