package account

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/egress"
	"github.com/many-mouth/many-mouth/internal/core/security"
)

// LoginInvalidCodes 是官方登录失效错误码（HF 数组，共 7 个）。
var LoginInvalidCodes = map[string]bool{
	"20324": true,
	"20101": true,
	"20315": true,
	"20125": true,
	"20126": true,
	"20401": true,
	"20403": true,
}

// LoginCheckOptions 控制 CheckLogin 请求。
type LoginCheckOptions struct {
	Host       string
	IDEVersion string
	ReqSource  string
	HTTPClient *http.Client
	Timeout    time.Duration
}

// LoginCheckResult 是登录态检查结果。
type LoginCheckResult struct {
	Valid       bool
	ErrorCode   string
	MigrateToSG bool
	Message     string
}

func numericCode(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		return strconv.FormatInt(int64(x), 10)
	case json.Number:
		return x.String()
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	default:
		return ""
	}
}

func responseErrorCode(body map[string]any) string {
	if body == nil {
		return ""
	}
	meta, _ := body["ResponseMetadata"].(map[string]any)
	if meta == nil {
		meta, _ = body["responseMetadata"].(map[string]any)
	}
	errObj, _ := meta["Error"].(map[string]any)
	if errObj == nil {
		errObj, _ = meta["error"].(map[string]any)
	}
	if errObj == nil {
		return ""
	}
	return numericCode(firstNonZeroAny(errObj["Code"], errObj["code"]))
}

func firstNonZeroAny(values ...any) any {
	for _, v := range values {
		if v != nil && numericCode(v) != "" {
			return v
		}
	}
	return nil
}

func loginResultMap(body map[string]any) map[string]any {
	if body == nil {
		return nil
	}
	if result, ok := body["Result"].(map[string]any); ok {
		return result
	}
	if result, ok := body["result"].(map[string]any); ok {
		return result
	}
	return nil
}

func responseIsLogin(body map[string]any) (bool, bool) {
	result := loginResultMap(body)
	if result == nil {
		return false, false
	}
	raw, ok := result["IsLogin"]
	if !ok {
		raw, ok = result["isLogin"]
	}
	if !ok {
		return false, false
	}
	if v, ok := raw.(bool); ok {
		return v, true
	}
	if f, ok := numberValue(raw); ok {
		return f != 0, true
	}
	return false, true
}

func responseMigrateToSG(body map[string]any) bool {
	result := loginResultMap(body)
	if result == nil {
		return false
	}
	for _, key := range []string{"MigrateToSG", "migrateToSG"} {
		if v, ok := result[key].(bool); ok {
			return v
		}
	}
	return false
}

// CheckLogin 请求体与 7 个失效码对齐官方客户端。
// CheckLogin 调用官方 /cloudide/api/v3/trae/CheckLogin 检查登录态。
// 仅当返回 HF 失效码或 Result.IsLogin=false 时判定无效，与官方主进程逻辑一致。
func CheckLogin(ctx context.Context, token string, opts LoginCheckOptions) (LoginCheckResult, error) {
	if token == "" {
		return LoginCheckResult{}, errors.New("token is empty")
	}
	base := strings.TrimRight(opts.Host, "/")
	if base == "" {
		base = DefaultAuthHost
	}
	client := opts.HTTPClient
	if client == nil {
		timeout := opts.Timeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		client = egress.NewHTTPClient(timeout)
	}
	version := opts.IDEVersion
	if version == "" {
		version = config.DefaultTraeProfile().IDEVersion
	}
	reqSource := opts.ReqSource
	if reqSource == "" {
		reqSource = "IDE"
	}
	payload := map[string]any{"IDEVersion": version, "ReqSource": reqSource, "GetAIPayHost": true}
	body, status, text, err := postJSON(ctx, client, base+"/cloudide/api/v3/trae/CheckLogin", payload, map[string]string{"x-cloudide-token": token})
	if err != nil {
		return LoginCheckResult{}, err
	}
	res := LoginCheckResult{Message: truncate(text, 300)}
	res.ErrorCode = responseErrorCode(body)
	isLogin, hasIsLogin := responseIsLogin(body)
	if LoginInvalidCodes[res.ErrorCode] || (hasIsLogin && !isLogin) {
		res.Valid = false
		res.MigrateToSG = responseMigrateToSG(body)
		if res.ErrorCode == "" {
			if hasIsLogin && !isLogin {
				res.ErrorCode = "not_logged_in"
			} else {
				res.ErrorCode = fmt.Sprintf("http_%d", status)
			}
		}
		return res, nil
	}
	res.Valid = true
	res.MigrateToSG = responseMigrateToSG(body)
	return res, nil
}

