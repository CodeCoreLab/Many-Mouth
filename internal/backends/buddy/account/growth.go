package account

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// 成长中心相关路径，相对 endpoint 根路径，与官网页面一致（不带 /v2{prefixPath} 前缀）。
// 成长中心是官网的网页，这里按官网脚本的调用方式接入。
const (
	growthTasksPath        = "/v2/activity/growth/tasks"
	growthTasksAcceptPath  = "/activity/growth/tasks/accept"
	growthTaskClaimPath    = "/activity/growth/tasks/{code}/claim"
	growthStreakPath       = "/activity/growth/streak"
	growthRedeemPath       = "/activity/growth/redeem"
	growthEnergyPath       = "/activity/growth/energy"
	travelConfigPath       = "/activity/growth/buddy/travel/config"
	travelStatusPath       = "/activity/growth/buddy/travel/status"
	travelDepartPath       = "/activity/growth/buddy/travel/depart"
	travelClaimPath        = "/activity/growth/buddy/travel/claim"
	lotterySummaryPath     = "/activity/growth/lottery/summary"
	lotteryDrawPath        = "/activity/growth/lottery/draw"
	giftStatusPath         = "/billing/meter/check-gift-claimed"
	giftClaimPath          = "/billing/meter/claim-gift"
	compensationStatusPath = "/billing/meter/compensation-status"
	compensationClaimPath  = "/billing/meter/claim-compensation"
	inviteProgressPath     = "/activity/workbuddy/invitation/v2/my-progress"
	growthHeatmapPath      = "/v2/activity/growth/heatmap"
	growthMakeupPath       = "/activity/growth/makeup-cards/use"
	buddyQuotaPath         = "/activity/growth/buddy/quota"
	buddyOpenPath          = "/activity/growth/buddy/open"
	activityBannerPath     = "/v2/activity/workbuddy/banner"
	campaignTasksPath      = "/portal/activity/tasks"
	campaignTaskClaimPath  = "/portal/activity/tasks/{code}/claim"
)

// 任务的领取状态，与官网页面的写法一致。
const (
	TaskNotAccepted = "not_accepted" // 还没有接受
	TaskAccepted    = "accepted"     // 已接受，尚未开始
	TaskInProgress  = "in_progress"  // 进行中
	TaskCompleted   = "completed"    // 已完成，可以领取奖励
	TaskClaimed     = "claimed"      // 奖励已领取
)

// 旅行的三种状态。
const (
	TravelIdle      = "idle"      // 在家，可以派出
	TravelTraveling = "traveling" // 旅行中
	TravelArrived   = "arrived"   // 已返回，可以领取奖励
)

// 连登奖励的三个档位，按从低到高排列。
const (
	TierStarter   = "7d"
	TierAdvanced  = "14d"
	TierLegendary = "28d"
)

// 连登档位的状态。
const (
	TierAvailable = "available" // 连登天数已达到，本月还没有兑换
	TierLocked    = "locked"    // 连登天数不足
	TierClaimed   = "claimed"   // 本月已经兑换
)

var (
	// GrowthTiers 是连登奖励的档位，GrowthTierDays 是各档要求的连续天数。
	GrowthTiers    = []string{TierStarter, TierAdvanced, TierLegendary}
	GrowthTierDays = map[string]int64{TierStarter: 7, TierAdvanced: 14, TierLegendary: 28}
)

// 成长中心里需要调用方区分的几种拒绝原因。
var (
	// ErrTravelDailyLimit 表示今天的旅行次数已经用完。
	ErrTravelDailyLimit = errors.New("buddy: travel daily limit reached")
	// ErrNoBuddy 表示账号还没有 Buddy，需要先在成长中心领取。
	ErrNoBuddy = errors.New("buddy: no active buddy")
	// ErrTravelLocationUnavailable 表示要去的地点当前不可用（已下线或还没开放），可以换一个地点。
	ErrTravelLocationUnavailable = errors.New("buddy: travel location is not available")
	// ErrStreakNotEnough 表示连续活跃天数没有达到要兑换的档位。
	ErrStreakNotEnough = errors.New("buddy: login streak is not long enough")
	// ErrLotteryClosed 表示抽奖活动当前没有开启。
	ErrLotteryClosed = errors.New("buddy: lottery is not open")
	// ErrLotteryNoChance 表示没有抽奖次数。
	ErrLotteryNoChance = errors.New("buddy: no lottery chance left")
)

// GrowthTask 是成长中心的一项任务；只保留判断能否领取与展示进度所需的字段。
type GrowthTask struct {
	Code         string  `json:"code"`
	Title        string  `json:"title"`
	Description  string  `json:"description"`
	Type         string  `json:"type"` // 官方的任务类型，新手任务为 beginner
	AcceptStatus string  `json:"accept_status"`
	Progress     int64   `json:"progress"`    // 当前进度
	Target       int64   `json:"target"`      // 目标进度
	Locked       bool    `json:"locked"`      // 前置任务没有完成，暂时不能接受
	RewardType   string  `json:"reward_type"` // credit / energy / buddy / badge / none
	RewardCredit float64 `json:"reward_credit"`
	RewardEnergy float64 `json:"reward_energy"`
	// JumpURL 是官方页面上的「去完成」地址，需要真人在客户端里操作时使用。
	JumpURL string `json:"jump_url"`
}

// GrowthAcceptResult 是接受一个任务的结果。
type GrowthAcceptResult struct {
	Code    string `json:"code"` // 任务代码；上游没有指明时为空
	OK      bool   `json:"ok"`
	Message string `json:"message"` // 被拒绝时的原因
}

// GrowthReward 是领取任务奖励后到账的内容。
type GrowthReward struct {
	Credit float64 `json:"credit"`
	Energy float64 `json:"energy"`
	Buddy  bool    `json:"buddy"` // 奖励是一只 Buddy
}

// GrowthTier 是一档连登奖励。
type GrowthTier struct {
	Tier    string  `json:"tier"` // 7d / 14d / 28d
	Days    int64   `json:"days"`
	Status  string  `json:"status"` // available / locked / claimed
	Credit  float64 `json:"credit"`
	Energy  float64 `json:"energy"`
	Cards   int64   `json:"cards"`   // 补登卡
	Chances int64   `json:"chances"` // 抽奖次数
}

// GrowthStreak 是连续活跃（连登）的状态。活跃的口径是当天完成一次有效对话。
type GrowthStreak struct {
	Days           int64        `json:"days"`      // 本月连续活跃天数
	NextTier       string       `json:"next_tier"` // 下一档；已到最高档时为空
	LaunchDate     string       `json:"launch_date"`
	Tiers          []GrowthTier `json:"tiers"` // 按 7d、14d、28d 排列
	MakeupCards    int64        `json:"makeup_cards"`
	MakeupCardsMax int64        `json:"makeup_cards_max"`
	// MakeupDates 是已经补登过的日期（YYYY-MM-DD），补登时需要排除。
	MakeupDates []string `json:"makeup_dates,omitempty"`
}

// AvailableTiers 返回本月可以兑换的档位。
func (s GrowthStreak) AvailableTiers() []string {
	var out []string
	for _, tier := range s.Tiers {
		if tier.Status == TierAvailable {
			out = append(out, tier.Tier)
		}
	}
	return out
}

