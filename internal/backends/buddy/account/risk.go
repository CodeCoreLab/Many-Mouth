package account

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// 上游业务码，取自官方客户端的错误码表。
const (
	CodeAuthForbidden          = 11140 // auth_forbidden，同时是风控码
	CodeModelBehaviorError     = 11141 // model_behavior_error，同时是风控码
	CodeAuthForbiddenAlias     = 11142 // 归为 auth_forbidden 的风控码
	CodeRiskRangeFirst         = 17271 // 风控码区间起点
	CodeRiskRangeLast          = 17276 // 风控码区间终点
	CodeAuthExpired            = 14015 // auth_expired
	CodeLicenseSeatLimit       = 12005 // 许可席位已满：登录链路立即终止
	CodeLicenseExpired         = 11212 // 许可已过期：登录链路立即终止
	CodeTrialExpired           = 11216 // 试用已到期：登录链路立即终止
	CodeQuotaActiveSession     = 10105 // 活跃会话数达到上限
	CodeQuotaWebSearch         = 15001 // 联网搜索额度用尽
	CodeQuotaRequestLimit      = 14003 // 请求频控
	CodeQuotaNotActivatedFirst = 14016 // 额度未开通（14016、14017）
	CodeQuotaNotActivatedLast  = 14017
	CodeQuotaTokenLimitMax     = 6004 // token 频控区间 6000-6004
	CodeQuotaRequestLimitLo    = 6005 // 请求频控区间 6005-6008
	CodeQuotaRequestLimitHi    = 6008
)

// quotaExhaustedCodes 是额度耗尽（quota_balance_exhausted）的业务码。
var quotaExhaustedCodes = []int{14001, 14002, 14012, 14013, 14014, 14018, 14022, 14023, 14024}

// codeKinds 把业务码映射到失败分类，优先级高于 HTTP 状态。
var codeKinds = func() map[int]FailureKind {
	kinds := map[int]FailureKind{
		CodeRiskPrimary: FailureRisk, CodeRiskSecondary: FailureRisk, CodeAuthForbiddenAlias: FailureRisk,
		CodeSessionRevoked: FailureRevoked, CodeChannelReject: FailureChannel,
		CodeAuthExpired:        FailureAuthExpired,
		CodeQuotaRequestLimit:  FailureRateLimit,
		CodeQuotaActiveSession: FailureQuotaScope, CodeQuotaWebSearch: FailureQuotaScope,
	}
	for code := CodeRiskRangeFirst; code <= CodeRiskRangeLast; code++ {
		kinds[code] = FailureRisk
	}
	for _, code := range quotaExhaustedCodes {
		kinds[code] = FailureQuotaExhausted
	}
	for code := CodeQuotaNotActivatedFirst; code <= CodeQuotaNotActivatedLast; code++ {
		kinds[code] = FailureQuotaExhausted
	}
	for code := 6000; code <= CodeQuotaTokenLimitMax; code++ {
		kinds[code] = FailureRateLimit
	}
	for code := CodeQuotaRequestLimitLo; code <= CodeQuotaRequestLimitHi; code++ {
		kinds[code] = FailureRateLimit
	}
	return kinds
}()

// ClassifyFailure 按官方错误码表归类一次上游失败：先看业务码，再看 HTTP 状态。
// 第二个返回值为 false 表示这不是会影响账号状态的失败（普通业务错误）。
func ClassifyFailure(status, code int) (FailureKind, bool) {
	if code != 0 {
		if kind, ok := codeKinds[code]; ok {
			return kind, kind != FailureQuotaScope
		}
	}
	switch {
	case status == http.StatusTooManyRequests:
		return FailureRateLimit, true
	case status == http.StatusUnauthorized:
		return FailureAuthExpired, true
	case status == http.StatusForbidden:
		return FailureAuthForbidden, true
	case status >= http.StatusInternalServerError:
		return FailureTransient, true
	}
	return "", false
}

// IsRiskCode 判断业务码是否属于风控码；带风控码的 403 不按鉴权失败处理。
func IsRiskCode(code int) bool { return codeKinds[code] == FailureRisk }

// IsQuotaExhaustedCode 判断业务码是否属于额度耗尽（quota_balance_exhausted），
// 与「额度未开通」（14016、14017）区分：前者应把积分快照压 0 并记录 credit_exhausted。
func IsQuotaExhaustedCode(code int) bool {
	for _, item := range quotaExhaustedCodes {
		if item == code {
			return true
		}
	}
	return false
}

// creditsExhaustedMarkers 是积分/额度耗尽的文案特征：上游只给提示文本、没有可识别业务码时用它兜底。
var creditsExhaustedMarkers = []string{
	"积分不足", "积分耗尽", "积分已耗尽", "积分已用完", "积分已用尽", "积分用完", "积分用尽",
	"额度不足", "额度耗尽", "额度已耗尽", "额度已用完", "额度已用尽", "额度用完", "额度用尽",
	"配额不足", "配额耗尽", "配额已耗尽", "配额已用完", "配额用尽",
	"余额不足", "余额耗尽", "余额已耗尽", "余额已用完", "余额已用尽", "余额用完", "余额用尽", "欠费",
	"exceeded the quota", "quota exceeded", "insufficient quota", "insufficient_quota",
	"insufficient credit", "insufficient credits", "insufficient_points",
	"insufficient balance", "insufficient funds", "balance insufficient",
	"no credit", "no credits", "credit exhausted", "credits exhausted", "credits have been exhausted",
	"balance exhausted", "quota exhausted", "quota_balance_exhausted",
}