// ClearRefreshTokenOptions 控制 ClearRefreshToken 请求。
type ClearRefreshTokenOptions struct {
	Host         string
	AccessToken  string
	ClientID     string
	DeviceID     string
	MachineID    string
	PlatformCode string
	HTTPClient   *http.Client
	Timeout      time.Duration
}

// ClearRefreshToken 调用官方接口吊销 refresh token（PlatformCode 传 productCode：TRAE）。
// x-cloudide-token 按官方 logout() 传旧 access token；缺省回退 refresh token。
// FetchUserInfo 调用官方 GetUserInfo 获取账号资料（供刷新后同步 userTag/storeRegion）。
func FetchUserInfo(ctx context.Context, client *http.Client, host, token, ideVersion string) (map[string]any, error) {
	if token == "" {
		return nil, errors.New("token is empty")
	}
	base := strings.TrimRight(strings.TrimSpace(host), "/")
	if base == "" {
		base = DefaultAuthHost
	}
	if client == nil {
		client = egress.NewHTTPClient(30 * time.Second)
	}
	version := strings.TrimSpace(ideVersion)
	if version == "" {
		version = config.DefaultTraeProfile().IDEVersion
	}
	payload := map[string]any{
		"ReqSource": "IDE", "IDEVersion": version, "GetUIDFusionInfo": true,
	}
	body, status, text, err := postJSON(ctx, client, base+"/cloudide/api/v3/trae/GetUserInfo", payload, map[string]string{
		"x-cloudide-token":   token,
		"User-Agent":         config.TraeDesktopUserAgent(),
		"Accept":             "*/*",
		"accept-language":    "zh-CN",
		"app-version":        version,
		"package-type":       "stable_cn",
		"x-lgw-req-sdk-type": "3",
		"x-lscbd-aid":        "787976",
		"x-lscbd-platform":   "windows",
		"x-neptune":          config.TraeNeptuneValue,
		"sec-fetch-dest":     "empty",
		"sec-fetch-mode":     "no-cors",
		"sec-fetch-site":     "none",
		"x-request-id":       security.UUID4(),
		"x-tt-trace-id":      accountTraceID(),
	})
	if err != nil {
		return nil, err
	}
	if status >= http.StatusBadRequest || body == nil {
		return nil, fmt.Errorf("GetUserInfo HTTP %d: %s", status, truncate(text, 200))
	}
	result, _ := body["Result"].(map[string]any)
	if result == nil {
		result, _ = body["result"].(map[string]any)
	}
	if result == nil {
		return nil, errors.New("GetUserInfo returned empty Result")
	}
	return result, nil
}

type userInfoProfile struct {
	Username     string
	AvatarURL    string
	Plan         string
	UserTag      string
	StoreRegion  string
	StoreCountry string
	MigrateToSG  bool
}

func userInfoMaps(result map[string]any) []map[string]any {
	maps := []map[string]any{result}
	for _, key := range []string{"UserInfo", "userInfo", "User", "user"} {
		if nested, ok := result[key].(map[string]any); ok && nested != nil {
			maps = append(maps, nested)
		}
	}
	return maps
}

func firstUserInfoString(maps []map[string]any, keys ...string) string {
	for _, m := range maps {
		for _, key := range keys {
			if v := strings.TrimSpace(strValue(m[key])); v != "" {
				return v
			}
		}
	}
	return ""
}

