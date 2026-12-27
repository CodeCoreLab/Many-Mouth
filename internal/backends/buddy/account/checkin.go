package account

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
)

// 签到接口路径，相对 endpoint 根路径，与官方客户端一致（带 /v2，不带 {prefixPath}）。
const (
	checkinClaimPath           = "/v2/billing/meter/daily-checkin"
	checkinStatusPath          = "/v2/billing/meter/checkin-activity-status"
	checkinCodeBuddyStatusPath = "/v2/billing/meter/checkin-status"
)

// 签到接口的业务码。
const (
	checkinCodeAlready    = 1001 // 今日已签
	checkinCodeIneligible = 1002 // 当前不可签到
	checkinCodeEnded      = 1003 // 签到活动已结束
)

// checkinMaxBody 是读取签到响应正文的上限，与 doURL 一致。
const checkinMaxBody = 1 << 20

// checkinSnipLen 是响应无法识别时写进提示信息的正文长度上限。
const checkinSnipLen = 200

// CheckinResult 是一次每日签到的结果，不含任何令牌。
// 只有 HTTP 成功、业务码为 0 且响应里认得出签到字段时 Claimed 才为 true。
type CheckinResult struct {
	OK            bool    // 上游已受理（含今日已签）
	Already       bool    // 今天已经签过
	Claimed       bool    // 本次签到成功
	RateLimited   bool    // 被上游限流
	Code          int     // 业务码；响应里没有业务码时为 0
	Message       string  // 上游说明或失败原因
	Credit        float64 // 本次获得的积分
	DailyCredit   float64 // 每日签到积分
	BonusCredit   float64 // 奖励积分
	StreakDays    int64   // 连续签到天数
	CumulativeDay int64   // 累计签到天数
	StreakDay     bool    // 今天是否计入连续签到
	CreditDelayed bool    // 积分是否延迟到账
	RetryIn       int     // 被限流时建议等待的秒数，上游没给时为 0
	Status        int     // HTTP 状态码
}

// CheckinMilestone 是签到活动的一个里程碑奖励。
type CheckinMilestone struct {
	Days    int64   `json:"days"`
	Type    string  `json:"type"`
	Credit  float64 `json:"credit"`
	Claimed bool    `json:"claimed"`
}

// CheckinTier 是签到活动当前的等级信息。
type CheckinTier struct {
	DailyCredit float64 `json:"daily_credit"`
	MaxCredits  float64 `json:"max_credits"`
}

// CheckinStatus 是签到活动状态，不含任何令牌；字段名与上游一致，数值统一成数字。
type CheckinStatus struct {
	Active         bool               `json:"active"`
	TodayCheckedIn bool               `json:"today_checked_in"`
	StreakDays     int64              `json:"streak_days"`
	DailyCredit    float64            `json:"daily_credit"`
	TodayCredit    float64            `json:"today_credit"`
	TotalCredits   float64            `json:"total_credits"`
	CumulativeDays int64              `json:"cumulative_days"`
	CheckinDates   []string           `json:"checkin_dates"`
	Milestones     []CheckinMilestone `json:"milestones"`
	Tier           CheckinTier        `json:"tier_info"`
}

// Checkin 提交每日签到：POST /v2/billing/meter/daily-checkin，请求体是空对象，请求头与计费接口相同。
// 上游的字段位置（顶层或 data）与写法（数字或字符串）都宽松解析；认不出的响应不当作签到成功。
func (c *Client) Checkin(ctx context.Context, accessToken, uid, enterpriseID, domain string) (CheckinResult, error) {
	if strings.TrimSpace(accessToken) == "" {
		return CheckinResult{}, errors.New("buddy: access token is empty")
	}
	res, err := c.checkinPost(ctx, checkinClaimPath, c.billingHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return CheckinResult{}, err
	}
	return checkinParseClaim(res), nil
}

// CheckinStatus 查询签到活动状态：POST /v2/billing/meter/checkin-activity-status。
// 非 2xx、业务码非 0 或响应里认不出签到状态字段时返回错误。
func (c *Client) CheckinStatus(ctx context.Context, accessToken, uid, enterpriseID, domain string) (CheckinStatus, error) {
	if strings.TrimSpace(accessToken) == "" {
		return CheckinStatus{}, errors.New("buddy: access token is empty")
	}
	path := checkinStatusPath
	if c.PlatformKind() == PlatformCodeBuddy {
		// CodeBuddy 静态客户端使用 /v2/billing/meter/checkin-status。
		path = checkinCodeBuddyStatusPath
	}
	res, err := c.checkinPost(ctx, path, c.billingHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return CheckinStatus{}, err
	}
	return checkinParseStatus(res)
}

