package account

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

// RefreshSession 是换票请求需要携带的旧会话信息：WorkBuddy 刷新要求带旧 access 与身份头。
type RefreshSession struct {
	AccessToken        string
	UID                string
	EnterpriseID       string
	DepartmentFullName string
	Domain             string
}

// Refresh 用 refresh_token 换新令牌：单次请求、不重试、不切换来源。
// WorkBuddy 动态实测带旧会话 Authorization + 身份头且不带 X-No-*；CodeBuddy 保持匿名（全套 X-No-*、无 Authorization）。
func (c *Client) Refresh(ctx context.Context, refreshToken string, session RefreshSession) (AuthTokens, *Failure) {
	if strings.TrimSpace(refreshToken) == "" {
		return AuthTokens{}, &Failure{Kind: FailureTransient, Message: "refresh token is empty"}
	}
	path := c.path("/auth/token/refresh")
	if !RefreshPathPattern.MatchString(path) {
		return AuthTokens{}, &Failure{Kind: FailureTransient, Message: "refresh path does not match official pattern: " + path}
	}
	spec, ok := EndpointByID(EndpointTokenRefresh)
	if !ok {
		return AuthTokens{}, &Failure{Kind: FailureTransient, Message: "refresh endpoint is not registered"}
	}
	target, err := url.Parse(c.cfg.Endpoint + path)
	if err != nil || target.Host == "" {
		return AuthTokens{}, &Failure{Kind: FailureTransient, Message: "build refresh request: invalid endpoint"}
	}
	headers := c.refreshHeaders(refreshToken, session)

	// 换票可能是一次性凭据：只向首选来源发一次，超时也不重发，避免令牌被消耗两次。
	resp, _, err := c.exchange(ctx, &spec, http.MethodPost, target, []byte("{}"), headers)
	if err != nil {
		return AuthTokens{}, &Failure{Kind: FailureTransient, Message: err.Error()}
	}
	defer resp.Body.Close()
	body, _ := readLimited(resp.Body)
	if failure := classifyRefresh(resp.StatusCode, resp.Header.Get("Retry-After"), body); failure != nil {
		return AuthTokens{}, failure
	}
	var env envelope
	_ = json.Unmarshal(body, &env)
	tokens, ok := parseTokens(env.Data)
	if !ok {
		return AuthTokens{}, &Failure{Kind: FailureTransient, Status: resp.StatusCode, Message: "refresh response has no accessToken"}
	}
	return tokens, nil
}

// refreshHeaders 构造换票请求头。
// WorkBuddy：旧会话 Authorization + 身份头 + 刷新专用头 + X-Product/X-Request-ID/X-Client-*/X-Domain，
// 不发 X-No-*、X-IDE-Version 与 trace 头。
// CodeBuddy：保持匿名（全套 X-No-*、不带 Authorization）与现行为。
func (c *Client) refreshHeaders(refreshToken string, session RefreshSession) []Header {
	domain := strings.TrimSpace(firstNonEmpty(session.Domain, c.domain))
	base := map[string]string{
		"Accept":            "application/json",
		"Content-Type":      "application/json",
		"User-Agent":        c.cfg.UserAgent,
		headerRefreshToken:  refreshToken,
		headerRefreshSource: refreshSourcePlugin,
	}
	if domain != "" {
		base[headerDomain] = domain
	}
	if c.PlatformKind() == PlatformCodeBuddy {
		if c.cfg.IDEVersion != "" {
			base[headerIDEVersion] = c.cfg.IDEVersion
		}
		merged := applyAuthPolicy(AuthRefreshToken, base)
		delete(merged, "Authorization")
		return headerList(merged)
	}
	base[headerRequestID] = DialogEgressRandomHex32()
	base[headerProduct] = c.cfg.Product
	base[headerClientVersion] = c.cfg.ClientVersion
	base[headerClientPlatform] = c.clientPlatform()
	base[headerClientProduct] = c.cfg.ClientProduct
	if token := strings.TrimSpace(session.AccessToken); token != "" {
		base["Authorization"] = "Bearer " + token
	}
	if uid := strings.TrimSpace(session.UID); uid != "" {
		base[headerUserID] = uid
	}
	if enterprise := strings.TrimSpace(session.EnterpriseID); enterprise != "" {
		base[headerEnterpriseID] = enterprise
		base[headerTenantID] = enterprise
	}
	if dept := strings.TrimSpace(session.DepartmentFullName); dept != "" {
		base[headerDepartmentInfo] = dept
	}
	return headerList(base)
}

// classifyRefresh 按官方语义分类换票结果；成功返回 nil。
// 业务码在官方错误码表里的按表分类；其余终态只认 refresh 侧的明确信号：
// 业务码 12153、正文 invalid_grant、401/403 + refresh token revoked。
func classifyRefresh(status int, retryAfterHeader string, body []byte) *Failure {
	var env envelope
	_ = json.Unmarshal(body, &env)
	code := envelopeCode(env)
	message := firstNonEmpty(env.Msg, env.Message)
	lower := strings.ToLower(string(body))

	// 业务码在官方错误码表里的按表分类；只认业务码，不带业务码的 401 / 403 仍按下面的文本信号判断。
	if kind, known := codeKinds[code]; code != 0 && known {
		failure := &Failure{Kind: kind, Status: status, Code: code, Message: message}
		if kind == FailureRateLimit || kind == FailureQuotaExhausted {
			failure.RetryAfter = parseRetryAfter(retryAfterHeader)
		}
		return failure
	}

	switch {
	case strings.Contains(lower, "invalid_grant"):
		return &Failure{Kind: FailureRevoked, Status: status, Code: code, Message: message}
	case (status == http.StatusUnauthorized || status == http.StatusForbidden) &&
		strings.Contains(lower, "refresh token revoked"):
		return &Failure{Kind: FailureRevoked, Status: status, Code: code, Message: message}
	case status == http.StatusTooManyRequests:
		return &Failure{
			Kind: FailureRateLimit, Status: status, Code: code, Message: message,
			RetryAfter: parseRetryAfter(retryAfterHeader),
		}
	case status < http.StatusOK || status >= http.StatusMultipleChoices:
		return &Failure{Kind: FailureTransient, Status: status, Code: code, Message: message}
	}
	return nil
}

func parseRetryAfter(raw string) int64 {
	if seconds := RetryAfterSeconds(raw); seconds > 0 {
		return seconds
	}
	return DefaultRetryAfterSeconds
}
