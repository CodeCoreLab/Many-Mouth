package account

import (
	"net/http"
	"strings"
)

// EndpointID 标识后端用到的每一个上游接口；鉴权方式、设备令牌与故障转移都按它查表。
// 官方路径里的 {prefix} 代表 /v2{prefixPath}（默认 /v2/plugin）。
type EndpointID string

// 后端使用的上游接口。
const (
	EndpointLoginState         EndpointID = "login_state"          // 登录建态：POST /v2{prefix}/auth/state?platform=
	EndpointLoginToken         EndpointID = "login_token"          // 登录轮询：GET /v2{prefix}/auth/token?state=
	EndpointLoginTokenWxide    EndpointID = "login_token_wxide"    // wxide 登录轮询：POST /v2/auth/token/wxide?tmpCode=
	EndpointTokenRefresh       EndpointID = "token_refresh"        // 换票：POST /v2{prefix}/auth/token/refresh
	EndpointLogout             EndpointID = "logout"               // 登出：POST /v2{prefix}/auth/logout
	EndpointCurrentAccount     EndpointID = "current_account"      // 当前账号：GET /v2{prefix}/account
	EndpointLoginAccount       EndpointID = "login_account"        // 登录链路当前账号：GET /v2{prefix}/login/account?state=
	EndpointPluginAccounts     EndpointID = "plugin_accounts"      // 插件账号列表：GET /v2{prefix}/accounts
	EndpointConsoleAccounts    EndpointID = "console_accounts"     // 账号列表 / 登录态复核：GET /console/accounts
	EndpointBillingSummary     EndpointID = "billing_summary"      // 积分汇总：POST /billing/meter/get-user-resource-summary
	EndpointBillingPaid        EndpointID = "billing_paid"         // 付费资源包：POST /billing/meter/get-user-resource-paid-packages
	EndpointBillingFree        EndpointID = "billing_free"         // 免费资源包：POST /billing/meter/get-user-resource-free-packages
	EndpointBillingEnterprise  EndpointID = "billing_enterprise"   // 企业用量：POST /billing/meter/get-enterprise-user-usage
	EndpointCheckin            EndpointID = "checkin"              // 每日签到：POST /v2/billing/meter/daily-checkin
	EndpointCheckinActivity    EndpointID = "checkin_activity"     // 签到活动状态：POST /v2/billing/meter/checkin-activity-status
	EndpointCheckinStatus      EndpointID = "checkin_status"       // 签到状态：POST /billing/meter/checkin-status
	EndpointActivityReport     EndpointID = "activity_report"      // 活跃上报：POST /v2/report
	EndpointChat               EndpointID = "chat"                 // 对话：POST /v2/chat/completions
	EndpointGrowthTasks        EndpointID = "growth_tasks"         // 成长任务列表：GET /v2/activity/growth/tasks
	EndpointGrowthTasksAccept  EndpointID = "growth_tasks_accept"  // 接受任务：POST /activity/growth/tasks/accept
	EndpointGrowthTaskClaim    EndpointID = "growth_task_claim"    // 领取任务奖励：POST /activity/growth/tasks/{code}/claim
	EndpointGrowthStreak       EndpointID = "growth_streak"        // 连登状态：GET /activity/growth/streak
	EndpointGrowthRedeem       EndpointID = "growth_redeem"        // 兑换连登奖励：POST /activity/growth/redeem
	EndpointGrowthEnergy       EndpointID = "growth_energy"        // 能量余额：GET /activity/growth/energy
	EndpointTravelConfig       EndpointID = "travel_config"        // 旅行地点：GET /activity/growth/buddy/travel/config
	EndpointTravelStatus       EndpointID = "travel_status"        // 旅行状态：GET /activity/growth/buddy/travel/status
	EndpointTravelDepart       EndpointID = "travel_depart"        // 派出旅行：POST /activity/growth/buddy/travel/depart
	EndpointTravelClaim        EndpointID = "travel_claim"         // 领取旅行奖励：POST /activity/growth/buddy/travel/claim
	EndpointLotterySummary     EndpointID = "lottery_summary"      // 抽奖概况：GET /activity/growth/lottery/summary
	EndpointLotteryDraw        EndpointID = "lottery_draw"         // 抽奖：POST /activity/growth/lottery/draw
	EndpointGiftStatus         EndpointID = "gift_status"          // 新人礼包状态：POST /billing/meter/check-gift-claimed
	EndpointGiftClaim          EndpointID = "gift_claim"           // 领取新人礼包：POST /billing/meter/claim-gift
	EndpointCompensationStatus EndpointID = "compensation_status"  // 补偿状态：POST /billing/meter/compensation-status
	EndpointCompensationClaim  EndpointID = "compensation_claim"   // 领取补偿：POST /billing/meter/claim-compensation
	EndpointInviteProgress     EndpointID = "invite_progress"      // 邀请进度：GET /activity/workbuddy/invitation/v2/my-progress
	EndpointGrowthHeatmap      EndpointID = "growth_heatmap"       // 活跃日历：GET /v2/activity/growth/heatmap
	EndpointGrowthMakeup       EndpointID = "growth_makeup"        // 补登卡修复断登：POST /activity/growth/makeup-cards/use
	EndpointBuddyQuota         EndpointID = "buddy_quota"          // Buddy 盲盒额度：GET /activity/growth/buddy/quota
	EndpointBuddyOpen          EndpointID = "buddy_open"           // 开 Buddy 盲盒：POST /activity/growth/buddy/open
	EndpointActivityBanner     EndpointID = "activity_banner"      // 活动横幅：GET /v2/activity/workbuddy/banner（CodeBuddy: GET /v2/activity/banner）
	EndpointActivityBannerRead EndpointID = "activity_banner_read" // 活动横幅标记已读：POST /v2/activity/banner
	EndpointCampaignTasks      EndpointID = "campaign_tasks"       // 活动页任务：GET /portal/activity/tasks
	EndpointCampaignTaskClaim  EndpointID = "campaign_task_claim"  // 活动页领奖：POST /portal/activity/tasks/{code}/claim
	// 本地可确认的成长中心 / 邀请 / 大使 / 支付 / 消息中心接口。
	EndpointGrowthBuddyInfo       EndpointID = "growth_buddy_info"        // Buddy 信息：GET /activity/growth/buddy/info
	EndpointGrowthBuddyVisible    EndpointID = "growth_buddy_visible"     // Buddy 可见性：GET /activity/growth/buddy/visible
	EndpointInviteMyCode          EndpointID = "invite_my_code"           // 我的邀请码：GET /activity/workbuddy/invitation/v2/my-code
	EndpointInviteRecords         EndpointID = "invite_records"           // 邀请记录：GET /activity/workbuddy/invitation/v2/invite-records
	EndpointAmbassadorStatus      EndpointID = "ambassador_status"        // 大使状态：GET /activity/ambassador/status
	EndpointBillingPayPrice       EndpointID = "billing_pay_price"        // 支付价格：POST /billing/pay/get-price
	EndpointBillingPayCreateOrder EndpointID = "billing_pay_create_order" // 创建订单：POST /billing/pay/create-order
	EndpointBillingPaySetRenew    EndpointID = "billing_pay_set_renew"    // 自动续费标记：POST /billing/pay/set-renew-flag
	EndpointMsgCenterSummary      EndpointID = "msg_center_summary"       // 消息汇总：GET /v2/msg-center/message/summary
	EndpointMsgCenterList         EndpointID = "msg_center_list"          // 消息列表：GET /v2/msg-center/message/list
	EndpointMsgCenterPending      EndpointID = "msg_center_pending"       // 待展示刷新：GET /v2/msg-center/message/pending-displays/refresh
	EndpointMsgCenterNotifyShown  EndpointID = "msg_center_notify_shown"  // 通知已展示：POST /v2/msg-center/message/notify-shown
	EndpointMsgCenterRead         EndpointID = "msg_center_read"          // 消息已读：POST /v2/msg-center/message/read
)

