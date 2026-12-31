package xhx

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

const (
	apiOrigin     = "https://www.xiaohuanxiong.com"
	authPrefix    = "/api/web/auth/v1"
	iamPrefix     = "/api/iam/v1"
	pointsPrefix  = "/api/web/points/v1"
	pointsRoot    = "/api/web/points"
	desktopPrefix = "/api/web/desktop/v1"
	mobilePrefix  = "/api/web/mobile/v1"
	llmPrefix     = "/api/web/llm/v2"
	// llmV1Prefix 是 200114 降级旁路使用的 v1 非流式对话接口前缀。
	llmV1Prefix    = "/api/web/llm/v1"
	clientVersion  = "1.3.7"
	clientVersionV = "v1.3.7"
	clientPlatform = "desktop-windows"
	clientOS       = "windows"
	// 对话身份头对齐插件实测可用的桌面端内置 box-agent（客户端 1.3.0 / openai-python 2.8.0），
	// 与渲染层业务接口的 1.3.7 头分开。
	chatClientVersionV  = "v1.3.0"
	agentClientPlatform = "desktop-windows-x64"
	defaultAgentOS      = "10.0.22631"
	agentPythonVersion  = "3.12.13"
	defaultNation       = "86"
	mobilePlatform      = "app-android"
	mobileVersion       = "v1.1.4"
	credentialKey       = "senseraccoon2023"
)

type apiError struct {
	Status   int
	Code     string
	Type     string
	Param    string
	Message  string
	Details  string
	Endpoint string
}

func (e *apiError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code != "" && e.Code != "0" {
		return fmt.Sprintf("%s (code=%s)", e.Message, e.Code)
	}
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("upstream HTTP %d", e.Status)
}

type tokenInfo struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    int64
}

type apiClient struct {
	origin    string
	http      *http.Client
	timeout   time.Duration
	maxTokens sync.Map // (api_base, model) -> true（上游要求 max_completion_tokens）

	rendererPlatform string
	rendererVersion  string
	rendererLanguage string

	// 版本策略状态（见 version_policy.go）按客户端实例隔离，不放包级变量。
	versionMu      sync.RWMutex
	versionLatest  string // 空表示尚未成功拉取
	versionLastTry time.Time
}

func newAPIClient(origin string, timeout time.Duration) *apiClient {
	if strings.TrimSpace(origin) == "" {
		origin = apiOrigin
	}
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &apiClient{
		origin: strings.TrimRight(strings.TrimSpace(origin), "/"),
		// 官方敏感请求 redirect:error：不跟随重定向，3xx 按上游错误处理。
		http: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		timeout:          timeout,
		rendererPlatform: clientPlatform,
		rendererVersion:  clientVersion,
		rendererLanguage: "",
	}
}

// applyConfig 把后端配置中的客户端版本/平台/语言同步到请求头默认值。
func (c *apiClient) applyConfig(cfg Config) {
	if c == nil {
		return
	}
	c.rendererPlatform = strings.TrimSpace(cfg.RendererPlatform)
	c.rendererVersion = strings.TrimSpace(cfg.RendererClientVersion)
	c.rendererLanguage = strings.TrimSpace(cfg.RendererLanguage)
}

// rendererHeaders 对齐渲染层 fetchWithAuth 动态实测附加的客户端头：
// 固定带 X-Client-Name: raccoon-work 与 X-Client-Page: local-agent；
// 语言头默认不发（仅配置 renderer_language 时发送）；X-Org-Code 仅在非 personal 时发送。
func (c *apiClient) rendererHeaders(org string) map[string]string {
	h := map[string]string{
		"X-Client-Name": runtimeClientName,
		"X-Client-Page": rendererClientPage,
	}
	if c != nil {
		if v := cleanHeaderValue(c.rendererPlatform); v != "" {
			h["X-Client-Platform"] = v
		}
		if v := c.effectiveClientVersion(); v != "" {
			h["X-Client-Version"] = v
		}
		if lang := cleanHeaderValue(c.rendererLanguage); lang != "" {
			h["X-Raccoon-Language"] = lang
		}
	}
	if value := orgCodeHeaderValue(org); value != "" {
		h["X-Org-Code"] = value
	}
	return h
}

// effectiveClientVersion 返回实际写入 X-Client-Version 的版本号：
// 配置里显式定制（与默认常量不同）时以配置为准，否则跟随版本策略解析结果（见 version_policy.go）。
func (c *apiClient) effectiveClientVersion() string {
	v := ""
	if c != nil {
		v = cleanHeaderValue(c.rendererVersion)
	}
	if v == "" || v != clientVersion {
		return v
	}
	return c.currentClientVersion()
}

// rendererVersionWithV 返回补 v 前缀的版本号；版本未配置时返回空。
func (c *apiClient) rendererVersionWithV() string {
	v := c.effectiveClientVersion()
	if v == "" {
		return ""
	}
	if strings.HasPrefix(v, "v") || strings.HasPrefix(v, "V") {
		return "v" + v[1:]
	}
	return "v" + v
}

func (c *apiClient) clientFor(ctx context.Context, timeout time.Duration) (*http.Request, context.Context, context.CancelFunc) {
	if timeout <= 0 {
		timeout = c.timeout
	}
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	return nil, rctx, cancel
}

const (
	rendererClientPage  = "local-agent"
	desktopBrowserUA    = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) 商汤小浣熊/1.3.7 Chrome/146.0.7680.72 Electron/41.0.1 Safari/537.36"
	sdkReadTimeoutValue = "1200.0"
)

// nodeHeaders 对齐 1.3.7 Electron 渲染层/主进程实际发送的浏览器形态请求头，不再使用 node UA。
func nodeHeaders() map[string]string {
	return map[string]string{
		"Accept":          "*/*",
		"Accept-Language": "zh-CN",
		"Origin":          "raccoon-desktop://shell",
		"Sec-Fetch-Mode":  "cors",
		"User-Agent":      desktopBrowserUA,
	}
}

func isOfficialHost(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	return host == "xiaohuanxiong.com" || strings.HasSuffix(host, ".xiaohuanxiong.com")
}

// orgCodeHeaderValue 返回可写入 X-Org-Code 的组织 code；personal 或非法值一律不发。
func orgCodeHeaderValue(org string) string {
	org = strings.TrimSpace(org)
	if org == "" || strings.EqualFold(org, "personal") {
		return ""
	}
	for _, ch := range org {
		if ch < 0x21 || ch > 0x7e {
			return ""
		}
	}
	return org
}

func orgHeaders(org string) map[string]string {
	if value := orgCodeHeaderValue(org); value != "" {
		return map[string]string{"X-Org-Code": value}
	}
	return nil
}

func orgCodeForAccount(acc *Account) string {
	if acc == nil {
		return ""
	}
	return orgCodeHeaderValue(acc.OfficeIdentity)
}

// virtualDeviceOSVersion 返回账号虚拟设备的 Windows 版本，保证对话身份头与设备绑定一致。
func virtualDeviceOSVersion(accountID string) string {
	if v, ok := virtualMachine(accountID)["os_version"].(string); ok && strings.TrimSpace(v) != "" {
		return v
	}
	return defaultAgentOS
}

func clientHeaders(origin, org, osVersion string) map[string]string {
	if !isOfficialHost(origin) {
		return nil
	}
	h := map[string]string{
		"x-client-name":     "@raccoon/office-desktop",
		"x-client-platform": agentClientPlatform,
		"x-client-version":  chatClientVersionV,
		"x-client-channel":  "official",
	}
	if v := cleanHeaderValue(osVersion); v != "" {
		h["x-client-os-version"] = v
	}
	return h
}

func cleanHeaderValue(value string) string {
	var b strings.Builder
	for _, ch := range value {
		if ch >= 0x21 && ch <= 0x7e {
			b.WriteRune(ch)
		}
		if b.Len() >= 100 {
			break
		}
	}
	return b.String()
}

// agentHeaderValue 对齐官方 _agent_headers：仅 strip()，不折叠空白、不截断；
// 非 ASCII 值按 UTF-8 字节写入请求头。
func agentHeaderValue(value string) string {
	return strings.TrimSpace(value)
}

func chatHeaders(origin string, sessionID, turnID, title, org, osVersion string) map[string]string {
	h := clientHeaders(origin, "", osVersion)
	if len(h) == 0 {
		return nil
	}
	h["X-RACCOON-Call-Kind"] = "session_turn"
	for k, v := range map[string]string{
		"X-RACCOON-Session-ID": sessionID,
		"X-RACCOON-Turn-ID":    turnID,
	} {
		if cleaned := agentHeaderValue(v); cleaned != "" {
			h[k] = cleaned
		}
	}
	return h
}

