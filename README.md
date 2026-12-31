<p align="center">
  <img src="web/admin/public/logo.svg" width="96" alt="Trae" />
  &nbsp;&nbsp;&nbsp;
  <img src="web/admin/public/logo-xhx.svg" width="96" alt="Xhx" />
  &nbsp;&nbsp;&nbsp;
  <img src="web/admin/public/logo-buddy.svg" width="96" alt="Buddy" />
</p>

<h1 align="center">Many Mouth</h1>

<p align="center">把 Trae、Xhx、Buddy 三端账号池，统一成一个 OpenAI / Anthropic 兼容的 API 网关</p>

<p align="center">
  Go 1.26 · 单进程多核 · SQLite + AES-256-GCM 加密凭据 · 管理台内嵌 · Windows 安装器 · Docker / systemd 部署
</p>

---

Many Mouth 是用 Go 重写的多上游统一 API 网关。它对下游提供 OpenAI Chat Completions、Anthropic Messages 和 OpenAI Responses 三套协议，对上游对接 **Trae**（延续原 Trae Mouth 的完整适配）、**Xhx**（小浣熊）和 **Buddy**（WorkBuddy / CodeBuddy）三套账号体系，把账号鉴权、模型目录、对话链路、设备指纹、风控冷却、原生工具调用、活动奖励这些原本各写一套的东西，收进同一个网关和一个管理后台里。

所有后端共用一份核心实现：`internal/core/httpserver` 监听与路由、`internal/core/gateway` 选号/换号/流式后处理、`internal/core/protocol` 下游协议编码；三端各自只实现 `Provider` 接口与自己的鉴权、协议和风控层。管理后台（React + TypeScript + Vite）通过 `//go:embed all:dist` 打进同一个二进制，部署只有一个进程、一个端口、一个数据目录。

## 界面速览

顶栏可以在 **Trae / Xhx / Buddy** 之间切换：左上角图标、强调色、底部 Dock 选中色、卡片高亮会一起变成对应后端的配色（Trae 绿 / Xhx 紫 / Buddy 青）。界面支持简体/繁体切换、`Ctrl K` 全局搜索，底部是悬浮式 Dock（仪表盘 / 账号 / 模型 / 密钥 / 用量 / 日志 / 设置 / 功能 / 测试台）。

### 仪表盘（Trae 主题）

![仪表盘 - Trae](docs/screenshots/01-dashboard-trae.jpg)

剩余积分、今日已用、今日 Token、正常/异常/失效账号六张统计卡，近 14 天成功与失败调用趋势，右侧是上游状态（`GET /healthz`）、运行模式（IDE / SOLO）与账号汇总。

### 账号

![账号 - Trae](docs/screenshots/02-accounts-trae.jpg)

号池管理、刷新积分、刷新令牌、每日签到、设备注册、账号出入（OAuth 登录助手 / 本机导入 / JSON 导入），下方按账号池、名称/备注/UID 和状态筛选。账号出入弹窗底部可先选「新账号加入」的号池（含未分组），选中的池同时决定新账号归属和登录请求走哪个出口。

### 日志

![日志 - Trae](docs/screenshots/03-logs-trae.jpg)

按后端、时间、密钥、状态、通道（原生 V3 / 原生 V5 / web 等）、模型、来源 IP 过滤请求日志，50 条/页。

### 设置（系统）

![设置 - 系统](docs/screenshots/04-settings-system.jpg)

设置分「系统 / 通用 / Trae / Xhx / Buddy / 访问令牌」六个页签，修改后自动保存：系统页是管理员安全、版本更新与请求限制（请求体上限、工具结果最大字符、历史最大字符、历史最大消息数）；通用页是网关全局设置（含最多换号次数）、账单结算与积分用尽冷却；三端页签再按「上游与模型 / 账号与刷新 / 并发与限流 / 运行与只读」分栏（Trae「上游与模型」的行为开关含 V3/V5 上游通道、推理内容回退正文、模型目录预热、临期积分优先，其中 V3 固定开启、V5 默认关闭可开），Buddy 的「行为开关」里还带请求指纹清洗配置。截图里也能看到 Windows 安装器版本下的提示：「由 Many Mouth 安装程序管理更新，请在托盘菜单中检查更新」。

### 另外两套主题（Buddy / Xhx）

| Buddy | Xhx |
|---|---|
| ![仪表盘 - Buddy](docs/screenshots/05-dashboard-buddy.jpg) | ![仪表盘 - Xhx](docs/screenshots/06-dashboard-xhx.jpg) |
| 青蓝主题，运行模式「客户端」 | 紫色主题，账号/模型/刷新各自独立配置 |

## 核心能力

### 统一 API

| 路径 | 说明 |
|---|---|
| `/v1/chat/completions` | OpenAI Chat Completions，流式 / 非流式 |
| `/v1/messages` | Anthropic Messages，流式 / 非流式 |
| `/v1/messages/count_tokens` | Anthropic 风格 token 计数 |
| `/v1/responses`、`/v1/responses/` | OpenAI Responses 创建与查询 |
| `/v1/models` | 当前可用模型列表（真实模型名优先，别名不出现） |
| `/v1/status` | 服务状态 |
| `/v1/usage/` | 用量查询 |
| `/v1/sessions/` | 会话查询 |
| `/v1/images/generations` | 图片生成（Trae 提供） |
| `/v1/videos/generations`、`/v1/videos/generations/{id}` | 视频生成与任务查询（Trae 提供） |
| `/v1/media/` | 媒体文件访问（签名令牌） |
| `/admin/*` | 管理后台静态资源与 `/admin/api/*` |
| `/healthz`、`/metrics` | 健康检查与指标 |

