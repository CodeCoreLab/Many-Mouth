package model

// ResolvedModel 是后端模型目录解析后的路由结果，供网关做模型归一化、通道判断与元数据输出。
// 原 trae/upstream.ResolvedModel 的类型别名指向这里，避免 core 反向依赖具体后端。
type ResolvedModel struct {
	ConfigName      string
	ModelName       string
	RawChatFunction string
	ConfigSource    int
	Endpoint        string
	Channel         string
	AgentType       string
	Web             bool
	MaxModeApplied  bool
	Entry           map[string]any
}

// MediaImageInput 是图片生成请求的统一入参。
type MediaImageInput struct {
	Prompt         string
	Size           string
	Watermark      bool
	ReferenceIDs   []string
	APIKeyID       string
	IdempotencyKey string
}

// MediaVideoInput 是视频生成请求的统一入参。
type MediaVideoInput struct {
	Prompt         string
	Resolution     string
	Ratio          string
	Duration       int
	Watermark      bool
	ImageIDs       []string
	VideoID        string
	APIKeyID       string
	IdempotencyKey string
}

// 媒体任务终态。
const (
	MediaStatusSucceeded = "succeeded"
	MediaStatusFailed    = "failed"
)

// NativeSessionInfo 是原生会话摘要（/v1/sessions 输出）。
type NativeSessionInfo struct {
	ConversationID  string
	Protocol        string
	ContextID       string
	UserMessageID   string
	PendingTools    []string
	HistoryIDCount  int
	HistoryCount    int
	AfterCompaction bool
	AccountID       string
	UpdatedAt       int64
}

// SessionUsage 是文本通道会话账单回查结果。
type SessionUsage struct {
	InputTokens  int
	OutputTokens int
	CachedTokens int
	Credits      float64
}