// GrowthRedeemResult 是一次连登兑换的发放结果。
type GrowthRedeemResult struct {
	Credit  float64 `json:"credit"`
	Energy  float64 `json:"energy"`
	Cards   int64   `json:"cards"`
	Chances int64   `json:"chances"`
	// Already 为 true 表示本月已经兑换过这一档，本次没有发放。
	Already bool `json:"already"`
}

// TravelLocation 是一个可以派 Buddy 前去的地点。
type TravelLocation struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	ExpireAt    int64  `json:"expire_at"`
}

// TravelStatus 是 Buddy 旅行的当前状态；不含任何令牌。
type TravelStatus struct {
	State             string          `json:"state"` // idle / traveling / arrived
	Location          *TravelLocation `json:"location,omitempty"`
	RecordID          int64           `json:"record_id,omitempty"` // 旅行记录 ID，领取时带回
	DepartAt          int64           `json:"depart_at"`
	ArriveAt          int64           `json:"arrive_at"` // 预计返回时间
	DailyLimitReached bool            `json:"daily_limit_reached"`
	RewardType        string          `json:"reward_type"` // arrived 时可领的奖励：credit / energy
	RewardCredit      float64         `json:"reward_credit"`
	RewardEnergy      float64         `json:"reward_energy"`
}

// TravelReward 是领取旅行奖励后到账的内容。
type TravelReward struct {
	Type   string  `json:"type"` // credit / energy
	Credit float64 `json:"credit"`
	Energy float64 `json:"energy"`
}

// ClaimStatus 是新人礼包或补偿的领取状态。
type ClaimStatus struct {
	Active    bool   `json:"active"` // 当前有可以领取的礼包或补偿
	Claimed   bool   `json:"claimed"`
	EndAt     int64  `json:"end_at"` // 活动截止时间，没有时为 0
	BadgeText string `json:"badge_text"`
}

// LotterySummary 是抽奖活动的概况。
type LotterySummary struct {
	Enabled bool  `json:"enabled"`
	Chances int64 `json:"chances"` // 剩余抽奖次数
}

// LotteryPrize 是一次抽奖的结果；上游的奖品结构没有固定写法，这里只取出常见的字段。
type LotteryPrize struct {
	Type   string  `json:"type"` // credit / physical / energy 等
	Name   string  `json:"name"`
	Credit float64 `json:"credit"`
	// NeedAddress 表示抽中实物奖，需要到成长中心填写收件信息。
	NeedAddress bool            `json:"need_address,omitempty"`
	Raw         json.RawMessage `json:"raw,omitempty"`
}

// InviteProgress 是邀请好友活动的进度；只读。
type InviteProgress struct {
	InviteCode           string  `json:"invite_code"`
	InviteCount          int64   `json:"invite_count"`
	ValidInviteCount     int64   `json:"valid_invite_count"`
	MaxInviteCount       int64   `json:"max_invite_count"`
	TotalCredits         float64 `json:"total_credits"` // 邀请累计获得的积分
	InviterRewardCredits float64 `json:"inviter_reward_credits"`
	InviteeRewardCredits float64 `json:"invitee_reward_credits"` // 好友注册即得的积分
	WelcomeCredits       float64 `json:"welcome_credits"`
}

// growthHeaders 构造成长中心请求的请求头：与计费接口相同，带访问令牌与身份头。
func (c *Client) growthHeaders(accessToken, uid, enterpriseID, domain string) map[string]string {
	return c.identityHeaders(accessToken, uid, enterpriseID, domain)
}

// growthCall 按接口清单向成长中心发请求并取出 data；非 2xx 或业务码非 0 时返回带状态码与说明的上游错误。
func (c *Client) growthCall(ctx context.Context, id EndpointID, body any, headers map[string]string) (json.RawMessage, error) {
	env, status, err := c.Do(ctx, id, nil, body, headers)
	if err != nil {
		return nil, err
	}
	spec, _ := EndpointByID(id)
	if status < http.StatusOK || status >= http.StatusMultipleChoices || (env.Code != nil && *env.Code != 0) {
		return nil, newUpstreamError(spec.Method, spec.Path(), status, env)
	}
	return env.Data, nil
}

// upstreamRejection 取出错误里的上游拒绝信息；网络错误等不是上游拒绝时返回 false。
func upstreamRejection(err error) (*UpstreamError, bool) {
	var up *UpstreamError
	if errors.As(err, &up) {
		return up, true
	}
	return nil, false
}

// rejectedWith 判断上游拒绝的说明里是否包含某段文字（不区分大小写）。
func rejectedWith(err error, text string) bool {
	up, ok := upstreamRejection(err)
	return ok && strings.Contains(strings.ToLower(up.Msg), strings.ToLower(text))
}

// rejectedMessage 返回上游拒绝的说明；不是上游拒绝时返回错误本身。
func rejectedMessage(err error) string {
	if up, ok := upstreamRejection(err); ok {
		return firstNonEmpty(up.Msg, up.Error())
	}
	return err.Error()
}

// decodeGrowth 把响应的 data 解码成 T；字段名同时接受下划线与驼峰写法，数值接受数字、字符串与 null。
func decodeGrowth[T any](data json.RawMessage, what string) (T, error) {
	var out T
	if !isJSONObject(data) {
		return out, fmt.Errorf("buddy: %s response has no data", what)
	}
	raw, err := profileCamelKeys(data)
	if err != nil {
		return out, fmt.Errorf("buddy: decode %s: %w", what, err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("buddy: decode %s: %w", what, err)
	}
	return out, nil
}

// newClientToken 生成兑换与抽奖用的防重复提交标记。官方页面用「前缀-随机串」，服务端只要求每次请求各不相同。
func newClientToken(prefix string) string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	}
	return prefix + "-" + hex.EncodeToString(buf)
}

// GrowthTasks 查询成长中心的任务列表：GET /v2/activity/growth/tasks。
func (c *Client) GrowthTasks(ctx context.Context, accessToken, uid, enterpriseID, domain string) ([]GrowthTask, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, errors.New("buddy: access token is empty")
	}
	data, err := c.growthCall(ctx, EndpointGrowthTasks, nil, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return nil, err
	}
	wire, err := decodeGrowth[growthTasksWire](data, growthTasksPath)
	if err != nil {
		return nil, err
	}
	out := make([]GrowthTask, 0, len(wire.Tasks))
	for _, item := range wire.Tasks {
		out = append(out, item.task())
	}
	return out, nil
}

// growthTasksWire 是任务列表的响应；字段名在解码前已去掉下划线（见 decodeGrowth），所以标签里不写下划线。
type growthTasksWire struct {
	Tasks []growthTaskWire `json:"tasks"`
}

type growthTaskWire struct {
	TaskCode     profileText  `json:"taskcode"`
	Title        profileText  `json:"title"`
	TaskDesc     profileText  `json:"taskdesc"`
	TaskType     profileText  `json:"tasktype"`
	JumpURL      profileText  `json:"jumpurl"`
	RewardCredit flexFloat64  `json:"rewardcredit"`
	RewardEnergy flexFloat64  `json:"rewardenergy"`
	BadgeName    profileText  `json:"badgename"`
	HasReward    *profileBool `json:"hasreward"`
	RewardBuddy  profileBool  `json:"rewardbuddy"`
	AcceptStatus profileText  `json:"acceptstatus"`
	Progress     struct {
		Current flexInt64 `json:"current"`
		Target  flexInt64 `json:"target"`
	} `json:"progress"`
	Locked profileBool `json:"locked"`
}