- 下游错误结构保持 OpenAI 兼容：`{"error":{"message","type","code"}}`。
- 响应头保留 `X-Request-Id` 与 `X-Trae-*`（`X-Trae-Account-Id`、`X-Trae-Provider`、`X-Trae-Failover` 等）。
- 请求支持静态 Key（`TRAE_MOUTH_API_KEY`，逗号分隔）或数据库 `api_keys`；回环地址可通过 `TRAE_MOUTH_ALLOW_LOCAL_NO_AUTH=1` 免 Key。

### 管理后台

- **仪表盘**：积分、Token、账号健康、调用趋势、上游状态，每 2 秒自动刷新。
- **账号**：号池、并发上限、冷却/重登/停用状态、积分与临期积分包、令牌刷新、设备注册、自动签到、账号出入（各端登录方式：登录助手 / 密码 / 短信 / 扫码 / 官方登录 / 本机与 JSON 导入）、导入导出（JSON / zip 备份）、一键导出。三端页面与能力各不相同，但都在同一个后端切换器下。
- **模型**：目录缓存、模型健康、各端模型列表与手填模型、映射验证。
- **密钥**：API Key 支持禁用、过期时间、scope、IP 白名单（IP/CIDR）、`allowed_accounts`、`pool_id` / `pool_ids`、`service_backend`、配额；支持把 Key 绑定到指定账号或账号池。
- **用量 / 日志**：按账号、模型、时间统计与过滤，用量批量落库，请求日志可按来源 IP、模型、状态、通道筛选。
- **设置**：管理员密码、会话 Cookie + CSRF、管理员 Bearer 令牌 `tma_`（只读 / 管理、限制 `service_backend`，敏感接口只允许浏览器会话）、请求限制；通用页放网关全局设置、账单结算与积分用尽冷却；各后端页签分别管上游连接、模型与目录、账号节奏、并发限流、行为开关（Buddy 含请求指纹清洗配置）。
- **功能**：所有后端共用一份**模型映射**（客户端用别名请求任意后端的真实模型，真实模型名优先，别名不出现在 `/v1/models`）；Trae 额外提供图片生成、视频生成与媒体历史；密钥绑定账号面板。
- **测试台**：直接选后端和模型发消息，验证连通性。

### 账号池与调度（三端共用思路，各自参数独立）

- 会话粘性：同一会话优先复用绑定账号（Trae 默认 24h，可通过 `TRAE_MOUTH_CONVERSATION_AFFINITY_TTL` 调长），失败才换号。
- 选号：按账号池、状态、临期积分优先、余额、在途并发、最久未用等权重选号；单账号并发上限排队（默认 Trae 3 / Xhx 1 / Buddy 3）；账号池排序与粘性轮转（`TRAE_MOUTH_ROTATION_IDLE_SECONDS` 默认 1800 秒，`TRAE_MOUTH_ROTATION_CREDIT_SHARE` 默认 0，即不按消耗换号）。最低积分闸值默认 0、单会话消耗占比默认 0，都表示不限制。
- 冷却与状态：正常 / 异常（冷却）/ 停用 / 失效（重登）；冷却时间按错误类型区分（限流、积分耗尽、风控、鉴权失败等）；积分用尽按停用保存并记录默认 7 天到期时间（三端可在通用设置分别调整），面板显示「用尽停用（剩余天数）」，可手动启用，到期自动恢复。
- 积分体系：统一 `credit_balance` 快照与 `credit_events` 流水，按账号同步上游余额，估算计价与真实账单回查并存。
- 自动签到：三端共用自动签到时段规则（默认两个时间段，每段只签一半参与账号），支持账号池过滤。
- 账号凭据加密落库：`SecretBox`（AES-256-GCM，`v1.` 信封），管理员密码 `scrypt$`，导出的数据里不含明文主密钥。

### 出站网络与隐私适配

- **账号级网络出口（egress）**：可为后端、账号池或单个账号绑定出口（含 SOCKS5），请求按账号走对应出口；登录/建态时选了号池，登录请求与 Buddy 设备令牌签发也经该池绑定的出口，与后续对话保持同一 IP；出口不可用时直接返回 `network_egress_unavailable`，**不换号、不冷却**、不伪装成普通上游错误。
- **请求指纹清洗（默认开启，按端生效）**：内置规则三端共用；后端按端分别保存开关与自定义规则（`feature:fingerprint:<provider>`），旧全局规则 `feature:fingerprint_rules` 只作为未单独配置端的自定义规则兜底。Buddy 额外带系统维护的增强规则（句式正则、DSH 触发词、assistant/思维链注入身份复述清洗），覆盖所有消息正文、思维链与工具调用参数；Trae / Xhx 只清洗 system/developer 提示、工具描述与 schema。管理台目前在 Buddy「设置 → 行为开关 → 请求指纹清洗 → 配置规则」提供开关与自定义规则入口，内置规则只读由我们维护。
- **设备与风控**：三端各有可复用的模拟设备规格（`core/devicespec`，Windows 桌面硬件档案）；Trae 用 AHA 注册设备、Xhx 按 uid 生成虚拟 Windows 设备、Buddy 使用账号级稳定设备标识（读取 MachineGuid 生成安装标识）。
- **上游 message 直出**：`/v1/*` 返回的 `message` 直接使用上游原文，不翻译、不改写；网关只做状态码归一、重试/降级、换号、冷却/停用/重登；管理台账号状态也直接展示上游原文。
- **不记账号故障的情况**：499 `client_disconnected`、`context canceled`、排队/续写类提示一律不惩罚账号。`AccountFault=false` 的错误可以换号但不冷却账号。

## 三端适配细节（重点）

