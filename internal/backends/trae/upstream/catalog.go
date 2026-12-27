// Package upstream 封装 Trae 上游 HTTP 协议：请求头、目录拉取、IDE 文本对话与 SSE 解析。
package upstream

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/egress"
)

// IDEHeaders 按官方客户端拼接 IDE 文本通道请求头。
// 云端请求头与 X-App-Id / 版本头对齐 3.4.44 / Electron UA / SDK 头；模型目录与 V3 端点由专用构造器覆盖。
func addTraeSDKBaseHeaders(h map[string]string) {
	h["package-type"] = "stable_cn"
	h["x-lgw-req-sdk-type"] = "3"
	h["x-lscbd-aid"] = "787976"
	h["x-lscbd-platform"] = "windows"
}

func IDEHeaders(ep Endpoints, token, userID string, device account.DeviceProfile, function, requestID, channel string) map[string]string {
	if function == "" {
		function = "chat_v3"
	}
	trace := randomHex(16)
	if requestID == "" {
		requestID = randomUUID()
	}
	cpu := device.CPUManufacturer
	if cpu == "" {
		cpu = device.CPU
	}
	if cpu == "" {
		cpu = "AMD"
	}
	brand := device.DeviceModel
	if brand == "" {
		brand = device.Brand
	}
	devType := device.OSName
	if devType == "" {
		devType = device.DeviceType
	}
	if devType == "" {
		devType = "windows"
	}
	osVersion := device.OSVersion
	if osVersion == "" {
		osVersion = "Windows 11 Pro"
	}
	appVersion := firstNonEmpty(ep.IDEVersion, DefaultIDEVersion)
	h := map[string]string{
		// Agent domain uses Authorization + x-ide-token; x-cloudide-token belongs to account domain.
		"Authorization":        "Cloud-IDE-JWT " + token,
		"X-Ide-Token":          token,
		"Content-Type":         "application/json",
		"Accept":               "application/json",
		"X-App-Id":             ep.appID(),
		"app-version":          appVersion,
		"X-App-Version":        appVersion,
		"X-Ide-Version":        appVersion,
		"X-Ide-Version-Type":   "stable",
		"X-Plugin-Channel":     "desktop",
		"X-Ide-Function":       function,
		"X-Request-Id":         requestID,
		"X-Custom-Trace-Id":    trace,
		"X-Flow-Traceparent":   fmt.Sprintf("04-%s-%s-01", trace, randomHex(8)),
		"traceparent":          fmt.Sprintf("00-%s-%s-01", trace, randomHex(8)),
		"request-traffic-type": "prod",
		"X-Device-Cpu":         cpu,
		"X-Device-Id":          device.DeviceID,
		"X-Machine-Id":         device.MachineID,
		"X-Device-Brand":       brand,
		"X-Device-Type":        devType,
		"X-Os-Version":         osVersion,
		"User-Agent":           config.TraeDesktopUserAgent(),
	}
	addTraeSDKBaseHeaders(h)
	if config.TraeLegacyTokenHeadersEnabled() {
		h["X-Cloudide-Token"] = token
	}
	if services := config.TraeAuthorizedServices(); services != "" {
		h["X-Trae-Authorized-Services"] = services
	}
	if capability := config.TraeExecReviewCapability(); capability != "" {
		h["X-Trae-Exec-Review-Capability"] = capability
	}
	if versionCode := ep.EndpointVersionCode(function, function, channel); versionCode != "" {
		h["X-App-Version-Code"] = versionCode
		h["X-Ide-Version-Code"] = versionCode
	}
	return h
}

// detailParamHeaders builds get_detail_param headers (completion version code, icube-ai plugin channel).
func detailParamHeaders(ep Endpoints, token, userID string, device account.DeviceProfile, function string) map[string]string {
	h := IDEHeaders(ep, token, userID, device, function, "", "")
	h["Accept"] = "*/*"
	h["X-Plugin-Channel"] = "icube-ai"
	delete(h, "X-Ide-Function")
	delete(h, "request-traffic-type")
	delete(h, "X-App-Version-Code")
	if versionCode := ep.EndpointVersionCode("get_detail_param", function, ""); versionCode != "" {
		h["X-Ide-Version-Code"] = versionCode
	} else {
		delete(h, "X-Ide-Version-Code")
	}
	h["x-ss-dp"] = "787976"
	return h
}