// sdkHeaders 对齐 box-agent 内置 openai-python 2.8.0 的请求头；x-stainless-read-timeout
// 取 box-agent LLMConfig.timeout（1200.0），与网关传输层超时分离。
func sdkHeaders() map[string]string {
	return map[string]string{
		"X-Stainless-Lang":            "python",
		"X-Stainless-Package-Version": "2.8.0",
		"X-Stainless-OS":              "Windows",
		"X-Stainless-Arch":            "x64",
		"X-Stainless-Runtime":         "CPython",
		"X-Stainless-Runtime-Version": agentPythonVersion,
		"X-Stainless-Async":           "async:asyncio",
		"x-stainless-retry-count":     "0",
		"x-stainless-read-timeout":    sdkReadTimeoutValue,
	}
}

var reasoningContentReplayModels = map[string]map[string]bool{
	"https://xiaohuanxiong.com/api/web/llm/v2": {
		"sn-glm-5-3-flash":            true,
		"sn-glm-5-2":                  true,
		"sn-sensenova-6-8-flash-lite": true,
		"sn-deepseek-v4-pro":          true,
		"sn-kimi-k3":                  true,
	},
	"https://code-stage.xiaohuanxiong.com/api/web/llm/v2": {
		"sn-glm-5-3-flash":            true,
		"sn-glm-5-2":                  true,
		"sn-sensenova-6-8-flash-lite": true,
		"sn-deepseek-v4-pro":          true,
		"sn-kimi-k3":                  true,
	},
}

func isOpenRouterEndpoint(apiBase string) bool {
	u, err := url.Parse(strings.TrimSpace(apiBase))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimRight(u.Hostname(), "."))
	return host == "openrouter.ai" || strings.HasSuffix(host, ".openrouter.ai")
}

func sensenovaModelPrefixes() []string {
	prefixes := []string{"sensenova-", "sn-sensenova-"}
	raw := strings.TrimSpace(os.Getenv("BOX_AGENT_SENSENOVA_MODEL_PREFIXES"))
	if raw == "" {
		return prefixes
	}
	seen := map[string]bool{}
	for _, p := range prefixes {
		seen[p] = true
	}
	for _, token := range strings.Fields(strings.ReplaceAll(raw, ",", " ")) {
		token = strings.ToLower(strings.TrimSpace(token))
		if len(token) < 3 {
			continue
		}
		if !strings.ContainsRune("-_/.:", rune(token[len(token)-1])) {
			continue
		}
		if seen[token] {
			continue
		}
		seen[token] = true
		prefixes = append(prefixes, token)
	}
	return prefixes
}

