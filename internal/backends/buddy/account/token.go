package account

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// 登录轮询的“继续等待”业务码：令牌未就绪 / 账号未就绪。
const (
	loginTokenPendingCode   = 11217
	loginAccountPendingCode = 12151
)

// AuthState 是建态结果。
type AuthState struct {
	State   string
	AuthURL string
}

// AuthTokens 是登录/换票返回的令牌集合。
type AuthTokens struct {
	AccessToken      string
	RefreshToken     string
	TokenType        string
	Scope            string
	Domain           string
	ExpiresIn        int64
	ExpiresAt        int64
	RefreshExpiresIn int64
	RefreshExpiresAt int64
}

// Account 是当前登录账号的公开信息。
// DepartmentFullName / IDSource / AuthMethod 用于生成官方身份头与 X-Userinfo。
type Account struct {
	UID                string `json:"uid"`
	UIN                string `json:"uin"`
	Nickname           string `json:"nickname"`
	Type               string `json:"type"`
	EnterpriseID       string `json:"enterpriseId"`
	OneIDAccountID     string `json:"oneidAccountId"`
	DepartmentFullName string `json:"departmentFullName"`
	IDSource           string `json:"idSource"`
	AuthMethod         string `json:"authMethod"`
	LastLogin          bool   `json:"lastLogin"`
	PluginEnabled      bool   `json:"pluginEnabled"`
}

// decodeAccount 解析账号响应，字段名兼容驼峰与下划线写法。
func decodeAccount(raw json.RawMessage) (Account, error) {
	var acct Account
	if !isJSONObject(raw) {
		return acct, errors.New("buddy: account response is empty")
	}
	normalized, err := profileCamelKeys(raw)
	if err != nil {
		return acct, fmt.Errorf("buddy: decode account: %w", err)
	}
	if err := json.Unmarshal(normalized, &acct); err != nil {
		return acct, fmt.Errorf("buddy: decode account: %w", err)
	}
	return acct, nil
}

// CreateState 建态：POST /v2{prefixPath}/auth/state?platform={platform}，不带鉴权与身份头。
func (c *Client) CreateState(ctx context.Context) (AuthState, error) {
	query := url.Values{"platform": []string{c.cfg.Platform}}
	env, status, err := c.do(ctx, http.MethodPost, "/auth/state", query, map[string]any{}, c.anonHeaders(""))
	if err != nil {
		return AuthState{}, err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return AuthState{}, newUpstreamError(http.MethodPost, "/auth/state", status, env)
	}
	var payload struct {
		State   string `json:"state"`
		AuthURL string `json:"authUrl"`
	}
	if isJSONObject(env.Data) {
		if err := json.Unmarshal(env.Data, &payload); err != nil {
			return AuthState{}, fmt.Errorf("buddy: decode auth state: %w", err)
		}
	}
	if payload.State == "" {
		return AuthState{}, errors.New("buddy: auth state response has no state")
	}
	return AuthState{State: payload.State, AuthURL: payload.AuthURL}, nil
}

// PollToken 轮询令牌；上游返回“继续等待”业务码时 pending 为 true。
func (c *Client) PollToken(ctx context.Context, state string) (AuthTokens, bool, error) {
	query := url.Values{"state": []string{state}}
	env, status, err := c.do(ctx, http.MethodGet, "/auth/token", query, nil, c.anonHeaders(""))
	if err != nil {
		return AuthTokens{}, false, err
	}
	if envelopeCode(env) == loginTokenPendingCode {
		return AuthTokens{}, true, nil
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return AuthTokens{}, false, newUpstreamError(http.MethodGet, "/auth/token", status, env)
	}
	tokens, ok := parseTokens(env.Data)
	if !ok {
		return AuthTokens{}, false, errors.New("buddy: auth token response has no accessToken")
	}
	return tokens, false, nil
}

// FetchAccount 拉取当前登录账号；上游返回“继续等待”业务码时 pending 为 true。
// 账号级登录优先走 GET /v2{prefix}/account，失败时回退旧路径 GET /v2{prefix}/login/account?state=。
func (c *Client) FetchAccount(ctx context.Context, state, accessToken, domain string) (Account, bool, error) {
	if accessToken == "" {
		return Account{}, false, errors.New("buddy: access token is empty")
	}
	var env envelope
	var status int
	var err error
	// 1. 账号级 provider 路径：GET /v2{prefix}/account；CodeBuddy 动态实测无此路径，直接用 /login/account。
	if c.PlatformKind() != PlatformCodeBuddy {
		env, status, err = c.Do(ctx, EndpointCurrentAccount, nil, nil, c.accountHeaders(accessToken, domain))
		if err == nil {
			if envelopeCode(env) == loginAccountPendingCode {
				if acct, ok, oldErr := c.fetchLegacyAccount(ctx, state, accessToken, domain); ok {
					return acct, false, nil
				} else if oldErr == nil {
					return Account{}, true, nil
				}
				return Account{}, true, nil
			}
			if status >= http.StatusOK && status < http.StatusMultipleChoices && isJSONObject(env.Data) {
				if acct, decodeErr := decodeAccount(env.Data); decodeErr == nil {
					return acct, false, nil
				}
			}
		}
	}
	// 2. 回退旧路径：GET /v2{prefix}/login/account?state=。
	acct, pending, oldErr := c.fetchLegacyAccount(ctx, state, accessToken, domain)
	if oldErr != nil {
		if err != nil {
			return Account{}, false, err
		}
		return Account{}, false, oldErr
	}
	return acct, pending, nil
}

