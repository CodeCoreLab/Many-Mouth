package account

import (
	"encoding/json"
	"errors"
	"strings"
)

// MaxImportItems 是一次导入允许的最大账号条数。
const MaxImportItems = 50

// ImportItem 是一条待导入的凭据；UID 只用于与上游返回交叉校验，不作为落库依据。
type ImportItem struct {
	UID              string
	Label            string
	Domain           string
	Endpoint         string
	AccessToken      string
	RefreshToken     string
	ExpiresIn        int64
	ExpiresAt        int64
	RefreshExpiresIn int64
	RefreshExpiresAt int64
}

// ImportResult 是单条导入结果，不含任何令牌。
type ImportResult struct {
	OK        bool   `json:"ok"`
	ID        string `json:"id"`
	UID       string `json:"uid"`
	Nickname  string `json:"nickname"`
	Refreshed bool   `json:"refreshed"`
	Error     string `json:"error"`
}

// rawImportItem 同时接受 camelCase 与 snake_case 两种键名。
type rawImportItem struct {
	UID      string `json:"uid"`
	Label    string `json:"label"`
	Nickname string `json:"nickname"`
	Domain   string `json:"domain"`
	Endpoint string `json:"endpoint"`

	AccessToken           string    `json:"accessToken"`
	AccessTokenSnake      string    `json:"access_token"`
	RefreshToken          string    `json:"refreshToken"`
	RefreshTokenSnake     string    `json:"refresh_token"`
	ExpiresIn             flexInt64 `json:"expiresIn"`
	ExpiresInSnake        flexInt64 `json:"expires_in"`
	ExpiresAt             flexInt64 `json:"expiresAt"`
	ExpiresAtSnake        flexInt64 `json:"expires_at"`
	RefreshExpiresIn      flexInt64 `json:"refreshExpiresIn"`
	RefreshExpiresInSnake flexInt64 `json:"refresh_expires_in"`
	RefreshExpiresAt      flexInt64 `json:"refreshExpiresAt"`
	RefreshExpiresAtSnake flexInt64 `json:"refresh_expires_at"`
}

func (r rawImportItem) toItem() ImportItem {
	return ImportItem{
		UID:              strings.TrimSpace(r.UID),
		Label:            strings.TrimSpace(firstNonEmpty(r.Label, r.Nickname)),
		Domain:           strings.TrimSpace(r.Domain),
		Endpoint:         strings.TrimSpace(r.Endpoint),
		AccessToken:      strings.TrimSpace(firstNonEmpty(r.AccessToken, r.AccessTokenSnake)),
		RefreshToken:     strings.TrimSpace(firstNonEmpty(r.RefreshToken, r.RefreshTokenSnake)),
		ExpiresIn:        int64(firstNonZero(int64(r.ExpiresIn), int64(r.ExpiresInSnake))),
		ExpiresAt:        int64(firstNonZero(int64(r.ExpiresAt), int64(r.ExpiresAtSnake))),
		RefreshExpiresIn: int64(firstNonZero(int64(r.RefreshExpiresIn), int64(r.RefreshExpiresInSnake))),
		RefreshExpiresAt: int64(firstNonZero(int64(r.RefreshExpiresAt), int64(r.RefreshExpiresAtSnake))),
	}
}

func firstNonZero(values ...int64) int64 {
	for _, value := range values {
		if value != 0 {
			return value
		}
	}
	return 0
}

// pickImportAccount 选定导入账号：指定 uid 时必须匹配，否则拒绝；未指定时优先取上游标记为最近登录的账号。
func pickImportAccount(accounts []Account, wantUID string) (Account, error) {
	if len(accounts) == 0 {
		return Account{}, errors.New("upstream returned no account for this credential")
	}
	if wantUID != "" {
		for _, acct := range accounts {
			if acct.UID == wantUID {
				return acct, nil
			}
		}
		return Account{}, errors.New("credential does not belong to uid " + wantUID)
	}
	for _, acct := range accounts {
		if acct.LastLogin && acct.UID != "" {
			return acct, nil
		}
	}
	for _, acct := range accounts {
		if acct.UID != "" {
			return acct, nil
		}
	}
	return Account{}, errors.New("upstream returned no account with uid")
}

// ParseImportPayload 解析导入内容：支持单对象、数组或 {"accounts":[...]}。
func ParseImportPayload(raw []byte) ([]ImportItem, error) {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return nil, errors.New("buddy: import payload is empty")
	}
	var raws []rawImportItem
	switch {
	case strings.HasPrefix(text, "["):
		if err := json.Unmarshal([]byte(text), &raws); err != nil {
			return nil, errors.New("buddy: import payload is not a valid account array")
		}
	case strings.HasPrefix(text, "{"):
		var wrapper struct {
			Accounts []rawImportItem `json:"accounts"`
		}
		if err := json.Unmarshal([]byte(text), &wrapper); err == nil && wrapper.Accounts != nil {
			raws = wrapper.Accounts
			break
		}
		var single rawImportItem
		if err := json.Unmarshal([]byte(text), &single); err != nil {
			return nil, errors.New("buddy: import payload is not a valid account object")
		}
		raws = []rawImportItem{single}
	default:
		return nil, errors.New("buddy: import payload must be a JSON object or array")
	}
	if len(raws) == 0 {
		return nil, errors.New("buddy: import payload has no account")
	}
	if len(raws) > MaxImportItems {
		return nil, errors.New("buddy: import payload exceeds the maximum account count")
	}
	items := make([]ImportItem, 0, len(raws))
	for _, raw := range raws {
		items = append(items, raw.toItem())
	}
	return items, nil
}