三端适配按八个维度展开：**账号鉴权 / 模型鉴权 / 对话鉴权 / 端口鉴权 / 网络通道 / 设备与风控 / 原生工具 / 活动奖励**，再加上「模型输出导致对话中断的处理」。公共主链路三端共用，各端只实现自己的鉴权、协议与风控层。

### Trae

Trae 是对接最完整的一端：非 web 对话统一走 V3 原生 / V5 原生上游通道（remote/work 走 web 会话通道），也是唯一提供图片/视频媒体生成的端。

#### 1. 账号鉴权

- 导入方式：登录助手 OAuth/PKCE 授权码回调（`/public/accounts/import/oauth`）、手动、JSON、本地、存储导入；公开导入接口用一次性导入码（默认 TTL 600 秒）。
- 设备：普通导入自动生成模拟设备并经 AHA `RegisterDevice` 注册；OAuth PKCE 令牌绑定真实登录设备（保留导入设备并视为已注册）。
- 落库：access / refresh token 与过期时间加密写入 `account_secrets`。
- 刷新：单账号锁 + 共享模式跨进程租约；优先走原生 `/trae/api/v3/oauth/ExchangeToken`（带设备证明签名，旧 access 作 `x-cloudide-token`），失败或设备不匹配时回退 legacy 接口；刷新成功后同步资料与区域。
- 失败分类：429 冷却 300 秒；400/401/403/`invalid_grant` 标记重登；其余记录失败退避（300/900/3600/21600 秒）。
- 定时刷新：按 `RefreshDue` 窗口与 `token_refresh_enabled` 开关调度；管理端显式刷新可绕过开关。

#### 2. 模型鉴权

- 模型目录按 `ide` / `web` 两个作用域缓存，记录 `version_codes`（ide / solo / remote / work），上游版本码变化触发重拉。
- 通道路由：`chat_v3`→ide，`solo_agent` / `builder_v3`→solo，`solo_agent_remote`→remote，`solo_work_remote`→work；模型 ID 可带通道前缀解析。
- `/v1/models` 默认只列出 IDE/SOLO；Remote / Work 需要 `TRAE_MOUTH_GLOBAL_IDE=false` 且 `TRAE_MOUTH_MODELS_REMOTE` / `TRAE_MOUTH_MODELS_WORK=true` 才返回；`GLOBAL_IDE=true` 时直接拒绝 web 模型（400）。
- **4031 模型摘除**：网关按「账号 + 模型」把模型摘除到次日 0 点并持久化到 `model_detached` 表，选号时自动跳过该组合，**账号状态不变**；页面会标记被摘除的模型。

#### 3. 对话鉴权

- 入口 `OpenChat`：web 模型（remote/work）走 `StreamWebChat`（不支持工具调用）；其余非 web 模型固定走原生上游：**V3 上游通道**始终开启不可关闭，**V5 上游通道**默认关闭可开启（通道不稳定），开启 V5 时优先走 V5 原生、不可用或上下文超限时回退 V3 原生；V3 失败按网关错误分类与换号策略处理，无文本桥回退。
- 原生请求体 masticate 加密，V5 可选 zstd 压缩。
- 账号亲和：按会话键优先复用绑定账号（默认 24h），成功后绑定。
- 原生会话持久化：`native_sessions` 表保存 `conversation_id` / `task_id` / `context_id` / `history_ids` / `histories` / `pending` / `after_compaction` / `family` / `model`，V5 与 V3 各自续接或重建（可主动清会话）。
- SSE：下游三套协议共用同一网关翻译；首字前预检最多 20 个事件；默认 15 秒心跳；批量 Flush 阈值 4096 字节 / 16ms，首个可见内容立即 Flush；`FirstTokenTimeout` 热更新（`DynamicTransport.SetResponseHeaderTimeout`）。
- 出口：请求通过 `egress.WithAccount` 绑定账号出口，不可用直接 `network_egress_unavailable`。

#### 4. 端口鉴权

- 复用核心监听与鉴权：管理后台 Cookie `tm_session` + CSRF（`tm_csrf` / `X-CSRF-Token`）；管理员令牌 `tma_` 区分只读/管理、可限制 `service_backend`，敏感接口只允许浏览器会话。
- `/v1/*`：静态 Key 或数据库 `api_keys`（禁用/过期、IP 白名单、scope、`allowed_accounts`、`pool_id`/`pool_ids`、`service_backend`、配额），`AllowLocalNoAuth` 时回环地址免 Key。
- 公开接口用一次性导入码；媒体访问用签名令牌。Trae 管理接口由 `core/admin` 直接处理并拒绝 `/status` 等系统独占路径；Xhx/Buddy 通过 `adminapi.Backend` 挂到 `/admin/api/<id>/`；三端都不监听独立端口。

#### 5. 网络通道

- 域名回退：`ModelGateway` → `UsageAPIHost` → `LegacyUsageAPIHost`（仅默认域名时追加），404/405/410/501 换下一域名；401/403/429 归账号故障；5xx 记录后按重试预算处理。
- HTTP/2、连接池 512/128、空闲 90 秒、TLS 10 秒；账号出口路由（`egress.NewRouter`）。
- 远程图片只允许公网地址、上限 20MB、最多 3 次重定向。
- 媒体任务与活动/用量接口同样有域名回退。

#### 6. 设备与风控

- 每账号独立模拟设备（生成硬件信息并注册）；OAuth 保留真实设备；设备标识按账号隔离。
- 失败分类：401/403/登录失效→重登；429/5xx/网络错误→冷却（默认 120 秒）；4008/1008 或积分耗尽文案→按停用保存并记录 7 天到期时间（604800 秒，可在通用设置调整；可手动启用，到期自动恢复）并标记积分已用；其余只记错误。`AccountFault=false` 不冷却（积分耗尽除外）。
- 模型级：4031 摘模型到次日；4023/1005 换号不冷却；4011 限流在原生流预读阶段最多等 8 秒重试一次。
- 并发：按账号在途计数、并发上限、账号池排序与粘性轮转。
- 请求指纹清洗在网关入口改写系统/developer 提示、工具描述与 schema。

