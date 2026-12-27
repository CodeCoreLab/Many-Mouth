package account

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// profileAccountsPath 是账号列表接口，相对 endpoint 根路径（不带 /v2{prefixPath} 前缀），与官方客户端一致。
const profileAccountsPath = "/console/accounts"

// Profile 是账号的套餐资料：GET /console/accounts 返回的账号列表里与账号 uid 对应的那一项。
// 只保留套餐与归属信息，不含手机号、邮箱与任何令牌。
// 时间统一为 Unix 秒，接受三种写法：秒时间戳、毫秒时间戳、日期字符串
// （"2006-01-02 15:04:05"、RFC3339、"2006-01-02"，不带时区的按北京时间解析）。
// ExpireAt 是套餐到期时间，RefreshAt 是套餐额度刷新时间，SyncedAt 是本地同步时间。
type Profile struct {
	UID            string `json:"uid"`
	Nickname       string `json:"nickname"`
	IsPro          bool   `json:"is_pro"`
	Edition        string `json:"edition"`
	Type           string `json:"type"`
	AccountType    string `json:"account_type"`
	PackageCode    string `json:"package_code"`
	ExpireAt       int64  `json:"expire_at"`
	RefreshAt      int64  `json:"refresh_at"`
	AutoRenew      bool   `json:"auto_renew"`
	EnterpriseID   string `json:"enterprise_id"`
	EnterpriseName string `json:"enterprise_name"`
	// Plan 是资源包汇总给出的订阅名称（SubscriptionPackageName）；没有订阅时为空，由 PlanName 退回其他写法。
	Plan     string `json:"plan"`
	SyncedAt int64  `json:"synced_at"`
}

// PlanName 返回套餐名称：优先用资源包汇总给出的订阅名称；没有时，套餐代码能对上资源包就用资源包名称，
// 否则按是否付费用户记为 pro / free。
func (p Profile) PlanName(packages []Package) string {
	if name := strings.TrimSpace(p.Plan); name != "" {
		return name
	}
	code := strings.TrimSpace(p.PackageCode)
	for i := range packages {
		if code != "" && packages[i].Code == code && strings.TrimSpace(packages[i].Name) != "" {
			return packages[i].Name
		}
	}
	if p.IsPro {
		return "pro"
	}
	return "free"
}

// profileAccount 是账号列表里的一项，字段名接受驼峰与下划线两种写法（见 profileCamelKeys）；
// 手机号、邮箱等其余字段没有声明，解码时即被丢弃。
type profileAccount struct {
	UID            profileText `json:"uid"`
	Nickname       profileText `json:"nickname"`
	Type           profileText `json:"type"`
	EditionType    profileText `json:"editionType"`
	AccountType    profileText `json:"accountType"`
	IsPro          profileBool `json:"isPro"`
	ExpireAt       flexTime    `json:"expireAt"`
	RefreshAt      flexTime    `json:"refreshAt"`
	RenewFlag      profileBool `json:"renewFlag"`
	PackageCode    profileText `json:"PackageCode"`
	EnterpriseID   profileText `json:"enterpriseId"`
	EnterpriseName profileText `json:"enterpriseName"`
}

// Profile 拉取账号列表（GET /console/accounts）并返回指定 uid 的套餐资料；请求头与积分查询相同。
// 列表里找不到该 uid、上游返回非 2xx 或业务码非 0 时返回错误。
func (c *Client) Profile(ctx context.Context, accessToken, uid, enterpriseID, domain string) (Profile, error) {
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return Profile{}, errors.New("buddy: account uid is empty")
	}
	if strings.TrimSpace(accessToken) == "" {
		return Profile{}, errors.New("buddy: access token is empty")
	}
	headers := c.billingHeaders(accessToken, uid, enterpriseID, domain)
	data, err := c.billingData(ctx, http.MethodGet, profileAccountsPath, nil, headers)
	if err != nil {
		return Profile{}, err
	}
	raw, err := profileCamelKeys(data)
	if err != nil {
		return Profile{}, fmt.Errorf("buddy: decode accounts: %w", err)
	}
	var payload struct {
		Accounts []profileAccount `json:"Accounts"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return Profile{}, fmt.Errorf("buddy: decode accounts: %w", err)
	}
	for _, item := range payload.Accounts {
		if strings.TrimSpace(string(item.UID)) != uid {
			continue
		}
		return item.profile(uid), nil
	}
	return Profile{}, fmt.Errorf("buddy: account not found in %s response", profileAccountsPath)
}

// profile 把列表项转成要保存的套餐资料。
func (a profileAccount) profile(uid string) Profile {
	return Profile{
		UID:            uid,
		Nickname:       string(a.Nickname),
		IsPro:          bool(a.IsPro),
		Edition:        string(a.EditionType),
		Type:           string(a.Type),
		AccountType:    string(a.AccountType),
		PackageCode:    string(a.PackageCode),
		ExpireAt:       int64(a.ExpireAt),
		RefreshAt:      int64(a.RefreshAt),
		AutoRenew:      bool(a.RenewFlag),
		EnterpriseID:   string(a.EnterpriseID),
		EnterpriseName: string(a.EnterpriseName),
	}
}

// profileCamelKeys 把 JSON 对象的键去掉下划线后再解码：下划线写法（edition_type）与驼峰写法（editionType）
// 落到同一个结构体字段上，因为 encoding/json 匹配字段时忽略大小写。数值保持原样，不经过浮点转换。
func profileCamelKeys(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	return json.Marshal(profileStripUnderscores(value))
}

func profileStripUnderscores(value any) any {
	switch item := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(item))
		for key, inner := range item {
			out[strings.ReplaceAll(key, "_", "")] = profileStripUnderscores(inner)
		}
		return out
	case []any:
		for i := range item {
			item[i] = profileStripUnderscores(item[i])
		}
		return item
	}
	return value
}

// profileText 容忍字符串、数值与布尔写法的文本字段；null、对象与数组视为缺失。
type profileText string

func (t *profileText) UnmarshalJSON(raw []byte) error {
	*t = ""
	text := strings.TrimSpace(string(raw))
	switch {
	case text == "" || text == "null" || text[0] == '{' || text[0] == '[':
	case text[0] == '"':
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return err
		}
		*t = profileText(strings.TrimSpace(value))
	default:
		*t = profileText(text)
	}
	return nil
}

// profileBool 容忍布尔、数值与字符串写法：true、非 0 数值、"true" / "1" 视为真，其余为假。
type profileBool bool

func (b *profileBool) UnmarshalJSON(raw []byte) error {
	*b = false
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return nil
	}
	if text[0] == '"' {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return err
		}
		text = strings.ToLower(strings.TrimSpace(value))
	}
	switch text {
	case "true", "1", "yes", "on":
		*b = true
		return nil
	}
	if value, err := strconv.ParseFloat(text, 64); err == nil && value != 0 {
		*b = true
	}
	return nil
}