// batchDetailHeaders builds batch_get_detail_param headers observed on the native model channel.
func batchDetailHeaders(ep Endpoints, token, userID string, device account.DeviceProfile) map[string]string {
	h := IDEHeaders(ep, token, userID, device, "batch_get_detail_param", "", "")
	h["User-Agent"] = config.TraeCloudUserAgent()
	h["Accept"] = "*/*"
	delete(h, "X-Ide-Function")
	delete(h, "X-Plugin-Channel")
	delete(h, "request-traffic-type")
	h["X-Request-Id"] = "req_" + randomUUID()
	h["x-requested-at-ms"] = strconv.FormatInt(time.Now().UnixMilli(), 10)
	h["x-ss-dp"] = "787976"
	h["x-user-region"] = "CN"
	h["x-harness"] = "1"
	h["x-agent-host-type"] = "0"
	h["x-bridge-transport"] = "aha"
	return h
}

// WebHeaders 拼接 web 通道请求头。
func WebHeaders(cfg *config.Config, ep Endpoints, token, userID, channel string) map[string]string {
	origin := cfg.TraeProfile().WebOrigin
	h := map[string]string{
		"Authorization":          "Cloud-IDE-JWT " + token,
		"Content-Type":           "application/json",
		"X-Trae-Client-Type":     "web",
		"X-Preferenced-Language": "zh-CN",
		"x-user-region":          "CN",
		"Origin":                 origin,
		"Referer":                origin + "/",
		"x-uid":                  userID,
		"User-Agent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
			"(KHTML, like Gecko) Chrome/149.0.0.0 Safari/537.36",
	}
	if channel != "" {
		if versionCode := ep.ChannelVersionCode("", channel); versionCode != "" {
			h["X-IDE-Version-Code"] = versionCode
		}
	}
	return h
}

const (
	defaultResponseHeaderTimeout = 60 * time.Second
	responseHeaderTimeoutMargin  = 15 * time.Second
)

// ResponseHeaderTimeoutForFirstToken 根据配置的首字超时推导等待响应头的上限；
// 配置未启用时保持 60s 默认值，启用时在首字超时上增加安全余量，
// 避免网关等待首字期间被 Transport 的响应头超时提前打断。
func ResponseHeaderTimeoutForFirstToken(seconds int) time.Duration {
	if seconds <= 0 {
		return defaultResponseHeaderTimeout
	}
	return time.Duration(seconds)*time.Second + responseHeaderTimeoutMargin
}

func newHTTPTransport(responseHeaderTimeout time.Duration) *http.Transport {
	if responseHeaderTimeout <= 0 {
		responseHeaderTimeout = defaultResponseHeaderTimeout
	}
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          512,
		MaxIdleConnsPerHost:   128,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: responseHeaderTimeout,
	}
}

// NewHTTPClient 返回供上游请求使用的 HTTP 客户端（无总超时，流式读取靠 context 控制）。
func NewHTTPClient() *http.Client {
	return &http.Client{Transport: newHTTPTransport(defaultResponseHeaderTimeout)}
}

// NewHTTPClientWithTimeout 返回指定响应头超时的 HTTP 客户端；timeout<=0 时使用默认 60s。
func NewHTTPClientWithTimeout(responseHeaderTimeout time.Duration) *http.Client {
	return &http.Client{Transport: newHTTPTransport(responseHeaderTimeout)}
}

func newHTTPClient() *http.Client {
	return NewHTTPClient()
}

func newHTTPClientForConfig(cfg *config.Config) *http.Client {
	sec := 0
	if cfg != nil {
		sec = cfg.FirstTokenTimeout
	}
	return NewHTTPClientWithTimeout(ResponseHeaderTimeoutForFirstToken(sec))
}

// DynamicTransport 支持运行时热更新 ResponseHeaderTimeout 的 RoundTripper；
// 通过 RWMutex 保护底层 Transport 切换，避免与在途请求产生数据竞争。
type DynamicTransport struct {
	mu      sync.RWMutex
	tr      *http.Transport
	version uint64
	egress  *egress.Router
}

// NewDynamicTransport 创建可热更新响应头超时的 Transport。
func NewDynamicTransport(responseHeaderTimeout time.Duration) *DynamicTransport {
	return &DynamicTransport{tr: newHTTPTransport(responseHeaderTimeout)}
}

func (t *DynamicTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.egress != nil {
		resp, ok, err := t.egress.RoundTripMatched(req)
		if err != nil {
			return nil, err
		}
		if ok {
			return resp, nil
		}
	}
	t.mu.RLock()
	tr := t.tr
	t.mu.RUnlock()
	return tr.RoundTrip(req)
}

// SetEgress 挂载网络出口路由器；命中绑定的账号池/后端时改用该出口 Transport，否则保持原行为。
func (t *DynamicTransport) SetEgress(router *egress.Router) {
	t.mu.Lock()
	t.egress = router
	t.mu.Unlock()
}

