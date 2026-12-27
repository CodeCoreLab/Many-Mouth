package account

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// FetchAccounts 拉取账号列表（GET /v2{prefixPath}/accounts）：单次、不重试。
// 凭据导入时以上游返回的账号为准，不信任导入文件里写的 uid。
func (c *Client) FetchAccounts(ctx context.Context, accessToken, domain string) ([]Account, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, errors.New("buddy: access token is empty")
	}
	env, status, err := c.do(ctx, http.MethodGet, "/accounts", nil, nil, c.accountHeaders(accessToken, domain))
	if err != nil {
		return nil, err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return nil, newUpstreamError(http.MethodGet, "/accounts", status, env)
	}
	if !isJSONObject(env.Data) {
		return nil, errors.New("buddy: accounts response is empty")
	}
	var payload struct {
		Accounts []json.RawMessage `json:"accounts"`
	}
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		return nil, fmt.Errorf("buddy: decode accounts: %w", err)
	}
	out := make([]Account, 0, len(payload.Accounts))
	for _, raw := range payload.Accounts {
		acct, err := decodeAccount(raw)
		if err != nil {
			continue
		}
		out = append(out, acct)
	}
	return out, nil
}