#### 7. 原生工具

- **V3 原生**：有图片时注入内部工具 `view_image`，并注入 `read_tool_result`；内部工具自动代答，轮数上限 2；客户端工具交下游并持久化 pending。
- **V5 原生**：只注入 `view_image`（自动代答）；客户端工具走 `ToolSearch` + `DeferExecuteTool` 协议，`V5AdaptFull` 负责工具名映射、参数增量下发（按 `params_order`）与收尾 `tool_call_done`。
- **云端工具**：`ToolSearch` / `target=cloud` 走 `V5Invoke`，连续云端轮上限 8；内部工具轮上限 2，超限回退。
- **工具调用解析**：`Translator` 解析 `<trae_mouth_tool_call>`、`<tool_call>`、`<|FunctionCallBegin|>`、DSML、旧版 `[client tool call]`，**全部跳过 Markdown 行内代码与围栏代码区**（未闭合围栏延伸到文末）；参数按 schema 归一，未声明工具过滤。
- **工具结果**：头尾裁剪；原生 commit 超过 15000 字节时保留头尾并提示 `read_tool_result`；V3 对超长原文缓存，`ReadChunk` 按 4000 字 / 12000 字节分段读取。

#### 8. 活动奖励

- 签到：先查状态再领取；9074/9095 限流会换签到设备号并冷却 15 分钟；自动签到按时段/补签调度，支持账号池过滤。
- 积分：定时校准余额与套餐；用量写入 `usage_events`；原生计费跟踪器按会话轮询账单、超时用估算兜底。
- 活动接口：活动信息、领取、裂变/工作奖励、支付状态、账单版本切换、模式信息等均有封装与域名回退。
- 维护任务：保活、积分校准、目录刷新、登录刷新四项，管理端可手动触发。

#### 9. 模型输出导致对话中断的处理（Trae 特有）

- **V5 上游上下文压缩**：识别 `compaction` 事件、`history` 的 `replaces_history_ids` / `summary` / `micro_compacted`、以及 `prompt_tokens` 骤降（前值 ≥20000 且现值不足一半），跨轮或轮内标记 `upstream_compaction`；带用量的压缩事件让网关豁免输入 token 下限并记录 `usage_events.context_compacted`；`after_compaction` 写入会话并在续接/续写时重发，响应头回传 `X-Trae-After-Compaction`。V3 同样识别 `compact` / `compact_finish` / `compact_token_usage` / `generate_summary`。V5 跳过自动压缩固定开启（新请求与续写都按压缩后语义带 `after_compaction`）；遇到 `compaction_required` 不自动压缩，直接回退 V3。
- **单轮输出超限续写**：V5 `error` 事件带 `output_length.partial_history_id` 且续写次数 <3 时，按候选顺序找到 `source_request_id`，构造 `input.output_length_continuation{source_request_id, partial_history_id}` + `output_length_recovery_supported: true` 重发；取不到源则报错或回退。
- **missing_history / history_required**：从本地会话历史内联对应 `history_id_list` 重发，最多 2 次；匹配失败或超限回退。
- **busy / transient / rebuild 分类恢复**：首事件前按 busy 1/2/4 秒、transient 0.5/1.5 秒重试，rebuild 清 V5 会话重建；首事件后由 `v5RecoverStream` 处理（busy 可到 8 秒、rebuild 最多 2 次），超限返回 503 且不冷号。已有可见事件后不再整套回退。
- **裸工具调用 / 未映射工具**：非 `ToolSearch`、非 cloud 的裸调用与映射不到的 `DeferExecuteTool` 归入 unsupported，生成 `UnsupportedToolResult` 回灌；无外部待答工具且轮数未到上限时续轮，否则带结果收尾。
- **空轮 / 仅思考 / 参数截断 / 无效参数**：统一归类为 `stream_incomplete`、`tool_required`、`reasoning_only`、`tool_call_failed`、`unrecognized_tool_call`、`empty_response` 等错误码；`reasoning_only` 在 `ReasoningAsContent` 下镜像为正文；`finish_reason` 统一归一 `max_tokens` / `max_output_tokens` / `model_output_truncated` → `length`。
- **自动重建 / 重试 / 回退**：对 `reasoning_only` 等先撤销账单再重建（最多 2 次），V5 重建附带被拒工具提醒；超长错误（4044 / 4026 / `context_length_exceeded`）在未出可见内容时按 1/2、1/4 缩小 prompt 预算重建（最多 3 次），否则清会话；首事件做 300ms 有界预读，识别 `native_fallback` 切换回退。
- **SSE 中断**：读错误带 `Last-Event-ID` 重连；V5 未完成轮主动 `V5Stop(action=cancel)`；只有确认完成、无错误、未取消的轮次才持久化会话。
- **避免把正文误判为工具调用**：代码区内的标记不解析；含 DSML 字样但代码区外无起始标记时保留正文；仅回收尾部唯一匹配 schema 或声明名的 ```json 围栏，多义/不匹配保留正文。
- **客户端断开**：记 499 `client_disconnected`，不记账号故障。

### Xhx（小浣熊）

#### 1. 账号鉴权

- 登录：密码、短信、IAM 扫码（不可用时回退旧二维码流程）、授权码回调导入；登录字段加密提交，凭据 `SecretBox` 加密存库。
- 续期：按剩余天数临期续期 + 定时调度；IAM 票遇 200901 先 `iam/confirm` 重试一次；IAM 票没有 refresh 通道（200009），不可续期账号会自动停用。
- 请求前确保令牌有效；401/403（401、200003、200009）触发续期/复核，IAM 走复核。

#### 2. 模型鉴权

- 目录接口带 `include_upgrade_model_previews=true`，无可用模型时回退无参再拉一次；按缓存时长与定时刷新，支持轮换账号拉取。
- 默认调用上游 `/chat/completions`（v2），由网关统一转 IR；按服务账号自己的目录做 `-p` 映射与 `max_tokens` 截断，账号目录没有的模型本地拦截不发上游（网关换号不冷却）；200114 默认原样返回不降级。

#### 3. 对话鉴权

- 请求头对齐桌面端内置 box-agent：`AsyncOpenAI/Python 2.8.0` + Stainless（CPython 3.12.13、read-timeout 1200.0）+ `x-client-version: v1.3.0` 等身份头，会话头仅带 `X-RACCOON-Call-Kind: session_turn`、`X-RACCOON-Session-ID`、`X-RACCOON-Turn-ID`（不带 Title / Org-Code / 设备头）。
- 请求体：`max_tokens` 按目录默认；思考等级 `raccoon_thinking_level` 按白名单收敛；采样与 `tool_choice` 仅在 `ForwardSamplingParams` 开启时转发；上游不接受 `max_tokens` 时切 `max_completion_tokens` 重试一次；历史消息原样拼装，思考内容按 `reasoning_content` 或 `reasoning_details` 回放，空 assistant 补占位。
- 会话：`sessionID` 按账号+会话稳定派生（无会话键时按账号+首条用户文本派生 UUIDv4）；`turnID` 为 `<session>-turn-<用户消息数>`，同一轮工具步骤复用（共享 turn 的请求账单按估算兜底防重复计账）；会话账号粘性。
- 并发：单账号滚动 1 小时请求上限（默认 45）。

#### 4. 端口鉴权

- 复用核心监听与认证链路；管理接口挂 `/admin/api/xhx/`；不监听独立端口，不提供回调服务。

#### 5. 网络通道

- 上游默认 `https://www.xiaohuanxiong.com`（避免部分网络下裸域被 WAF 403），可由 `XHX_ORIGIN` 或设置页 `origin` 覆盖；HTTP/2、连接池、请求超时默认 180 秒。
- 请求级重试 `callWithRetry` 按次数与线性退避（300ms × 次数），**只对网络错误或 5xx 重试**（401/出口不可用不重试）；账号级换号在网关首包前完成。
- 图片不下载内联，按 `image_url` 原样透传；Xhx 不实现 `MediaProvider`，媒体能力仅 Trae 提供。
- 出口不可用时原样返回，不包装成普通上游错误继续换号。