func isSensenovaModel(model string) bool {
	name := strings.ToLower(strings.TrimSpace(model))
	if name == "" {
		return false
	}
	for _, prefix := range sensenovaModelPrefixes() {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// shouldReplayReasoningContent 对齐官方 agent 的 reasoning_content 回放规则。
func shouldReplayReasoningContent(apiBase, model string) bool {
	normalizedBase := strings.TrimRight(strings.TrimSpace(apiBase), "/")
	normalizedBase = strings.Replace(normalizedBase, "://www.xiaohuanxiong.com", "://xiaohuanxiong.com", 1)
	normalizedModel := strings.ToLower(strings.TrimSpace(model))
	normalizedModel = strings.TrimSuffix(normalizedModel, "-p")
	if models, ok := reasoningContentReplayModels[normalizedBase]; ok && models[normalizedModel] {
		return true
	}
	if isOpenRouterEndpoint(normalizedBase) {
		return false
	}
	return isSensenovaModel(model) || strings.Contains(normalizedModel, "deepseek")
}

const (
	runtimeClientName       = "raccoon-work"
	runtimeChannel          = "official"
	runtimeHeartbeatTimeout = 5 * time.Second
)

// runtimeID 按官方 runtimeHeartbeat.js 的 5 分钟窗口算法生成运行时 ID。
func runtimeID(uuid string, nowMs int64) string {
	window := nowMs / 300000
	mac := hmac.New(sha256.New, []byte(strings.ToLower(uuid)))
	_, _ = mac.Write([]byte(strconv.FormatInt(window, 10)))
	sum := mac.Sum(nil)
	b := make([]byte, 16)
	copy(b, sum[:16])
	b[6] = (b[6] & 0x0f) | 0x80
	b[8] = (b[8] & 0x3f) | 0x80
	hexStr := hex.EncodeToString(b)
	return hexStr[0:8] + "-" + hexStr[8:12] + "-" + hexStr[12:16] + "-" + hexStr[16:20] + "-" + hexStr[20:32]
}

// runtimeHeartbeat 发送桌面运行时心跳；要求 HTTP 204，5 秒超时，失败由调用方忽略。
func (c *apiClient) runtimeHeartbeat(ctx context.Context, token, org string, dev *DeviceProfile, runtimeUUID string) error {
	if strings.TrimSpace(token) == "" {
		return errors.New("runtime heartbeat requires token")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rctx, cancel := context.WithTimeout(ctx, runtimeHeartbeatTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, c.origin+desktopPrefix+"/runtime/hb", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if value := orgCodeHeaderValue(org); value != "" {
		req.Header.Set("X-Org-Code", value)
	}
	req.Header.Set("X-Client-Name", runtimeClientName)
	platform := clientPlatform
	version := ""
	if c != nil {
		if v := cleanHeaderValue(c.rendererPlatform); v != "" {
			platform = v
		}
		version = cleanHeaderValue(c.rendererVersion)
	}
	if version == "" {
		version = c.currentClientVersion()
	}
	req.Header.Set("X-Client-Version", version)
	req.Header.Set("X-Client-Platform", platform)
	if dev != nil {
		if v := cleanHeaderValue(dev.ClientDeviceID); v != "" {
			req.Header.Set("X-Client-Device-Id", v)
		}
	}
	// 官方 runtimeHeartbeat 用真实系统版本；取不到时回退设备画像版本。
	osVersion := cleanHeaderValue(systemOSVersion())
	if osVersion == "" && dev != nil {
		osVersion = cleanHeaderValue(dev.OsVersion)
	}
	if osVersion != "" {
		req.Header.Set("X-Client-OS-Version", osVersion)
	}
	req.Header.Set("X-Client-Channel", runtimeChannel)
	if id := strings.TrimSpace(runtimeUUID); id != "" {
		req.Header.Set("X-Raccoon-Runtime-Id", runtimeID(id, time.Now().UnixMilli()))
	}
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusNoContent {
		return &apiError{Status: resp.StatusCode, Code: fmt.Sprintf("http_%d", resp.StatusCode), Message: fmt.Sprintf("runtime heartbeat HTTP %d", resp.StatusCode), Endpoint: desktopPrefix + "/runtime/hb"}
	}
	return nil
}

func (c *apiClient) applyHeaders(req *http.Request, headers map[string]string) {
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
}

func (c *apiClient) requestJSON(ctx context.Context, method, path string, body any, token string, headers map[string]string, query map[string]string) (map[string]any, error) {
	return c.requestJSONWithTimeout(ctx, method, path, body, token, headers, query, c.timeout)
}

func (c *apiClient) requestJSONWithTimeout(ctx context.Context, method, path string, body any, token string, headers map[string]string, query map[string]string, timeout time.Duration) (map[string]any, error) {
	_, rctx, cancel := c.clientFor(ctx, timeout)
	defer cancel()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}
	u := c.origin + path
	if len(query) > 0 {
		q := url.Values{}
		for k, v := range query {
			q.Set(k, v)
		}
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(rctx, method, u, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range nodeHeaders() {
		req.Header.Set(k, v)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	c.applyHeaders(req, headers)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	// legacy logout: HTTP 2xx 直接成功，不解析响应体。
	if method == http.MethodPost && path == authPrefix+"/logout" && resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		return map[string]any{}, nil
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, &apiError{Status: resp.StatusCode, Code: fmt.Sprintf("http_%d", resp.StatusCode), Message: fmt.Sprintf("%s: HTTP %d non-JSON response: %s", path, resp.StatusCode, truncateString(string(raw), 200)), Endpoint: path}
	}
	code, message, details, typ, param := extractErrorFields(payload)
	hasError := hasErrorField(payload)
	ok := resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices && !hasError && (code == "0" || code == "OK" || code == "<nil>" || code == "")
	if !ok {
		if message == "" {
			message = resp.Status
		}
		return nil, &apiError{
			Status: resp.StatusCode, Code: code, Type: typ, Param: param,
			Message:  message,
			Details:  details,
			Endpoint: path,
		}
	}
	if data, ok := payload["data"].(map[string]any); ok {
		return data, nil
	}
	if payload["data"] != nil && payload["code"] != nil {
		return map[string]any{}, nil
	}
	return payload, nil
}

func strValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func encryptCredential(text string) (string, error) {
	if text == "" {
		return "", errors.New("待加密内容不能为空")
	}
	block, err := aes.NewCipher([]byte(credentialKey))
	if err != nil {
		return "", err
	}
	iv := make([]byte, aes.BlockSize)
	if _, err := rand.Read(iv); err != nil {
		return "", err
	}
	out := make([]byte, len(text))
	cipher.NewCFBEncrypter(block, iv).XORKeyStream(out, []byte(text))
	return base64.StdEncoding.EncodeToString(append(iv, out...)), nil
}

func normalizeNation(raw string) string {
	nation := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "+"))
	if nation == "" {
		return defaultNation
	}
	return nation
}

// deviceHeaders 构建设备绑定/心跳等确实需要设备身份的接口头。
// 官方登录/授权码交换/刷新不带这些头，因此不要用于登录与续期。
func (c *apiClient) deviceHeaders(clientDeviceID string) map[string]string {
	clientDeviceID = strings.TrimSpace(clientDeviceID)
	if clientDeviceID == "" {
		return nil
	}
	return map[string]string{
		"X-Client-Platform":  clientPlatform,
		"X-Client-Device-ID": clientDeviceID,
		"X-Client-Version":   c.currentClientVersion(),
		"X-Request-Id":       newUUID(),
	}
}

func (c *apiClient) loginPassword(ctx context.Context, nation, phone, password string) (tokenInfo, error) {
	pe, err := encryptCredential(phone)
	if err != nil {
		return tokenInfo{}, err
	}
	pwe, err := encryptCredential(password)
	if err != nil {
		return tokenInfo{}, err
	}
	data, err := c.requestJSON(ctx, http.MethodPost, authPrefix+"/login_with_password", map[string]any{
		"nation_code": normalizeNation(nation), "phone": pe, "password": pwe,
	}, "", nil, nil)
	if err != nil {
		return tokenInfo{}, err
	}
	return tokensFromData(data)
}

func tokensFromData(data map[string]any) (tokenInfo, error) {
	access := strValue(data["access_token"])
	if access == "" {
		return tokenInfo{}, &apiError{Status: http.StatusOK, Code: "invalid-response", Message: "响应里没有 access_token"}
	}
	refresh := strValue(data["refresh_token"])
	info := tokenInfo{AccessToken: access, RefreshToken: refresh, ExpiresAt: expiresAtMillis(access)}
	if tokenIsIAM(access) {
		info.RefreshToken = ""
	}
	return info, nil
}

func (c *apiClient) sendSMS(ctx context.Context, nation, phone, captcha string) (map[string]any, error) {
	pe, err := encryptCredential(phone)
	if err != nil {
		return nil, err
	}
	return c.requestJSON(ctx, http.MethodPost, authPrefix+"/send_sms", map[string]any{
		"nation_code": normalizeNation(nation), "phone": pe, "captcha_param": captcha,
	}, "", nil, nil)
}

func (c *apiClient) loginSMS(ctx context.Context, nation, phone, code, inviter, utm string, attribution map[string]any) (tokenInfo, error) {
	pe, err := encryptCredential(phone)
	if err != nil {
		return tokenInfo{}, err
	}
	body := map[string]any{
		"nation_code": normalizeNation(nation), "phone": pe, "sms_code": code,
		"utm_source": utm, "inviter_user_id": inviter,
	}
	if len(attribution) > 0 {
		body["registration_attribution"] = attribution
	}
	data, err := c.requestJSON(ctx, http.MethodPost, authPrefix+"/login_with_sms", body, "", nil, nil)
	if err != nil {
		return tokenInfo{}, err
	}
	return tokensFromData(data)
}

// isLegacyQRCode 判断是否为 1.3.6 客户端本地生成的 qrcode_code：13 位毫秒时间戳 + 32 位小写 hex。
func isLegacyQRCode(code string) bool {
	if len(code) != 45 {
		return false
	}
	for i := 0; i < 13; i++ {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	for i := 13; i < len(code); i++ {
		c := code[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func newLegacyQRCode() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%d%x", time.Now().UnixMilli(), b)
}

func (c *apiClient) legacyLoginQR() map[string]any {
	code := newLegacyQRCode()
	url := c.origin + "/login/mp?code=" + url.QueryEscape(code) + "&appname=" + url.QueryEscape("小浣熊官网")
	return map[string]any{
		"status": "pending", "code": code, "url": url,
		"expires_in": 300, "poll_interval": 2, "flow": "legacy",
	}
}

func (c *apiClient) createLoginQR(ctx context.Context) (map[string]any, error) {
	data, err := c.requestJSON(ctx, http.MethodPost, iamPrefix+"/auth/mp/qrcode", map[string]any{}, "", nil, nil)
	if err == nil {
		code := strings.TrimSpace(strValue(data["qrcode_code"]))
		scanPath := strValue(data["scan_path"])
		if code != "" && scanPath != "" && strings.HasPrefix(scanPath, "/") && !strings.HasPrefix(scanPath, "//") {
			query := url.Values{}
			query.Set("code", code)
			query.Set("appname", "商汤小浣熊")
			query.Set("source", "platform")
			data["url"] = c.origin + scanPath + "?" + query.Encode()
			return data, nil
		}
	}
	// IAM 扫码接口不可用时，回退到旧客户端的本地 qrcode_code + login_with_qrcode_code 流程。
	return c.legacyLoginQR(), nil
}

func (c *apiClient) pollLoginQR(ctx context.Context, code string) (map[string]any, error) {
	if isLegacyQRCode(code) {
		return c.requestJSON(ctx, http.MethodPost, authPrefix+"/login_with_qrcode_code", map[string]any{"qrcode_code": code}, "", nil, nil)
	}
	return c.requestJSON(ctx, http.MethodPost, iamPrefix+"/auth/mp/qrcode/login", map[string]any{"qrcode_code": code}, "", nil, nil)
}

func (c *apiClient) cancelLoginQR(ctx context.Context, code string) error {
	if isLegacyQRCode(code) {
		// 旧流程没有远端取消接口，本地丢弃即可。
		return nil
	}
	_, err := c.requestJSON(ctx, http.MethodPut, iamPrefix+"/auth/mp/qrcode", map[string]any{"qrcode_code": code, "status": "canceled"}, "", nil, nil)
	return err
}

func (c *apiClient) loginWithAuthorizationCode(ctx context.Context, code string) (tokenInfo, map[string]string, error) {
	data, err := c.requestJSON(ctx, http.MethodPost, authPrefix+"/login_with_authorization_code", map[string]any{"authorization_code": code}, "", nil, nil)
	if err != nil {
		return tokenInfo{}, nil, err
	}
	tokens, err := tokensFromData(data)
	if err != nil {
		return tokenInfo{}, nil, err
	}
	meta := map[string]string{
		"office_identity": strValue(data["office_identity"]),
		"office_org_name": strValue(data["office_org_name"]),
		"office_org_role": strValue(data["office_org_role"]),
	}
	return tokens, meta, nil
}

func (c *apiClient) userInfo(ctx context.Context, token string) (map[string]any, error) {
	return c.userInfoOnce(ctx, token, false)
}

func (c *apiClient) userInfoOnce(ctx context.Context, token string, confirmed bool) (map[string]any, error) {
	data, err := c.requestJSON(ctx, http.MethodGet, authPrefix+"/user_info", nil, token, nil, nil)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.Code == "200901" && tokenIsIAM(token) && !confirmed {
			if _, cerr := c.requestJSON(ctx, http.MethodPost, authPrefix+"/iam/confirm", map[string]any{}, token, nil, nil); cerr == nil {
				return c.userInfoOnce(ctx, token, true)
			}
		}
		return nil, err
	}
	return data, nil
}

func (c *apiClient) refreshAccount(ctx context.Context, access, refresh string) (tokenInfo, error) {
	if tokenIsIAM(access) {
		return tokenInfo{}, &apiError{Status: http.StatusUnauthorized, Code: "200009", Message: "IAM 票没有 refresh 通道，只能重新登录", Endpoint: "refresh"}
	}
	if refresh == "" {
		return tokenInfo{}, &apiError{Status: http.StatusBadRequest, Code: "no-refresh-token", Message: "账号没有 refresh_token", Endpoint: "refresh"}
	}
	// 对齐插件 callRefreshApi：只发 Content-Type / Accept，不带 Authorization、Origin 或设备头。
	_, rctx, cancel := c.clientFor(ctx, c.timeout)
	defer cancel()
	raw, err := json.Marshal(map[string]any{"refresh_token": refresh})
	if err != nil {
		return tokenInfo{}, err
	}
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, c.origin+authPrefix+"/refresh", bytes.NewReader(raw))
	if err != nil {
		return tokenInfo{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return tokenInfo{}, err
	}
	defer resp.Body.Close()
	bodyBytes, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if rerr != nil {
		return tokenInfo{}, rerr
	}
	var payload map[string]any
	if json.Unmarshal(bodyBytes, &payload) != nil || payload == nil {
		return tokenInfo{}, &apiError{Status: resp.StatusCode, Code: fmt.Sprintf("http_%d", resp.StatusCode), Message: fmt.Sprintf("refresh: HTTP %d non-JSON response: %s", resp.StatusCode, truncateString(string(bodyBytes), 200)), Endpoint: authPrefix + "/refresh"}
	}
	code, message, details, typ, param := extractErrorFields(payload)
	okStatus := resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices && !hasErrorField(payload) && (code == "0" || code == "OK" || code == "" || code == "<nil>")
	if !okStatus {
		if message == "" {
			message = resp.Status
		}
		return tokenInfo{}, &apiError{Status: resp.StatusCode, Code: code, Type: typ, Param: param, Message: message, Details: details, Endpoint: authPrefix + "/refresh"}
	}
	data, ok := payload["data"].(map[string]any)
	if !ok || data == nil {
		data = payload
	}
	return tokensFromData(data)
}

// Logout 登出账号：传统 token HTTP 2xx 即成功；IAM token 要求 code=="OK" 且 data.revoked==true。
func (c *apiClient) Logout(ctx context.Context, token string) error {
	if !tokenIsIAM(token) {
		_, err := c.requestJSON(ctx, http.MethodPost, authPrefix+"/logout", nil, token, nil, nil)
		return err
	}
	data, err := c.requestJSON(ctx, http.MethodPost, iamPrefix+"/auth/logout", nil, token, nil, nil)
	if err != nil {
		return err
	}
	if revoked, _ := data["revoked"].(bool); !revoked {
		return &apiError{Status: http.StatusOK, Code: "logout_not_revoked", Message: "IAM 登出未确认吊销", Endpoint: iamPrefix + "/auth/logout"}
	}
	return nil
}

func (c *apiClient) bindDevice(ctx context.Context, token string, dev *DeviceProfile) (string, error) {
	if dev == nil {
		return "", errors.New("device profile is nil")
	}
	osVersion := dev.OsVersion
	if osVersion == "" {
		osVersion = "10.0.22631"
	}
	body := map[string]any{
		"client_device_id_source": "unknown",
		"client_device_id":        dev.ClientDeviceID,
		"client_platform":         clientPlatform,
		"client_version":          c.currentClientVersion(),
		"device_name":             firstNonEmptyString(dev.DeviceName, "Desktop"),
		"os":                      clientOS,
		"os_version":              osVersion,
		"application":             "desktop",
		"push_permission":         "unknown",
	}
	data, err := c.requestJSON(ctx, http.MethodPost, authPrefix+"/devices_current_bind", body, token, c.deviceHeaders(dev.ClientDeviceID), nil)
	if err != nil {
		return "", err
	}
	deviceID := strings.TrimSpace(strValue(data["device_id"]))
	if deviceID == "" {
		return "", &apiError{Status: http.StatusOK, Code: "invalid_device_response", Message: "服务器未返回可信设备 ID"}
	}
	return deviceID, nil
}

func (c *apiClient) heartbeat(ctx context.Context, token string, dev *DeviceProfile) error {
	if dev == nil {
		return nil
	}
	_, err := c.requestJSON(ctx, http.MethodPost, authPrefix+"/devices_current_heartbeat", nil, token, c.deviceHeaders(dev.ClientDeviceID), nil)
	return err
}

// ---- 积分 ----

func (c *apiClient) balance(ctx context.Context, token, org string) (map[string]any, error) {
	return c.requestJSON(ctx, http.MethodGet, pointsPrefix+"/balance", nil, token, c.rendererHeaders(org), nil)
}

func (c *apiClient) bills(ctx context.Context, token, kind string, limit int, org string) ([]map[string]any, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 100 {
		limit = 100
	}
	if kind != "all" {
		kind = "income"
	}
	query := map[string]string{"paging.limit": strconv.Itoa(limit), "type": kind}
	headers := c.rendererHeaders(org)
	// 官方桌面端使用 v2/bills；旧部署不识别该路由时回退到 v1/bills。
	data, err := c.requestJSON(ctx, http.MethodGet, pointsRoot+"/v2/bills", nil, token, headers, query)
	if err != nil {
		var ae *apiError
		if !errors.As(err, &ae) || (ae.Status != http.StatusNotFound && ae.Status != http.StatusMethodNotAllowed && ae.Status != http.StatusGone && ae.Status != http.StatusNotImplemented) {
			return nil, err
		}
		data, err = c.requestJSON(ctx, http.MethodGet, pointsPrefix+"/bills", nil, token, headers, query)
		if err != nil {
			return nil, err
		}
	}
	items, _ := data["items"].([]any)
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, nil
}

func (c *apiClient) taskStates(ctx context.Context, token, org string) (map[string]string, error) {
	data, err := c.requestJSON(ctx, http.MethodGet, pointsPrefix+"/tasks", nil, token, c.rendererHeaders(org), nil)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	if items, ok := data["new_user_task_states"].([]any); ok {
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			key := strings.TrimSpace(strValue(item["key"]))
			if key != "" {
				out[key] = strings.TrimSpace(strValue(item["status"]))
			}
		}
	}
	return out, nil
}

// desktopLoginGrant 官方桌面登录报到：0 字节空 body（Content-Type 仍为 application/json），
// 用于触发当天登录，把 00:00 发放的 daily_grant 有效期延长到 7 天，并幂等发放登录奖励。
func (c *apiClient) desktopLoginGrant(ctx context.Context, token, org string) (map[string]any, error) {
	headers := c.rendererHeaders(org)
	headers["X-Client-Platform"] = clientPlatform
	if version := c.rendererVersionWithV(); version != "" {
		headers["X-Client-Version"] = version
	}
	return c.requestJSONWithTimeout(ctx, http.MethodPost, desktopPrefix+"/login/points/grant", nil, token, headers, nil, 60*time.Second)
}

func (c *apiClient) claimGrants(ctx context.Context, token string, mobile bool, org string) (map[string]any, error) {
	out := map[string]any{}
	if mobile {
		res, err := c.requestJSON(ctx, http.MethodPost, mobilePrefix+"/login/points/grant", map[string]any{}, token, map[string]string{
			"X-Client-Platform": mobilePlatform, "X-Client-Version": mobileVersion,
		}, nil)
		if err != nil {
			return nil, err
		}
		out["mobile"] = res
		return out, nil
	}
	headers := c.rendererHeaders(org)
	headers["X-Client-Platform"] = clientPlatform
	if version := c.rendererVersionWithV(); version != "" {
		headers["X-Client-Version"] = version
	}
	// 官方 login/points/grant 为 0 字节空体（Content-Type 仍为 application/json）。
	res, err := c.requestJSON(ctx, http.MethodPost, desktopPrefix+"/login/points/grant", nil, token, headers, nil)
	if err != nil {
		out["desktop"] = map[string]any{"error": err.Error()}
		return out, nil
	}
	out["desktop"] = res
	return out, nil
}

func (c *apiClient) claimDaily(ctx context.Context, token, captcha, org string) (map[string]any, error) {
	captcha = strings.TrimSpace(captcha)
	if captcha == "" {
		return nil, errors.New("签到需要人机验证，请在面板里完成滑块验证")
	}
	headers := c.rendererHeaders(org)
	prepared, err := c.requestJSON(ctx, http.MethodPost, pointsRoot+"/v2/daily-claim/prepare", map[string]any{}, token, headers, nil)
	if err != nil {
		return nil, err
	}
	claimToken := strings.TrimSpace(strValue(prepared["claim_token"]))
	if claimToken == "" {
		return nil, errors.New("上游没有返回 claim_token")
	}
	res, err := c.requestJSON(ctx, http.MethodPost, pointsRoot+"/v2/daily-claim", map[string]any{
		"claim_token": claimToken, "captcha_param": captcha,
	}, token, headers, nil)
	if err != nil {
		return nil, err
	}
	if status := strings.TrimSpace(strValue(res["status"])); status != "claimed" {
		return nil, fmt.Errorf("claim unconfirmed (status=%s)", firstNonEmptyString(status, "?"))
	}
	return res, nil
}

// ---- LLM v2 ----

type thinkingCap struct {
	Managed      bool              `json:"managed"`
	Supported    bool              `json:"supported"`
	CanDisable   bool              `json:"can_disable"`
	DefaultLevel string            `json:"default_level"`
	Levels       []string          `json:"levels"`
	Labels       map[string]string `json:"labels"`
}

// xhxModelDisplayNames 是小浣熊模型 ID 到展示名的映射。
// 上游 model_catalog 只给模型 ID（name/model_name 相同），没有展示名；
// 这里按官方模型命名习惯补齐，用于管理页模型列表第二行与 /v1/models 的 name。
var xhxModelDisplayNames = map[string]string{
	"sn-deepseek-v4-1-flash-1017": "DeepSeek-V4.1-Flash（1017）",
	"sn-deepseek-v4-1-flash-1214": "DeepSeek-V4.1-Flash（1214）",
	"sn-glm-5-3-flash":            "GLM-5.3-Flash",
	"sn-glm-5-4":                  "GLM-5.4",
	"sn-kimi-k3-1-pro":            "Kimi-K3.1-Pro",
	"sn-minimax-m4":               "MiniMax-M4",
	"sn-qwen4-max":                "Qwen4-Max",
	"sn-sensenova-6-8-flash-lite": "SenseNova-6.8-Flash-Lite",
	"sn-sensenova-6-9-flash":      "SenseNova-6.9-Flash",
}

// xhxModelDisplayName 优先用上游给的展示名，其次本地映射，最后回退模型 ID。
func xhxModelDisplayName(modelName, upstreamName string) string {
	if upstreamName != "" && upstreamName != modelName {
		return upstreamName
	}
	if name, ok := xhxModelDisplayNames[modelName]; ok {
		return name
	}
	return modelName
}

type catalogModel struct {
	Name                       string         `json:"name"`
	DisplayName                string         `json:"display_name,omitempty"`
	Visible                    bool           `json:"visible"`
	Description                string         `json:"description"`
	Category                   string         `json:"category"`
	Default                    bool           `json:"default"`
	ContextWindow              int            `json:"context_window"`
	MaxTokens                  int            `json:"max_tokens"`
	Multiplier                 float64        `json:"multiplier"`
	PointsMultiplier           float64        `json:"points_multiplier,omitempty"`
	BillingMultiplier          float64        `json:"billing_multiplier,omitempty"`
	BillingEffectiveMultiplier float64        `json:"billing_effective_multiplier,omitempty"`
	BillingStatus              string         `json:"billing_status,omitempty"`
	BillingDiscounts           []any          `json:"billing_discounts,omitempty"`
	UpgradePricing             map[string]any `json:"upgrade_pricing,omitempty"`
	FreePricing                map[string]any `json:"free_pricing,omitempty"`
	Thinking                   *thinkingCap   `json:"thinking,omitempty"`
	Tags                       []string       `json:"tags"`
	Vision                     bool           `json:"vision"`
}

// PriceMultiplier 返回当前生效的积分消耗倍率：限免为 0，折扣用生效倍率，
// 其余按 billing_multiplier → points_multiplier → billing_effective_multiplier 回退。
func (m catalogModel) PriceMultiplier() float64 {
	switch strings.ToLower(strings.TrimSpace(m.BillingStatus)) {
	case "limited_free":
		return 0
	case "discount":
		if m.BillingEffectiveMultiplier > 0 {
			return m.BillingEffectiveMultiplier
		}
	}
	if m.BillingMultiplier > 0 {
		return m.BillingMultiplier
	}
	if m.PointsMultiplier > 0 {
		return m.PointsMultiplier
	}
	if m.BillingEffectiveMultiplier > 0 {
		return m.BillingEffectiveMultiplier
	}
	return m.Multiplier
}

// UsageCost 返回管理台展示的模型倍率：限免/免费模型为 0，目录完全缺少计费信息时返回 nil。
func (m catalogModel) UsageCost() *float64 {
	if cost := m.PriceMultiplier(); cost > 0 {
		return &cost
	}
	if strings.Contains(strings.ToLower(strings.TrimSpace(m.BillingStatus)), "free") ||
		len(m.FreePricing) > 0 ||
		m.Multiplier > 0 || m.PointsMultiplier > 0 || m.BillingMultiplier > 0 || m.BillingEffectiveMultiplier > 0 {
		zero := 0.0
		return &zero
	}
	return nil
}

func parseThinkingCap(raw any) *thinkingCap {
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return nil
	}
	managed := true
	if v, ok := m["managed"].(bool); ok {
		managed = v
	}
	supported, _ := m["supported"].(bool)
	canDisable, _ := m["can_disable"].(bool)
	cap := &thinkingCap{Managed: managed, Supported: supported, CanDisable: canDisable, DefaultLevel: strValue(m["default_level"]), Levels: []string{}, Labels: map[string]string{}}
	if rawLevels, ok := m["display_levels"].([]any); ok {
		for _, entry := range rawLevels {
			item, _ := entry.(map[string]any)
			value := strValue(item["value"])
			if value == "" {
				continue
			}
			cap.Levels = append(cap.Levels, value)
			if label := strings.TrimSpace(strValue(item["label"])); label != "" {
				cap.Labels[value] = label
			}
		}
	}
	return cap
}

func normalizeCatalogTags(raw any) []string {
	list, _ := raw.([]any)
	seen := map[string]bool{}
	out := make([]string, 0, len(list))
	for _, entry := range list {
		text, ok := entry.(string)
		if !ok {
			continue
		}
		text = strings.ToLower(strings.TrimSpace(text))
		var b strings.Builder
		for _, ch := range text {
			if ch >= 0x20 && ch != 0x7f {
				b.WriteRune(ch)
			}
		}
		text = b.String()
		if len([]rune(text)) > 64 {
			text = string([]rune(text)[:64])
		}
		if text == "" {
			continue
		}
		if text == "image" || text == "image-understanding" {
			text = "vision"
		}
		if seen[text] {
			continue
		}
		seen[text] = true
		out = append(out, text)
		if len(out) >= 32 {
			break
		}
	}
	return out
}

type rawCatalogCategory struct {
	kind         string
	defaultModel string
	models       []any
}

func (c *apiClient) hasChatCatalogModels(data map[string]any) bool {
	categories, _ := data["categories"].([]any)
	for _, rawCat := range categories {
		category, _ := rawCat.(map[string]any)
		if category == nil || strValue(category["type"]) != "chat" {
			continue
		}
		if models, _ := category["models"].([]any); len(models) > 0 {
			return true
		}
	}
	return false
}

func (c *apiClient) modelCatalog(ctx context.Context, token, org string) ([]catalogModel, error) {
	// 1.3.7 客户端请求带 include_upgrade_model_previews；预览专用响应可能只有升级预览、没有可调用模型，
	// 这种情况回退到不带 query 的目录，避免网关模型列表被清空。
	data, err := c.requestJSON(ctx, http.MethodGet, llmPrefix+"/model_catalog", nil, token, orgHeaders(org), map[string]string{"include_upgrade_model_previews": "true"})
	if err != nil {
		return nil, err
	}
	if !c.hasChatCatalogModels(data) {
		if fallback, ferr := c.requestJSON(ctx, http.MethodGet, llmPrefix+"/model_catalog", nil, token, orgHeaders(org), nil); ferr == nil && c.hasChatCatalogModels(fallback) {
			data = fallback
		}
	}
	out := []catalogModel{}
	categories, _ := data["categories"].([]any)
	parsed := make([]rawCatalogCategory, 0, len(categories))
	for _, rawCat := range categories {
		category, _ := rawCat.(map[string]any)
		if category == nil {
			continue
		}
		models, _ := category["models"].([]any)
		parsed = append(parsed, rawCatalogCategory{
			kind:         strValue(category["type"]),
			defaultModel: strValue(category["default_model"]),
			models:       models,
		})
	}
	chosen := parsed
	for _, cat := range parsed {
		if cat.kind == "chat" {
			chosen = []rawCatalogCategory{cat}
			break
		}
	}
	for _, cat := range chosen {
		type entry struct {
			rawName string
			model   catalogModel
		}
		entries := make([]entry, 0, len(cat.models))
		for _, rawModel := range cat.models {
			item, _ := rawModel.(map[string]any)
			if item == nil {
				continue
			}
			params, _ := item["params"].(map[string]any)
			// 上游目录以 name 作为模型 ID（付费号带 -p），model_name 仅在 name 缺失时兜底。
			name := strings.TrimSpace(strValue(item["name"]))
			if name == "" {
				name = strings.TrimSpace(strValue(item["model_name"]))
			}
			rawName := name
			if name == "" {
				continue
			}
			desc := firstNonEmptyString(strValue(item["display_description"]), strValue(item["description"]))
			tags := normalizeCatalogTags(item["tags"])
			pointsMult := floatFromAny(item["points_multiplier"])
			billingMult := floatFromAny(item["billing_multiplier"])
			effectiveMult := floatFromAny(item["billing_effective_multiplier"])
			mult := effectiveMult
			if mult == 0 {
				mult = billingMult
			}
			if mult == 0 {
				mult = pointsMult
			}
			contextWindow := int(intFromAny(params["context_window"]))
			if contextWindow == 0 {
				contextWindow = int(intFromAny(item["context_window"]))
			}
			if contextWindow == 0 {
				contextWindow = 256000
			}
			maxTokens := int(intFromAny(params["max_tokens"]))
			if maxTokens == 0 {
				maxTokens = int(intFromAny(item["max_tokens"]))
			}
			if maxTokens == 0 {
				maxTokens = 80000
			}
			visible := true
			if v, ok := item["visible"].(bool); ok {
				visible = v
			}
			displayName := strings.TrimSpace(strValue(item["display_name"]))
			if displayName == "" && desc != "" && len([]rune(desc)) <= 64 {
				displayName = desc
			}
			if displayName == "" {
				displayName = xhxModelDisplayName(strings.TrimSuffix(name, "-p"), "")
			}
			model := catalogModel{
				Name: name, DisplayName: displayName, Visible: visible, Description: desc, Category: cat.kind,
				ContextWindow: contextWindow, MaxTokens: maxTokens, Multiplier: mult,
				PointsMultiplier: pointsMult, BillingMultiplier: billingMult, BillingEffectiveMultiplier: effectiveMult,
				BillingStatus: strValue(item["billing_status"]),
				Thinking:      parseThinkingCap(params["raccoon_thinking"]),
				Tags:          tags, Vision: slices.Contains(tags, "vision"),
			}
			if list, ok := item["billing_discounts"].([]any); ok {
				model.BillingDiscounts = list
			}
			if pricing, ok := item["upgrade_pricing"].(map[string]any); ok {
				model.UpgradePricing = pricing
			}
			if pricing, ok := item["free_pricing"].(map[string]any); ok {
				model.FreePricing = pricing
			}
			entries = append(entries, entry{rawName: rawName, model: model})
		}
		defaultFinal := cat.defaultModel
		matched := false
		for _, e := range entries {
			if e.rawName == cat.defaultModel || e.model.Name == cat.defaultModel {
				defaultFinal = e.model.Name
				matched = true
				break
			}
		}
		if !matched && len(entries) > 0 {
			defaultFinal = entries[0].model.Name
		}
		for _, e := range entries {
			e.model.Default = defaultFinal != "" && e.model.Name == defaultFinal
			out = append(out, e.model)
		}
	}
	return out, nil
}

func boolFromAny(v any) bool {
	b, _ := v.(bool)
	return b
}

func intFromAny(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int:
		return int64(n)
	case int64:
		return n
	case string:
		var out int64
		fmt.Sscanf(n, "%d", &out)
		return out
	}
	return 0
}

func floatFromAny(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case string:
		var out float64
		fmt.Sscanf(n, "%f", &out)
		return out
	}
	return 0
}

func (c *apiClient) buildChatHeaders(token, sessionID, turnID, title, org, osVersion string) map[string]string {
	h := map[string]string{
		"Authorization": "Bearer " + token,
		"Content-Type":  "application/json",
		"Accept":        "application/json",
		"User-Agent":    "AsyncOpenAI/Python 2.8.0",
	}
	for k, v := range sdkHeaders() {
		h[k] = v
	}
	for k, v := range chatHeaders(c.origin, sessionID, turnID, title, org, osVersion) {
		h[k] = v
	}
	return h
}

// maxTokensBindingKey 是官方 (api_base, model) 记忆键。
func (c *apiClient) maxTokensBindingKey(model string) string {
	return c.origin + llmPrefix + "\x00" + strings.TrimSpace(model)
}

// maxTokensBindingKeyV1 是 v1 非流式接口的 (api_base, model) 记忆键，与 v2 分开。
func (c *apiClient) maxTokensBindingKeyV1(model string) string {
	return c.origin + llmV1Prefix + "\x00" + strings.TrimSpace(model)
}

func (c *apiClient) withMaxTokensFallbackFor(key string, body map[string]any) map[string]any {
	if _, forced := c.maxTokens.Load(key); forced {
		if v, ok := body["max_tokens"]; ok {
			delete(body, "max_tokens")
			body["max_completion_tokens"] = v
		}
	}
	return body
}

func (c *apiClient) withMaxTokensFallback(model string, body map[string]any) map[string]any {
	return c.withMaxTokensFallbackFor(c.maxTokensBindingKey(model), body)
}

// isMaxTokensUnsupportedError 严格对齐官方 _call_with_token_limit_fallback：
// 仅 HTTP 400 且 error.code=="unsupported_parameter"、error.param=="max_tokens"、
// message 含 "max_completion_tokens" 时触发一次回退。
func isMaxTokensUnsupportedError(raw []byte) bool {
	var payload map[string]any
	if json.Unmarshal(raw, &payload) != nil || payload == nil {
		return false
	}
	node := payload
	if errObj, ok := payload["error"].(map[string]any); ok && errObj != nil {
		node = errObj
	}
	code := strings.TrimSpace(anyScalarString(node["code"]))
	param := strings.TrimSpace(strValue(node["param"]))
	message := strValue(node["message"])
	return code == "unsupported_parameter" && param == "max_tokens" && strings.Contains(message, "max_completion_tokens")
}

// anyScalarString 把 JSON 标量转为字符串；数字按十进制输出，避免 1000007 变成科学计数法。
func anyScalarString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	default:
		return fmt.Sprint(v)
	}
}

