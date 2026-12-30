package account

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/egress"
	"github.com/many-mouth/many-mouth/internal/core/security"
)

// ExchangeResult 是 ExchangeToken 的解析结果。
type ExchangeResult struct {
	Token            string
	RefreshToken     string
	TokenExpiresAt   int64
	RefreshExpiresAt int64
	ClientID         string
	UserID           string
	UserInfo         map[string]any
	Endpoint         string
	NativeError      string
}

func jsonObject(value any) map[string]any {
	if m, ok := value.(map[string]any); ok {
		return m
	}
	if s, ok := value.(string); ok && s != "" {
		var m map[string]any
		if json.Unmarshal([]byte(s), &m) == nil {
			return m
		}
	}
	return map[string]any{}
}

func pickValue(data map[string]any, keys ...string) any {
	for _, key := range keys {
		if v, ok := data[key]; ok && v != nil && v != "" {
			return v
		}
	}
	return nil
}

func normalizeExchange(body map[string]any, clientID, refreshToken, userID, endpoint string) (*ExchangeResult, string) {
	if body == nil {
		return nil, "ExchangeToken response is not an object"
	}
	result := body
	if r, ok := body["Result"].(map[string]any); ok {
		result = r
	} else if r, ok := body["result"].(map[string]any); ok {
		result = r
	}
	token := strValue(pickValue(result, "Token", "token", "AccessToken", "accessToken"))
	if token == "" {
		meta, _ := body["ResponseMetadata"].(map[string]any)
		errVal := meta["Error"]
		msg := "did not return a token"
		if errVal != nil {
			msg += fmt.Sprintf(": %v", errVal)
		}
		return nil, msg
	}
	userInfo := jsonObject(pickValue(result, "UserInfo", "userInfo"))
	refresh := strValue(pickValue(result, "RefreshToken", "refreshToken"))
	if refresh == "" {
		refresh = refreshToken
	}
	resUserID := strValue(pickValue(userInfo, "UserID", "userId"))
	if resUserID == "" {
		resUserID = strValue(pickValue(result, "UserID", "userId"))
	}
	if resUserID == "" {
		resUserID = userID
	}
	resClientID := strValue(pickValue(result, "ClientID", "clientId"))
	if resClientID == "" {
		resClientID = clientID
	}
	return &ExchangeResult{
		Token:            token,
		RefreshToken:     refresh,
		TokenExpiresAt:   NormalizeTimestamp(pickValue(result, "TokenExpireAt", "tokenExpireAt")),
		RefreshExpiresAt: NormalizeTimestamp(pickValue(result, "RefreshExpireAt", "refreshExpireAt")),
		ClientID:         resClientID,
		UserID:           resUserID,
		UserInfo:         userInfo,
		Endpoint:         endpoint,
	}, ""
}

const (
	DeviceMismatchCode   = "20403"
	DeviceMismatchMarker = "device not match"
)

// DeviceMismatch 判断上游是否返回令牌与设备不匹配。
func DeviceMismatch(status int, body map[string]any) bool {
	if status != http.StatusUnauthorized || body == nil {
		return false
	}
	meta, _ := body["ResponseMetadata"].(map[string]any)
	errObj, _ := meta["Error"].(map[string]any)
	if errObj == nil {
		return false
	}
	code := strValue(errObj["Code"])
	message := strings.ToLower(strValue(errObj["Message"]))
	return code == DeviceMismatchCode || strings.Contains(message, DeviceMismatchMarker)
}

// ExchangeOptions 控制 refresh_token 换票行为。
type ExchangeOptions struct {
	ClientID      string
	UserID        string
	Host          string
	Timeout       time.Duration
	Device        *DeviceProfile
	PrivateKeyPEM string
	IDEVersion    string
	UseDeviceInfo bool
	SkipNative    bool
	HTTPClient    *http.Client
	// AccessToken 是刷新前的旧 access token；官方 ExchangeToken 请求头 x-cloudide-token 使用它。
	// 为空时回退 refresh token，保持旧调用方/legacy 兼容。
	AccessToken string
}