// checkinResponse 是一次签到接口请求的原始响应。
type checkinResponse struct {
	status     int
	retryAfter string
	body       []byte
}

// checkinTap 包住客户端原有的传输层，留下响应的原始正文与 Retry-After。
// doURL 只返回统一信封（code / msg / data），而签到结果可能整体放在顶层、业务码也可能是字符串，
// 要拿到原始正文才能稳妥解析。故障转移时的多次尝试逐次覆盖，最后留下的是最终那次响应。
type checkinTap struct {
	base       http.RoundTripper
	retryAfter string
	body       []byte
}

func (t *checkinTap) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, checkinMaxBody))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	t.body, t.retryAfter = raw, resp.Header.Get("Retry-After")
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	return resp, nil
}

// checkinPost 发起签到接口请求，请求体是空对象；请求头、设备令牌与故障转移见 rawRequest。
func (c *Client) checkinPost(ctx context.Context, path string, headers map[string]string) (checkinResponse, error) {
	return c.rawRequest(ctx, http.MethodPost, c.cfg.Endpoint+path, map[string]any{}, headers)
}

// rawRequest 发起一个请求并留下响应的原始正文与 Retry-After，供需要自己解析响应的接口使用（签到、奖励领取）。
// 请求头、请求体、设备令牌与故障转移都沿用 doURL。
// 为了拿到原始正文，这里按同一份配置另建一个客户端，把它的传输层接到原客户端的传输层外面，
// 并共用原客户端的故障转移与节奏状态；与其他调用共享的原客户端不受影响。
// Client 里带有锁的字段，不能直接复制整个结构体，所以经由 NewClient 构造。
func (c *Client) rawRequest(ctx context.Context, method, target string, body any, headers map[string]string) (checkinResponse, error) {
	tap := &checkinTap{base: http.DefaultTransport}
	if c.http.Transport != nil {
		tap.base = c.http.Transport
	}
	httpClient := *c.http
	httpClient.Transport = tap
	clone := NewClient(c.cfg, &httpClient)
	clone.router, clone.pacer = c.router, c.pacer
	_, status, err := clone.doURL(ctx, method, target, body, headers)
	if err != nil {
		return checkinResponse{}, err
	}
	return checkinResponse{status: status, retryAfter: tap.retryAfter, body: tap.body}, nil
}

// checkinRewardKeys 是签到结果里表示「确实签到过」的字段；一个都没有时不当作签到成功。
var checkinRewardKeys = []string{
	"credit", "daily_credit", "bonus_credit", "today_credit",
	"streak_days", "cumulative_days", "is_streak_day", "credit_delayed",
}

// checkinParseClaim 把签到接口的原始响应整理成结果。
// 只有「HTTP 成功 + 业务码为 0 + 认得出签到字段」才算签到成功；业务码缺失、正文不是 JSON 等情况一律不算。
func checkinParseClaim(res checkinResponse) CheckinResult {
	out := CheckinResult{Status: res.status}
	layers := checkinLayers(res.body)
	out.Message = checkinMessage(layers)
	code, hasCode := checkinCode(layers)
	if hasCode {
		out.Code = code
	}
	if res.status == http.StatusTooManyRequests {
		out.RateLimited, out.RetryIn = true, checkinRetrySeconds(res.retryAfter)
		out.Message = firstNonEmpty(out.Message, fmt.Sprintf("HTTP %d", res.status))
		return out
	}
	if res.status < http.StatusOK || res.status >= http.StatusMultipleChoices {
		out.Message = firstNonEmpty(out.Message, fmt.Sprintf("HTTP %d", res.status))
		return out
	}
	if len(layers) == 0 {
		out.Message = checkinSnippet(res.body)
		return out
	}
	if !hasCode {
		out.Message = checkinSnippet(res.body)
		return out
	}
	switch code {
	case 0:
	case checkinCodeAlready:
		out.OK, out.Already = true, true
		out.Message = firstNonEmpty(out.Message, fmt.Sprintf("code=%d", code))
		return out
	case checkinCodeIneligible:
		out.Message = firstNonEmpty(out.Message, fmt.Sprintf("code=%d", code))
		return out
	case checkinCodeEnded:
		out.Message = firstNonEmpty(out.Message, fmt.Sprintf("code=%d", code))
		return out
	default:
		out.Message = firstNonEmpty(out.Message, fmt.Sprintf("code=%d", code))
		return out
	}
	if !checkinHasAny(layers, checkinRewardKeys) {
		out.Message = checkinSnippet(res.body)
		return out
	}
	out.Credit, _ = checkinPickNumber(layers, "credit")
	out.DailyCredit, _ = checkinPickNumber(layers, "daily_credit")
	out.BonusCredit, _ = checkinPickNumber(layers, "bonus_credit")
	out.StreakDays = checkinPickInt(layers, "streak_days")
	out.CumulativeDay = checkinPickInt(layers, "cumulative_days")
	out.StreakDay, _ = checkinPickBool(layers, "is_streak_day")
	out.CreditDelayed, _ = checkinPickBool(layers, "credit_delayed")
	out.OK, out.Claimed = true, true
	out.Message = firstNonEmpty(out.Message, "OK")
	return out
}

