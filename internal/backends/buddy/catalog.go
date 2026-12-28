package buddy

import (
	"strings"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

// catalogRow 是内置目录的一行：
// ID、显示名、积分倍率（0 表示官方标注为免费或未标注）、上下文长度、最大输出、是否支持工具调用、是否支持图片输入。
type catalogRow struct {
	id            string
	name          string
	credits       float64
	contextWindow int
	maxOutput     int
	tools         bool
	images        bool
	// defaultReasoning 是官方标注的默认推理档位，空表示官方没有为该模型标注档位。
	defaultReasoning string
	// efforts 是官方为该模型限定的可用档位，为空表示不限定。
	efforts []string
}

// reasoningEfforts 是官方客户端认可的推理档位，从低到高排列；模型没有限定可用档位时六档都可选。
var reasoningEfforts = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

// reasoningAliases 把网关里其他后端的档位写法换算成官方客户端的档位。
var reasoningAliases = map[string]string{"light": "low", "lite": "low", "extra_high": "xhigh", "ultra": "max"}

// builtinCatalog 是官方 WorkBuddy 模型选择器里的对话模型目录。
// WorkBuddy 没有拉取模型列表的上游接口：客户端用账号令牌从 /v3/config 取产品配置，
// 选择器里出现的模型就是其中 agents[name=cli].models 这一份（其余条目供子智能体、补全、画图、视频等使用）。
// 这里照搬 2026-12-24 取到的远程配置里的选择器列表，顺序与官方一致，倍率、上下文、最大输出、推理档位取自同一份配置。
var builtinCatalog = []catalogRow{
	{"fast-model", "快速", 0.15, 300000, 48000, true, true, "medium", nil},
	{"balanced-model", "均衡", 0.50, 300000, 48000, true, true, "medium", nil},
	{"deep-model", "极致", 1.00, 300000, 48000, true, true, "medium", nil},
	{"hy4std", "Hy4", 0.29, 960000, 64000, true, true, "high", effortsHighOnly},
	{"hy4.1-flash", "Hy4.1 flash", 0.00, 960000, 64000, true, true, "high", effortsHighOnly},
	{"hy4.1-flash-paid", "Hy4.1 flash（付费线）", 0.03, 960000, 64000, true, true, "high", effortsHighOnly},
	{"deepseek-v4.1-flash", "DeepSeek-V4.1-Flash", 0.11, 1000000, 128000, true, true, "high", effortsLowHighMax},
	{"kimi-k3.2-flash", "Kimi-K3.2-Flash", 0.10, 1000000, 128000, true, true, "high", effortsNoMinimal},
	{"minimax-m4", "MiniMax-M4", 0.35, 1000000, 128000, true, true, "high", effortsNoMinimal},
	{"qwen4-max", "Qwen4-Max", 0.53, 1000000, 128000, true, true, "high", effortsLowHighXhigh},
	{"minimax-m4-highspeed", "MiniMax-M4-Highspeed", 0.70, 1000000, 128000, true, true, "high", effortsNoMinimal},
	{"glm-5.4", "GLM-5.4", 0.69, 1000000, 32768, true, true, "high", effortsLowHighMax},
	{"glm-5.3", "GLM-5.3", 0.69, 1000000, 64000, true, true, "high", effortsLowHighMax},
	{"glm-5.3-flash", "GLM-5.3-Flash", 0.08, 1000000, 131072, true, true, "high", effortsLowHighMax},
	{"glm-5.2", "GLM-5.2", 0.79, 1000000, 64000, true, true, "high", effortsHighXhigh},
	{"space-bunny", "Space-Bunny", 0.08, 1000000, 128000, true, true, "max", effortsNoMinimal},
	{"minimax-m3.1-flash", "MiniMax-M3.1-Flash", 0.08, 1000000, 128000, true, true, "max", effortsNoMinimal},
	{"kimi-k3.1-pro", "Kimi-K3.1-Pro", 0.97, 1000000, 32000, true, true, "high", effortsLowHighMax},
	{"kimi-k3-1", "Kimi-K3", 1.62, 1000000, 32000, true, true, "high", effortsLowHighMax},
	{"kimi-k2.8-preview", "Kimi-K2.8-Preview", 0.77, 1000000, 64000, true, true, "high", effortsLowHighMax},
	{"deepseek-v4-pro", "DeepSeek-V4-Pro", 0.51, 1000000, 128000, true, true, "high", effortsHighXhigh},
	{"step-5", "Step-5", 0.33, 1000000, 64000, true, true, "high", effortsNoMinimal},
	{"mimo-v2.6-pro", "Xiaomi MiMo-V2.6-Pro", 0.13, 1000000, 128000, true, true, "high", nil},
}

// 官方为模型限定的可用档位，相同的列表在多个模型间复用。
var (
	effortsHighOnly     = []string{"high"}
	effortsLowHighMax   = []string{"low", "high", "max"}
	effortsLowHighXhigh = []string{"low", "high", "xhigh"}
	effortsHighXhigh    = []string{"high", "xhigh"}
	effortsNoMinimal    = []string{"low", "medium", "high", "xhigh", "max"}
)

func (row catalogRow) toModel() model.Model {
	out := model.Model{
		ID: row.id, Name: row.name, Provider: providerID,
		ContextWindow: row.contextWindow, MaxContext: row.contextWindow, MaxOutput: row.maxOutput,
		ToolsSupported: row.tools, Multimodal: row.images,
	}
	if levels := row.reasoningLevels(); len(levels) > 0 {
		out.ReasoningLevels = levels
		out.DefaultReasoningLevel = clampReasoning(row.defaultReasoning, levels)
	}
	if row.contextWindow > row.maxOutput {
		out.PromptMaxTokens = row.contextWindow - row.maxOutput
	}
	// 倍率 0 表示官方标注免费，同样下发 usage_cost，让管理台显示为 0 而不是空白。
	cost := row.credits
	out.UsageCost = &cost
	return out
}

// reasoningLevels 返回模型可选的推理档位：官方有限定时用限定的列表，否则六档都可选；没有标注档位时返回空。
func (row catalogRow) reasoningLevels() []string {
	if row.defaultReasoning == "" {
		return nil
	}
	if len(row.efforts) > 0 {
		return append([]string(nil), row.efforts...)
	}
	return append([]string(nil), reasoningEfforts...)
}

// builtinModels 按模型 ID 索引内置目录，供请求前收敛推理档位使用。
var builtinModels = func() map[string]catalogRow {
	out := make(map[string]catalogRow, len(builtinCatalog))
	for _, row := range builtinCatalog {
		out[row.id] = row
	}
	return out
}()

// reasoningIndex 返回档位在官方档位里的序号，无法识别时返回 -1。
func reasoningIndex(level string) int {
	for i, item := range reasoningEfforts {
		if item == level {
			return i
		}
	}
	return -1
}

// clampReasoning 把档位收敛到模型支持的范围内，做法与官方客户端一致：取不高于它的最近一档，没有更低的档位时取最低一档。
func clampReasoning(level string, levels []string) string {
	for _, item := range levels {
		if item == level {
			return level
		}
	}
	for i := reasoningIndex(level) - 1; i >= 0; i-- {
		for _, item := range levels {
			if item == reasoningEfforts[i] {
				return item
			}
		}
	}
	return levels[0]
}

// reasoningEffortFor 把客户端传来的推理档位换成发给上游的值：内置模型收敛到官方限定的范围内。
// 无法识别的值不传，由上游按模型默认处理；手填的模型原样透传。
func reasoningEffortFor(modelName, requested string) string {
	requested = strings.ToLower(strings.TrimSpace(requested))
	if alias, ok := reasoningAliases[requested]; ok {
		requested = alias
	}
	if reasoningIndex(requested) < 0 {
		return ""
	}
	row, ok := builtinModels[modelName]
	if !ok || row.defaultReasoning == "" {
		return requested
	}
	return clampReasoning(requested, row.reasoningLevels())
}

// mergeCatalog 把管理后台手填的模型并入内置目录：
// 内置目录在前并保持官方顺序，手填且不在目录里的模型按填写顺序追加在后。
func mergeCatalog(configured []model.Model) []model.Model {
	out := make([]model.Model, 0, len(builtinCatalog)+len(configured))
	seen := make(map[string]bool, len(builtinCatalog)+len(configured))
	for _, row := range builtinCatalog {
		out = append(out, row.toModel())
		seen[row.id] = true
	}
	for _, item := range configured {
		if seen[item.ID] {
			continue
		}
		seen[item.ID] = true
		out = append(out, item)
	}
	return out
}
