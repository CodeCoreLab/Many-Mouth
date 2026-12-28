package account

import (
	"encoding/hex"
	"strings"
)

// 官方 CLI 对话请求里确认过的固定取值。
const (
	// DefaultAgentIntent 是会话未指定模式时的代理意图。
	DefaultAgentIntent = "craft"
	// DefaultAgentRuntime 是 WorkBuddy 主会话默认的代理运行时。
	DefaultAgentRuntime = "local-agent"
	// DefaultCodeBuddyAgentRuntime 是 CodeBuddy 主会话默认的代理运行时。
	DefaultCodeBuddyAgentRuntime = "other"
	// DefaultAgentType 是主会话（非子代理、非团队）的代理类型。
	DefaultAgentType = "main"
	// DefaultAuxiliaryAgentType 是辅助请求（如标题生成）的代理类型。
	DefaultAuxiliaryAgentType = "auxiliary"
	// DefaultAgentCore 是 CLI 的代理内核。
	DefaultAgentCore = "agent-cli"
	// DefaultAgentPurpose 是默认的代理用途。
	DefaultAgentPurpose = "conversation"
	// DefaultAuxiliaryAgentPurpose 是辅助请求的代理用途。
	DefaultAuxiliaryAgentPurpose = "conversation_topic"
	// DefaultFeatureModule 是 WorkBuddy 主会话默认的功能模块标识。
	DefaultFeatureModule = "local-task"
	// DefaultPrivateData 是对话请求默认的私有数据标记。
	DefaultPrivateData = "false"
	// DefaultIDEType / DefaultIDEName 是桌面端下发给 CLI 的客户端标识。
	DefaultIDEType = "WorkBuddy"
	DefaultIDEName = "WorkBuddy"
	// DefaultLanguage 是桌面端的默认语言头。
	DefaultLanguage = "zh-CN"
	// DefaultTokenSource 是 X-Userinfo 里 token_source 的默认取值。
	DefaultTokenSource = "bearer"
	// DefaultRequestedWith 是官方网关请求的 X-Requested-With 取值。
	DefaultRequestedWith = "XMLHttpRequest"
)

// ChatHeadersInput 是官方对话接口请求头的输入。
type ChatHeadersInput struct {
	AccessToken        string
	UID                string
	UIN                string
	EnterpriseID       string
	Domain             string
	DepartmentFullName string
	IDSource           string
	AuthMethod         string
	TokenSource        string
	// Model 保留给调用方传递模型名；官方对话请求不再发送 X-Model-ID（仅 MCP 代理按需使用）。
	Model string
	// AccountID 是上游账号 ID：默认会话头按账号混入派生，保证 failover 换号时不复用同一会话标识。
	AccountID string
	// ConversationID 是下游带来的会话标识，用来派生稳定的 X-Conversation-ID；留空时每次请求生成新的会话标识。
	ConversationID string
	// ParentConversationID 是父会话标识；仅在显式提供且不等于当前会话时发送。
	ParentConversationID string
	// FeatureModule 覆盖默认的 X-Feature-Module 取值。
	FeatureModule string
	// Auxiliary 标记辅助请求（如会话标题生成）：使用辅助用途，不发根请求 ID。
	Auxiliary bool
	// Compaction / ContextCompacted 仅在压缩场景由调用方提供；非空时才发送。
	Compaction       string
	ContextCompacted string
	// 以下字段可覆盖动态默认取值。
	AgentRuntime string
	AgentType    string
	AgentPurpose string
	AgentIntent  string
	PrivateData  string
}