// checkinStatusKeys 是签到状态响应里认得出的字段；一个都没有时视为响应无法识别。
var checkinStatusKeys = []string{
	"active", "today_checked_in", "streak_days", "daily_credit", "today_credit",
	"checkin_dates", "total_credits", "cumulative_days", "milestones", "tier_info",
}

// checkinParseStatus 把签到活动状态的原始响应整理成结果；响应不是签到状态时返回错误。
func checkinParseStatus(res checkinResponse) (CheckinStatus, error) {
	out := CheckinStatus{CheckinDates: []string{}, Milestones: []CheckinMilestone{}}
	layers := checkinLayers(res.body)
	code, hasCode := checkinCode(layers)
	if res.status < http.StatusOK || res.status >= http.StatusMultipleChoices || (hasCode && code != 0) {
		return out, &UpstreamError{
			Method: http.MethodPost, Path: checkinStatusPath, Status: res.status,
			Code: code, Msg: checkinMessage(layers),
		}
	}
	if !checkinHasAny(layers, checkinStatusKeys) {
		return out, fmt.Errorf("buddy: %s response is not a checkin status: %s", checkinStatusPath, checkinSnippet(res.body))
	}
	out.Active, _ = checkinPickBool(layers, "active")
	out.TodayCheckedIn, _ = checkinPickBool(layers, "today_checked_in")
	out.StreakDays = checkinPickInt(layers, "streak_days")
	out.DailyCredit, _ = checkinPickNumber(layers, "daily_credit")
	out.TodayCredit, _ = checkinPickNumber(layers, "today_credit")
	out.TotalCredits, _ = checkinPickNumber(layers, "total_credits")
	out.CumulativeDays = checkinPickInt(layers, "cumulative_days")
	if raw, ok := checkinPick(layers, "checkin_dates"); ok {
		var dates []json.RawMessage
		if json.Unmarshal(raw, &dates) == nil {
			for _, date := range dates {
				// 日期只认字符串写法，其余条目忽略。
				var text string
				if json.Unmarshal(date, &text) == nil && strings.TrimSpace(text) != "" {
					out.CheckinDates = append(out.CheckinDates, strings.TrimSpace(text))
				}
			}
		}
	}
	if raw, ok := checkinPick(layers, "milestones"); ok {
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) == nil {
			for _, item := range items {
				fields := checkinLayers(item)
				if len(fields) == 0 || !checkinHasAny(fields, []string{"days", "type", "credit", "claimed"}) {
					continue
				}
				credit, _ := checkinPickNumber(fields, "credit")
				claimed, _ := checkinPickBool(fields, "claimed")
				out.Milestones = append(out.Milestones, CheckinMilestone{
					Days: checkinPickInt(fields, "days"), Type: checkinPickText(fields, "type"),
					Credit: credit, Claimed: claimed,
				})
			}
		}
	}
	if raw, ok := checkinPick(layers, "tier_info"); ok {
		tier := checkinLayers(checkinObject(raw)["current"])
		out.Tier.DailyCredit, _ = checkinPickNumber(tier, "daily_credit")
		out.Tier.MaxCredits, _ = checkinPickNumber(tier, "max_credits")
	}
	return out, nil
}

// checkinLayers 把响应正文拆成由外到内的字段表：顶层、data、data.data。
// 桌面端在顶层读签到字段，IDE 端在 data 里读，两种写法都接受，靠前的位置优先。
func checkinLayers(raw []byte) []map[string]json.RawMessage {
	var layers []map[string]json.RawMessage
	obj := checkinObject(raw)
	for len(layers) < 3 && obj != nil {
		layers = append(layers, obj)
		obj = checkinObject(obj["data"])
	}
	return layers
}

