package upstream

import (
	"regexp"
	"strings"
)

// DSML 解析：参考 ide_chat.py _scan_dsml，按嵌套深度配对同类标签。

var (
	reDSMLScanTag   = regexp.MustCompile(`(?is)<(/)?\s*(?:[|｜]\s*[|｜]?\s*DSML\s*[|｜]\s*[|｜]?)\s*(tool_calls|function_calls|calls|invoke|parameter)\b([^>]*)>`)
	reDSMLAttrName  = regexp.MustCompile(`(?i)\bname\s*=\s*["']([^"']*)["']`)
	reDSMLAttrStr   = regexp.MustCompile(`(?i)\bstring\s*=\s*["']([^"']*)["']`)
	reDSMLPrefix    = regexp.MustCompile(`(?i)<\s*(?:[|｜]\s*[|｜]?\s*DSML\s*[|｜]\s*[|｜]?)\s*`)
	reDSMLOpenCheck = regexp.MustCompile(`(?i)<\s*(?:[|｜]\s*[|｜]?\s*DSML\s*[|｜]\s*[|｜]?)`)
)

func dsmlKind(raw string) string {
	switch strings.ToLower(raw) {
	case "calls", "tool_calls", "function_calls":
		return "calls"
	default:
		return strings.ToLower(raw)
	}
}