func (w growthTaskWire) task() GrowthTask {
	task := GrowthTask{
		Code:         string(w.TaskCode),
		Title:        string(w.Title),
		Description:  string(w.TaskDesc),
		Type:         string(w.TaskType),
		AcceptStatus: string(w.AcceptStatus),
		Progress:     int64(w.Progress.Current),
		Target:       int64(w.Progress.Target),
		Locked:       bool(w.Locked),
		RewardCredit: float64(w.RewardCredit),
		RewardEnergy: float64(w.RewardEnergy),
		JumpURL:      string(w.JumpURL),
	}
	// 没有奖励的任务（has_reward 为 false）不展示奖励数量，也不参与领取。
	if w.HasReward != nil && !bool(*w.HasReward) {
		task.RewardType, task.RewardCredit, task.RewardEnergy = "none", 0, 0
		return task
	}
	switch {
	case w.RewardCredit > 0:
		task.RewardType = "credit"
	case w.RewardEnergy > 0:
		task.RewardType = "energy"
	case bool(w.RewardBuddy):
		task.RewardType = "buddy"
	case string(w.BadgeName) != "":
		task.RewardType = "badge"
	default:
		task.RewardType = "none"
	}
	return task
}

// GrowthTasksAccept 接受任务：POST /activity/growth/tasks/accept，请求体 {task_codes}。
// 上游逐个返回结果，被拒绝的任务不算出错，而是带回原因。
func (c *Client) GrowthTasksAccept(ctx context.Context, accessToken, uid, enterpriseID, domain string, codes []string) ([]GrowthAcceptResult, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, errors.New("buddy: access token is empty")
	}
	if len(codes) == 0 {
		return nil, errors.New("buddy: no task codes to accept")
	}
	data, err := c.growthCall(ctx, EndpointGrowthTasksAccept, map[string]any{"task_codes": codes}, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return nil, err
	}
	wire, err := decodeGrowth[growthAcceptWire](data, growthTasksAcceptPath)
	if err != nil {
		return nil, err
	}
	out := make([]GrowthAcceptResult, 0, len(wire.Results))
	for _, item := range wire.Results {
		out = append(out, GrowthAcceptResult{
			Code:    string(item.TaskCode),
			OK:      !strings.EqualFold(strings.TrimSpace(string(item.Status)), "error"),
			Message: string(item.Message),
		})
	}
	return out, nil
}

// growthAcceptWire 是接受任务的响应。
type growthAcceptWire struct {
	Results []struct {
		TaskCode profileText `json:"taskcode"`
		Status   profileText `json:"status"`
		Message  profileText `json:"message"`
	} `json:"results"`
}