// checkinObject 把 JSON 对象解析成字段表；不是对象时返回 nil。
func checkinObject(raw []byte) map[string]json.RawMessage {
	if !isJSONObject(raw) {
		return nil
	}
	var out map[string]json.RawMessage
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

// checkinPick 按位置由外到内、按 key 的先后顺序取第一个非 null 的字段。
func checkinPick(layers []map[string]json.RawMessage, keys ...string) (json.RawMessage, bool) {
	for _, layer := range layers {
		for _, key := range keys {
			if value, ok := layer[key]; ok && string(value) != "null" {
				return value, true
			}
		}
	}
	return nil, false
}

// checkinHasAny 判断任一位置是否存在给定的某个字段。
func checkinHasAny(layers []map[string]json.RawMessage, keys []string) bool {
	_, ok := checkinPick(layers, keys...)
	return ok
}

func checkinMessage(layers []map[string]json.RawMessage) string {
	raw, ok := checkinPick(layers, "msg", "message")
	if !ok {
		return ""
	}
	return checkinText(raw)
}

// checkinCode 读取业务码：接受整数与整数字符串；响应里没有可识别的业务码时返回 false。
func checkinCode(layers []map[string]json.RawMessage) (int, bool) {
	raw, ok := checkinPick(layers, "code")
	if !ok {
		return 0, false
	}
	value, ok := checkinNumber(raw)
	if !ok || value != math.Trunc(value) || math.Abs(value) > math.MaxInt32 {
		return 0, false
	}
	return int(value), true
}

func checkinPickNumber(layers []map[string]json.RawMessage, keys ...string) (float64, bool) {
	raw, ok := checkinPick(layers, keys...)
	if !ok {
		return 0, false
	}
	return checkinNumber(raw)
}

func checkinPickInt(layers []map[string]json.RawMessage, keys ...string) int64 {
	value, ok := checkinPickNumber(layers, keys...)
	if !ok {
		return 0
	}
	return int64(value)
}

func checkinPickBool(layers []map[string]json.RawMessage, keys ...string) (bool, bool) {
	raw, ok := checkinPick(layers, keys...)
	if !ok {
		return false, false
	}
	return checkinBool(raw)
}

func checkinPickText(layers []map[string]json.RawMessage, keys ...string) string {
	raw, ok := checkinPick(layers, keys...)
	if !ok {
		return ""
	}
	return checkinText(raw)
}

// checkinNumber 读取数值：接受数字与数值字符串，其余写法返回 false。
func checkinNumber(raw json.RawMessage) (float64, bool) {
	text := strings.TrimSpace(string(raw))
	if strings.HasPrefix(text, `"`) {
		if json.Unmarshal(raw, &text) != nil {
			return 0, false
		}
		text = strings.TrimSpace(text)
	}
	if text == "" {
		return 0, false
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}
	return value, true
}

// checkinBool 读取布尔值：接受 true / false、0 / 1 与对应的字符串写法，其余写法返回 false。
func checkinBool(raw json.RawMessage) (bool, bool) {
	text := strings.TrimSpace(string(raw))
	if strings.HasPrefix(text, `"`) {
		if json.Unmarshal(raw, &text) != nil {
			return false, false
		}
		text = strings.ToLower(strings.TrimSpace(text))
	}
	switch text {
	case "true", "1":
		return true, true
	case "false", "0", "":
		return false, true
	}
	if value, ok := checkinNumber(raw); ok {
		return value != 0, true
	}
	return false, false
}

// checkinText 读取文本：接受字符串，数值也转成文本；其余写法返回空串。
func checkinText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text)
	}
	if value, ok := checkinNumber(raw); ok {
		return strconv.FormatFloat(value, 'f', -1, 64)
	}
	return ""
}

// checkinRetrySeconds 解析 Retry-After（秒）；无效或超过一天时返回 0。
func checkinRetrySeconds(raw string) int {
	seconds, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || seconds <= 0 || seconds > config.SecondsPerDay {
		return 0
	}
	return int(seconds)
}

// checkinSnippet 取响应正文的开头，写进失败提示，便于对照真实上游的返回。
func checkinSnippet(raw []byte) string {
	text := strings.Join(strings.Fields(string(raw)), " ")
	if text == "" {
		return "(empty)"
	}
	runes := []rune(text)
	if len(runes) > checkinSnipLen {
		runes = append(runes[:checkinSnipLen], '…')
	}
	return string(runes)
}