func hasErrorField(payload map[string]any) bool {
	v, ok := payload["error"]
	if !ok || v == nil {
		return false
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s) != ""
	}
	if m, ok := v.(map[string]any); ok {
		return len(m) > 0
	}
	return true
}

// extractErrorFields 同时解析顶层 code/message/details 与 error.code/error.message/error.param/error.type。
func extractErrorFields(payload map[string]any) (code, message, details, typ, param string) {
	if payload == nil {
		return
	}
	code = anyScalarString(payload["code"])
	message = firstNonEmptyString(strValue(payload["message"]), strValue(payload["msg"]))
	details = strValue(payload["details"])
	typ = strValue(payload["type"])
	param = strValue(payload["param"])
	if errObj, ok := payload["error"].(map[string]any); ok && errObj != nil {
		if v := anyScalarString(errObj["code"]); v != "" {
			code = v
		}
		if v := firstNonEmptyString(strValue(errObj["message"]), strValue(errObj["msg"])); v != "" {
			message = v
		}
		if v := strValue(errObj["details"]); v != "" {
			details = v
		}
		if v := strValue(errObj["type"]); v != "" {
			typ = v
		}
		if v := strValue(errObj["param"]); v != "" {
			param = v
		}
	} else if s, ok := payload["error"].(string); ok && s != "" && message == "" {
		message = s
	}
	if message == "" {
		message = details
	}
	return
}