func dsmlAttr(attrs, name string) string {
	re := reDSMLAttrName
	if name == "string" {
		re = reDSMLAttrStr
	}
	if m := re.FindStringSubmatch(attrs); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func nativeValue(value, stringAttr string) any {
	if strings.Contains(strings.ToLower(stringAttr), "true") {
		return value
	}
	stripped := strings.TrimSpace(value)
	if stripped == "" {
		return ""
	}
	var parsed any
	if decodeJSONUseNumber([]byte(stripped), &parsed) == nil {
		return parsed
	}
	return value
}

type dsmlFrame struct {
	kind      string
	name      string
	arguments map[string]any
	count     int
	start     int
	attrs     string
}

func dsmlArgument(invoke *dsmlFrame, name string, value any) {
	invoke.count++
	if name == "arguments" || name == "parameters" {
		switch v := value.(type) {
		case map[string]any:
			for k, val := range v {
				invoke.arguments[k] = val
			}
			return
		case string:
			var parsed map[string]any
			if decodeJSONUseNumber([]byte(v), &parsed) == nil && parsed != nil {
				for k, val := range parsed {
					invoke.arguments[k] = val
				}
				return
			}
			invoke.arguments[name] = value
			return
		}
	}
	invoke.arguments[name] = value
}

func scanDSML(text string, final bool) (string, []ParsedToolCall, string, bool) {
	var prose strings.Builder
	var calls []ParsedToolCall
	var stack []*dsmlFrame
	cursor := 0
	blockStart := 0
	blockCalls := 0
	opened := false
	codeRanges := markdownCodeRanges(text)
	var tags [][]int
	if reDSMLHint.MatchString(text) {
		for _, tag := range reDSMLScanTag.FindAllStringSubmatchIndex(text, -1) {
			// Markdown 代码区域中的 DSML 示例只作为正文，不参与调用提取。
			if inCodeRange(codeRanges, tag[0]) {
				continue
			}
			tags = append(tags, tag)
		}
	}
	topmost := func(kind string) int {
		for i := len(stack) - 1; i >= 0; i-- {
			if stack[i].kind == kind {
				return i
			}
		}
		return -1
	}
	closeTo := func(index, end int) {
		for len(stack) > index {
			entry := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			quoted := len(stack) > 0 && stack[len(stack)-1].kind == "parameter"
			if entry.kind == "parameter" {
				var owner *dsmlFrame
				for i := len(stack) - 1; i >= 0; i-- {
					if stack[i].kind == "invoke" {
						owner = stack[i]
						break
					}
				}
				if entry.name != "" && owner != nil && !quoted {
					dsmlArgument(owner, entry.name, nativeValue(text[entry.start:end], entry.attrs))
				}
			} else if entry.kind == "invoke" && entry.name != "" && !quoted {
				calls = append(calls, ParsedToolCall{Name: entry.name, Arguments: entry.arguments})
			}
		}
	}
	for i, tag := range tags {
		start, end := tag[0], tag[1]
		closeIdx := tag[2]
		kind := dsmlKind(text[tag[4]:tag[5]])
		attrs := ""
		if tag[6] >= 0 {
			attrs = text[tag[6]:tag[7]]
		}
		if closeIdx < 0 {
			if len(stack) == 0 {
				if kind != "calls" {
					continue
				}
				opened = true
				blockStart = start
				blockCalls = len(calls)
				prose.WriteString(text[cursor:blockStart])
			}
			if kind == "invoke" {
				stack = append(stack, &dsmlFrame{kind: kind, name: dsmlAttr(attrs, "name"), arguments: map[string]any{}})
			} else if kind == "parameter" {
				stack = append(stack, &dsmlFrame{kind: kind, name: dsmlAttr(attrs, "name"), start: end, attrs: attrs})
			} else {
				stack = append(stack, &dsmlFrame{kind: kind})
			}
			continue
		}
		target := topmost(kind)
		if target < 0 {
			if opened && len(stack) == 0 && strings.TrimSpace(text[cursor:start]) == "" {
				cursor = end
			}
			continue
		}
		parameter := topmost("parameter")
		if parameter >= 0 && target <= parameter && (parameter == 0 || stack[parameter-1].kind == "invoke") {
			var following []int
			if i+1 < len(tags) {
				following = tags[i+1]
			}
			if following == nil {
				if !final {
					continue
				}
			} else {
				between := strings.TrimSpace(text[end:following[0]])
				followClose := following[2] >= 0
				followKind := ""
				if followClose {
					followKind = dsmlKind(text[following[4]:following[5]])
				}
				if between != "" && !(followClose && (followKind == "invoke" || followKind == "calls")) {
					continue
				}
			}
		}
		closeTo(target, start)
		if len(stack) == 0 {
			cursor = end
		}
	}
	if len(stack) == 0 {
		prose.WriteString(text[cursor:])
		return prose.String(), calls, "", false
	}
	tail := text[blockStart:]
	if !final {
		return prose.String(), calls, tail, false
	}
	if topmost("parameter") >= 0 {
		return prose.String(), calls, tail, true
	}
	hasCounted := false
	for _, entry := range stack {
		if entry.kind == "invoke" && entry.name != "" && entry.count > 0 {
			hasCounted = true
			break
		}
	}
	if len(calls) == blockCalls && !hasCounted {
		prose.WriteString(tail)
		return prose.String(), calls, "", false
	}
	for _, entry := range stack {
		if entry.kind == "invoke" && entry.name != "" && entry.count > 0 {
			calls = append(calls, ParsedToolCall{Name: entry.name, Arguments: entry.arguments})
		}
	}
	return prose.String(), calls, "", false
}

func callAttemptComplete(text string) bool {
	lower := strings.ToLower(text)
	if strings.Contains(lower, "</function") || strings.Contains(lower, "</invoke") {
		return true
	}
	if strings.Contains(lower, "</parameter") {
		return strings.Count(lower, "<parameter") <= strings.Count(lower, "</parameter>")
	}
	return false
}

func bareStyleOnly(text string) bool {
	lower := strings.ToLower(text)
	return !strings.Contains(lower, "<parameter") && !strings.Contains(lower, "function=") && !strings.Contains(lower, "<invoke")
}

func salvageNativeXML(text string) []ParsedToolCall {
	if callAttemptComplete(text) {
		return parseXMLToolCalls(text)
	}
	if strings.Contains(strings.ToLower(text), "<tool_call") && bareStyleOnly(text) {
		var out []ParsedToolCall
		for _, call := range parseXMLToolCalls(text) {
			if len(call.Arguments) > 0 {
				out = append(out, call)
			}
		}
		return out
	}
	return nil
}

func looksLikeCallAttempt(text string) bool {
	lower := strings.ToLower(text)
	if callAttemptComplete(text) {
		return true
	}
	if strings.Contains(lower, "<function=") || strings.Contains(lower, "<invoke") {
		return true
	}
	re := regexp.MustCompile(`<tool_call>\s*`)
	loc := re.FindStringIndex(lower)
	if loc == nil {
		return reDSMLHint.MatchString(text)
	}
	rest := lower[loc[1]:]
	return strings.HasPrefix(rest, "<") || (len(rest) > 0 && ((rest[0] >= 'a' && rest[0] <= 'z') || (rest[0] >= 'A' && rest[0] <= 'Z') || rest[0] == '_'))
}