// fetchLegacyAccount 是旧 ExternalLink 路径的当前账号查询。
func (c *Client) fetchLegacyAccount(ctx context.Context, state, accessToken, domain string) (Account, bool, error) {
	query := url.Values{}
	if state != "" {
		query.Set("state", state)
	}
	env, status, err := c.do(ctx, http.MethodGet, "/login/account", query, nil, c.accountHeaders(accessToken, domain))
	if err != nil {
		return Account{}, false, err
	}
	if envelopeCode(env) == loginAccountPendingCode {
		return Account{}, true, nil
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return Account{}, false, newUpstreamError(http.MethodGet, "/login/account", status, env)
	}
	acct, err := decodeAccount(env.Data)
	if err != nil {
		return Account{}, false, err
	}
	return acct, false, nil
}

// FetchCurrentAccount 拉取当前账号：GET /v2{prefix}/account（账号级 provider 路径）。
func (c *Client) FetchCurrentAccount(ctx context.Context, accessToken, domain string) (Account, error) {
	if strings.TrimSpace(accessToken) == "" {
		return Account{}, errors.New("buddy: access token is empty")
	}
	if c.PlatformKind() == PlatformCodeBuddy {
		// CodeBuddy 动态实测用 GET /v2/plugin/accounts 取账号列表，优先 lastLogin。
		accounts, err := c.FetchAccounts(ctx, accessToken, domain)
		if err != nil {
			return Account{}, err
		}
		if len(accounts) == 0 {
			return Account{}, errors.New("buddy: account list is empty")
		}
		for _, item := range accounts {
			if item.LastLogin {
				return item, nil
			}
		}
		return accounts[0], nil
	}
	env, status, err := c.Do(ctx, EndpointCurrentAccount, nil, nil, c.accountHeaders(accessToken, domain))
	if err != nil {
		return Account{}, err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return Account{}, newUpstreamError(http.MethodGet, "/account", status, env)
	}
	return decodeAccount(env.Data)
}

// Logout 向上游吊销会话：单次请求、不重试。
func (c *Client) Logout(ctx context.Context, refreshToken, domain string) error {
	if refreshToken == "" {
		return errors.New("buddy: refresh token is empty")
	}
	headers := c.anonHeaders(domain)
	headers[headerRefreshToken] = refreshToken
	headers[headerRefreshSource] = refreshSourcePlugin
	_, status, err := c.do(ctx, http.MethodPost, "/auth/logout", nil, map[string]any{}, headers)
	if err != nil {
		return err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return &UpstreamError{Method: http.MethodPost, Path: "/auth/logout", Status: status}
	}
	return nil
}

func parseTokens(raw json.RawMessage) (AuthTokens, bool) {
	if !isJSONObject(raw) {
		return AuthTokens{}, false
	}
	var payload struct {
		AccessToken      string    `json:"accessToken"`
		RefreshToken     string    `json:"refreshToken"`
		TokenType        string    `json:"tokenType"`
		Scope            string    `json:"scope"`
		Domain           string    `json:"domain"`
		ExpiresIn        flexInt64 `json:"expiresIn"`
		ExpiresAt        flexInt64 `json:"expiresAt"`
		RefreshExpiresIn flexInt64 `json:"refreshExpiresIn"`
		RefreshExpiresAt flexInt64 `json:"refreshExpiresAt"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.AccessToken == "" {
		return AuthTokens{}, false
	}
	return AuthTokens{
		AccessToken:      payload.AccessToken,
		RefreshToken:     payload.RefreshToken,
		TokenType:        payload.TokenType,
		Scope:            payload.Scope,
		Domain:           payload.Domain,
		ExpiresIn:        int64(payload.ExpiresIn),
		ExpiresAt:        int64(payload.ExpiresAt),
		RefreshExpiresIn: int64(payload.RefreshExpiresIn),
		RefreshExpiresAt: int64(payload.RefreshExpiresAt),
	}, true
}

func isJSONObject(raw json.RawMessage) bool {
	return strings.HasPrefix(strings.TrimSpace(string(raw)), "{")
}

// flexInt64 容忍数值、字符串与 null 三种写法的整数。
type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(raw []byte) error {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		*f = 0
		return nil
	}
	if strings.HasPrefix(text, `"`) {
		var str string
		if err := json.Unmarshal(raw, &str); err != nil {
			return err
		}
		text = strings.TrimSpace(str)
		if text == "" {
			*f = 0
			return nil
		}
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		*f = 0
		return nil
	}
	*f = flexInt64(value)
	return nil
}

// normalizeExpiry 归一化过期时间：expiresAt 为毫秒时间戳时转秒，否则按秒使用；缺失时用 now+expiresIn。
func normalizeExpiry(now, expiresIn, expiresAt int64) int64 {
	if expiresAt > 0 {
		if expiresAt > 1000000000000 {
			return expiresAt / 1000
		}
		return expiresAt
	}
	if expiresIn > 0 {
		return now + expiresIn
	}
	return 0
}