func decodeOpenAIError(status int, raw []byte, endpoint string) error {
	var payload map[string]any
	_ = json.Unmarshal(raw, &payload)
	code, msg, details, typ, param := extractErrorFields(payload)
	if msg == "" {
		msg = truncateString(strings.TrimSpace(string(raw)), 300)
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	return &apiError{Status: status, Code: code, Type: typ, Param: param, Message: msg, Details: details, Endpoint: endpoint}
}

// decodeSSEFrameError 解析 SSE data: 帧里的错误（error.code / 顶层 code 两种形态）。
func decodeSSEFrameError(frame map[string]any) *apiError {
	if frame == nil {
		return nil
	}
	if !hasErrorField(frame) {
		code := anyScalarString(frame["code"])
		if code == "" || code == "0" || code == "OK" {
			return nil
		}
	}
	code, message, details, typ, param := extractErrorFields(frame)
	if code == "0" || code == "OK" {
		code = ""
	}
	status := 0
	if errObj, ok := frame["error"].(map[string]any); ok && errObj != nil {
		if v := intFromAny(errObj["status"]); v >= 400 && v < 600 {
			status = int(v)
		}
	}
	if status == 0 {
		if v := intFromAny(frame["status"]); v >= 400 && v < 600 {
			status = int(v)
		}
	}
	if status == 0 {
		status = businessCodeHTTPStatus(code)
	}
	if code == "" {
		code = "xhx_stream_error"
	}
	msg := firstNonEmptyString(message, "upstream stream error")
	return &apiError{Status: status, Code: code, Type: typ, Param: param, Message: msg, Details: details, Endpoint: "/chat/completions"}
}

func decodeJSONMap(raw []byte) (map[string]any, error) {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	if payload == nil {
		return nil, errors.New("response is not an object")
	}
	hasError := hasErrorField(payload)
	if code, ok := payload["code"]; (ok && code != nil) || hasError {
		s := anyScalarString(code)
		if hasError || (s != "0" && s != "OK" && s != "") {
			return nil, decodeOpenAIError(200, raw, "/chat/completions")
		}
	}
	return payload, nil
}

func (c *apiClient) chat(ctx context.Context, token string, body map[string]any, sessionID, turnID, title, org, osVersion string) (map[string]any, error) {
	body = c.withMaxTokensFallback(strValue(body["model"]), body)
	delete(body, "stream")
	headers := c.buildChatHeaders(token, sessionID, turnID, title, org, osVersion)
	post := func() (*http.Response, []byte, error) {
		_, rctx, cancel := c.clientFor(ctx, c.timeout)
		defer cancel()
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
		req, err := http.NewRequestWithContext(rctx, http.MethodPost, c.origin+llmPrefix+"/chat/completions", bytes.NewReader(raw))
		if err != nil {
			return nil, nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, nil, err
		}
		defer resp.Body.Close()
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		return resp, data, rerr
	}
	resp, raw, err := post()
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusBadRequest && body["max_tokens"] != nil && isMaxTokensUnsupportedError(raw) {
		if model := strValue(body["model"]); model != "" {
			c.maxTokens.Store(c.maxTokensBindingKey(model), true)
		}
		body = c.withMaxTokensFallback(strValue(body["model"]), body)
		resp, raw, err = post()
		if err != nil {
			return nil, err
		}
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, decodeOpenAIError(resp.StatusCode, raw, "/chat/completions")
	}
	payload, err := decodeJSONMap(raw)
	if err != nil {
		return nil, err
	}
	return payload, nil
}

// buildV1ChatBody 把 v2 对话体裁成 v1 非流式请求体：去掉 stream/stream_options/raccoon_thinking_level
// 等 v2 专有参数，并去掉历史消息里的 v2 专有 reasoning_details。
func buildV1ChatBody(body map[string]any) map[string]any {
	out := cloneMap(body)
	delete(out, "stream")
	delete(out, "stream_options")
	delete(out, "raccoon_thinking_level")
	if msgs, ok := out["messages"].([]map[string]any); ok {
		copied := make([]map[string]any, len(msgs))
		for i, m := range msgs {
			nm := cloneMap(m)
			delete(nm, "reasoning_details")
			copied[i] = nm
		}
		out["messages"] = copied
	}
	return out
}

// chatV1 调用 v1 非流式对话接口（200114 降级旁路）：固定非流式，不发送 v2 专有参数。
// 头复用官方客户端 chat 头（Authorization/客户端指纹），Accept 为 application/json。
func (c *apiClient) chatV1(ctx context.Context, token string, body map[string]any, sessionID, turnID, title, org, osVersion string) (map[string]any, error) {
	body = buildV1ChatBody(body)
	body = c.withMaxTokensFallbackFor(c.maxTokensBindingKeyV1(strValue(body["model"])), body)
	headers := c.buildChatHeaders(token, sessionID, turnID, title, org, osVersion)
	post := func() (*http.Response, []byte, error) {
		_, rctx, cancel := c.clientFor(ctx, c.timeout)
		defer cancel()
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
		req, err := http.NewRequestWithContext(rctx, http.MethodPost, c.origin+llmV1Prefix+"/chat/completions", bytes.NewReader(raw))
		if err != nil {
			return nil, nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, nil, err
		}
		defer resp.Body.Close()
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		return resp, data, rerr
	}
	resp, raw, err := post()
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusBadRequest && body["max_tokens"] != nil && isMaxTokensUnsupportedError(raw) {
		if model := strValue(body["model"]); model != "" {
			c.maxTokens.Store(c.maxTokensBindingKeyV1(model), true)
		}
		body = c.withMaxTokensFallbackFor(c.maxTokensBindingKeyV1(strValue(body["model"])), body)
		resp, raw, err = post()
		if err != nil {
			return nil, err
		}
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, decodeOpenAIError(resp.StatusCode, raw, llmV1Prefix+"/chat/completions")
	}
	return decodeJSONMap(raw)
}

// errStreamInterrupted 表示上游 SSE 在未发送 [DONE] 前 EOF/断流。
var errStreamInterrupted = errors.New("upstream SSE stream interrupted")

type chatSSEStream struct {
	body io.ReadCloser
	scan *bufio.Scanner
	done bool
}

func (s *chatSSEStream) Next() (map[string]any, error) {
	if s.done {
		return nil, io.EOF
	}
	for s.scan.Scan() {
		line := strings.TrimSpace(s.scan.Text())
		if line == "" || strings.HasPrefix(line, ":") || !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			s.done = true
			return nil, io.EOF
		}
		var frame map[string]any
		if err := json.Unmarshal([]byte(data), &frame); err != nil {
			continue
		}
		return frame, nil
	}
	if err := s.scan.Err(); err != nil {
		s.done = true
		return nil, err
	}
	s.done = true
	return nil, errStreamInterrupted
}