// SetResponseHeaderTimeout 重建底层 Transport 并原子切换；旧连接池异步关闭空闲连接。
func (t *DynamicTransport) SetResponseHeaderTimeout(responseHeaderTimeout time.Duration) {
	t.mu.Lock()
	old := t.tr
	t.tr = newHTTPTransport(responseHeaderTimeout)
	t.version++
	t.mu.Unlock()
	if old != nil {
		old.CloseIdleConnections()
	}
}

// DeriveTransport 衍生一份同超时配置的独立 Transport，供网络出口路由附加代理后使用。
func (t *DynamicTransport) DeriveTransport() *http.Transport {
	t.mu.RLock()
	defer t.mu.RUnlock()
	timeout := defaultResponseHeaderTimeout
	if t.tr != nil && t.tr.ResponseHeaderTimeout > 0 {
		timeout = t.tr.ResponseHeaderTimeout
	}
	return newHTTPTransport(timeout)
}

// TransportVersion 返回底层 Transport 切换版本号，供出口路由器缓存失效。
func (t *DynamicTransport) TransportVersion() uint64 {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.version
}

// ResponseHeaderTimeout 返回当前生效的响应头超时时间。
func (t *DynamicTransport) ResponseHeaderTimeout() time.Duration {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.tr == nil {
		return 0
	}
	return t.tr.ResponseHeaderTimeout
}

// WebModelNames 拉取 web 目录的模型名列表（参考 catalog.py fetch_web_models）。
func WebModelNames(ctx context.Context, client *http.Client, cfg *config.Config, ep Endpoints, token, userID string) ([]string, error) {
	if client == nil {
		client = newHTTPClientForConfig(cfg)
	}
	url := ep.WebAPIBase + "/models?functions=solo_agent_remote%2Csolo_work_remote&show_custom_model=true"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range WebHeaders(cfg, ep, token, userID, "") {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("web models HTTP %d: %s", resp.StatusCode, truncateBytes(body, 300))
	}
	var payload any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("web models invalid JSON: %w", err)
	}
	names := map[string]struct{}{}
	walkModels(payload, func(m map[string]any) {
		for _, key := range []string{"config_name", "name", "model_name"} {
			if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
				names[v] = struct{}{}
				break
			}
		}
	})
	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

func walkModels(node any, visit func(map[string]any)) {
	switch v := node.(type) {
	case map[string]any:
		if list, ok := v["models"].([]any); ok {
			for _, item := range list {
				if m, ok := item.(map[string]any); ok {
					visit(m)
				}
			}
		}
		for _, child := range v {
			walkModels(child, visit)
		}
	case []any:
		for _, child := range v {
			walkModels(child, visit)
		}
	}
}

// IDEDetailParam 调用 get_detail_param 拉取指定功能的配置行（原始 JSON）。
func IDEDetailParam(ctx context.Context, client *http.Client, ep Endpoints, token, userID string, device account.DeviceProfile, function string) (json.RawMessage, error) {
	if client == nil {
		client = newHTTPClient()
	}
	if function == "" {
		function = "chat_v3"
	}
	body := map[string]any{
		"function":            function,
		"config_names":        nil,
		"need_prompt":         false,
		"current_config_info": nil,
		"poly_prompt":         true,
		"mode_type":           nil,
		"agent_type":          nil,
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.ModelGateway+"/api/ide/v1/get_detail_param", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	for k, v := range detailParamHeaders(ep, token, userID, device, function) {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("ide detail param HTTP %d: %s", resp.StatusCode, truncateBytes(data, 300))
	}
	return json.RawMessage(data), nil
}

const IDEConnectPath = "/api/ide/v1/connect"

// IDEConnectParams 构造 /api/ide/v1/connect 参数。
// 官方 authorized_services 取值格式未证实：仅在配置 TRAE_AUTHORIZED_SERVICES 时携带，未配置保持兼容。
func IDEConnectParams(params map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range params {
		out[k] = v
	}
	if services := config.TraeAuthorizedServices(); services != "" {
		out["authorized_services"] = services
	}
	return out
}

// IDEConnect 调用 /api/ide/v1/connect 预建会话并声明授权的服务。
func IDEConnect(ctx context.Context, client *http.Client, ep Endpoints, token, userID string, device account.DeviceProfile, params map[string]any) (json.RawMessage, error) {
	if client == nil {
		client = newHTTPClient()
	}
	raw, _ := json.Marshal(IDEConnectParams(params))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.ModelGateway+IDEConnectPath, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	for k, v := range IDEHeaders(ep, token, userID, device, "chat_v3", "", "") {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("ide connect HTTP %d: %s", resp.StatusCode, truncateBytes(data, 300))
	}
	return json.RawMessage(data), nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func randomUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func truncateBytes(b []byte, limit int) string {
	if len(b) <= limit {
		return string(b)
	}
	return string(b[:limit])
}