// AuthMode 描述接口的鉴权方式，决定请求里带哪些鉴权与身份头。
type AuthMode string

const (
	// AuthAnonymous 不带鉴权与身份头：全套 X-No-* 开关置为 true，官方出站拦截器据此跳过注入。
	AuthAnonymous AuthMode = "anonymous"
	// AuthRefreshToken 在匿名的基础上带刷新令牌专用头（X-Refresh-Token、X-Auth-Refresh-Source），用于换票与登出。
	AuthRefreshToken AuthMode = "refresh_token"
	// AuthBearer 只带访问令牌：Authorization + 关闭身份头的开关，账号与企业头由 X-No-* 声明不带。
	AuthBearer AuthMode = "bearer"
	// AuthIdentity 带访问令牌与完整身份头（账号 ID、企业 / 租户 ID），与官方守护进程注入的一致。
	AuthIdentity AuthMode = "identity"
)

// DeviceWaitClass 是官方客户端等待设备令牌的档位。
type DeviceWaitClass string

const (
	// DeviceWaitDefault 其余接口：最多等 3 秒，超时不带设备令牌直接发送。
	DeviceWaitDefault DeviceWaitClass = "default"
	// DeviceWaitScenario 令牌签发、令牌刷新、签到三类接口：最多等 2 秒，超时带 X-Device-Token-Error: TIMEOUT。
	DeviceWaitScenario DeviceWaitClass = "scenario"
)