func (s *chatSSEStream) Close() error {
	if s.body != nil {
		return s.body.Close()
	}
	return nil
}

func (c *apiClient) chatStream(ctx context.Context, token string, body map[string]any, sessionID, turnID, title, org, osVersion string) (*chatSSEStream, error) {
	body = c.withMaxTokensFallback(strValue(body["model"]), body)
	body["stream"] = true
	if opts, ok := body["stream_options"].(map[string]any); !ok {
		body["stream_options"] = map[string]any{"include_usage": true}
	} else {
		if _, exists := opts["include_usage"]; !exists {
			opts["include_usage"] = true
		}
	}
	headers := c.buildChatHeaders(token, sessionID, turnID, title, org, osVersion)
	open := func() (*http.Response, error) {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.origin+llmPrefix+"/chat/completions", bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		return c.http.Do(req)
	}
	resp, err := open()
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusBadRequest {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if body["max_tokens"] != nil && isMaxTokensUnsupportedError(raw) {
			if model := strValue(body["model"]); model != "" {
				c.maxTokens.Store(c.maxTokensBindingKey(model), true)
			}
			body = c.withMaxTokensFallback(strValue(body["model"]), body)
			resp, err = open()
			if err != nil {
				return nil, err
			}
		} else {
			return nil, decodeOpenAIError(resp.StatusCode, raw, "/chat/completions")
		}
	}
	if resp.StatusCode >= http.StatusBadRequest {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		return nil, decodeOpenAIError(resp.StatusCode, raw, "/chat/completions")
	}
	scan := bufio.NewScanner(resp.Body)
	scan.Buffer(make([]byte, 64*1024), 8*1024*1024)
	return &chatSSEStream{body: resp.Body, scan: scan}, nil
}