// IsCreditsExhausted 判断错误是否表示积分/额度耗尽：已知耗尽业务码，或文案命中耗尽提示。
func IsCreditsExhausted(code int, message string) bool {
	if IsQuotaExhaustedCode(code) {
		return true
	}
	text := strings.ToLower(strings.TrimSpace(message))
	if text == "" {
		return false
	}
	for _, marker := range creditsExhaustedMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// IsModelRateLimitCode 判断业务码是否属于账号×模型用量/ token 频控（6000-6004）。
// 这类限流只影响当前账号×模型，不冷却整个账号。
func IsModelRateLimitCode(code int) bool {
	return code >= 6000 && code <= CodeQuotaTokenLimitMax
}

// LoginError 是登录链路里上游明确要求终止的错误。
type LoginError struct {
	Code    int
	Message string
	cause   error
}

func (e *LoginError) Error() string {
	if e.cause != nil {
		return e.cause.Error()
	}
	return "buddy: login aborted: " + e.Message
}

func (e *LoginError) Unwrap() error { return e.cause }

// loginFatalCodes 是登录轮询里应当立即终止的业务码。
var loginFatalCodes = map[int]bool{
	CodeLicenseSeatLimit: true,
	CodeLicenseExpired:   true,
	CodeTrialExpired:     true,
}

// LoginFatalMessage 返回登录链路终止码的纯技术标识；不是终止码时返回空串。
func LoginFatalMessage(code int) string {
	if loginFatalCodes[code] {
		return fmt.Sprintf("code=%d", code)
	}
	return ""
}

// IsLicenseFatalCode 判断业务码是否属于许可席位已满 / 许可过期 / 试用到期，需要直接停用。
func IsLicenseFatalCode(code int) bool { return isLicenseExpiredCode(code) }

// IsLoginPendingCode 判断业务码是否表示登录尚未完成、应当继续轮询（令牌未就绪 11217、账号未就绪 12151）。
func IsLoginPendingCode(code int) bool {
	return code == loginTokenPendingCode || code == loginAccountPendingCode
}

// WrapLoginError 标记登录链路里的许可类终止错误，保留上游原文；其它错误原样返回。
func WrapLoginError(err error) error {
	var up *UpstreamError
	if !errors.As(err, &up) {
		return err
	}
	if fallback := LoginFatalMessage(up.Code); fallback != "" {
		message := strings.TrimSpace(up.Msg)
		if message == "" {
			message = fallback
		}
		return &LoginError{Code: up.Code, Message: message, cause: err}
	}
	return err
}

// SessionState 是登录态复核的结果。
type SessionState int

const (
	// SessionUnknown 表示复核请求本身没有拿到明确答复（网络错误、5xx），不能据此判断登录态。
	SessionUnknown SessionState = iota
	// SessionValid 表示账号列表正常返回，登录态有效。
	SessionValid
	// SessionInvalid 表示上游明确拒绝，或账号列表为空。
	SessionInvalid
)

// Revalidate 用访问令牌请求 GET /console/accounts 复核登录态，与官方客户端收到 401 后的恢复动作一致：
// 账号列表能正常返回就说明登录态仍然有效。
func (c *Client) Revalidate(ctx context.Context, accessToken, uid, enterpriseID, domain string) (SessionState, error) {
	if firstNonEmpty(accessToken) == "" {
		return SessionInvalid, errors.New("buddy: access token is empty")
	}
	headers := map[string]string{"Authorization": "Bearer " + accessToken}
	if uid = firstNonEmpty(uid); uid != "" {
		headers[headerUserID] = uid
	}
	if enterpriseID = firstNonEmpty(enterpriseID); enterpriseID != "" {
		headers[headerEnterpriseID], headers[headerTenantID] = enterpriseID, enterpriseID
	}
	if d := firstNonEmpty(domain, c.domain); d != "" {
		headers[headerDomain] = d
	}
	env, status, err := c.Do(ctx, EndpointConsoleAccounts, nil, nil, headers)
	if err != nil {
		return SessionUnknown, err
	}
	up := newUpstreamError(http.MethodGet, "/console/accounts", status, env)
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		if isInfraStatus(status) {
			return SessionUnknown, up
		}
		return SessionInvalid, up
	}
	if code := envelopeCode(env); code != 0 {
		return SessionInvalid, up
	}
	if !hasAccounts(env.Data) {
		return SessionInvalid, errors.New("buddy: console accounts response has no accounts")
	}
	return SessionValid, nil
}

// hasAccounts 判断账号列表响应里是否有账号：兼容 data.accounts、data 为数组、顶层 accounts 三种形状。
func hasAccounts(raw json.RawMessage) bool {
	if !isJSONObject(raw) {
		var list []json.RawMessage
		return json.Unmarshal(raw, &list) == nil && len(list) > 0
	}
	var payload struct {
		Accounts []json.RawMessage `json:"accounts"`
		Data     json.RawMessage   `json:"data"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return false
	}
	if len(payload.Accounts) > 0 {
		return true
	}
	if len(payload.Data) == 0 {
		return false
	}
	return hasAccounts(payload.Data)
}

// RetryAfterSeconds 解析响应头 Retry-After 的秒数；缺失、无效时为 0，超过上限时按上限计。
func RetryAfterSeconds(raw string) int64 {
	seconds, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || seconds <= 0 {
		return 0
	}
	if seconds > MaxRetryAfterSeconds {
		return MaxRetryAfterSeconds
	}
	return seconds
}

// DescribeFailure 把失败分类转成给账号日志看的说明（不含凭据）。
// 只保留分类与原始状态码、业务码，不补中文归因，便于直接对照上游原文排障。
func DescribeFailure(kind FailureKind, status, code int) string {
	detail := fmt.Sprintf("HTTP %d", status)
	if code != 0 {
		detail += fmt.Sprintf(" code=%d", code)
	}
	if kind == "" {
		return detail
	}
	return fmt.Sprintf("%s %s", kind, detail)
}
