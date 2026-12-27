package trae

import (
	"net/http"
	"strings"

	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

func classifyNativeError(code, message string) int {
	if upstream.IsContextLengthExceeded(code, message) || upstream.IsMessageTooLong(code, message) {
		return 400
	}
	if upstream.IsModelServiceUnavailable(code, message) {
		return 503
	}
	switch code {
	case "401", "1001", "1002", "20403", "20324", "20101", "20315", "20125", "20126", "20401":
		return 401
	case "403":
		return 403
	case "429", "4011":
		return 429
	case "4008", "1008":
		return 429
	case "400", "4001", "4023", "1005", "413":
		return 400
	case "991210", "9090", "5200000", "5900002":
		return 503
	}
	lower := strings.ToLower(message)
	for _, item := range []struct {
		marker string
		status int
	}{
		{"http 401", 401},
		{"http 403", 403},
		{"http 429", 429},
	} {
		if strings.Contains(lower, item.marker) {
			return item.status
		}
	}
	for _, marker := range []string{"param is invalid", "invalid param", "invalidparameter", "model is unknown", "config item is empty", "failed to select model"} {
		if strings.Contains(lower, marker) {
			return 400
		}
	}
	return 502
}

// nativeV5ErrorAPIError 把 V5 错误事件转成对外 APIError，保留上游 HTTP 状态码。
func nativeV5ErrorAPIError(data map[string]any) *model.APIError {
	code := strValue(data["code"])
	message := strValue(data["message"])
	if message == "" {
		message = "native v5 error"
	}
	status := classifyNativeError(code, message)
	if n := intValue(data["status"]); n > 0 && (status == http.StatusBadGateway || n == 401 || n == 403 || n == 429) {
		status = n
	}
	fault := nativeErrorFault(data, code, message)
	if _, ok := data["account_fault"].(bool); !ok && code == "" {
		fault = false
	}
	return nativeAccountFault(model.NewAPIError(status, code, message), fault)
}
