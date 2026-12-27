package account

import (
	"fmt"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"regexp"
)

// RefreshPathPattern 是官方识别换票路径的正则，用于自检，避免刷新请求被注入 Authorization。
var RefreshPathPattern = regexp.MustCompile(`^/v2(/[^/]+)?/auth/token/refresh$`)

// 上游业务码。
const (
	CodeChannelReject  = 11128
	CodeRiskPrimary    = 11140
	CodeRiskSecondary  = 11141
	CodeSessionRevoked = 12153
)

// 限流冷却的兜底与上限（秒）。
const (
	DefaultRetryAfterSeconds = 300
	MaxRetryAfterSeconds     = 7 * config.SecondsPerDay
)

// FailureKind 是上游失败的分类，决定状态机走向。
type FailureKind string

const (
	FailureTransient FailureKind = "transient"
	FailureRevoked   FailureKind = "revoked"
	FailureRisk      FailureKind = "risk"
	FailureRateLimit FailureKind = "rate_limit"
	FailureChannel   FailureKind = "channel"
	// FailureAuthExpired 是登录态过期（14015，或不带业务码的 401）：强制换票可以恢复，
	// 换票之后仍被拒绝才需要重新登录。
	FailureAuthExpired FailureKind = "auth_expired"
	// FailureAuthForbidden 是不带风控码的 403：官方归为鉴权失败，先复核登录态再决定是否要求重新登录。
	FailureAuthForbidden FailureKind = "auth_forbidden"
	// FailureQuotaExhausted 是额度耗尽或未开通（14001 等、14016、14017）：账号进入冷却，时长优先取 Retry-After。
	FailureQuotaExhausted FailureKind = "quota_exhausted"
	// FailureQuotaScope 只影响本次请求（活跃会话数上限 10105、联网搜索额度 15001），不改账号状态。
	FailureQuotaScope FailureKind = "quota_scope"
)

// Failure 描述一次换票失败。
type Failure struct {
	Kind       FailureKind
	Status     int
	Code       int
	Message    string
	RetryAfter int64
}

func (f *Failure) Error() string {
	if f == nil {
		return ""
	}
	detail := fmt.Sprintf("HTTP %d", f.Status)
	if f.Code != 0 {
		detail += fmt.Sprintf(" code=%d", f.Code)
	}
	if f.Message != "" {
		detail += ": " + f.Message
	}
	return "buddy: refresh " + string(f.Kind) + " " + detail
}

// Terminal 返回该失败是否应视为终态（不再重试）。
func (f *Failure) Terminal() bool {
	if f == nil {
		return false
	}
	if isLicenseExpiredCode(f.Code) {
		return true
	}
	switch f.Kind {
	case FailureRevoked, FailureRisk, FailureAuthExpired, FailureAuthForbidden:
		return true
	}
	return false
}