#### 6. 设备与风控

- 设备：按 `uid` 确定性生成虚拟 Windows 设备；`bindAccount` 绑定可信设备；设备心跳与运行时心跳默认关闭（手动开启后默认间隔 60 秒，运行时心跳要求 204）；200811/20403 自动重绑重试一次。
- 错误分类：受限类（200109/200108 等）冷却 3 小时、积分不足（1000007）默认冷却 7 天并归零余额（通用设置可分别调整三端积分用尽冷却）、认证失败、速率超限、上游异常等；`Penalize` 决定是否记账号故障。
- 选号优先级：临期积分 → 余额多 → 在途少 → 最久未用；`MinCredits` 积分闸值、`MaxInflight` 并发上限、`CreditShare` 会话轮换；受限类硬冷却持久化。

#### 7. 原生工具

- 没有独立原生工具协议：工具定义随 chat 请求体透传（保留 strict/扩展字段），增量累积并在结束时补 `EventToolCallDone`；未声明工具与参数校验由网关统一后处理。无文本桥回退分支。

#### 8. 活动奖励

- 签到：只查 `setting_info` 状态并做桌面登录报到保活（不走社区活动 `local_turns` 假轮次，也不自动同意社区协议；不模拟手机端自动领 `mobile_login`）；滑块流程由前端完成。
- 积分：刷新余额快照（含临期积分包）；账单按 `turn_id` 回查，超时后本地估算兜底；线上活动定时拉取与参与。

#### 9. 模型输出中断处理（Xhx 特有）

- 不涉及 V5 上下文压缩与会话持久化，历史消息原样拼装。
- **200114 模型服务无权限**：默认原样返回上游 403 与 200114 原文，**不降级 v1、不换号、不重试、不冷却**；仅当显式开启 `v1_fallback_on_200114` 时才走 v1 非流式旁路并记 5 分钟 `v2Unavailable` 窗口。
- **空响应**：首包前预检判 `empty_response` 换号一次并排除账号；模型输出类错误预检可换号但不冷却。
- **SSE 中断 / 缺 `[DONE]`**：没有 `[DONE]` 的 EOF 视为流中断；已收到 `finish_reason` 则正常收尾，已输出内容补错误事件且不记账号故障；预检阶段按 5xx 换号不冷却。
- **401/403 续期复核、200811/20403 重绑重试、4031 模型摘除、积分耗尽默认冷却 7 天**均按前述规则处理；空响应重试最多一次；只有首包前才能换号。
- 输出上限按下游 `max_tokens` / `max_output_tokens` 裁剪正文并置 `truncated`、`finish_reason=length`。

### Buddy（WorkBuddy / CodeBuddy）

#### 1. 账号鉴权

