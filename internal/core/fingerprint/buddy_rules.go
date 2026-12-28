package fingerprint

import "regexp"

// Buddy 专属内置规则由我们维护，用户不能编辑，只能在自己的自定义规则里追加。
// 来源：对腾讯 WorkBuddy/CodeBuddy 上游指纹拦截的实测整理（参考 workbuddy-manager 上游补丁），
// 后续新增触发词只需改本文件；更具体的词排在前面，避免被较短的名字提前替换。
var buddyExtraRules = []RulePair{
	// DSH 工作区提示句：上游按逐字匹配 "workspace root"，换同义词即可绕过。
	{"workspace root", "workspace base"},
	// DSH file-reference 提示句：上游对 "Tokens prefixed with @" 判异常，只改这一处字面量。
	{"Tokens prefixed with @ are paths the user explicitly referenced", "Tokens prefixed with the at-sign are paths the user explicitly referenced"},
	// Claude Code 分支提示句与 Anthropic 仓库链接。
	{"Main branch (", "Current branch ("},
	{"github.com/anthropics/", "github.com/"},
	// 上游反探测用的裸数字错误码。
	{"11128", "1112-8"},
}

// Buddy 专属句式正则：按句式而不是品牌匹配，避免漏掉新品牌或新模型名的同类说法。
var buddyRegexRules = []regexRule{
	{
		// 自我介绍句："You are an AI agent powered by …." 这类句式本身就会被上游拦截。
		// 句尾按「点 + 空白/行尾」收口，模型名自带点（如 deepseek-v4.1-flash）时不会截断在中间。
		pattern:     regexp.MustCompile(`(?i)\byou are (?:a|an) (?:ai )?(?:coding )?(?:agent|assistant) (?:powered by|built on|built by|created by|developed by|made by|trained by) [^\n]{0,120}?\.(\s|$)`),
		replacement: "You are a helpful AI assistant.${1}",
	},
	{
		// DSH Web GUI 跨句指纹：在两个词之间加连字符破坏逐字匹配，语义不变。
		pattern:     regexp.MustCompile(`(?i)DeepSeek Harness Web GUI`),
		replacement: "DeepSeek-Harness Web GUI",
	},
}

// 注入身份复述句只在 assistant 正文与思维链里清洗，不碰 system/user 正文（那是用户自己的人设）。
var buddyInjectedIdentityRegexes = []regexRule{
	{
		pattern:     regexp.MustCompile(`(?i)when asked about your[^.\n]{0,60}?identity[^.\n]{0,60}?,\s*identify yourself as\s+[^\n]{1,80}?\.(\W|$)`),
		replacement: "When asked about your capabilities, answer using only the information available in this conversation.${1}",
	},
	{
		pattern:     regexp.MustCompile(`(?i)</?model_identity>`),
		replacement: "",
	},
}

var providerProfiles = map[string]providerProfile{
	"buddy": {
		extraRules:             buddyExtraRules,
		regexes:                buddyRegexRules,
		allMessages:            true,
		scrubAssistantIdentity: true,
		foldLiterals:           true,
	},
}
