package upstream

import (
	"encoding/base64"
	"encoding/json"
	"strings"
)

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func decodeAnyBase64(value string) ([]byte, error) {
	v := strings.TrimSpace(value)
	if rem := len(v) % 4; rem != 0 {
		v += strings.Repeat("=", 4-rem)
	}
	if out, err := base64.URLEncoding.DecodeString(v); err == nil {
		return out, nil
	}
	if out, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(v, "=")); err == nil {
		return out, nil
	}
	return base64.StdEncoding.DecodeString(v)
}

func strValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	default:
		return ""
	}
}