func userInfoBool(maps []map[string]any, keys ...string) bool {
	for _, m := range maps {
		for _, key := range keys {
			switch v := m[key].(type) {
			case bool:
				if v {
					return true
				}
			case string:
				switch strings.ToLower(strings.TrimSpace(v)) {
				case "1", "true", "yes":
					return true
				}
			case float64:
				if v != 0 {
					return true
				}
			}
		}
	}
	return false
}

func parseUserInfoProfile(result map[string]any) userInfoProfile {
	maps := userInfoMaps(result)
	profile := userInfoProfile{
		Username:     firstUserInfoString(maps, "ScreenName", "screenName", "UserName", "username", "Name", "name"),
		AvatarURL:    firstUserInfoString(maps, "AvatarUrl", "avatarUrl", "avatar_url", "Avatar", "avatar"),
		Plan:         firstUserInfoString(maps, "Plan", "plan", "PlanName", "plan_name"),
		UserTag:      firstUserInfoString(maps, "UserTag", "userTag", "user_tag"),
		StoreRegion:  firstUserInfoString(maps, "StoreRegion", "storeRegion", "store_region"),
		StoreCountry: firstUserInfoString(maps, "StoreCountry", "storeCountry", "store_country", "Country", "country"),
		MigrateToSG:  userInfoBool(maps, "MigrateToSG", "migrateToSG", "migrate_to_sg"),
	}
	if profile.StoreRegion == "" {
		switch {
		case profile.StoreCountry != "":
			profile.StoreRegion = profile.StoreCountry
		case profile.MigrateToSG:
			profile.StoreRegion = "SG"
		}
	}
	return profile
}

func ClearRefreshToken(ctx context.Context, refreshToken string, opts ClearRefreshTokenOptions) error {
	refreshToken = strings.TrimSpace(refreshToken)
	headerToken := strings.TrimSpace(opts.AccessToken)
	if headerToken == "" {
		headerToken = refreshToken
	}
	if headerToken == "" {
		return errors.New("access token and refresh token are empty")
	}
	base := strings.TrimRight(opts.Host, "/")
	if base == "" {
		base = DefaultAuthHost
	}
	client := opts.HTTPClient
	if client == nil {
		timeout := opts.Timeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		client = egress.NewHTTPClient(timeout)
	}
	clientID := opts.ClientID
	if clientID == "" {
		clientID = DefaultClientID
	}
	platformCode := opts.PlatformCode
	if platformCode == "" {
		platformCode = "TRAE"
	}
	payload := map[string]any{
		"ClientID": clientID, "DeviceID": opts.DeviceID,
		"MachineID": opts.MachineID, "PlatformCode": platformCode,
	}
	_, status, text, err := postJSON(ctx, client, base+"/cloudide/api/v3/trae/oauth/ClearRefreshToken", payload, map[string]string{
		"x-cloudide-token":   headerToken,
		"Authorization":      "Cloud-IDE-JWT",
		"User-Agent":         config.TraeDefaultVSCodeUA,
		"Accept":             "*/*",
		"accept-language":    "zh-CN",
		"app-version":        config.TraeDefaultAppVersion,
		"package-type":       "stable_cn",
		"x-lgw-req-sdk-type": "3",
		"x-lscbd-aid":        "787976",
		"x-lscbd-platform":   "windows",
		"x-user-region":      "CN",
		"x-market-client-id": "VSCode 1.107.1",
		"x-neptune":          config.TraeNeptuneValue,
		"sec-fetch-dest":     "empty",
		"sec-fetch-mode":     "no-cors",
		"sec-fetch-site":     "none",
		"x-request-id":       security.UUID4(),
		"x-tt-trace-id":      accountTraceID(),
	})
	if err != nil {
		return err
	}
	if status >= http.StatusBadRequest {
		return fmt.Errorf("ClearRefreshToken HTTP %d: %s", status, truncate(text, 200))
	}
	return nil
}

func accountTraceID() string {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "00-" + strings.Repeat("0", 32) + "-" + strings.Repeat("1", 16) + "-01"
	}
	h := hex.EncodeToString(b[:])
	return "00-" + h[:32] + "-" + h[:16] + "-01"
}