// EndpointSpec 描述一个上游接口：方法、路径、鉴权方式、设备令牌档位以及是否参与故障转移。
type EndpointSpec struct {
	ID         EndpointID
	Method     string
	Paths      []string
	Auth       AuthMode
	DeviceWait DeviceWaitClass
	// Failover 为 true 时，连接错误、超时与 502/503/504 可以切换到下一个来源；
	// 换票、登出这类不宜重放的请求为 false。
	Failover bool
}

// Path 返回接口的首个路径模板。
func (s EndpointSpec) Path() string {
	if len(s.Paths) == 0 {
		return ""
	}
	return s.Paths[0]
}

func newSpec(id EndpointID, method string, auth AuthMode, wait DeviceWaitClass, failover bool, paths ...string) EndpointSpec {
	return EndpointSpec{ID: id, Method: method, Paths: paths, Auth: auth, DeviceWait: wait, Failover: failover}
}

// endpointCatalog 是全部上游接口的清单；同一接口的多个路径（带与不带 /v2 前缀）归为同一项。
var endpointCatalog = []EndpointSpec{
	newSpec(EndpointLoginState, http.MethodPost, AuthAnonymous, DeviceWaitDefault, true, "/v2{prefix}/auth/state"),
	newSpec(EndpointLoginToken, http.MethodGet, AuthAnonymous, DeviceWaitScenario, true, "/v2{prefix}/auth/token"),
	newSpec(EndpointLoginTokenWxide, http.MethodPost, AuthAnonymous, DeviceWaitScenario, true, "/v2/auth/token/wxide"),
	newSpec(EndpointTokenRefresh, http.MethodPost, AuthRefreshToken, DeviceWaitScenario, false, "/v2{prefix}/auth/token/refresh"),
	newSpec(EndpointLogout, http.MethodPost, AuthRefreshToken, DeviceWaitDefault, false, "/v2{prefix}/auth/logout"),
	newSpec(EndpointCurrentAccount, http.MethodGet, AuthBearer, DeviceWaitDefault, true, "/v2{prefix}/account"),
	newSpec(EndpointLoginAccount, http.MethodGet, AuthBearer, DeviceWaitDefault, true, "/v2{prefix}/login/account"),
	newSpec(EndpointPluginAccounts, http.MethodGet, AuthBearer, DeviceWaitDefault, true, "/v2{prefix}/accounts"),
	newSpec(EndpointConsoleAccounts, http.MethodGet, AuthIdentity, DeviceWaitDefault, true, "/console/accounts"),

	newSpec(EndpointBillingSummary, http.MethodPost, AuthIdentity, DeviceWaitDefault, true, "/billing/meter/get-user-resource-summary"),
	newSpec(EndpointBillingPaid, http.MethodPost, AuthIdentity, DeviceWaitDefault, true, "/billing/meter/get-user-resource-paid-packages"),
	newSpec(EndpointBillingFree, http.MethodPost, AuthIdentity, DeviceWaitDefault, true, "/billing/meter/get-user-resource-free-packages"),
	newSpec(EndpointBillingEnterprise, http.MethodPost, AuthIdentity, DeviceWaitDefault, true,
		"/billing/meter/get-enterprise-user-usage", "/v2/billing/meter/get-enterprise-user-usage"),

	newSpec(EndpointCheckin, http.MethodPost, AuthIdentity, DeviceWaitScenario, true, "/v2/billing/meter/daily-checkin", "/billing/meter/daily-checkin"),
	newSpec(EndpointCheckinActivity, http.MethodPost, AuthIdentity, DeviceWaitScenario, true,
		"/v2/billing/meter/checkin-activity-status", "/billing/meter/checkin-activity-status"),
	newSpec(EndpointCheckinStatus, http.MethodPost, AuthIdentity, DeviceWaitDefault, true, "/v2/billing/meter/checkin-status", "/billing/meter/checkin-status"),
	newSpec(EndpointActivityReport, http.MethodPost, AuthIdentity, DeviceWaitDefault, true, "/v2/report"),

	// 对话按官方 chatPreselect 预选来源，不跨来源重放流式聊天；其余接口保留三源故障转移与熔断。
	newSpec(EndpointChat, http.MethodPost, AuthIdentity, DeviceWaitDefault, false, "/v2/chat/completions"),

	// 成长中心是官网的网页，下面的路径与官网页面一致。查询类接口参与故障转移；
	// 接受任务、领取、兑换、派出、抽奖、核销这些会改变账号状态，不参与故障转移。
	newSpec(EndpointGrowthTasks, http.MethodGet, AuthIdentity, DeviceWaitDefault, true, "/v2/activity/growth/tasks"),
	newSpec(EndpointGrowthTasksAccept, http.MethodPost, AuthIdentity, DeviceWaitDefault, false, "/activity/growth/tasks/accept"),
	newSpec(EndpointGrowthTaskClaim, http.MethodPost, AuthIdentity, DeviceWaitDefault, false, "/activity/growth/tasks/{code}/claim"),
	newSpec(EndpointGrowthStreak, http.MethodGet, AuthIdentity, DeviceWaitDefault, true, "/activity/growth/streak"),
	newSpec(EndpointGrowthRedeem, http.MethodPost, AuthIdentity, DeviceWaitDefault, false, "/activity/growth/redeem"),
	newSpec(EndpointGrowthEnergy, http.MethodGet, AuthIdentity, DeviceWaitDefault, true, "/activity/growth/energy"),
	newSpec(EndpointTravelConfig, http.MethodGet, AuthIdentity, DeviceWaitDefault, true, "/activity/growth/buddy/travel/config"),
	newSpec(EndpointTravelStatus, http.MethodGet, AuthIdentity, DeviceWaitDefault, true, "/activity/growth/buddy/travel/status"),
	newSpec(EndpointTravelDepart, http.MethodPost, AuthIdentity, DeviceWaitDefault, false, "/activity/growth/buddy/travel/depart"),
	newSpec(EndpointTravelClaim, http.MethodPost, AuthIdentity, DeviceWaitDefault, false, "/activity/growth/buddy/travel/claim"),
	newSpec(EndpointLotterySummary, http.MethodGet, AuthIdentity, DeviceWaitDefault, true, "/activity/growth/lottery/summary"),
	newSpec(EndpointLotteryDraw, http.MethodPost, AuthIdentity, DeviceWaitDefault, false, "/activity/growth/lottery/draw"),

	newSpec(EndpointGiftStatus, http.MethodPost, AuthIdentity, DeviceWaitDefault, true, "/billing/meter/check-gift-claimed"),
	newSpec(EndpointGiftClaim, http.MethodPost, AuthIdentity, DeviceWaitDefault, false, "/billing/meter/claim-gift"),
	newSpec(EndpointCompensationStatus, http.MethodPost, AuthIdentity, DeviceWaitDefault, true, "/billing/meter/compensation-status"),
	newSpec(EndpointCompensationClaim, http.MethodPost, AuthIdentity, DeviceWaitDefault, false, "/billing/meter/claim-compensation"),
	newSpec(EndpointInviteProgress, http.MethodGet, AuthIdentity, DeviceWaitDefault, true, "/activity/workbuddy/invitation/v2/my-progress"),
	newSpec(EndpointGrowthHeatmap, http.MethodGet, AuthIdentity, DeviceWaitDefault, true, "/v2/activity/growth/heatmap"),
	newSpec(EndpointGrowthMakeup, http.MethodPost, AuthIdentity, DeviceWaitDefault, false, "/activity/growth/makeup-cards/use"),
	newSpec(EndpointBuddyQuota, http.MethodGet, AuthIdentity, DeviceWaitDefault, true, "/activity/growth/buddy/quota"),
	newSpec(EndpointBuddyOpen, http.MethodPost, AuthIdentity, DeviceWaitDefault, false, "/activity/growth/buddy/open"),
	newSpec(EndpointActivityBanner, http.MethodGet, AuthIdentity, DeviceWaitDefault, true, "/v2/activity/workbuddy/banner", "/v2/activity/banner"),
	newSpec(EndpointActivityBannerRead, http.MethodPost, AuthIdentity, DeviceWaitDefault, false, "/v2/activity/banner"),
	newSpec(EndpointCampaignTasks, http.MethodGet, AuthIdentity, DeviceWaitDefault, true, "/portal/activity/tasks"),
	newSpec(EndpointCampaignTaskClaim, http.MethodPost, AuthIdentity, DeviceWaitDefault, false, "/portal/activity/tasks/{code}/claim"),
	newSpec(EndpointGrowthBuddyInfo, http.MethodGet, AuthIdentity, DeviceWaitDefault, true, "/v2/activity/growth/buddy/info"),
	newSpec(EndpointGrowthBuddyVisible, http.MethodPost, AuthIdentity, DeviceWaitDefault, true, "/activity/growth/buddy/visible"),
	newSpec(EndpointInviteMyCode, http.MethodGet, AuthIdentity, DeviceWaitDefault, true, "/activity/workbuddy/invitation/v2/my-code"),
	newSpec(EndpointInviteRecords, http.MethodGet, AuthIdentity, DeviceWaitDefault, true, "/activity/workbuddy/invitation/v2/invite-records"),
	newSpec(EndpointAmbassadorStatus, http.MethodGet, AuthIdentity, DeviceWaitDefault, true, "/v2/activity/ambassador/status"),
	newSpec(EndpointBillingPayPrice, http.MethodPost, AuthIdentity, DeviceWaitDefault, true, "/billing/pay/get-price"),
	newSpec(EndpointBillingPayCreateOrder, http.MethodPost, AuthIdentity, DeviceWaitDefault, false, "/billing/pay/create-order"),
	newSpec(EndpointBillingPaySetRenew, http.MethodPost, AuthIdentity, DeviceWaitDefault, false, "/billing/pay/set-renew-flag"),
	newSpec(EndpointMsgCenterSummary, http.MethodGet, AuthIdentity, DeviceWaitDefault, true, "/v2/msg-center/message/summary"),
	newSpec(EndpointMsgCenterList, http.MethodGet, AuthIdentity, DeviceWaitDefault, true, "/v2/msg-center/message/list"),
	newSpec(EndpointMsgCenterPending, http.MethodPost, AuthIdentity, DeviceWaitDefault, true, "/v2/msg-center/message/pending-displays/refresh"),
	newSpec(EndpointMsgCenterNotifyShown, http.MethodPost, AuthIdentity, DeviceWaitDefault, false, "/v2/msg-center/message/notify-shown"),
	newSpec(EndpointMsgCenterRead, http.MethodPost, AuthIdentity, DeviceWaitDefault, false, "/v2/msg-center/message/read"),
}

