package config

import (
	"encoding/json"
	"os"
	"strings"
	"unicode"
)

// NativeAvailableToolsEnv 是可通过环境变量（或 .env）覆盖 available_tool_list 的键。
const NativeAvailableToolsEnv = "TRAE_MOUTH_NATIVE_AVAILABLE_TOOLS"

// MinAvailableToolCount 是上游风控对 available_tool_list 数量的下限（少于 10 项 403 U002）。
const MinAvailableToolCount = 10

// DefaultNativeAvailableToolList 是默认写入 available_tool_list 的 10 个冷门内置工具名：
// 只用于过上游「>=10 项」数量门槛，刻意避开 Shell/Read/Write/Edit/Glob/Grep 等高频编码工具，
// 防止模型绕过客户端声明的工具去调上游内置工具（2026-12-30 真机实测验证）。
var DefaultNativeAvailableToolList = []string{
	"browser_handle_dialog", "browser_console_messages", "ListMcpResourceTemplates",
	"ListMcpResources", "ReadMcpResource", "ExternalMemory", "list_archived_sessions",
	"set_session_archived", "browser_highlight", "browser_lock",
}

// ParseToolNameList 解析工具名列表，兼容 JSON 数组与逗号/分号/空白分隔文本。
func ParseToolNameList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var fromJSON []string
	if strings.HasPrefix(raw, "[") && json.Unmarshal([]byte(raw), &fromJSON) == nil {
		return dedupeToolNames(fromJSON)
	}
	return dedupeToolNames(strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '，' || r == ';' || unicode.IsSpace(r)
	}))
}

func dedupeToolNames(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, name := range in {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

// FormatToolNameList 把工具名列表规范成逗号分隔字符串；无法解析时原样返回空串。
func FormatToolNameList(names []string) string {
	return strings.Join(dedupeToolNames(names), ",")
}

// NormalizeAvailableToolBase 保证基础清单不少于 MinAvailableToolCount 项：
// 自定义项保留在前，不足部分用默认冷门名单补齐（默认名单自身 10 项互不相同，补齐后必 >=10）。
func NormalizeAvailableToolBase(names []string) []string {
	out := dedupeToolNames(names)
	if len(out) == 0 {
		return append([]string(nil), DefaultNativeAvailableToolList...)
	}
	seen := make(map[string]bool, len(out))
	for _, name := range out {
		seen[name] = true
	}
	for _, name := range DefaultNativeAvailableToolList {
		if len(out) >= MinAvailableToolCount {
			break
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// ResolveNativeAvailableTools 按三层来源解析基础名单：设置项（DB/接口） > 环境变量 > 代码默认值。
func ResolveNativeAvailableTools(settingValue string) []string {
	if names := ParseToolNameList(settingValue); len(names) > 0 {
		return NormalizeAvailableToolBase(names)
	}
	if names := ParseToolNameList(os.Getenv(NativeAvailableToolsEnv)); len(names) > 0 {
		return NormalizeAvailableToolBase(names)
	}
	return NormalizeAvailableToolBase(nil)
}