- 外部链接账号流程：`CreateState` → `PollToken`（业务码 11217/12151 视为继续等待）→ `FetchAccount`（优先 `/v2{prefix}/account`，失败回退旧 `/v2{prefix}/login/account`）→ 持久化；再拉账号级资料。
- 刷新：`X-Refresh-Token` + `X-Auth-Refresh-Source: plugin` + 刷新会话（POST `/v2{prefix}/auth/token/refresh`，空对象请求体）；WorkBuddy 带旧 access 与身份头，CodeBuddy 匿名；只向首选来源发一次不重试。单飞 + 跨进程租约 + 刷新间隔抖动；受 `token_refresh_enabled` 开关控制，支持手动/批量刷新。

#### 2. 模型鉴权

- 内置 WorkBuddy 模型目录（含积分倍率、上下文、最大输出、推理档位）；内置目录只在原生账号池有账号时展示；CodeBuddy CN 的 36 个模型静态表未随项目提供，只返回空列表，不编造模型。
- 转发：只支持原生账号池直连 `/v2/chat/completions`，未绑定账号池时按全池选号。
- 模型 ID 对外用 `buddy-` 前缀（`ModelIDSeparator = "-"`），与 `/v1/models` 一致。
- 推理档位由 `reasoningEffortFor` / `clampReasoning` 收敛。

#### 3. 对话鉴权

- 请求体：`model`、`messages`、`tools`、`tool_choice`、`reasoning_effort`、`reasoning_summary: auto`、`cache_retention`、`extra_vars`（harness 元数据 + `initiator` / `interactionType`）；主请求默认 `temperature=0.9`、`max_tokens=64000`、`verbosity=high`，辅助请求不带；原生固定 `stream=true` + `stream_options.include_usage`；不再注入 `extra_fields/_meta`。
- 请求头：调用方头 → `Authorization` → 身份头（`X-User-ID`、企业头、`X-Domain` 等）→ 会话/追踪头（`X-Conversation-ID` 按账号 + 会话派生）；`X-Context-Compacted` 只在调用方提供时透传；设备令牌按来源附带。
- 节奏：同账号最小间隔（pacer）；原生请求先等轮次再发；SSE 解析 `data:`、错误信封 `{code,msg}`、`[DONE]` 与 EOF 收尾；原生非流式也以流式聚合后返回。

#### 4. 端口鉴权

- 复用核心监听与认证链路；管理接口挂 `/admin/api/buddy/`；不监听独立端口，不提供回调服务。

#### 5. 网络通道

- 三个默认来源按优先级；`Router` 只把连接错误、超时与 502/503/504 计入熔断，按健康度与半开探测切换。
- 聊天接口 `EndpointChat` 固定首选来源，不跨来源故障转移；兜底 IP 只对官方第一方主机 DNS 失败时使用。
- 原生客户端开启 HTTP/2、连接池 100/32、空闲 90 秒、TLS 10 秒；经 `egress.WrapClient` 走账号级出口。

#### 6. 设备与风控

- 设备：账号级稳定设备标识 + 安装标识（Windows 读取 MachineGuid 派生）；设备令牌（`X-Device-Token`）由网关内置的 Go 实现按官方 turing-sdk 协议直接向腾讯 tmf 签发（约 4 分钟刷新，仅驻内存，取不到时不附带该头），可用 `BUDDY_TURING_TOKEN=off` 关闭；也支持手工 `BUDDY_DEVICE_TOKEN` / `BUDDY_DEVICE_TOKEN_FILE`（含按账号文件 `<file>.<accountID>`）兜底，上游签发的 `v3:` 令牌按原值发送。设备画像、主机名与令牌按「设备桶」隔离：桶 = 作用域（号池，未分组用 default）+ 账号哈希分片（`BUDDY_DEVICE_BUCKET_SHARDS`，默认 32），桶内共享、桶间互不相同。
- 等待档位：默认最多等 3 秒，超时省略；令牌签发/刷新/签到场景最多等 2 秒，超时带 `X-Device-Token-Error: TIMEOUT`；仅第一方来源附带。
- 错误分类：业务码表（风控码 11140/11141/11142/17271-17276、吊销、鉴权过期 14015、限流 14003/6000-6008、额度耗尽、未开通 14016/14017）再按 HTTP 状态；带风控码的 403 不按鉴权失败处理；写风控/重登/停用或冷却（优先 `Retry-After`），额度耗尽压零积分并默认冷却 7 天。
- `6000-6004` 账号 × 模型频控只摘除该模型，不冷却账号。
- 鉴权类失败先强制换票（带去重窗口），仍失败用 `Revalidate`（`GET /console/accounts`）复核，明确拒绝才标重登。
- 登录、刷新、签到、活动与聊天请求都走节奏控制与调度抖动。

#### 7. 原生工具

- 工具定义与 `tool_choice` 原样透传到上游，无文本桥协议、无工具函数名映射；增量累积并在结束时补 `EventToolCallDone`；网关统一做未声明工具丢弃、参数归一与收尾。

#### 8. 活动奖励

- 签到：先查状态再签到，区分已签、不可签、已结束、限流（429 / `Retry-After` 冷却）；401 强制换票重试一次；调度器按时段/补签运行，支持账号池过滤与冷却。
- 成长中心：任务（含小程序通道）、连登、能量、旅行、礼包与补偿、抽奖、邀请、活跃日历与补登、Buddy 盲盒、活动横幅与任务；上报对话活跃。
- 积分/账单：定时刷新积分快照，付费与免费资源包合并；部分活动与账单细分接口未覆盖。

#### 9. 模型输出中断处理（Buddy 特有）