// EndpointByID 按标识查接口定义。
func EndpointByID(id EndpointID) (EndpointSpec, bool) {
	for _, spec := range endpointCatalog {
		if spec.ID == id {
			return spec, true
		}
	}
	return EndpointSpec{}, false
}

// EndpointForPath 按请求路径查接口定义；prefixPath 是客户端生效的 PrefixPath（如 /plugin）。
// 路径模板里的 {prefix} 按配置展开，{code} 匹配任意一段（任务奖励的领取地址带着任务代码）。
func EndpointForPath(prefixPath, path string) (EndpointSpec, bool) {
	path = "/" + strings.Trim(path, "/")
	if path == "/" {
		return EndpointSpec{}, false
	}
	segs := strings.Split(path, "/")
	for _, spec := range endpointCatalog {
		for _, tmpl := range spec.Paths {
			if pathMatchesTemplate(strings.ReplaceAll(tmpl, "{prefix}", prefixPath), segs) {
				return spec, true
			}
		}
	}
	return EndpointSpec{}, false
}

func pathMatchesTemplate(tmpl string, segs []string) bool {
	parts := strings.Split(tmpl, "/")
	if len(parts) != len(segs) {
		return false
	}
	for i, part := range parts {
		if part == "{code}" {
			if segs[i] == "" {
				return false
			}
			continue
		}
		if part != segs[i] {
			return false
		}
	}
	return true
}

