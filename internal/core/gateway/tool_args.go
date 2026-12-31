package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
)

var intPattern = regexp.MustCompile(`^[+-]?\d+$`)

// normalizeToolArguments 对齐 Python ide_chat.normalize_tool_arguments：
// strict 为真时非法 JSON/非对象报错，否则包装成 {"value": 原值}；
// 其余缺省值、空串占位与类型错误按 schema 尽量修复。
func normalizeToolArguments(name string, arguments any, schema any, strict bool) (map[string]any, error) {
	var args map[string]any
	switch v := arguments.(type) {
	case nil:
		args = map[string]any{}
	case map[string]any:
		args = copyAnyMap(v)
	case string:
		var parsed any
		dec := json.NewDecoder(strings.NewReader(v))
		dec.UseNumber()
		if err := dec.Decode(&parsed); err != nil {
			if strict {
				return nil, fmt.Errorf("tool %q arguments are not valid JSON", name)
			}
			return map[string]any{"value": v}, nil
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			if strict {
				return nil, fmt.Errorf("tool %q arguments are not valid JSON", name)
			}
			return map[string]any{"value": v}, nil
		}
		if m, ok := parsed.(map[string]any); ok {
			args = copyAnyMap(m)
		} else {
			if strict {
				return nil, fmt.Errorf("tool %q arguments must be a JSON object", name)
			}
			return map[string]any{"value": normalizeJSONNumber(parsed)}, nil
		}
	default:
		if strict {
			return nil, fmt.Errorf("tool %q arguments must be a JSON object", name)
		}
		return map[string]any{"value": v}, nil
	}
	schemaMap, ok := schema.(map[string]any)
	if !ok {
		return args, nil
	}
	properties, _ := schemaMap["properties"].(map[string]any)
	requiredSet := map[string]bool{}
	switch req := schemaMap["required"].(type) {
	case []any:
		for _, item := range req {
			if s, ok := item.(string); ok {
				requiredSet[s] = true
			}
		}
	case []string:
		for _, s := range req {
			requiredSet[s] = true
		}
	}
	for key, rawProp := range properties {
		prop, ok := rawProp.(map[string]any)
		if !ok {
			continue
		}
		if _, exists := args[key]; !exists {
			if def, ok := prop["default"]; ok {
				args[key] = deepCopyAny(def)
			}
		}
	}
	for key, value := range args {
		rawProp, ok := properties[key]
		if !ok || value == nil {
			continue
		}
		prop, ok := rawProp.(map[string]any)
		if !ok {
			continue
		}
		if s, ok := value.(string); ok && strings.TrimSpace(s) == "" {
			expected := expectedType(prop["type"])
			if expected != "" && expected != "string" && !requiredSet[key] {
				delete(args, key)
				continue
			}
		}
		coerced, err := coerceToolValue(value, prop, name)
		if err == nil {
			args[key] = coerced
		}
	}
	return args, nil
}

func expectedType(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		for _, item := range t {
			if s, ok := item.(string); ok && s != "null" {
				return s
			}
		}
	}
	return ""
}

func coerceToolValue(value any, schema map[string]any, name string) (any, error) {
	expected := expectedType(schema["type"])
	switch expected {
	case "integer":
		switch v := value.(type) {
		case bool:
			if v {
				return 1, nil
			}
			return 0, nil
		case json.Number:
			if n, err := v.Int64(); err == nil {
				return n, nil
			}
			if f, err := v.Float64(); err == nil && math.Trunc(f) == f {
				return int64(f), nil
			}
		case float64:
			if math.Trunc(v) == v {
				return int64(v), nil
			}
		case int:
			return v, nil
		case int64:
			return v, nil
		case string:
			s := strings.TrimSpace(v)
			if intPattern.MatchString(s) {
				if n, err := strconv.ParseInt(s, 10, 64); err == nil {
					return n, nil
				}
			}
		}
		return nil, fmt.Errorf("tool %q field expects integer", name)
	case "number":
		switch v := value.(type) {
		case bool:
			if v {
				return 1, nil
			}
			return 0, nil
		case json.Number:
			if f, err := v.Float64(); err == nil {
				return f, nil
			}
		case float64:
			return v, nil
		case int, int64:
			return v, nil
		case string:
			if s := strings.TrimSpace(v); s != "" {
				if f, err := strconv.ParseFloat(s, 64); err == nil {
					return f, nil
				}
			}
		}
		return nil, fmt.Errorf("tool %q field expects number", name)
	case "boolean":
		switch v := value.(type) {
		case bool:
			return v, nil
		case float64:
			if v == 0 || v == 1 {
				return v == 1, nil
			}
		case int:
			if v == 0 || v == 1 {
				return v == 1, nil
			}
		case json.Number:
			if n, err := v.Int64(); err == nil && (n == 0 || n == 1) {
				return n == 1, nil
			}
		case string:
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "true", "1", "yes":
				return true, nil
			case "false", "0", "no":
				return false, nil
			}
		}
		return nil, fmt.Errorf("tool %q field expects boolean", name)
	case "array":
		switch v := value.(type) {
		case []any:
			return v, nil
		case string:
			var parsed any
			if json.Unmarshal([]byte(v), &parsed) == nil {
				if arr, ok := parsed.([]any); ok {
					return arr, nil
				}
			}
		}
		return nil, fmt.Errorf("tool %q field expects array", name)
	case "object":
		switch v := value.(type) {
		case map[string]any:
			return v, nil
		case string:
			var parsed any
			if json.Unmarshal([]byte(v), &parsed) == nil {
				if obj, ok := parsed.(map[string]any); ok {
					return obj, nil
				}
			}
		}
		return nil, fmt.Errorf("tool %q field expects object", name)
	case "string":
		if _, ok := value.(string); !ok {
			switch v := value.(type) {
			case bool:
				if v {
					return "True", nil
				}
				return "False", nil
			case json.Number:
				return v.String(), nil
			case float64:
				if math.Trunc(v) == v {
					return strconv.FormatInt(int64(v), 10), nil
				}
				return strconv.FormatFloat(v, 'f', -1, 64), nil
			case int:
				return strconv.Itoa(v), nil
			case int64:
				return strconv.FormatInt(v, 10), nil
			default:
				return nil, fmt.Errorf("tool %q field expects string", name)
			}
		}
	}
	if enum, ok := schema["enum"].([]any); ok {
		found := false
		for _, candidate := range enum {
			if fmt.Sprint(candidate) == fmt.Sprint(value) {
				found = true
				break
			}
		}
		if !found {
			if s, ok := value.(string); ok {
				for _, candidate := range enum {
					if cs, ok := candidate.(string); ok && strings.EqualFold(cs, s) {
						return cs, nil
					}
				}
			}
		}
	}
	return value, nil
}

func copyAnyMap(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func deepCopyAny(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&out) != nil {
		return v
	}
	return normalizeJSONNumber(out)
}

func normalizeJSONNumber(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[k] = normalizeJSONNumber(item)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = normalizeJSONNumber(item)
		}
		return out
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	}
	return v
}

func marshalCompact(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}

var errInvalidToolArgs = errors.New("model returned a tool call with invalid arguments")
