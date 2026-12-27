package protocol

import (
	"bytes"
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
)

// PythonJSONDumps 模拟 Python json.dumps(value, ensure_ascii=False) 的默认
// 分隔符（", " 与 ": "）和转义语义，供 token 估算对齐参考实现。
func PythonJSONDumps(v any) string {
	var b strings.Builder
	writePythonJSON(&b, normalizePythonJSON(v))
	return b.String()
}

func normalizePythonJSON(v any) any {
	switch x := v.(type) {
	case nil, bool, string, int, int64, float64, float32, json.Number:
		return x
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = normalizePythonJSON(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[k] = normalizePythonJSON(item)
		}
		return out
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out any
	if dec.Decode(&out) != nil {
		return nil
	}
	return out
}

func writePythonJSON(b *strings.Builder, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		b.WriteString(pythonJSONString(x))
	case json.Number:
		s := string(x)
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			b.WriteString(strconv.FormatInt(i, 10))
		} else if f, err := strconv.ParseFloat(s, 64); err == nil {
			b.WriteString(pythonJSONFloat(f))
		} else {
			b.WriteString(s)
		}
	case int:
		b.WriteString(strconv.Itoa(x))
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case float64:
		b.WriteString(pythonJSONFloat(x))
	case float32:
		b.WriteString(pythonJSONFloat(float64(x)))
	case []any:
		b.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			writePythonJSON(b, item)
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for key := range x {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(pythonJSONString(key))
			b.WriteString(": ")
			writePythonJSON(b, x[key])
		}
		b.WriteByte('}')
	default:
		b.WriteString("null")
	}
}

func pythonJSONString(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	out := strings.TrimSuffix(buf.String(), "\n")
	// Go 固定转义 U+2028/U+2029，Python ensure_ascii=False 原样输出。
	out = strings.ReplaceAll(out, `\u2028`, "\u2028")
	out = strings.ReplaceAll(out, `\u2029`, "\u2029")
	return out
}

func pythonJSONFloat(f float64) string {
	if math.IsNaN(f) {
		return "NaN"
	}
	if math.IsInf(f, 1) {
		return "Infinity"
	}
	if math.IsInf(f, -1) {
		return "-Infinity"
	}
	s := strconv.FormatFloat(f, 'g', -1, 64)
	if !strings.ContainsAny(s, ".eE") {
		s += ".0"
	}
	return s
}

// IsWideChar 判断字符是否按 1 token 估算（中日韩等宽字符）。
func IsWideChar(r rune) bool {
	switch {
	case r >= 0x1100 && r <= 0x115f:
		return true
	case r >= 0x2e80 && r <= 0x303e:
		return true
	case r >= 0x3041 && r <= 0x33ff:
		return true
	case r >= 0x3400 && r <= 0x4dbf:
		return true
	case r >= 0x4e00 && r <= 0x9fff:
		return true
	case r >= 0xa000 && r <= 0xa4cf:
		return true
	case r >= 0xac00 && r <= 0xd7a3:
		return true
	case r >= 0xf900 && r <= 0xfaff:
		return true
	case r >= 0xfe30 && r <= 0xfe4f:
		return true
	case r >= 0xff00 && r <= 0xff60:
		return true
	case r >= 0xffe0 && r <= 0xffe6:
		return true
	case r >= 0x20000 && r <= 0x3fffd:
		return true
	}
	return false
}

// EstimateTextTokens 按字符宽度估算 token：宽字符 1 字 1 token，其余 4 字符 1 token。
func EstimateTextTokens(text string) int {
	if text == "" {
		return 0
	}
	wide, narrow := 0, 0
	for _, r := range text {
		if IsWideChar(r) {
			wide++
		} else {
			narrow++
		}
	}
	return wide + (narrow+3)/4
}

// TruncateToTokens 按估算 token 截断文本，返回（文本，是否截断）。
func TruncateToTokens(text string, limit int) (string, bool) {
	if limit <= 0 || EstimateTextTokens(text) <= limit {
		return text, false
	}
	var b strings.Builder
	wide, narrow := 0, 0
	for _, r := range text {
		if IsWideChar(r) {
			wide++
		} else {
			narrow++
		}
		if wide+(narrow+3)/4 > limit {
			break
		}
		b.WriteRune(r)
	}
	return b.String(), true
}

// estimateAnyTokens 对应 anthropic_routes._content_tokens。
func estimateAnyTokens(value any) int {
	switch v := value.(type) {
	case string:
		return EstimateTextTokens(v)
	case map[string]any:
		if content, ok := v["content"]; ok {
			return estimateAnyTokens(content)
		}
		return EstimateTextTokens(PythonJSONDumps(v))
	case []any:
		total := 0
		for _, block := range v {
			total += estimateBlockTokens(block)
		}
		return total
	case nil:
		return 0
	default:
		return EstimateTextTokens(PythonJSONDumps(v))
	}
}

func estimateBlockTokens(block any) int {
	switch b := block.(type) {
	case string:
		return EstimateTextTokens(b)
	case map[string]any:
		blockType := asStringValue(b["type"])
		if blockType == "" {
			if content, ok := b["content"]; ok {
				return estimateAnyTokens(content)
			}
		}
		switch blockType {
		case "image":
			return 4000
		case "tool_use":
			total := EstimateTextTokens(asStringValue(b["name"]))
			input := b["input"]
			if input == nil {
				input = map[string]any{}
			}
			return total + EstimateTextTokens(PythonJSONDumps(input))
		case "tool_result":
			return estimateAnyTokens(b["content"])
		default:
			return EstimateTextTokens(asStringValue(b["text"]))
		}
	}
	return 0
}

func asStringValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// EstimateAnthropicTokens 本地估算 /v1/messages/count_tokens 的输入 token 数。
func EstimateAnthropicTokens(body map[string]any) int {
	tokens := 0
	if system, ok := body["system"]; ok {
		switch s := system.(type) {
		case string:
			tokens += EstimateTextTokens(s)
		case []any:
			parts := make([]string, 0, len(s))
			for _, raw := range s {
				if block, ok := raw.(map[string]any); ok && asStringValue(block["type"]) == "text" {
					if text := asStringValue(block["text"]); text != "" {
						parts = append(parts, text)
					}
				}
			}
			tokens += EstimateTextTokens(strings.Join(parts, "\n"))
		}
	}
	tokens += estimateAnyTokens(body["messages"])
	if tools, ok := body["tools"].([]any); ok {
		for _, raw := range tools {
			tool, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			tokens += EstimateTextTokens(asStringValue(tool["name"]))
			tokens += EstimateTextTokens(asStringValue(tool["description"]))
			schema := tool["input_schema"]
			if schema == nil {
				schema = map[string]any{}
			}
			tokens += EstimateTextTokens(PythonJSONDumps(schema))
		}
	}
	if tokens < 1 {
		tokens = 1
	}
	return tokens
}