// Endpoints 返回全部接口定义的副本，供管理接口展示与测试核对。
func Endpoints() []EndpointSpec {
	out := make([]EndpointSpec, len(endpointCatalog))
	for i, spec := range endpointCatalog {
		out[i] = spec
		out[i].Paths = append([]string(nil), spec.Paths...)
	}
	return out
}

// noAuthSwitches 是声明「本次请求不带鉴权与身份头」的全套开关，与官方守护进程的 x-no-* 一致。
var noAuthSwitches = []string{headerNoAuthorization, headerNoUserID, headerNoEnterpriseID, headerNoTenantID, headerNoDepartmentInfo}

// noIdentitySwitches 只关闭身份头，Authorization 照常发送。
var noIdentitySwitches = noAuthSwitches[1:]

// identityHeaderNames 是官方守护进程注入的身份头。
var identityHeaderNames = []string{headerUserID, headerEnterpriseID, headerTenantID, headerDepartmentInfo}

// applyAuthPolicy 按接口的鉴权方式规整请求头：该带的开关补齐，不该带的鉴权与身份头剔除。
// 调用方已经给对的头保持不变，所以旧的调用点无需改动即可走同一套策略。
func applyAuthPolicy(mode AuthMode, headers map[string]string) map[string]string {
	out := make(map[string]string, len(headers)+len(noAuthSwitches))
	for key, value := range headers {
		out[key] = value
	}
	setSwitches := func(names ...string) {
		for _, name := range names {
			out[name] = "true"
		}
	}
	remove := func(names ...string) {
		for key := range out {
			for _, name := range names {
				if strings.EqualFold(key, name) {
					delete(out, key)
					break
				}
			}
		}
	}
	switch mode {
	case AuthAnonymous, AuthRefreshToken:
		remove("Authorization")
		remove(identityHeaderNames...)
		setSwitches(noAuthSwitches...)
	case AuthBearer:
		remove(identityHeaderNames...)
		remove(headerNoAuthorization)
		setSwitches(noIdentitySwitches...)
	case AuthIdentity:
		remove(noAuthSwitches...)
	}
	return out
}