// ---- 错误分类 ----

type cooldownRule struct {
	Kind     string
	Seconds  int64
	Penalize bool
	Fatal    bool
}

func secondsUntilDailyReset() int64 {
	loc := time.FixedZone("CST", 8*3600)
	now := time.Now().In(loc)
	reset := time.Date(now.Year(), now.Month(), now.Day(), 0, 5, 0, 0, loc)
	if !reset.After(now) {
		reset = reset.AddDate(0, 0, 1)
	}
	sec := int64(reset.Sub(now).Seconds())
	if sec < 600 {
		sec = 600
	}
	return sec
}

func secondsUntilMonthReset() int64 {
	loc := time.FixedZone("CST", 8*3600)
	now := time.Now().In(loc)
	year, month := now.Year(), now.Month()+1
	if month > 12 {
		year, month = year+1, 1
	}
	reset := time.Date(year, month, 1, 0, 5, 0, 0, loc)
	sec := int64(reset.Sub(now).Seconds())
	if sec < 3600 {
		sec = 3600
	}
	return sec
}

var codeRules = map[string]struct {
	kind     string
	seconds  int64
	penalize bool
}{
	"200114":                  {"模型服务无权限", 0, false},
	"200109":                  {"受限", 3 * 3600, true},
	"200108":                  {"受限", 3 * 3600, true},
	"200113":                  {"请求速率超限", 60, true},
	"user_model_rate_limited": {"请求速率超限", 30, false},
	"200822":                  {"刷新令牌冲突", 0, false},
	"2013":                    {"请求参数错误", 0, false},
	"81011":                   {"内容审核", 0, false},
	"100041":                  {"内容审核", 0, false},
	"1026":                    {"内容审核", 0, false},
	"new_sensitive":           {"内容审核", 0, false},
	"20403":                   {"设备不匹配", 60, true},
	"200811":                  {"设备待重绑", 0, false},
	"200009":                  {"账号已被禁用", config.SecondsPerDay, true},
	"200904":                  {"注销条件不满足", 0, false},
	"200905":                  {"注销条件变化", 0, false},
	"200044":                  {"企业版过期", 6 * 3600, true},
	"200045":                  {"Pro 过期", 6 * 3600, true},
	"200023":                  {"企业代码过期", 6 * 3600, true},
	"200003":                  {"认证失败", 300, true},
	"200012":                  {"认证信息过期", 300, true},
	"200901":                  {"登录确认未完成", 0, false},
	"200101":                  {"账号锁定", 60, true},
	"200103":                  {"请求速率超限", 60, true},
	"200104":                  {"验证码请求超限", 0, false},
	"200105":                  {"密码校验超限", 0, false},
	"200506":                  {"当日问题数超限", -1, true},
	"200507":                  {"当日联网用量超限", -1, true},
	"200508":                  {"当月联网用量超限", -2, true},
	"200511":                  {"对话次数超限", -1, true},
	"1000007":                 {"积分不足", -1, true},
	"100000":                  {"请求参数错误", 0, false},
	"100002":                  {"请求参数错误", 0, false},
	"100003":                  {"请求参数错误", 0, false},
	"1000201":                 {"验证码无效", 0, false},
	"1000202":                 {"每日领取不可用", 0, false},
	"1000203":                 {"每日领取过期", 0, false},
	"1000204":                 {"今日已领取", 0, false},
	"1000205":                 {"每日领取处理中", 0, false},
	"1000206":                 {"每日领取失败", 0, false},
	"1000207":                 {"每日领取过期", 0, false},
	"200002":                  {"参数不合法", 0, false},
	"200004":                  {"用户名或密码错误", 0, false},
	"200005":                  {"用户不存在", 0, false},
	"200006":                  {"用户已存在", 0, false},
	"200010":                  {"邮箱被占用", 0, false},
	"200011":                  {"旧密码错误", 0, false},
	"200099":                  {"资源不存在", 0, false},
	"100001":                  {"缺少参数", 0, false},
	"1000002":                 {"输出长度超限", 0, false},
	"1000003":                 {"循环次数超限", 0, false},
}

