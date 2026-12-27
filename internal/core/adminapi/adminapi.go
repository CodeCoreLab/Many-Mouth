// Package adminapi 定义后端各自管理接口所需的共享契约。
// 每个后端在 /admin/api/<backend-id>/ 下暴露自己的接口，由 core/admin 鉴权后转发。
package adminapi

import (
	"context"
	"net/http"

	"encoding/json"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/provider"
	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/store"
	"io"
)

// Deps 是 core 提供给后端管理接口的共享依赖。
type Deps struct {
	DB       *store.DB
	Cfg      *config.Config
	Box      *security.SecretBox
	Registry *provider.Registry
	// Version 是当前程序版本，供后端管理接口（如仪表盘指标）返回。
	Version string
}

// Backend 由各后端可选实现：返回挂载在 /admin/api/<id>/ 下的处理器。
// 请求路径已是相对路径（例如 /config、/models），鉴权与 CSRF 由 core 完成。
type Backend interface {
	AdminHandler(deps Deps) http.Handler
}

type userKey struct{}

// WithUserID 把已认证管理员写入请求上下文。
func WithUserID(ctx context.Context, userID string) context.Context {
	return context.WithValue(ctx, userKey{}, userID)
}

// UserID 读取当前请求的管理员标识。
func UserID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(userKey{}).(string); ok {
		return v
	}
	return ""
}

// WriteJSON 写出 JSON 响应，统一 Content-Type 与状态码。
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// WriteError 写出管理接口统一错误信封。
func WriteError(w http.ResponseWriter, status int, message string) {
	WriteJSON(w, status, map[string]any{"error": map[string]any{"message": message, "code": "admin_error"}})
}

// maxJSONBytes 是管理接口 JSON 请求体的默认上限（1MiB）。
const maxJSONBytes = 1 << 20

// DecodeJSON 解码请求体（默认限制 1MiB）；空请求体返回 io.EOF，调用方可按需忽略。
func DecodeJSON(r *http.Request, dst any) error {
	return DecodeJSONLimit(r, dst, maxJSONBytes)
}

// DecodeJSONLimit 以指定字节上限解码请求体；空请求体返回 io.EOF，调用方可按需忽略。
func DecodeJSONLimit(r *http.Request, dst any, limit int64) error {
	if r == nil || r.Body == nil {
		return io.EOF
	}
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, limit)).Decode(dst)
}