// ChatHeaders 按官方顺序构造对话请求头：调用方头 → Authorization → 身份头 → 会话/追踪头。
// 只写名称与取值都在官方客户端里确认过的头；设备令牌由传输层按来源决定是否附带，不在这里加。
func (c *Client) ChatHeaders(in ChatHeadersInput) []Header {
	kind := c.PlatformKind()
	out := make([]Header, 0, 48)
	add := func(name, value string) {
		if value != "" {
			out = append(out, Header{Name: name, Value: value})
		}
	}
	// 1. 调用方头：内容协商、客户端标识与代理意图。
	out = append(out,
		Header{Name: "Content-Type", Value: "application/json"},
		Header{Name: "Accept", Value: "application/json"},
	)
	add("User-Agent", c.chatUserAgent())
	add(headerIDEType, c.cfg.IDEType)
	add(headerIDEName, c.cfg.IDEName)
	add(headerIDEVersion, c.cfg.IDEVersion)
	add(headerProduct, c.cfg.Product)
	clientVersion, clientProduct := c.cfg.ClientVersion, c.cfg.ClientProduct
	if kind == PlatformCodeBuddy {
		// CodeBuddy 对话由 CLI 发起，客户端版本与产品标识与后端非对话请求不同。
		clientVersion, clientProduct = DefaultCodeBuddyChatClientVersion, DefaultCodeBuddyChatClientProduct
	}
	add(headerClientVersion, clientVersion)
	add(headerClientPlatform, c.clientPlatform())
	add(headerClientProduct, clientProduct)

	agentIntent, agentPurpose, agentRuntime, agentType, agentCore := DefaultAgentIntent, DefaultAgentPurpose, DefaultAgentRuntime, DefaultAgentType, DefaultAgentCore
	featureModule, privateData := DefaultFeatureModule, DefaultPrivateData
	if kind == PlatformCodeBuddy {
		agentRuntime = DefaultCodeBuddyAgentRuntime
		featureModule = ""
	}
	if in.Auxiliary {
		agentType = DefaultAuxiliaryAgentType
		agentPurpose = DefaultAuxiliaryAgentPurpose
		featureModule = ""
	}
	if v := strings.TrimSpace(in.AgentIntent); v != "" {
		agentIntent = v
	}
	if v := strings.TrimSpace(in.AgentPurpose); v != "" {
		agentPurpose = v
	}
	if v := strings.TrimSpace(in.AgentRuntime); v != "" {
		agentRuntime = v
	}
	if v := strings.TrimSpace(in.AgentType); v != "" {
		agentType = v
	}
	if v := strings.TrimSpace(in.FeatureModule); v != "" {
		featureModule = v
	}
	if v := strings.TrimSpace(in.PrivateData); v != "" {
		privateData = v
	}
	add(headerAgentIntent, agentIntent)
	add(headerAgentPurpose, agentPurpose)
	add(headerAgentRuntime, agentRuntime)
	add(headerAgentType, agentType)
	add(headerAgentCore, agentCore)
	// 2. 访问令牌。
	add("Authorization", "Bearer "+strings.TrimSpace(in.AccessToken))
	// 3. 身份头：账号与企业 ID，企业 ID 同时作为租户 ID；补充部门、Userinfo 与认证方式。
	add(headerUserID, strings.TrimSpace(in.UID))
	if enterprise := strings.TrimSpace(in.EnterpriseID); enterprise != "" {
		add(headerEnterpriseID, enterprise)
		add(headerTenantID, enterprise)
	}
	add(headerDepartmentInfo, strings.TrimSpace(in.DepartmentFullName))
	add(headerDomain, firstNonEmpty(in.Domain, c.domain))
	authMethod := strings.TrimSpace(in.AuthMethod)
	if authMethod == "" {
		authMethod = DefaultTokenSource
	}
	add(headerUserinfo, encodeUserinfo(in.UID, in.UIN, firstNonEmpty(strings.TrimSpace(in.TokenSource), authMethod)))
	add(headerAuthMethod, authMethod)

	// 4. 会话与追踪头。
	conversationID := strings.TrimSpace(in.ConversationID)
	// 会话 id 由调用方按账号隔离后传入，原样使用。
	if !isSafeHeaderValue(conversationID) {
		conversationID = newUUID()
	}
	add(headerConversationID, conversationID)
	// 官方动态语义：Request-ID == Conversation-Message-ID，Conversation-Request-ID 独立，
	// 主请求的 Root-Request-ID 等于 Conversation-Request-ID，辅助请求不发 Root；
	// 请求级标识全部按请求随机。
	messageID := DialogEgressRandomHex32()
	convRequestID := DialogEgressRandomHex32()
	for convRequestID == messageID {
		convRequestID = DialogEgressRandomHex32()
	}
	add(headerConversationRequestID, convRequestID)
	add(headerConversationMessageID, messageID)
	add(headerRequestID, messageID)
	if !in.Auxiliary {
		add(headerRootRequestID, convRequestID)
	}
	// 父会话与压缩标记只在显式提供时发送。
	if parent := strings.TrimSpace(in.ParentConversationID); parent != "" {
		if parent != conversationID && isSafeHeaderValue(parent) {
			add(headerParentConvID, parent)
		}
	}
	add(headerCompaction, strings.TrimSpace(in.Compaction))
	add(headerContextCompacted, strings.TrimSpace(in.ContextCompacted))
	// CodeBuddy 主/辅请求都会显式发送空的 X-Feature-Module；WorkBuddy 主请求为 local-task。
	out = append(out, Header{Name: headerFeatureModule, Value: featureModule})
	add(headerPrivateData, privateData)
	if kind == PlatformCodeBuddy {
		add(headerRequestedWith, DefaultRequestedWith)
	}
	// 追踪标识每请求随机，b3 为 4 段且父 span 非全零。
	traceID, spanID, parentSpanID := DialogEgressTraceIDs()
	add("traceparent", "00-"+traceID+"-"+spanID+"-01")
	add("b3", traceID+"-"+spanID+"-1-"+parentSpanID)
	add("X-B3-TraceId", traceID)
	add("X-B3-ParentSpanId", parentSpanID)
	add("X-B3-SpanId", spanID)
	add("X-B3-Sampled", "1")
	add("X-Trace-ID", traceID)
	return out
}

// formatUUID 把 16 字节排成 8-4-4-4-12 的写法。
func formatUUID(raw []byte) string {
	hexed := hex.EncodeToString(raw)
	return hexed[0:8] + "-" + hexed[8:12] + "-" + hexed[12:16] + "-" + hexed[16:20] + "-" + hexed[20:32]
}