- 不涉及 V5 压缩与原生会话持久化；原生固定流式请求上游，网关聚合成非流式返回，并解析 reasoning / 工具 / 用量 / 错误、保留业务码。
- **额度用尽（14018 等）**：压零积分快照、记 `credit_exhausted`、按停用保存并记录 7 天到期时间（通用设置可调整三端积分用尽冷却；面板显示「用尽停用（剩余天数）」，可手动启用，到期自动恢复）；是否换号看 HTTP 状态（只 429/401/403/≥500 换号，400/422 返回额度码时只冷却当前账号）；未开通（14016/14017）按 `Retry-After` 冷却。
- `6000-6004` 账号 × 模型频控由网关摘除模型、不冷号。
- **SSE 异常**：遇 EOF 调 `flushFinal` 合成收尾；中途读错误产出 502 错误事件、不记账号故障；首载荷后不再换号。
- **鉴权失败**：强制换票一次再重试（带风控码的 403 除外）；同一错误签名连续两次 429/5xx 由网关终止换号；失败换号上限默认取账号池账号数 - 1（可在通用设置调整），失败账号进入排除列表。
- 客户端断开记 499 `client_disconnected`，不记账号故障。

### 三端共用的错误与容错约定

- 统一错误类型 `model.APIError`，`AccountFault` 决定是否惩罚账号；网关 `shouldReportFailure` 处理 499、取消、排队类文案等特例。
- 网关边界：4031 / 模型频控只摘模型不冷号；积分耗尽按后端规则停用（带到期时间，可手动启用，到期自动恢复）；其余仅 `AccountFault` 允许时惩罚。
- 下游始终有完整收尾（`finish` 与 `[DONE]`），流式中断由协议编码器补齐。
- 请求超时、首字超时、流心跳、并发上限、冷却时间、换号上限、请求体/工具结果/历史长度上限都可在设置页或 `.env` 调整。

## 兼容性与数据安全

- **复用原 Trae Mouth 的数据格式**：SQLite 表结构、`master.key`（AES-256-GCM `v1.` 信封）、`scrypt$` 密码格式，旧数据可直接迁移。
- **兼容旧环境变量与响应头**：保留 `TRAE_MOUTH_*` 环境变量、`X-Request-Id` / `X-Trae-*` 响应头与 OpenAI 错误结构；新增后端使用独立配置前缀（如 `XHX_*`、`BUDDY_*`）。
- **凭据加密**：账号令牌、API Key、后端配置中的密钥以 `SecretBox` 加密落库；`master.key` 不存在时自动生成并保存在数据目录，仓库不包含任何真实 `.env`、`data/`、`master.key` 或账号数据。
- **上游原文直出**：账号状态与错误详情不做中文改归因，便于对照上游。

## Windows 安装器

仓库里的 `installer/` 是一个基于 Wails v2 + WebView2 的 Windows 安装器，和网关一起构建、一起发布：

- **窗口**：620×400 无边框自绘窗口，纯白面板 + 16px 连续曲率圆角；顶栏自绘最小化/关闭；第一行三端图标（82px），第二行标题（36px），中间是 Install / Update / Uninstall 胶囊按钮，底部是安装位置、桌面图标、开机启动三个选项（卸载模式只显示「备份账号数据」）。
- **三种模式**：未安装走 Install；检测到已安装（卸载注册表项或默认目录里的 `ManyMouth.exe`）自动走 Update；`--uninstall` / `/uninstall` 走 Uninstall。标题与按钮文案全英文，状态有进度百分比、错误提示和完成打勾。
- **真实安装**：内嵌 `ManyMouth.exe`（构建时由 `installer/build-payload.ps1` 从 `./cmd/gateway` 构建，带 `VERSION` 与 SHA-256）；安装时停网关、校验并写入主程序、写 `VERSION` 与 `install_mode` 标记、复制安装器自身、写开机自启（`HKCU\...\Run`）与卸载注册表项、创建桌面与开始菜单快捷方式（带 `-root <目录> -open`）、启动网关并等待健康检查；更新模式固定沿用原安装目录。
- **托盘**：安装完成后出现托盘图标，只在网关运行时显示；网关启动时会拉起 `ManyMouth-Setup.exe --tray` 作为纯托盘宿主（单实例互斥，已有安装器实例时直接退出）。右键菜单是自绘卡片（黑白风格、左侧图标，支持悬停/键盘/右键或点击外部关闭）：启动网关 / 检查更新 / 开机启动（开关状态用绿色、红色对勾表示）/ 重启网关 / 关闭网关；托盘图标固定位置，网关重启或更新后不变；重启期间保留托盘、不误判退出。
- **检查更新**：请求 GitHub `releases/latest`（60 秒超时），比较版本；启动 5 秒后自动检查一次，之后每小时一次，发现新版本弹 Windows 系统通知（每次检查到新版本都会提醒）；点击通知或托盘「下载更新」都用默认浏览器打开 Release 页面。
- **卸载**：停网关、可选把三端账号导出成桌面 zip（调用内嵌网关 `-export-accounts`，无账号时不建文件）、删注册表与快捷方式、删安装目录；正在运行的安装器自身由延迟命令清理。

更多说明见 [installer/README.md](installer/README.md)。

## 部署与构建

### 本地构建

环境：Go 1.26+、Node 24+（仅构建管理台前端时需要）。

```bash
# 后端编译 / 测试
go build ./...
go test ./...

# 管理台前端（产出 web/admin/dist，随后被 go:embed 嵌入）
cd web/admin
npm ci
npm run build
```

本地调试可直接运行构建出的二进制（`go build -o many-mouth ./cmd/gateway && ./many-mouth -root .`），默认端口 `18792`，健康检查 `http://127.0.0.1:18792/healthz`。

### 配置

复制 `.env.example` 为 `.env`，至少要改管理员密码、主密钥和对外地址（完整说明见 [DEPLOY.md](DEPLOY.md)）。常用项：