// ExchangeToken 刷新体与设备签名对齐官方客户端。
// ExchangeRefreshToken 用 refresh_token 换 Cloud-IDE-JWT：先走设备绑定原生接口，再回退旧接口。
func ExchangeRefreshToken(ctx context.Context, refreshToken string, opts ExchangeOptions) (*ExchangeResult, error) {
	if refreshToken == "" {
		return nil, errors.New("refresh token is empty")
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
	var errs []string
	nativeErr := ""
	legacyFallback := opts.SkipNative || !opts.UseDeviceInfo
	if !legacyFallback && opts.Device != nil && opts.PrivateKeyPEM != "" && opts.Device.PublicKey != "" {
		nativePath := "/trae/api/v3/oauth/ExchangeToken"
		proof, err := BuildDeviceProof("POST", nativePath, opts.ClientID, refreshToken, opts.PrivateKeyPEM)
		if err != nil {
			return nil, fmt.Errorf("native proof failed: %w", err)
		}
		ideVersion := opts.IDEVersion
		if ideVersion == "" {
			ideVersion = opts.Device.AppVersion
		}
		payload := map[string]any{
			"ClientID":     opts.ClientID,
			"ClientSecret": "",
			"RefreshToken": refreshToken,
			"DeviceInfo":   BuildDeviceInfo(*opts.Device),
			"DeviceProof":  proof,
			"IDEVersion":   ideVersion,
		}
		// 官方 main.js: getHeaders(e.token)，刷新头带旧 access token；空值保留 refresh token 兜底。
		headerToken := strings.TrimSpace(opts.AccessToken)
		if headerToken == "" {
			headerToken = refreshToken
		}
		refreshVersion := firstNonEmpty(opts.IDEVersion, ideVersion, config.TraeDefaultAppVersion)
		body, status, text, err := postJSON(ctx, client, base+nativePath, payload, map[string]string{
			"x-cloudide-token":   headerToken,
			"User-Agent":         config.TraeDesktopUserAgent(),
			"Accept":             "*/*",
			"accept-language":    "zh-CN",
			"app-version":        refreshVersion,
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
			return nil, fmt.Errorf("native: %w", err)
		}
		if status < http.StatusBadRequest && body != nil {
			parsed, errMsg := normalizeExchange(body, opts.ClientID, refreshToken, opts.UserID, "native")
			if parsed != nil {
				return parsed, nil
			}
			return nil, fmt.Errorf("native: %s", errMsg)
		}
		if DeviceMismatch(status, body) {
			// 令牌不是用本设备密钥签发的（导入账号常见）：回退旧接口换票，不直接判失效。
			nativeErr = MismatchReason
			legacyFallback = true
			errs = append(errs, nativeErr)
		} else {
			detail := text
			if len(detail) > 300 {
				detail = detail[:300]
			}
			nativeErr = fmt.Sprintf("native HTTP %d: %s", status, detail)
			if status != http.StatusNotFound && status != http.StatusMethodNotAllowed && status != http.StatusGone && status != http.StatusNotImplemented {
				return nil, errors.New(nativeErr)
			}
			legacyFallback = true
			errs = append(errs, nativeErr)
		}
	}
	if !legacyFallback {
		return nil, errors.New("native refresh is not available for this account")
	}
	legacyURL := base + "/cloudide/api/v3/trae/oauth/ExchangeToken"
	payload := map[string]any{
		"ClientID": opts.ClientID, "RefreshToken": refreshToken,
		"ClientSecret": "-", "UserID": opts.UserID,
	}
	body, status, text, err := postJSON(ctx, client, legacyURL, payload, nil)
	if err == nil && status < http.StatusBadRequest && body != nil {
		parsed, errMsg := normalizeExchange(body, opts.ClientID, refreshToken, opts.UserID, "legacy")
		if parsed != nil {
			parsed.NativeError = nativeErr
			return parsed, nil
		}
		errs = append(errs, "legacy: "+errMsg)
	} else if err != nil {
		errs = append(errs, "legacy: "+err.Error())
	} else {
		detail := text
		if len(detail) > 300 {
			detail = detail[:300]
		}
		errs = append(errs, fmt.Sprintf("legacy HTTP %d: %s", status, detail))
	}
	if len(errs) == 0 {
		return nil, errors.New("ExchangeToken failed")
	}
	return nil, errors.New(strings.Join(errs, "; "))
}

func postJSON(ctx context.Context, client *http.Client, url string, payload map[string]any, headers map[string]string) (map[string]any, int, string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return nil, 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, "", err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, resp.StatusCode, string(data), nil
	}
	return parsed, resp.StatusCode, string(data), nil
}

// ExchangeAuthCode 用 PKCE auth_code 换令牌。
func ExchangeAuthCode(ctx context.Context, authCode, codeVerifier string, opts ExchangeOptions) (*ExchangeResult, error) {
	if authCode == "" {
		return nil, errors.New("auth code is empty")
	}
	if codeVerifier == "" {
		return nil, errors.New("code verifier is empty")
	}
	base := strings.TrimRight(opts.Host, "/")
	if base == "" {
		base = DefaultAuthHost
	}
	path := "/trae/api/v3/oauth/ExchangeToken"
	version := opts.IDEVersion
	if version == "" && opts.Device != nil {
		version = opts.Device.AppVersion
	}
	payload := map[string]any{
		"ClientID": opts.ClientID, "AuthCode": authCode, "CodeVerifier": codeVerifier,
		"DeviceInfo": map[string]any{}, "IDEVersion": version,
	}
	if opts.Device != nil {
		payload["DeviceInfo"] = BuildDeviceInfo(*opts.Device)
	}
	client := opts.HTTPClient
	if client == nil {
		client = egress.NewHTTPClient(30 * time.Second)
	}
	appVersion := version
	if appVersion == "" {
		appVersion = config.TraeDefaultAppVersion
	}
	body, status, text, err := postJSON(ctx, client, base+path, payload, map[string]string{
		"User-Agent":         config.TraeDesktopUserAgent(),
		"Accept":             "*/*",
		"accept-language":    "zh-CN",
		"app-version":        appVersion,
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
	if status < http.StatusBadRequest && body != nil {
		parsed, errMsg := normalizeExchange(body, opts.ClientID, "", opts.UserID, "native_auth_code")
		if parsed != nil {
			return parsed, nil
		}
		return nil, fmt.Errorf("auth code exchange failed: HTTP %d: %s", status, errMsg)
	}
	detail := text
	if len(detail) > 300 {
		detail = detail[:300]
	}
	return nil, fmt.Errorf("auth code exchange failed: HTTP %d: %s", status, detail)
}

// ImportFromCallback 将 OAuth 回调参数转为账号，参考 oauth.py import_from_callback。
type CallbackOptions struct {
	DeviceData      map[string]any
	DefaultClientID string
	DefaultHost     string
	AppVersion      string
	IDEVersion      string
	IDEVersionCode  string
	HTTPClient      *http.Client
}

func ImportFromCallback(ctx context.Context, callback map[string]any, opts CallbackOptions) (*ImportedAccount, error) {
	def := config.DefaultTraeProfile()
	if opts.DefaultHost == "" {
		opts.DefaultHost = def.AuthHost
	}
	if opts.DefaultClientID == "" {
		opts.DefaultClientID = def.ClientID
	}
	if opts.AppVersion == "" {
		opts.AppVersion = def.LoginAppVersion
	}
	if opts.IDEVersion == "" {
		opts.IDEVersion = def.IDEVersion
	}
	if opts.IDEVersionCode == "" {
		opts.IDEVersionCode = def.IDEVersionCode
	}
	userJWT := jsonObject(firstNonZero(callback["userJwt"], callback["userjwt"]))
	token := strValue(pickValue(userJWT, "Token", "token"))
	refresh := strValue(pickValue(userJWT, "RefreshToken", "refreshToken"))
	if refresh == "" {
		refresh = strValue(firstNonZero(callback["refreshToken"], callback["data"]))
	}
	tokenExp := NormalizeTimestamp(firstNonZero(pickValue(userJWT, "TokenExpireAt", "tokenExpireAt"), callback["expiredAt"]))
	refreshExp := NormalizeTimestamp(firstNonZero(pickValue(userJWT, "RefreshExpireAt", "refreshExpireAt"), callback["refreshExpireAt"]))
	clientID := strValue(firstNonZero(pickValue(userJWT, "ClientID", "clientId"), callback["clientID"], callback["clientId"], callback["client_id"]))
	userInfo := jsonObject(callback["userInfo"])
	userID := strValue(pickValue(userInfo, "UserID", "userId", "user_id"))
	if userID == "" {
		userID = strValue(callback["userId"])
	}
	if userID == "" {
		userID = security.JWTUserID(token)
	}
	host := strings.TrimRight(strValue(firstNonZero(callback["host"], opts.DefaultHost)), "/")
	if host == "" || strings.Contains(host, "mchost.guru") {
		host = opts.DefaultHost
	}
	var devPtr *DeviceProfile
	if opts.DeviceData != nil {
		d := deviceFromMap(opts.DeviceData)
		devPtr = &d
	}
	device := NormalizeDevice(devPtr, opts.AppVersion, opts.IDEVersion, opts.IDEVersionCode)
	authCode := ""
	if info, ok := callback["authCodeInfo"]; ok {
		m := jsonObject(info)
		authCode = strValue(pickValue(m, "AuthCode", "authCode", "code"))
	}
	if authCode == "" {
		if v, ok := callback["authcodeinfo"]; ok {
			m := jsonObject(v)
			authCode = strValue(pickValue(m, "AuthCode", "authCode", "code"))
		}
	}
	if authCode == "" {
		authCode = strValue(firstNonZero(callback["authCode"], callback["code"]))
	}
	codeVerifier := strValue(firstNonZero(callback["codeVerifier"], callback["code_verifier"]))
	exchangeOpts := ExchangeOptions{
		ClientID: firstNonEmpty(clientID, opts.DefaultClientID), UserID: userID, Host: host,
		Device: &device, IDEVersion: firstNonEmpty(opts.IDEVersion, opts.AppVersion),
		HTTPClient: opts.HTTPClient,
	}
	if token == "" && authCode != "" {
		exchanged, err := ExchangeAuthCode(ctx, authCode, codeVerifier, exchangeOpts)
		if err != nil {
			return nil, err
		}
		token = exchanged.Token
		if exchanged.RefreshToken != "" {
			refresh = exchanged.RefreshToken
		}
		if exchanged.TokenExpiresAt > 0 {
			tokenExp = exchanged.TokenExpiresAt
		}
		if exchanged.RefreshExpiresAt > 0 {
			refreshExp = exchanged.RefreshExpiresAt
		}
		if exchanged.ClientID != "" {
			clientID = exchanged.ClientID
		}
		if exchanged.UserID != "" {
			userID = exchanged.UserID
		}
		if len(exchanged.UserInfo) > 0 {
			userInfo = exchanged.UserInfo
		}
	} else if token == "" && refresh != "" {
		exchanged, err := ExchangeRefreshToken(ctx, refresh, exchangeOpts)
		if err != nil {
			return nil, err
		}
		token = exchanged.Token
		if exchanged.RefreshToken != "" {
			refresh = exchanged.RefreshToken
		}
		if exchanged.TokenExpiresAt > 0 {
			tokenExp = exchanged.TokenExpiresAt
		}
		if exchanged.RefreshExpiresAt > 0 {
			refreshExp = exchanged.RefreshExpiresAt
		}
		if exchanged.ClientID != "" {
			clientID = exchanged.ClientID
		}
		if exchanged.UserID != "" {
			userID = exchanged.UserID
		}
		if len(exchanged.UserInfo) > 0 {
			userInfo = exchanged.UserInfo
		}
	}
	if token == "" {
		return nil, errors.New("OAuth callback did not contain a token, auth code or refresh token")
	}
	if userID == "" {
		userID = security.JWTUserID(token)
	}
	if userID == "" {
		return nil, errors.New("cannot determine account user id")
	}
	username := strValue(pickValue(userInfo, "ScreenName", "screenName", "username", "UserName", "name"))
	avatar := strValue(pickValue(userInfo, "AvatarUrl", "avatarUrl", "avatar_url", "Avatar"))
	webID := strValue(pickValue(userInfo, "WebId", "webId"))
	if webID == "" {
		webID = newWebID()
	}
	if device.WebID == "" {
		device.WebID = webID
	}
	return &ImportedAccount{
		Profile: ManualAccount{
			UserID: userID, Username: username, AvatarURL: avatar, Edition: "cn", Host: host,
			ClientID: firstNonEmpty(clientID, opts.DefaultClientID), Source: "web_oauth",
			Token: token, RefreshToken: refresh, TokenExpiresAt: tokenExp, RefreshExpiresAt: refreshExp,
			Device: &device,
		},
		Tokens: TokenBundle{Token: token, RefreshToken: refresh, TokenExpiresAt: tokenExp, RefreshExpiresAt: refreshExp},
		Device: device,
	}, nil
}

func deviceFromMap(data map[string]any) DeviceProfile {
	return DeviceProfile{
		MachineID: strValue(data["machine_id"]), DeviceID: strValue(data["device_id"]),
		Brand: strValue(data["brand"]), CPU: strValue(data["cpu"]),
		DeviceType: firstNonEmpty(strValue(data["device_type"]), "windows"),
		OSVersion:  strValue(data["os_version"]), AppVersion: strValue(data["app_version"]),
		IDEVersion: strValue(data["ide_version"]), IDEVersionCode: strValue(data["ide_version_code"]),
		WebID: strValue(data["web_id"]), DeviceName: strValue(data["device_name"]),
		DeviceModel: strValue(data["device_model"]), DeviceManufacturer: strValue(data["device_manufacturer"]),
		CPUManufacturer: strValue(data["cpu_manufacturer"]), CPUBrand: strValue(data["cpu_brand"]),
		CPUModel: strValue(data["cpu_model"]), CPUFamily: strValue(data["cpu_family"]),
		CPUStepping: strValue(data["cpu_stepping"]), CPUSpeed: floatValue(data["cpu_speed"]),
		CPUCount: intValue(data["cpu_count"]), Memory: int64(intValue(data["memory"])),
		OSName: strValue(data["os_name"]), OSRelease: strValue(data["os_release"]), OSKernel: strValue(data["os_kernel"]),
		Platform: strValue(data["platform"]), PlatformCode: strValue(data["platform_code"]),
		DeviceClass: strValue(data["device_class"]), ScreenWidth: intValue(data["screen_width"]),
		ScreenHeight: intValue(data["screen_height"]), Language: strValue(data["language"]),
		PublicKey: strValue(data["public_key"]), PrivateKeyPEM: strValue(data["private_key_pem"]),
	}
}

func floatValue(v any) float64 {
	if f, ok := numberValue(v); ok {
		return f
	}
	return 0
}

func intValue(v any) int {
	if f, ok := numberValue(v); ok {
		return int(f)
	}
	return 0
}
