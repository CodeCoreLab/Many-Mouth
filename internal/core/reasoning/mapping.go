// Package reasoning 维护多网关思考等级到 OpenAI 标准写法的统一映射。
// 映射表由项目维护，不向用户开放编辑；开关只控制是否启用。
package reasoning

import "strings"

// traeLevels 是 Trae 原生档位到 OpenAI 标准 reasoning_effort 的映射。
var traeLevels = map[string]string{
	"light":      "low",
	"high":       "high",
	"extra_high": "max",
}

// traeNative 是 OpenAI 标准写法回到 Trae 原生档位的映射。
// xhigh 作为历史兼容值继续归并到 extra_high。
var traeNative = map[string]string{
	"low":   "light",
	"high":  "high",
	"max":   "extra_high",
	"xhigh": "extra_high",
}

// xhxLevels 是小浣熊原生档位到 OpenAI 标准 reasoning_effort 的映射。
var xhxLevels = map[string]string{
	"level_1": "low",
	"level_2": "low",
	"level_3": "medium",
	"level_4": "high",
	"level_5": "max",
	"off":     "off",
}

// xhxNative 是 OpenAI 标准写法回到小浣熊原生档位的映射。
var xhxNative = map[string]string{
	"minimal":    "level_1",
	"low":        "level_1",
	"light":      "level_1",
	"medium":     "level_3",
	"high":       "level_4",
	"xhigh":      "level_5",
	"extra_high": "level_5",
	"max":        "level_5",
	"ultra":      "level_5",
	"off":        "off",
	"none":       "off",
}

// ToOpenAI 把后端原生档位转换为 OpenAI 标准写法。
func ToOpenAI(providerID, level string) string {
	text := strings.ToLower(strings.TrimSpace(level))
	if text == "" {
		return ""
	}
	if strings.EqualFold(providerID, "trae") {
		if mapped, ok := traeLevels[text]; ok {
			return mapped
		}
	}
	if strings.EqualFold(providerID, "xhx") {
		if mapped, ok := xhxLevels[text]; ok {
			return mapped
		}
	}
	if strings.EqualFold(providerID, "buddy") {
		// buddy 的原生档位与 OpenAI 标准写法一致（含 minimal、xhigh），不需要换算。
		return text
	}
	switch text {
	case "light", "lite", "minimal":
		return "low"
	case "extra_high", "xhigh", "ultra":
		return "max"
	}
	return text
}

// ToNative 把 OpenAI 标准写法转换回后端原生档位。
func ToNative(providerID, effort string) string {
	text := strings.ToLower(strings.TrimSpace(effort))
	if text == "" {
		return ""
	}
	if strings.EqualFold(providerID, "trae") {
		if mapped, ok := traeNative[text]; ok {
			return mapped
		}
	}
	if strings.EqualFold(providerID, "xhx") {
		if mapped, ok := xhxNative[text]; ok {
			return mapped
		}
	}
	return text
}

// MapLevels 按开关映射档位列表，保留顺序并去重。
func MapLevels(providerID string, levels []string, enabled bool) []string {
	if len(levels) == 0 {
		return []string{}
	}
	if !enabled {
		return append([]string(nil), levels...)
	}
	out := make([]string, 0, len(levels))
	seen := make(map[string]bool, len(levels))
	for _, level := range levels {
		mapped := ToOpenAI(providerID, level)
		if mapped == "" || seen[mapped] {
			continue
		}
		seen[mapped] = true
		out = append(out, mapped)
	}
	return out
}

// MapDefault 按开关映射默认档位。
func MapDefault(providerID, level string, enabled bool) string {
	if !enabled {
		return strings.TrimSpace(level)
	}
	return ToOpenAI(providerID, level)
}