| 变量 | 默认 / 说明 |
|---|---|
| `TRAE_MOUTH_HOST` / `TRAE_MOUTH_PORT` | `127.0.0.1` / `18792` |
| `TRAE_MOUTH_DATA_DIR` | 默认 `data/`，SQLite、`master.key`、日志都在这里 |
| `TRAE_MOUTH_MASTER_KEY` | 留空时自动生成 `data/master.key` |
| `TRAE_MOUTH_ADMIN_USERNAME` / `TRAE_MOUTH_ADMIN_PASSWORD` | 管理员账号；密码也可留空在面板首次访问时创建 |
| `TRAE_MOUTH_API_KEY` | 静态 API Key（逗号分隔）；也可在面板「密钥」里创建数据库 Key |
| `TRAE_MOUTH_ALLOW_LOCAL_NO_AUTH` | 是否允许回环地址免 Key（默认 `false`） |
| `TRAE_MOUTH_TRUST_PROXY` / `TRAE_MOUTH_COOKIE_SECURE` | 反向代理与 Cookie 安全策略 |
| `TRAE_MOUTH_DISABLE_SELF_UPDATE` | 置 `1` 关闭网页端在线更新；安装器版自动关闭 |
| `TRAE_MOUTH_UPDATE_REPO` | 在线更新仓库，默认 `taylorpelisse/Many-Mouth`；显式留空关闭在线更新 |
| `TRAE_MOUTH_MAX_REQUEST_BYTES` | 请求体上限，默认 `67108864` |
| `TRAE_MOUTH_MIN_ACCOUNT_CREDITS` / 并发 / 冷却 / 换号上限 | 最低积分默认 0（不限）、并发默认 3、失败冷却默认 120 秒；换号上限 `TRAE_MOUTH_ACCOUNT_FAILOVER_LIMIT=-1` 自动取三端账号总数 - 1 |
| `TRAE_MOUTH_CREDIT_EXHAUSTED_COOLDOWN_TRAE` / `_XHX` / `_BUDDY` | 三端积分用尽冷却秒数，默认 `604800`（7 天），范围 60 ~ 2592000 |

### Docker（推荐）

```bash
cp .env.example .env
# 编辑 .env，设置管理员密码、主密钥与对外地址
docker compose up -d --build
curl http://127.0.0.1:${TRAE_MOUTH_PORT:-18792}/healthz
```

多架构镜像（`linux/amd64`、`linux/arm64`）发布在 GHCR：`ghcr.io/taylorpelisse/many-mouth`。

### systemd + Nginx

参考 [DEPLOY.md](DEPLOY.md) 的裸机部署与反向代理配置。

### 更新通道

- **zip 部署版（含 Docker / systemd）**：保留网页面板的在线更新（检查 GitHub Release、下载 zip 与 `.zip.sha256` 校验、回滚守护）；自动更新可选补丁 / 小版本范围，大版本走「一键更新」手动确认；也支持上传安装包。非安装器部署还可使用随 Release 提供的单文件外置工具 `external_update.py`（Python 3.8+，Linux / Windows / macOS 通用），内嵌对应版本的完整安装包、离线部署（不访问 GitHub），自动探测安装目录、修复 systemd 配置并清理失败残留，详见 [DEPLOY.md](DEPLOY.md#外置更新工具linux--windows--macos-直接部署)。
- **exe 安装版**：安装器写入 `install_mode` 标记，网关启动时识别为安装程序管理，面板「版本更新」卡片改为提示并禁用自动/在线更新；更新由托盘负责——启动 5 秒后自动检查一次、之后每小时一次，发现新版本弹 Windows 系统通知；点通知或托盘「下载更新」都打开 GitHub Release 页面下载新版安装器。
- **容器**：同样可在面板在线更新（写入容器层，`docker restart` 后保留）；用新镜像重建容器时回到镜像版本。`TRAE_MOUTH_DISABLE_SELF_UPDATE=1` 可关闭网页端更新。

## 目录结构

```
cmd/gateway/                网关主程序入口（flag：-root / -config / -precheck / -export-accounts / -open）
cmd/updater/                独立更新程序入口（在线更新时由网关拉起）
internal/core/              与后端无关的公共能力
  admin/ adminapi/          管理接口、会话与令牌、公开导入/助手接口
  gateway/                  下游 API 主链路：API Key 鉴权、路由、选号换号、流式后处理、工具参数修复、用量落库、会话、媒体
  protocol/                 OpenAI Chat / Anthropic Messages / OpenAI Responses 解析与输出
  provider/ model/          Provider 接口、可选能力接口与统一 IR
  config/ credit/ egress/   配置、统一积分、账号级出口
  fingerprint/ reasoning/   请求指纹清洗、思考等级映射
  httpserver/ restart/ runtime/ security/ storage/ store/ update/
internal/backends/
  trae/                     原生对话（V3 / V5）与 web 会话、账号、上游协议、维护、媒体
  xhx/                      中转 + 原生账号池、签到、账单、自动续期
  buddy/                    原生账号池、账号、成长中心、签到、计费
web/admin/                  管理后台（React + TypeScript + Vite，dist 被 go:embed 嵌入）
installer/                  Windows 安装器（Wails v2 + WebView2）
docs/screenshots/           README 截图
.github/workflows/          GitHub Actions 配置
user tool/                  账号导入工具（只依赖 Python 标准库）
external_update.py          跨平台外置更新工具模板（内嵌对应版本包，发布时由 scripts/build_external_update.py 生成）
scripts/                    发布构建脚本（生成自包含 external_update.py）
DEPLOY.md                   部署说明
Makefile / Dockerfile / docker-compose.yml
```

## 文档与链接

- 仓库：https://github.com/taylorpelisse/Many-Mouth
- 部署说明：[DEPLOY.md](DEPLOY.md)
- 安装器构建：[installer/README.md](installer/README.md)
- 环境变量示例：[.env.example](.env.example)