func classifyError(err error) cooldownRule {
	status := 0
	code := ""
	message := strings.ToLower(err.Error())
	var ae *apiError
	if errors.As(err, &ae) {
		status = ae.Status
		code = strings.TrimSpace(ae.Code)
		message = strings.ToLower(ae.Message)
	}
	// ReportFailure 收到的是网关归一化后的 model.APIError，这里同样取出状态码/业务码，
	// 否则所有失败都会落成「未知错误」，丢失真实归因。
	var mae *model.APIError
	if errors.As(err, &mae) && mae != nil {
		status = mae.Status
		if c := strings.TrimSpace(mae.Code); c != "" {
			code = c
		}
		if m := strings.ToLower(strings.TrimSpace(mae.Message)); m != "" {
			message = m
		}
	}
	if rule, ok := codeRules[code]; ok {
		seconds := rule.seconds
		if seconds == -1 {
			seconds = secondsUntilDailyReset()
		}
		if seconds == -2 {
			seconds = secondsUntilMonthReset()
		}
		return cooldownRule{Kind: rule.kind, Seconds: seconds, Penalize: rule.penalize, Fatal: rule.kind == "认证失败"}
	}
	textRules := []struct {
		dict     []string
		kind     string
		seconds  int64
		penalize bool
	}{
		{[]string{"当前请求无权访问模型服务"}, "模型服务无权限", 0, false},
		{[]string{"200109", "异常调用", "非官方客户端", "系统检测到当前账号存在异常调用"}, "受限", 3 * 3600, true},
		{[]string{"短时间内使用量较高"}, "请求速率超限", 60, true},
		{[]string{"user_model_rate_limited", "模型请求频率超限"}, "请求速率超限", 30, false},
		{[]string{"refresh_conflict", "refresh token conflict"}, "刷新令牌冲突", 0, false},
		{[]string{"common_sensitive_words", "sensitive_words_error", "new_sensitive", "content blocked", "moderation"}, "内容审核", 0, false},
		{[]string{"token device not match", "native token device"}, "设备不匹配", 60, true},
		{[]string{"账号已被锁定", "account has been locked"}, "账号锁定", 60, true},
		{[]string{"账号已被禁用", "account has been disabled"}, "账号已被禁用", config.SecondsPerDay, true},
		{[]string{"认证信息已过期", "authentication information has expired"}, "认证信息过期", 300, true},
		{[]string{"认证失败", "authentication failed"}, "认证失败", 300, true},
		{[]string{"请求速率超限", "请求过于频繁", "rate limit", "too many requests"}, "请求速率超限", 60, true},
		{[]string{"积分不足", "insufficient_points", "insufficient quota", "余额不足", "欠费"}, "积分不足", -1, true},
		{[]string{"次数已用尽", "次数超限", "用量超限", "quota exceeded", "已达上限"}, "额度超限", -1, true},
		{[]string{"模型繁忙", "排队", "busy", "overloaded", "服务暂不可用", "service unavailable"}, "上游繁忙", 30, false},
		{[]string{"内容不符合", "content filter", "内容审核", "content_filter", "risk_control"}, "内容审核", 0, false},
		{[]string{"超时", "timeout", "timed out"}, "上游超时", 30, false},
	}
	for _, rule := range textRules {
		for _, needle := range rule.dict {
			if strings.Contains(message, strings.ToLower(needle)) {
				seconds := rule.seconds
				if seconds == -1 {
					seconds = secondsUntilDailyReset()
				}
				return cooldownRule{Kind: rule.kind, Seconds: seconds, Penalize: rule.penalize}
			}
		}
	}
	if status >= http.StatusInternalServerError {
		return cooldownRule{Kind: "上游异常", Seconds: 30, Penalize: false}
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return cooldownRule{Kind: "认证失败", Seconds: 300, Penalize: true, Fatal: true}
	}
	if status == http.StatusTooManyRequests {
		return cooldownRule{Kind: "请求速率超限", Seconds: 60, Penalize: true}
	}
	if status >= http.StatusBadRequest && status < http.StatusInternalServerError {
		return cooldownRule{Kind: "请求错误", Seconds: 0, Penalize: false}
	}
	// 未收录的码不再默认惩罚账号：保留归因，交回调用方按 502 返回并记事件。
	return cooldownRule{Kind: "未知错误", Seconds: 0, Penalize: false}
}

// businessCodeHTTPStatus 把已知业务码映射为对外 HTTP 状态（用于 HTTP 200 信封与 SSE 错误帧）。
func businessCodeHTTPStatus(code string) int {
	switch strings.TrimSpace(code) {
	case "200114", "200811":
		return http.StatusForbidden
	case "20403":
		return http.StatusUnauthorized
	case "200109", "200108", "200113", "user_model_rate_limited", "10105", "15001", "200103":
		return http.StatusTooManyRequests
	case "81011", "100041", "1026", "new_sensitive":
		return http.StatusForbidden
	case "200822", "2013", "100000", "100002", "100003", "1000201", "1000202", "1000203", "1000204", "1000205", "1000206", "1000207":
		return http.StatusBadRequest
	}
	return 0
}

func cooldownHTTPStatus(rule cooldownRule, err error) int {
	switch rule.Kind {
	case "受限", "请求速率超限", "额度超限", "积分不足", "账号锁定", "当日问题数超限", "当日联网用量超限", "当月联网用量超限", "对话次数超限":
		return 429
	case "账号已被禁用", "企业版过期", "Pro 过期", "企业代码过期", "注销条件不满足", "注销条件变化":
		return 403
	case "模型服务无权限", "内容审核":
		return 403
	case "刷新令牌冲突", "请求参数错误", "验证码无效", "每日领取不可用", "每日领取过期", "今日已领取", "每日领取处理中", "每日领取失败":
		return 400
	}
	if ae, ok := err.(*apiError); ok && ae.Status >= http.StatusBadRequest && ae.Status < 600 {
		return ae.Status
	}
	if mae, ok := err.(*model.APIError); ok && mae != nil && mae.Status >= http.StatusBadRequest && mae.Status < 600 {
		return mae.Status
	}
	return 502
}
