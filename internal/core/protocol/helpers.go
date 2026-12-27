package protocol

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

// readBody 读取请求体并检查大小上限。
func readBody(r *http.Request, maxBytes int64) ([]byte, error) {
	if r == nil || r.Body == nil {
		return nil, badRequest("invalid_json", "invalid JSON body")
	}
	var reader io.Reader = r.Body
	if maxBytes > 0 {
		reader = io.LimitReader(r.Body, maxBytes+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, badRequest("invalid_request_error", "failed to read request body")
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, model.NewAPIError(http.StatusRequestEntityTooLarge, "request_too_large", "request body too large")
	}
	return data, nil
}

// fillRequestMeta 填充 RequestID、Headers、ClientIP 与原始请求体。
func fillRequestMeta(req *model.ChatRequest, r *http.Request, raw []byte) {
	req.RawBody = raw
	req.RequestID = requestID(r)
	req.Headers = requestHeaders(r)
	req.ClientIP = clientIP(r)
}

// requestID 每次生成新的内部请求 ID，不采用客户端传入的 X-Request-Id。
func requestID(r *http.Request) string {
	return "req_" + randomHex(16)
}

func requestHeaders(r *http.Request) map[string]string {
	headers := make(map[string]string)
	if r == nil {
		return headers
	}
	for k, vals := range r.Header {
		headers[k] = strings.Join(vals, ", ")
	}
	return headers
}

func clientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	// 不无条件信任 X-Forwarded-For / X-Real-IP；代理头只在网关层按 TrustProxy 采信。
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// decodeJSONObject 要求请求体是 JSON 对象，并禁止尾随内容。
func decodeJSONObject(raw []byte, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("body must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("trailing data after JSON body")
	}
	return nil
}

func badRequest(code, message string) *model.APIError {
	return model.NewAPIError(http.StatusBadRequest, code, message)
}

func isJSONNull(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) == 0 || bytes.Equal(t, []byte("null"))
}

func cloneRaw(raw json.RawMessage) json.RawMessage {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil
	}
	return append(json.RawMessage(nil), t...)
}

// marshalJSON 关闭 HTML 转义，保持与 Python 参考实现一致的 UTF-8 输出。
func marshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}

func sseDataBytes(payload any) ([]byte, error) {
	b, err := marshalJSON(payload)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(b)+8)
	out = append(out, "data: "...)
	out = append(out, b...)
	out = append(out, '\n', '\n')
	return out, nil
}

func sseEventBytes(name string, payload any) ([]byte, error) {
	b, err := marshalJSON(payload)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(name)+len(b)+16)
	out = append(out, "event: "...)
	out = append(out, name...)
	out = append(out, '\n')
	out = append(out, "data: "...)
	out = append(out, b...)
	out = append(out, '\n', '\n')
	return out, nil
}

func randomHex(nbytes int) string {
	b := make([]byte, nbytes)
	if _, err := rand.Read(b); err != nil {
		return time.Now().Format("150405.000000000")
	}
	return hex.EncodeToString(b)
}

// parseStop 兼容 stop 为字符串或字符串数组。
func parseStop(raw json.RawMessage) []string {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil
	}
	if t[0] == '"' {
		var s string
		if err := json.Unmarshal(t, &s); err == nil {
			return []string{s}
		}
		return nil
	}
	if t[0] == '[' {
		var arr []json.RawMessage
		if err := json.Unmarshal(t, &arr); err == nil {
			out := make([]string, 0, len(arr))
			for _, item := range arr {
				var s string
				if err := json.Unmarshal(item, &s); err == nil {
					out = append(out, s)
				}
			}
			if len(out) > 0 {
				return out
			}
		}
	}
	return nil
}

// parseImageURLField 解析 image_url 字段：可以是字符串，也可以是 {url, detail}。
func parseImageURLField(raw json.RawMessage) (string, string) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return "", ""
	}
	if t[0] == '"' {
		var s string
		if err := json.Unmarshal(t, &s); err == nil {
			return s, ""
		}
		return "", ""
	}
	var obj struct {
		URL    string `json:"url"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(t, &obj); err == nil {
		return obj.URL, obj.Detail
	}
	return "", ""
}

// splitDataURL 拆分 data:<mime>;base64,<data>。
func splitDataURL(value string) (string, string) {
	if !strings.HasPrefix(value, "data:") {
		return "", value
	}
	rest := strings.TrimPrefix(value, "data:")
	if idx := strings.Index(rest, ";base64,"); idx >= 0 {
		return rest[:idx], rest[idx+len(";base64,"):]
	}
	if idx := strings.Index(rest, ","); idx >= 0 {
		return rest[:idx], rest[idx+1:]
	}
	return "", value
}

// rawToArguments 把 JSON 字符串或对象转成工具参数字符串。
func rawToArguments(raw json.RawMessage) string {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return ""
	}
	if t[0] == '"' {
		var s string
		if err := json.Unmarshal(t, &s); err == nil {
			return s
		}
	}
	return string(t)
}

// rawToJSONObjectString 把对象压缩成紧凑 JSON；非对象回退为 {}。
func rawToJSONObjectString(raw json.RawMessage) string {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return "{}"
	}
	if t[0] == '{' {
		var buf bytes.Buffer
		if err := json.Compact(&buf, t); err == nil {
			return buf.String()
		}
		return string(t)
	}
	return "{}"
}

// normalizeFinishReason 把上游 finish_reason 归一为 OpenAI 的四种取值。
func normalizeFinishReason(reason string) string {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "max_tokens", "max_output_tokens", "model_output_truncated":
		return "length"
	case "stop", "length", "content_filter", "tool_calls":
		return strings.ToLower(strings.TrimSpace(reason))
	default:
		return ""
	}
}

func openAIErrorBody(err *model.APIError) map[string]any {
	if err == nil {
		return map[string]any{"message": "upstream error", "type": "api_error", "code": ""}
	}
	typ := err.Type
	if typ == "" {
		if err.Status >= http.StatusBadRequest && err.Status < http.StatusInternalServerError {
			typ = "invalid_request_error"
		} else {
			typ = "api_error"
		}
	}
	return map[string]any{"message": err.Message, "type": typ, "code": err.Code}
}

func openAIUsageMap(u *model.Usage) map[string]any {
	if u == nil {
		return nil
	}
	total := u.TotalTokens
	if total == 0 {
		total = u.PromptTokens + u.CompletionTokens
	}
	m := map[string]any{
		"prompt_tokens":     u.PromptTokens,
		"completion_tokens": u.CompletionTokens,
		"total_tokens":      total,
	}
	if u.PromptTokens > 0 {
		cached := u.CachedTokens
		miss := u.PromptTokens - cached
		if miss < 0 {
			miss = 0
		}
		m["prompt_tokens_details"] = map[string]any{"cached_tokens": cached}
		m["prompt_cache_hit_tokens"] = cached
		m["prompt_cache_miss_tokens"] = miss
		m["cache_read_input_tokens"] = cached
		m["cache_creation_input_tokens"] = u.CacheCreationTokens
	} else if u.CachedTokens > 0 {
		m["prompt_tokens_details"] = map[string]any{"cached_tokens": u.CachedTokens}
	}
	if u.ReasoningTokens > 0 {
		m["completion_tokens_details"] = map[string]any{"reasoning_tokens": u.ReasoningTokens}
	}
	return m
}
