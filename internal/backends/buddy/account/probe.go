package account

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// ProbeResult 是一次只读探针的结果，不含任何令牌。
type ProbeResult struct {
	Status   int    `json:"status"`
	Code     int    `json:"code"`
	Message  string `json:"message"`
	Accounts int    `json:"accounts"`
}

// ProbeAccounts 用访问令牌发一条只读请求（GET /v2/plugin/accounts）：单次、不重试。
func (c *Client) ProbeAccounts(ctx context.Context, accessToken, domain string) (ProbeResult, error) {
	if strings.TrimSpace(accessToken) == "" {
		return ProbeResult{}, errors.New("buddy: access token is empty")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.Endpoint+c.path("/accounts"), nil)
	if err != nil {
		return ProbeResult{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.cfg.UserAgent)
	if c.cfg.IDEVersion != "" {
		req.Header.Set(headerIDEVersion, c.cfg.IDEVersion)
	}
	if token := c.deviceToken(ctx); token != "" {
		req.Header.Set(headerDeviceToken, token)
	}
	for key, value := range c.accountHeaders(accessToken, domain) {
		req.Header.Set(key, value)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return ProbeResult{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var env envelope
	_ = json.Unmarshal(body, &env)
	out := ProbeResult{
		Status:  resp.StatusCode,
		Code:    envelopeCode(env),
		Message: firstNonEmpty(env.Msg, env.Message),
	}
	if isJSONObject(env.Data) {
		var payload struct {
			Accounts []json.RawMessage `json:"accounts"`
		}
		if json.Unmarshal(env.Data, &payload) == nil {
			out.Accounts = len(payload.Accounts)
		}
	}
	return out, nil
}