// GrowthTaskClaim 领取一项已完成任务的奖励：POST /activity/growth/tasks/{code}/claim，请求体是空对象。
func (c *Client) GrowthTaskClaim(ctx context.Context, accessToken, uid, enterpriseID, domain, taskCode string) (GrowthReward, error) {
	taskCode = strings.TrimSpace(taskCode)
	if strings.TrimSpace(accessToken) == "" {
		return GrowthReward{}, errors.New("buddy: access token is empty")
	}
	if taskCode == "" || strings.ContainsAny(taskCode, "/?#") {
		return GrowthReward{}, errors.New("buddy: task code is required")
	}
	spec, _ := EndpointByID(EndpointGrowthTaskClaim)
	target := c.cfg.Endpoint + strings.ReplaceAll(spec.Path(), "{code}", url.PathEscape(taskCode))
	env, status, err := c.doURL(ctx, spec.Method, target, map[string]any{}, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return GrowthReward{}, err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices || (env.Code != nil && *env.Code != 0) {
		return GrowthReward{}, newUpstreamError(spec.Method, spec.Path(), status, env)
	}
	wire, err := decodeGrowth[growthRewardWire](env.Data, growthTaskClaimPath)
	if err != nil {
		return GrowthReward{}, err
	}
	return GrowthReward{
		Credit: float64(wire.Credit), Energy: float64(wire.Energy), Buddy: isJSONObject(wire.Buddy),
	}, nil
}

// growthRewardWire 是任务奖励的响应；buddy 是一个对象，领到 Buddy 时才存在。
type growthRewardWire struct {
	Credit flexFloat64     `json:"credit"`
	Energy flexFloat64     `json:"energy"`
	Buddy  json.RawMessage `json:"buddy"`
}

// GrowthStreak 查询连登状态：GET /activity/growth/streak。三个档位始终按 7d、14d、28d 返回。
func (c *Client) GrowthStreak(ctx context.Context, accessToken, uid, enterpriseID, domain string) (GrowthStreak, error) {
	if strings.TrimSpace(accessToken) == "" {
		return GrowthStreak{}, errors.New("buddy: access token is empty")
	}
	data, err := c.growthCall(ctx, EndpointGrowthStreak, nil, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return GrowthStreak{}, err
	}
	wire, err := decodeGrowth[growthStreakWire](data, growthStreakPath)
	if err != nil {
		return GrowthStreak{}, err
	}
	days := int64(wire.Streak.Days)
	statuses := map[string]string{
		TierStarter:   string(wire.RedemptionStatus.Tier7d),
		TierAdvanced:  string(wire.RedemptionStatus.Tier14d),
		TierLegendary: string(wire.RedemptionStatus.Tier28d),
	}
	rewards := map[string]growthTierWire{}
	for _, item := range wire.RedemptionStatus.Tiers {
		rewards[strings.TrimSpace(string(item.Tier))] = item
	}
	out := GrowthStreak{
		Days: days, NextTier: string(wire.Streak.NextTier), LaunchDate: string(wire.Streak.LaunchDate),
		Tiers:          make([]GrowthTier, 0, len(GrowthTiers)),
		MakeupCards:    int64(wire.MakeupCards.Balance),
		MakeupCardsMax: int64(wire.MakeupCards.Max),
	}
	for _, date := range wire.Streak.MakeupDates {
		if text := strings.TrimSpace(string(date)); text != "" {
			out.MakeupDates = append(out.MakeupDates, text)
		}
	}
	for _, tier := range GrowthTiers {
		need := GrowthTierDays[tier]
		status := strings.ToLower(strings.TrimSpace(statuses[tier]))
		if status == "" {
			// 上游没有给出状态时按天数推算。
			status = TierLocked
			if days >= need {
				status = TierAvailable
			}
		}
		item := rewards[tier]
		out.Tiers = append(out.Tiers, GrowthTier{
			Tier: tier, Days: need, Status: status,
			Credit: float64(item.Credit), Energy: float64(item.Energy), Cards: int64(item.Cards), Chances: int64(item.Chances),
		})
	}
	return out, nil
}

// growthStreakWire 是连登状态的响应。
type growthStreakWire struct {
	Streak struct {
		Days        flexInt64     `json:"days"`
		NextTier    profileText   `json:"nexttier"`
		LaunchDate  profileText   `json:"launchdate"`
		MakeupDates []profileText `json:"makeupdates"`
	} `json:"streak"`
	RedemptionStatus struct {
		Tier7d  profileText      `json:"tier7dstatus"`
		Tier14d profileText      `json:"tier14dstatus"`
		Tier28d profileText      `json:"tier28dstatus"`
		Tiers   []growthTierWire `json:"tiers"`
	} `json:"redemptionstatus"`
	MakeupCards struct {
		Balance flexInt64 `json:"balance"`
		Max     flexInt64 `json:"max"`
	} `json:"makeupcards"`
}

// growthTierWire 是一档奖励：档位加上各项奖励的数量，字段名与官网页面读取的写法一致。
type growthTierWire struct {
	Tier    profileText `json:"tier"`
	Credit  flexFloat64 `json:"credit"`
	Energy  flexFloat64 `json:"energy"`
	Cards   flexInt64   `json:"cards"`
	Chances flexInt64   `json:"chances"`
}

// GrowthRedeem 兑换一档连登奖励：POST /activity/growth/redeem，请求体 {tier, client_token}。
// 本月已经兑换过时返回 Already 为 true 且不算出错；连续天数不足时返回 ErrStreakNotEnough。
func (c *Client) GrowthRedeem(ctx context.Context, accessToken, uid, enterpriseID, domain, tier string) (GrowthRedeemResult, error) {
	tier = strings.TrimSpace(tier)
	if strings.TrimSpace(accessToken) == "" {
		return GrowthRedeemResult{}, errors.New("buddy: access token is empty")
	}
	if _, known := GrowthTierDays[tier]; !known {
		return GrowthRedeemResult{}, fmt.Errorf("buddy: unknown streak tier %q", tier)
	}
	body := map[string]any{"tier": tier, "client_token": newClientToken("redeem")}
	data, err := c.growthCall(ctx, EndpointGrowthRedeem, body, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		up, rejected := upstreamRejection(err)
		switch {
		case rejected && up.Status == http.StatusConflict:
			// 409 既可能是重复提交，也可能是本月已兑换：两者都表示这次不用再发，具体发放以之后的查询为准。
			return GrowthRedeemResult{Already: true}, nil
		case rejected && up.Status == http.StatusForbidden:
			return GrowthRedeemResult{}, fmt.Errorf("%w: %s", ErrStreakNotEnough, rejectedMessage(err))
		}
		return GrowthRedeemResult{}, err
	}
	wire, err := decodeGrowth[growthRedeemWire](data, growthRedeemPath)
	if err != nil {
		return GrowthRedeemResult{}, err
	}
	return GrowthRedeemResult{
		Credit: float64(wire.CreditGranted), Energy: float64(wire.EnergyGranted),
		Cards: int64(wire.CardsGranted), Chances: int64(wire.ChancesGranted),
	}, nil
}

// growthRedeemWire 是兑换的响应。
type growthRedeemWire struct {
	CreditGranted  flexFloat64 `json:"creditgranted"`
	EnergyGranted  flexFloat64 `json:"energygranted"`
	CardsGranted   flexInt64   `json:"cardsgranted"`
	ChancesGranted flexInt64   `json:"chancesgranted"`
}

// GrowthEnergy 查询能量余额：GET /activity/growth/energy。能量用来开 Buddy 盲盒，不是积分。
func (c *Client) GrowthEnergy(ctx context.Context, accessToken, uid, enterpriseID, domain string) (float64, error) {
	if strings.TrimSpace(accessToken) == "" {
		return 0, errors.New("buddy: access token is empty")
	}
	data, err := c.growthCall(ctx, EndpointGrowthEnergy, nil, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return 0, err
	}
	wire, err := decodeGrowth[struct {
		Balance flexFloat64 `json:"balance"`
	}](data, growthEnergyPath)
	if err != nil {
		return 0, err
	}
	return float64(wire.Balance), nil
}

// ReportChatActivity 发送一条对话活跃上报：POST /v2/report。
// 事件形状对齐官方客户端 chat_request_send；userId 必填，缺失会被上游静默丢弃。
func (c *Client) ReportChatActivity(ctx context.Context, accessToken, uid, enterpriseID, domain, conversationID, requestID string) error {
	if strings.TrimSpace(accessToken) == "" {
		return errors.New("buddy: access token is empty")
	}
	if strings.TrimSpace(conversationID) == "" {
		conversationID = fmt.Sprintf("mm-%d", time.Now().UnixMilli())
	}
	if strings.TrimSpace(requestID) == "" {
		requestID = conversationID
	}
	now := time.Now().UnixMilli()
	ev := map[string]any{
		"eventCode": "chat_request_send", "timestamp": now, "reportDelay": 0,
		"mode": "craft", "conversationId": conversationID, "requestId": requestID,
		"inputLength": 12, "requestModelId": "deepseek-v4-flash", "requestModelName": "DeepSeek V4 Flash",
		"isPlan": false, "isAutoExecuteTerminal": false, "isAutoModify": false, "codebaseEnable": false,
		"maxToken": 0, "maxSteps": 0, "temperature": 0, "maxRetries": 0,
		"mentionContexts": []any{}, "knowledgeId": []any{}, "knowledgeName": []any{},
		"codebaseId": "", "mentionContextCount": 0, "command": "", "expertId": "", "recommendId": "",
		"skillId": "", "skillCount": 0, "totalCount": 0, "fileUri": "", "presentAt": now,
		"traceId": "", "rootRequestId": conversationID, "parentConversationId": conversationID,
		"agentName": "default", "agentType": "conversation", "userId": uid,
	}
	_, err := c.growthCall(ctx, EndpointActivityReport, []map[string]any{ev}, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	return err
}

// TravelConfig 查询可以派 Buddy 前去的地点：GET /activity/growth/buddy/travel/config。地点为空表示活动没有开放。
func (c *Client) TravelConfig(ctx context.Context, accessToken, uid, enterpriseID, domain string) ([]TravelLocation, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, errors.New("buddy: access token is empty")
	}
	data, err := c.growthCall(ctx, EndpointTravelConfig, nil, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return nil, err
	}
	wire, err := decodeGrowth[struct {
		Locations []travelLocationWire `json:"locations"`
	}](data, travelConfigPath)
	if err != nil {
		return nil, err
	}
	out := make([]TravelLocation, 0, len(wire.Locations))
	for _, item := range wire.Locations {
		out = append(out, item.location())
	}
	return out, nil
}

type travelLocationWire struct {
	ID          profileText `json:"id"`
	Name        profileText `json:"name"`
	Description profileText `json:"description"`
	ExpireAt    flexTime    `json:"expireat"`
}

func (w travelLocationWire) location() TravelLocation {
	return TravelLocation{
		ID: string(w.ID), Name: string(w.Name), Description: string(w.Description), ExpireAt: int64(w.ExpireAt),
	}
}

// TravelStatus 查询 Buddy 旅行的当前状态：GET /activity/growth/buddy/travel/status。
func (c *Client) TravelStatus(ctx context.Context, accessToken, uid, enterpriseID, domain string) (TravelStatus, error) {
	if strings.TrimSpace(accessToken) == "" {
		return TravelStatus{}, errors.New("buddy: access token is empty")
	}
	data, err := c.growthCall(ctx, EndpointTravelStatus, nil, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return TravelStatus{}, err
	}
	return decodeTravelStatus(data)
}

// travelStatusWire 是旅行状态的响应，也是派出接口的响应。
type travelStatusWire struct {
	State             profileText         `json:"state"`
	Location          *travelLocationWire `json:"location"`
	RecordID          flexInt64           `json:"recordid"`
	DepartAt          flexInt64           `json:"departat"`
	ArriveAt          flexInt64           `json:"arriveat"`
	DailyLimitReached profileBool         `json:"dailylimitreached"`
	RewardType        profileText         `json:"rewardtype"`
	RewardCredit      flexFloat64         `json:"rewardcredit"`
	RewardEnergy      flexFloat64         `json:"rewardenergy"`
}

func decodeTravelStatus(data json.RawMessage) (TravelStatus, error) {
	wire, err := decodeGrowth[travelStatusWire](data, travelStatusPath)
	if err != nil {
		return TravelStatus{}, err
	}
	status := TravelStatus{
		State: strings.ToLower(strings.TrimSpace(string(wire.State))), RecordID: int64(wire.RecordID),
		DepartAt: int64(wire.DepartAt), ArriveAt: int64(wire.ArriveAt),
		DailyLimitReached: bool(wire.DailyLimitReached), RewardType: strings.TrimSpace(string(wire.RewardType)),
		RewardCredit: float64(wire.RewardCredit), RewardEnergy: float64(wire.RewardEnergy),
	}
	if status.State == "" {
		status.State = TravelIdle
	}
	if wire.Location != nil {
		location := wire.Location.location()
		status.Location = &location
	}
	return status, nil
}

// TravelDepart 派 Buddy 去某个地点旅行：POST /activity/growth/buddy/travel/depart，请求体 {location_id}。
// 每人每天只能派出一次；次数用完、还没有 Buddy、地点不可用时返回对应的错误，已在旅行中时返回当前状态。
func (c *Client) TravelDepart(ctx context.Context, accessToken, uid, enterpriseID, domain, locationID string) (TravelStatus, error) {
	if strings.TrimSpace(accessToken) == "" {
		return TravelStatus{}, errors.New("buddy: access token is empty")
	}
	if strings.TrimSpace(locationID) == "" {
		return TravelStatus{}, errors.New("buddy: location id is required")
	}
	// 上游按数字接收地点 ID；地点列表里的 id 是数字，传字符串会被拒绝为 400 invalid request。
	var locationValue any = locationID
	if n, err := strconv.Atoi(strings.TrimSpace(locationID)); err == nil {
		locationValue = n
	}
	body := map[string]any{"location_id": locationValue}
	data, err := c.growthCall(ctx, EndpointTravelDepart, body, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		up, rejected := upstreamRejection(err)
		switch {
		case rejected && (up.Status == http.StatusTooManyRequests || rejectedWith(err, "daily limit")):
			return TravelStatus{}, fmt.Errorf("%w: %s", ErrTravelDailyLimit, rejectedMessage(err))
		case rejectedWith(err, "no active buddy"):
			return TravelStatus{}, fmt.Errorf("%w: %s", ErrNoBuddy, rejectedMessage(err))
		case rejectedWith(err, "not available"):
			return TravelStatus{}, fmt.Errorf("%w: %s", ErrTravelLocationUnavailable, rejectedMessage(err))
		case rejectedWith(err, "already traveling"):
			return c.TravelStatus(ctx, accessToken, uid, enterpriseID, domain)
		}
		return TravelStatus{}, err
	}
	return decodeTravelStatus(data)
}

// TravelClaim 领取旅行奖励：POST /activity/growth/buddy/travel/claim，请求体带 record_id（有记录 ID 时）。
// Buddy 返回后才能领取。
func (c *Client) TravelClaim(ctx context.Context, accessToken, uid, enterpriseID, domain string, recordID int64) (TravelReward, error) {
	if strings.TrimSpace(accessToken) == "" {
		return TravelReward{}, errors.New("buddy: access token is empty")
	}
	body := map[string]any{}
	if recordID > 0 {
		body["record_id"] = recordID
	}
	data, err := c.growthCall(ctx, EndpointTravelClaim, body, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return TravelReward{}, err
	}
	wire, err := decodeGrowth[travelRewardWire](data, travelClaimPath)
	if err != nil {
		return TravelReward{}, err
	}
	return travelRewardOf(wire.RewardType, wire.RewardCredit, wire.RewardEnergy), nil
}

type travelRewardWire struct {
	RewardType   profileText `json:"rewardtype"`
	RewardCredit flexFloat64 `json:"rewardcredit"`
	RewardEnergy flexFloat64 `json:"rewardenergy"`
}

// travelRewardOf 把奖励的三个字段整理成结果；类型缺失时按哪一项有数值推断。
func travelRewardOf(kind profileText, credit, energy flexFloat64) TravelReward {
	reward := TravelReward{
		Type: strings.ToLower(strings.TrimSpace(string(kind))), Credit: float64(credit), Energy: float64(energy),
	}
	if reward.Type == "" {
		switch {
		case reward.Energy > 0 && reward.Credit <= 0:
			reward.Type = "energy"
		default:
			reward.Type = "credit"
		}
	}
	return reward
}

// GiftStatus 查询新人礼包的领取状态：POST /billing/meter/check-gift-claimed。
func (c *Client) GiftStatus(ctx context.Context, accessToken, uid, enterpriseID, domain string) (ClaimStatus, error) {
	return c.claimStatus(ctx, EndpointGiftStatus, giftStatusPath, accessToken, uid, enterpriseID, domain)
}

// ClaimGift 领取新人礼包：POST /billing/meter/claim-gift。
func (c *Client) ClaimGift(ctx context.Context, accessToken, uid, enterpriseID, domain string) error {
	return c.claimOnce(ctx, EndpointGiftClaim, giftClaimPath, accessToken, uid, enterpriseID, domain)
}

// CompensationStatus 查询补偿的领取状态：POST /billing/meter/compensation-status。
func (c *Client) CompensationStatus(ctx context.Context, accessToken, uid, enterpriseID, domain string) (ClaimStatus, error) {
	return c.claimStatus(ctx, EndpointCompensationStatus, compensationStatusPath, accessToken, uid, enterpriseID, domain)
}

// ClaimCompensation 领取补偿：POST /billing/meter/claim-compensation。
func (c *Client) ClaimCompensation(ctx context.Context, accessToken, uid, enterpriseID, domain string) error {
	return c.claimOnce(ctx, EndpointCompensationClaim, compensationClaimPath, accessToken, uid, enterpriseID, domain)
}

// claimStatus 查询礼包或补偿的状态；两个接口的返回结构相同。
func (c *Client) claimStatus(ctx context.Context, id EndpointID, path, accessToken, uid, enterpriseID, domain string) (ClaimStatus, error) {
	if strings.TrimSpace(accessToken) == "" {
		return ClaimStatus{}, errors.New("buddy: access token is empty")
	}
	data, err := c.growthCall(ctx, id, map[string]any{}, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return ClaimStatus{}, err
	}
	wire, err := decodeGrowth[struct {
		Active    profileBool `json:"active"`
		Claimed   profileBool `json:"claimed"`
		EndAt     flexTime    `json:"endtime"`
		BadgeText profileText `json:"badgetext"`
	}](data, path)
	if err != nil {
		return ClaimStatus{}, err
	}
	return ClaimStatus{
		Active: bool(wire.Active), Claimed: bool(wire.Claimed), EndAt: int64(wire.EndAt), BadgeText: string(wire.BadgeText),
	}, nil
}

// claimOnce 领取礼包或补偿；两个接口都以业务码 0 表示成功。
func (c *Client) claimOnce(ctx context.Context, id EndpointID, path, accessToken, uid, enterpriseID, domain string) error {
	if strings.TrimSpace(accessToken) == "" {
		return errors.New("buddy: access token is empty")
	}
	_, err := c.growthCall(ctx, id, map[string]any{}, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	return err
}

// LotterySummary 查询抽奖概况：GET /activity/growth/lottery/summary。活动没有开启时 Enabled 为 false。
func (c *Client) LotterySummary(ctx context.Context, accessToken, uid, enterpriseID, domain string) (LotterySummary, error) {
	if strings.TrimSpace(accessToken) == "" {
		return LotterySummary{}, errors.New("buddy: access token is empty")
	}
	data, err := c.growthCall(ctx, EndpointLotterySummary, nil, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return LotterySummary{}, err
	}
	wire, err := decodeGrowth[struct {
		Chances flexInt64 `json:"chances"`
		Module  *struct {
			Enabled profileBool `json:"enabled"`
		} `json:"module"`
	}](data, lotterySummaryPath)
	if err != nil {
		return LotterySummary{}, err
	}
	summary := LotterySummary{Chances: int64(wire.Chances)}
	summary.Enabled = wire.Module != nil && bool(wire.Module.Enabled)
	return summary, nil
}

// LotteryDraw 抽一次奖：POST /activity/growth/lottery/draw，请求体 {client_token}。
// 活动没有开启、没有抽奖次数时返回对应的错误。
func (c *Client) LotteryDraw(ctx context.Context, accessToken, uid, enterpriseID, domain string) (LotteryPrize, error) {
	if strings.TrimSpace(accessToken) == "" {
		return LotteryPrize{}, errors.New("buddy: access token is empty")
	}
	data, err := c.growthCall(ctx, EndpointLotteryDraw, map[string]any{"client_token": newClientToken("draw")}, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		switch {
		case rejectedWith(err, "lottery disabled"):
			return LotteryPrize{}, fmt.Errorf("%w: %s", ErrLotteryClosed, rejectedMessage(err))
		case rejectedWith(err, "insufficient lottery chance"):
			return LotteryPrize{}, fmt.Errorf("%w: %s", ErrLotteryNoChance, rejectedMessage(err))
		}
		return LotteryPrize{}, err
	}
	return decodeLotteryPrize(data)
}

// decodeLotteryPrize 从抽奖结果里取出常见的字段；结构对不上时只保留原始内容，不报错。
func decodeLotteryPrize(data json.RawMessage) (LotteryPrize, error) {
	prize := LotteryPrize{Raw: data}
	if !isJSONObject(data) {
		return prize, nil
	}
	raw, err := profileCamelKeys(data)
	if err != nil {
		return prize, fmt.Errorf("buddy: decode %s: %w", lotteryDrawPath, err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return prize, fmt.Errorf("buddy: decode %s: %w", lotteryDrawPath, err)
	}
	pick := func(keys ...string) string {
		for _, key := range keys {
			if value, ok := fields[key]; ok {
				return checkinText(value)
			}
		}
		return ""
	}
	prize.Type = strings.ToLower(pick("rewardtype", "prizetype", "type"))
	prize.Name = pick("prizename", "name", "rewardname")
	for _, key := range []string{"credit", "rewardcredit", "credits"} {
		if value, ok := fields[key]; ok {
			if number, ok := checkinNumber(value); ok {
				prize.Credit = number
				break
			}
		}
	}
	for _, key := range []string{"needaddress", "requireaddress"} {
		if value, ok := fields[key]; ok {
			var flag profileBool
			if json.Unmarshal(value, &flag) == nil && bool(flag) {
				prize.NeedAddress = true
				break
			}
		}
	}
	return prize, nil
}

// InviteProgress 查询邀请好友的进度：GET /activity/workbuddy/invitation/v2/my-progress。
func (c *Client) InviteProgress(ctx context.Context, accessToken, uid, enterpriseID, domain string) (InviteProgress, error) {
	if strings.TrimSpace(accessToken) == "" {
		return InviteProgress{}, errors.New("buddy: access token is empty")
	}
	data, err := c.growthCall(ctx, EndpointInviteProgress, nil, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return InviteProgress{}, err
	}
	wire, err := decodeGrowth[struct {
		InviteCode           profileText `json:"invitecode"`
		InviteCount          flexInt64   `json:"invitecount"`
		ValidInviteCount     flexInt64   `json:"validinvitecount"`
		MaxInviteCount       flexInt64   `json:"maxinvitecount"`
		TotalCredits         flexFloat64 `json:"totalcredits"`
		InviterRewardCredits flexFloat64 `json:"inviterrewardcredits"`
		InviteeRewardCredits flexFloat64 `json:"inviteerewardcredits"`
		WelcomeCredits       flexFloat64 `json:"welcomecredits"`
	}](data, inviteProgressPath)
	if err != nil {
		return InviteProgress{}, err
	}
	return InviteProgress{
		InviteCode: string(wire.InviteCode), InviteCount: int64(wire.InviteCount), ValidInviteCount: int64(wire.ValidInviteCount),
		MaxInviteCount: int64(wire.MaxInviteCount), TotalCredits: float64(wire.TotalCredits),
		InviterRewardCredits: float64(wire.InviterRewardCredits), InviteeRewardCredits: float64(wire.InviteeRewardCredits),
		WelcomeCredits: float64(wire.WelcomeCredits),
	}, nil
}

// miniprogramHeaders 在小程序通道的请求头上加 X-Client-Platform；小程序下发的任务
// （如校园日、小程序首对话）只在带这个头时才能看到、接受与领奖。
func miniprogramHeaders(base map[string]string) map[string]string {
	out := make(map[string]string, len(base)+1)
	for key, value := range base {
		out[key] = value
	}
	out["X-Client-Platform"] = "miniprogram"
	return out
}

// GrowthTasksMP 查询小程序通道的任务列表：GET /v2/activity/growth/tasks（带小程序头）。
func (c *Client) GrowthTasksMP(ctx context.Context, accessToken, uid, enterpriseID, domain string) ([]GrowthTask, error) {
	return c.growthTasksWith(ctx, miniprogramHeaders(c.growthHeaders(accessToken, uid, enterpriseID, domain)))
}

func (c *Client) growthTasksWith(ctx context.Context, headers map[string]string) ([]GrowthTask, error) {
	if strings.TrimSpace(headers["Authorization"]) == "" {
		return nil, errors.New("buddy: access token is empty")
	}
	data, err := c.growthCall(ctx, EndpointGrowthTasks, nil, headers)
	if err != nil {
		return nil, err
	}
	wire, err := decodeGrowth[growthTasksWire](data, growthTasksPath)
	if err != nil {
		return nil, err
	}
	out := make([]GrowthTask, 0, len(wire.Tasks))
	for _, item := range wire.Tasks {
		out = append(out, item.task())
	}
	return out, nil
}

// GrowthTasksAcceptMP 通过小程序通道接受任务：POST /activity/growth/tasks/accept。
func (c *Client) GrowthTasksAcceptMP(ctx context.Context, accessToken, uid, enterpriseID, domain string, codes []string) ([]GrowthAcceptResult, error) {
	return c.growthTasksAcceptWith(ctx, miniprogramHeaders(c.growthHeaders(accessToken, uid, enterpriseID, domain)), codes)
}

func (c *Client) growthTasksAcceptWith(ctx context.Context, headers map[string]string, codes []string) ([]GrowthAcceptResult, error) {
	if strings.TrimSpace(headers["Authorization"]) == "" {
		return nil, errors.New("buddy: access token is empty")
	}
	if len(codes) == 0 {
		return nil, errors.New("buddy: no task codes to accept")
	}
	data, err := c.growthCall(ctx, EndpointGrowthTasksAccept, map[string]any{"task_codes": codes}, headers)
	if err != nil {
		return nil, err
	}
	wire, err := decodeGrowth[growthAcceptWire](data, growthTasksAcceptPath)
	if err != nil {
		return nil, err
	}
	out := make([]GrowthAcceptResult, 0, len(wire.Results))
	for _, item := range wire.Results {
		out = append(out, GrowthAcceptResult{
			Code:    string(item.TaskCode),
			OK:      !strings.EqualFold(strings.TrimSpace(string(item.Status)), "error"),
			Message: string(item.Message),
		})
	}
	return out, nil
}

// GrowthTaskClaimMP 通过小程序通道领取任务奖励：POST /activity/growth/tasks/{code}/claim。
func (c *Client) GrowthTaskClaimMP(ctx context.Context, accessToken, uid, enterpriseID, domain, taskCode string) (GrowthReward, error) {
	return c.growthTaskClaimWith(ctx, miniprogramHeaders(c.growthHeaders(accessToken, uid, enterpriseID, domain)), taskCode)
}

func (c *Client) growthTaskClaimWith(ctx context.Context, headers map[string]string, taskCode string) (GrowthReward, error) {
	taskCode = strings.TrimSpace(taskCode)
	if strings.TrimSpace(headers["Authorization"]) == "" {
		return GrowthReward{}, errors.New("buddy: access token is empty")
	}
	if taskCode == "" || strings.ContainsAny(taskCode, "/?#") {
		return GrowthReward{}, errors.New("buddy: task code is required")
	}
	spec, _ := EndpointByID(EndpointGrowthTaskClaim)
	target := c.cfg.Endpoint + strings.ReplaceAll(spec.Path(), "{code}", url.PathEscape(taskCode))
	env, status, err := c.doURL(ctx, spec.Method, target, map[string]any{}, headers)
	if err != nil {
		return GrowthReward{}, err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices || (env.Code != nil && *env.Code != 0) {
		return GrowthReward{}, newUpstreamError(spec.Method, spec.Path(), status, env)
	}
	wire, err := decodeGrowth[growthRewardWire](env.Data, growthTaskClaimPath)
	if err != nil {
		return GrowthReward{}, err
	}
	return GrowthReward{
		Credit: float64(wire.Credit), Energy: float64(wire.Energy), Buddy: isJSONObject(wire.Buddy),
	}, nil
}

// HeatmapCell 是活跃日历的一天：日期（YYYY-MM-DD）与活跃分数（>0 为活跃，0 为断登）。
type HeatmapCell struct {
	Date  string
	Score float64
}

// GrowthHeatmap 是活跃日历：服务端今天日期与每日活跃分数。
type GrowthHeatmap struct {
	Today string
	Cells []HeatmapCell
}

// GrowthHeatmapInfo 查询活跃日历：GET /v2/activity/growth/heatmap。
func (c *Client) GrowthHeatmapInfo(ctx context.Context, accessToken, uid, enterpriseID, domain string) (GrowthHeatmap, error) {
	if strings.TrimSpace(accessToken) == "" {
		return GrowthHeatmap{}, errors.New("buddy: access token is empty")
	}
	data, err := c.growthCall(ctx, EndpointGrowthHeatmap, nil, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return GrowthHeatmap{}, err
	}
	wire, err := decodeGrowth[struct {
		Today struct {
			Date profileText `json:"date"`
		} `json:"today"`
		Cells []struct {
			Date  profileText `json:"date"`
			Score flexFloat64 `json:"score"`
		} `json:"cells"`
	}](data, growthHeatmapPath)
	if err != nil {
		return GrowthHeatmap{}, err
	}
	out := GrowthHeatmap{Today: strings.TrimSpace(string(wire.Today.Date)), Cells: make([]HeatmapCell, 0, len(wire.Cells))}
	for _, cell := range wire.Cells {
		out.Cells = append(out.Cells, HeatmapCell{Date: strings.TrimSpace(string(cell.Date)), Score: float64(cell.Score)})
	}
	return out, nil
}

// GrowthMakeupUse 用一张补登卡修复指定日期的断登：POST /activity/growth/makeup-cards/use。
// date 必须是 YYYY-MM-DD 且为当前自然月内的断登日期。
func (c *Client) GrowthMakeupUse(ctx context.Context, accessToken, uid, enterpriseID, domain, date string) error {
	if strings.TrimSpace(accessToken) == "" {
		return errors.New("buddy: access token is empty")
	}
	_, err := c.growthCall(ctx, EndpointGrowthMakeup, map[string]any{"target_date": date}, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	return err
}

// BuddyQuota 是开 Buddy 盲盒的额度概况：能量够开几次、一次最多开几个。
type BuddyQuota struct {
	Affordable   int64   `json:"affordable"`
	MaxOpenCount int64   `json:"max_open_count"`
	Energy       float64 `json:"energy"`
}

// BuddyQuota 查询开 Buddy 盲盒的额度：GET /activity/growth/buddy/quota。
func (c *Client) BuddyQuotaInfo(ctx context.Context, accessToken, uid, enterpriseID, domain string) (BuddyQuota, error) {
	if strings.TrimSpace(accessToken) == "" {
		return BuddyQuota{}, errors.New("buddy: access token is empty")
	}
	data, err := c.growthCall(ctx, EndpointBuddyQuota, nil, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return BuddyQuota{}, err
	}
	wire, err := decodeGrowth[struct {
		Affordable   flexInt64   `json:"affordable"`
		MaxOpenCount flexInt64   `json:"maxopencount"`
		Balance      flexFloat64 `json:"balance"`
		Energy       flexFloat64 `json:"energy"`
	}](data, buddyQuotaPath)
	if err != nil {
		return BuddyQuota{}, err
	}
	energy := float64(wire.Energy)
	if energy <= 0 {
		energy = float64(wire.Balance)
	}
	return BuddyQuota{Affordable: int64(wire.Affordable), MaxOpenCount: int64(wire.MaxOpenCount), Energy: energy}, nil
}

// BuddyOpenResult 是开 Buddy 盲盒的结果。
type BuddyOpenResult struct {
	Name   string
	Credit float64
	Energy float64
}

// BuddyOpen 用能量开 Buddy 盲盒：POST /activity/growth/buddy/open，请求体 {count, client_token}。
func (c *Client) BuddyOpen(ctx context.Context, accessToken, uid, enterpriseID, domain string, count int) (BuddyOpenResult, error) {
	if strings.TrimSpace(accessToken) == "" {
		return BuddyOpenResult{}, errors.New("buddy: access token is empty")
	}
	if count < 1 {
		count = 1
	}
	body := map[string]any{"count": count, "client_token": newClientToken("open")}
	data, err := c.growthCall(ctx, EndpointBuddyOpen, body, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return BuddyOpenResult{}, err
	}
	wire, err := decodeGrowth[struct {
		Name   profileText `json:"name"`
		Buddy  profileText `json:"buddy"`
		Credit flexFloat64 `json:"credit"`
		Energy flexFloat64 `json:"energy"`
	}](data, buddyOpenPath)
	if err != nil {
		return BuddyOpenResult{Name: "新 Buddy"}, nil
	}
	name := firstNonEmptyText(string(wire.Buddy), string(wire.Name), "新 Buddy")
	return BuddyOpenResult{Name: name, Credit: float64(wire.Credit), Energy: float64(wire.Energy)}, nil
}

func firstNonEmptyText(values ...string) string {
	for _, value := range values {
		if text := strings.TrimSpace(value); text != "" {
			return text
		}
	}
	return ""
}

// ActivityBannerCodes 从活动横幅发现当前活动码：
// WorkBuddy 为 GET /v2/activity/workbuddy/banner，CodeBuddy 为 GET /v2/activity/banner。
// 返回 activity_id 以及 action.url / detail_link 里的 activity_code；发现失败时返回空列表。
func (c *Client) ActivityBannerCodes(ctx context.Context, accessToken, uid, enterpriseID, domain string) []string {
	if strings.TrimSpace(accessToken) == "" {
		return nil
	}
	data, err := c.activityBannerData(ctx, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return nil
	}
	wire, err := decodeGrowth[struct {
		ActivityID    profileText `json:"activityid"`
		BannerContent profileText `json:"bannercontent"`
		DetailLink    profileText `json:"detaillink"`
		Action        struct {
			URL         profileText `json:"url"`
			FallbackURL profileText `json:"fallbackurl"`
		} `json:"action"`
	}](data, c.ActivityBannerPath())
	if err != nil {
		return nil
	}
	codes := []string{}
	add := func(code string) {
		code = strings.TrimSpace(code)
		if code == "" || strings.ContainsAny(code, "/?#&") {
			return
		}
		for _, existing := range codes {
			if existing == code {
				return
			}
		}
		codes = append(codes, code)
	}
	add(string(wire.ActivityID))
	for _, link := range []string{string(wire.DetailLink), string(wire.Action.URL), string(wire.Action.FallbackURL)} {
		if link == "" {
			continue
		}
		if u, err := url.Parse(link); err == nil {
			for _, code := range u.Query()["activity_code"] {
				add(code)
			}
		}
	}
	return codes
}

// CampaignTask 是活动页（/portal/activity/tasks）的一项任务，已合并进度。
type CampaignTask struct {
	Code         string
	Title        string
	RewardCredit float64
	Enabled      bool
	Target       int64
	Progress     int64
	Completed    bool
	Claimed      bool
}

// CampaignTasks 查询某个活动码下的活动页任务：GET /portal/activity/tasks?activity_code=...（带小程序头）。
func (c *Client) CampaignTasks(ctx context.Context, accessToken, uid, enterpriseID, domain, campaignCode string) ([]CampaignTask, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, errors.New("buddy: access token is empty")
	}
	campaignCode = strings.TrimSpace(campaignCode)
	if campaignCode == "" {
		return nil, errors.New("buddy: campaign code is required")
	}
	headers := miniprogramHeaders(c.growthHeaders(accessToken, uid, enterpriseID, domain))
	target := c.cfg.Endpoint + campaignTasksPath + "?activity_code=" + url.QueryEscape(campaignCode)
	env, status, err := c.doURL(ctx, http.MethodGet, target, nil, headers)
	if err != nil {
		return nil, err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices || (env.Code != nil && *env.Code != 0) {
		return nil, newUpstreamError(http.MethodGet, campaignTasksPath, status, env)
	}
	wire, err := decodeGrowth[struct {
		Tasks []struct {
			TaskCode     profileText  `json:"taskcode"`
			Title        profileText  `json:"title"`
			Enabled      *profileBool `json:"enabled"`
			TargetCount  flexInt64    `json:"targetcount"`
			RewardCredit flexFloat64  `json:"rewardcredit"`
		} `json:"tasks"`
		Progress []struct {
			TaskCode    profileText `json:"taskcode"`
			Progress    flexInt64   `json:"progress"`
			CompletedAt profileText `json:"completedat"`
			ClaimedAt   profileText `json:"claimedat"`
		} `json:"progress"`
	}](env.Data, campaignTasksPath)
	if err != nil {
		return nil, err
	}
	progress := map[string]int64{}
	completed := map[string]bool{}
	claimed := map[string]bool{}
	for _, row := range wire.Progress {
		code := strings.TrimSpace(string(row.TaskCode))
		if code == "" {
			continue
		}
		progress[code] = int64(row.Progress)
		if strings.TrimSpace(string(row.CompletedAt)) != "" {
			completed[code] = true
		}
		if strings.TrimSpace(string(row.ClaimedAt)) != "" {
			claimed[code] = true
		}
	}
	out := make([]CampaignTask, 0, len(wire.Tasks))
	for _, row := range wire.Tasks {
		code := strings.TrimSpace(string(row.TaskCode))
		if code == "" {
			continue
		}
		enabled := true
		if row.Enabled != nil {
			enabled = bool(*row.Enabled)
		}
		target := int64(row.TargetCount)
		cur := progress[code]
		out = append(out, CampaignTask{
			Code: code, Title: strings.TrimSpace(string(row.Title)), RewardCredit: float64(row.RewardCredit),
			Enabled: enabled, Target: target, Progress: cur,
			Completed: completed[code] || (target > 0 && cur >= target), Claimed: claimed[code],
		})
	}
	return out, nil
}

// CampaignTaskClaim 领取活动页任务奖励：POST /portal/activity/tasks/{code}/claim?activity_code=...（带小程序头）。
func (c *Client) CampaignTaskClaim(ctx context.Context, accessToken, uid, enterpriseID, domain, campaignCode, taskCode string) (GrowthReward, error) {
	if strings.TrimSpace(accessToken) == "" {
		return GrowthReward{}, errors.New("buddy: access token is empty")
	}
	taskCode, campaignCode = strings.TrimSpace(taskCode), strings.TrimSpace(campaignCode)
	if taskCode == "" || campaignCode == "" || strings.ContainsAny(taskCode, "/?#") {
		return GrowthReward{}, errors.New("buddy: task code and campaign code are required")
	}
	headers := miniprogramHeaders(c.growthHeaders(accessToken, uid, enterpriseID, domain))
	target := c.cfg.Endpoint + strings.ReplaceAll(campaignTaskClaimPath, "{code}", url.PathEscape(taskCode)) +
		"?activity_code=" + url.QueryEscape(campaignCode)
	env, status, err := c.doURL(ctx, http.MethodPost, target, map[string]any{}, headers)
	if err != nil {
		return GrowthReward{}, err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices || (env.Code != nil && *env.Code != 0) {
		return GrowthReward{}, newUpstreamError(http.MethodPost, campaignTaskClaimPath, status, env)
	}
	wire, err := decodeGrowth[growthRewardWire](env.Data, campaignTaskClaimPath)
	if err != nil {
		return GrowthReward{Credit: 0}, nil
	}
	return GrowthReward{Credit: float64(wire.Credit), Energy: float64(wire.Energy)}, nil
}
