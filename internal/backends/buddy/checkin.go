package buddy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/checkinslot"
	"github.com/many-mouth/many-mouth/internal/core/credit"
	"github.com/many-mouth/many-mouth/internal/core/egress"
)

// 签到接口对齐官方客户端；调度语义与 trae 的自动签到一致。
const (
	// checkinSettingsKey、checkinStateKey 是签到设置与自动签到运行状态在 settings 表中的 key。
	checkinSettingsKey = "backend:buddy:checkin"
	checkinStateKey    = "backend:buddy:checkin_state"

	// defaultCheckinTime 是每日自动签到的默认两个时间段（逗号隔开）。
	defaultCheckinTime = checkinslot.DefaultText

	// checkinRetryInterval 是当天没签成时补签的间隔；23:30（checkinLastRun）之后当天不再发起。
	checkinRetryInterval = 30 * time.Minute
	checkinLastRunHour   = 23
	checkinLastRunMinute = 30

	// checkinPassTimeout 是一轮自动签到的时长上限。
	checkinPassTimeout = 30 * time.Minute

	// checkinCooldown 是签到被上游限流后的冷却时长。
	checkinCooldown = 15 * time.Minute

	// 自动签到的默认节奏：调度循环每分钟检查一次，一轮里相邻账号间隔 3 到 5 秒。
	checkinDefaultTick   = time.Minute
	checkinDefaultGap    = 3 * time.Second
	checkinDefaultJitter = 2 * time.Second
)

// checkinTimePattern 是签到时刻的格式（HH:MM），与前端一致。
var checkinTimePattern = regexp.MustCompile(`^([01]\d|2[0-3]):([0-5]\d)$`)

// checkinSettings 是签到设置，对应前端 /settings 里的 checkin_auto、checkin_auto_time、checkin_ungrouped。
type checkinSettings struct {
	Auto     bool   `json:"auto"`
	AutoTime string `json:"auto_time"`
	// Ungrouped 为 nil 表示还没有保存过，按默认的「未分组账号参与自动签到」处理。
	Ungrouped *bool `json:"ungrouped,omitempty"`
}

func (s checkinSettings) ungrouped() bool { return s.Ungrouped == nil || *s.Ungrouped }

// timeText 返回展示用的签到时间段；没有保存过时用默认两段，只填一段时补上另一段。
func (s checkinSettings) timeText() string {
	text := strings.TrimSpace(s.AutoTime)
	if text == "" {
		return defaultCheckinTime
	}
	if slots, ok := checkinslot.NormalizeTimes(text); ok {
		return strings.Join(slots, ",")
	}
	return text
}

// timeValid 判断保存的签到时间段是否合法：逗号分隔的 1 到 2 个 HH:MM。
func (s checkinSettings) timeValid() bool {
	_, ok := checkinslot.NormalizeTimes(s.AutoTime)
	return ok
}

// times 返回解析后的签到时间段；保存的值非法时回落到默认两段。
func (s checkinSettings) times() []string {
	return checkinslot.ParseTimes(s.AutoTime)
}

// normalizeCheckinTime 校验 HH:MM：合法时返回去掉首尾空白后的值，否则返回空串。
func normalizeCheckinTime(value string) string {
	value = strings.TrimSpace(value)
	if checkinTimePattern.MatchString(value) {
		return value
	}
	return ""
}

// loadCheckinSettings 读取签到设置；没有保存过时使用默认值。
func (p *Provider) loadCheckinSettings(ctx context.Context) checkinSettings {
	settings := checkinSettings{AutoTime: defaultCheckinTime}
	if p.db == nil || p.db.Read() == nil {
		return settings
	}
	raw, ok, err := p.db.GetSetting(ctx, checkinSettingsKey)
	if err != nil || !ok {
		return settings
	}
	_ = json.Unmarshal([]byte(raw), &settings)
	if strings.TrimSpace(settings.AutoTime) == "" {
		settings.AutoTime = defaultCheckinTime
	}
	return settings
}

// saveCheckinSettings 保存签到设置。
func (p *Provider) saveCheckinSettings(ctx context.Context, settings checkinSettings) error {
	if p.db == nil || p.db.Write() == nil {
		return errors.New("database unavailable")
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	return p.db.SetSetting(ctx, checkinSettingsKey, string(raw))
}

// checkinState 是自动签到的运行状态：当天的补签进度、最近一轮结果与各账号的限流冷却截止时间。
type checkinState struct {
	Day     string           `json:"day"`
	LastRun int64            `json:"last_run"`
	Done    bool             `json:"done"`
	Last    *checkinSummary  `json:"last,omitempty"`
	Blocked map[string]int64 `json:"blocked,omitempty"`
}

// loadCheckinState 读取自动签到的运行状态；没有记录时返回空状态。
func (p *Provider) loadCheckinState(ctx context.Context) checkinState {
	var state checkinState
	if p.db == nil || p.db.Read() == nil {
		return state
	}
	raw, ok, err := p.db.GetSetting(ctx, checkinStateKey)
	if err != nil || !ok {
		return state
	}
	_ = json.Unmarshal([]byte(raw), &state)
	return state
}

// saveCheckinState 保存自动签到的运行状态。
func (p *Provider) saveCheckinState(ctx context.Context, state checkinState) error {
	if p.db == nil || p.db.Write() == nil {
		return errors.New("database unavailable")
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return p.db.SetSetting(ctx, checkinStateKey, string(raw))
}

// checkinItem 是一轮自动签到里的一个账号。
type checkinItem struct {
	AccountID string `json:"account_id"`
	Label     string `json:"label"`
	Status    string `json:"status"` // signed / rate_limited / failed / cooldown
	Detail    string `json:"detail"`
}

// checkinSummary 是一轮自动签到的汇总，也是 /checkin/auto 返回的 last。
type checkinSummary struct {
	At          int64         `json:"at"`
	Trigger     string        `json:"trigger"`
	Day         string        `json:"day"`
	Total       int           `json:"total"`
	Signed      int           `json:"signed"`
	RateLimited int           `json:"rate_limited"`
	Failed      int           `json:"failed"`
	Pending     int           `json:"pending"`
	Skipped     int           `json:"skipped"`
	Items       []checkinItem `json:"items"`
}

// checkinAccountResult 是单个账号的签到结果，是 /activity/checkin/account 的响应，字段与 trae 一致。
type checkinAccountResult struct {
	AccountID    string  `json:"account_id"`
	AccountLabel string  `json:"account_label"`
	OK           bool    `json:"ok"`
	Already      bool    `json:"already"`
	Claimed      bool    `json:"claimed"`
	RateLimited  bool    `json:"rate_limited"`
	Code         int     `json:"code"`
	Message      string  `json:"message"`
	Credit       float64 `json:"credit"`
	StreakDays   int64   `json:"streak_days"`
	RetryIn      int     `json:"retry_in,omitempty"`
	// Skipped 为 true 表示没有请求上游（账号已停用或尚未确认身份）。
	Skipped bool `json:"skipped,omitempty"`
}

// checkinScheduler 负责每日自动签到，并保存只存在于内存里的运行标记与当天已签的账号。
// 运行进度落在 settings 表，进程重启后当天的补签进度不丢。
type checkinScheduler struct {
	start sync.Once
	mu    sync.Mutex

	running       bool
	cancel        context.CancelFunc
	signed        map[string]bool // 进程内刚签成的账号
	signedDay     string          // signed 所属的日期
	tickEvery     time.Duration   // 调度循环的检查间隔
	gap           time.Duration   // 一轮里相邻账号之间的基础间隔
	jitter        time.Duration   // 间隔的随机浮动上限
	customSpacing bool            // 测试覆盖了账号间隔与抖动时不读取设置
	now           func() time.Time
	wake          chan struct{} // 检查间隔或时钟被替换时唤醒调度循环
}

func newCheckinScheduler() *checkinScheduler {
	return &checkinScheduler{
		signed:    map[string]bool{},
		tickEvery: checkinDefaultTick,
		gap:       checkinDefaultGap,
		jitter:    checkinDefaultJitter,
		now:       func() time.Time { return time.Now().In(creditsLoc) },
		wake:      make(chan struct{}, 1),
	}
}

// checkinSchedulers 按 Provider 登记各自的签到调度器。Provider 的字段由 provider.go 维护，
// 这里先以 Provider 指针为键；同一个 Provider 只会有一个调度器。
var checkinSchedulers sync.Map

func (p *Provider) checkinRunner() *checkinScheduler {
	if runner, ok := checkinSchedulers.Load(p); ok {
		return runner.(*checkinScheduler)
	}
	runner, _ := checkinSchedulers.LoadOrStore(p, newCheckinScheduler())
	return runner.(*checkinScheduler)
}

// timeNow 返回当前时间（北京时间）；测试里会替换成固定的时刻。
func (s *checkinScheduler) timeNow() time.Time {
	s.mu.Lock()
	now := s.now
	s.mu.Unlock()
	return now().In(creditsLoc)
}

// setClock 替换取时间的函数并唤醒调度循环；测试里用来模拟时刻。
func (s *checkinScheduler) setClock(now func() time.Time) {
	s.mu.Lock()
	s.now = now
	s.mu.Unlock()
	s.wakeLoop()
}

// setSpacing 设置调度循环的检查间隔与一轮里相邻账号的间隔，非正值保持默认。
// 对已经在运行的调度循环同样生效；测试里用它把间隔调小。
func (s *checkinScheduler) setSpacing(tickEvery, gap, jitter time.Duration) {
	s.mu.Lock()
	if tickEvery > 0 {
		s.tickEvery = tickEvery
	}
	if gap > 0 {
		s.gap = gap
	}
	if jitter > 0 {
		s.jitter = jitter
	}
	s.customSpacing = true
	s.mu.Unlock()
	s.wakeLoop()
}

// wakeLoop 让调度循环按当前的检查间隔重新计时。
func (s *checkinScheduler) wakeLoop() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// spacing 返回一轮里相邻账号之间的基础间隔与随机浮动上限。
func (s *checkinScheduler) spacing() (gap, jitter time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gap, s.jitter
}

func (s *checkinScheduler) spacingFor(ctx context.Context, p *Provider) (time.Duration, time.Duration) {
	s.mu.Lock()
	custom := s.customSpacing
	gap, jitter := s.gap, s.jitter
	s.mu.Unlock()
	if custom {
		return gap, jitter
	}
	return p.loadRefreshSettings(ctx).spacing()
}

func (s *checkinScheduler) isRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// startCheckinLoop 启动自动签到的调度循环，可重复调用；数据库或账号池不可用时不启动。
// 启动时会先检查一次，进程在签到时刻之后启动时当天直接补签。
func (p *Provider) startCheckinLoop() {
	if p.db == nil || p.accounts == nil || !p.accounts.Ready() {
		return
	}
	s := p.checkinRunner()
	s.start.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		s.mu.Lock()
		s.cancel = cancel
		s.mu.Unlock()
		go s.run(ctx, p)
	})
}

// stop 结束调度循环；没有启动过时不做任何事。
func (s *checkinScheduler) stop() {
	s.mu.Lock()
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// run 是调度循环：启动时检查一次，之后每隔一段固定时间检查是否到点。
func (s *checkinScheduler) run(ctx context.Context, p *Provider) {
	s.checkDue(ctx, p)
	for {
		timer := time.NewTimer(s.tickInterval())
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-s.wake:
			// 间隔或时钟变了：按新的设置重新计时。
			timer.Stop()
			continue
		}
		timer.Stop()
		s.checkDue(ctx, p)
	}
}

// tickInterval 返回调度循环的检查间隔。
func (s *checkinScheduler) tickInterval() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tickEvery
}

// checkDue 到点时发起一轮自动签到；一轮的时长有上限。
func (s *checkinScheduler) checkDue(ctx context.Context, p *Provider) {
	passCtx, cancel := context.WithTimeout(ctx, checkinPassTimeout)
	defer cancel()
	s.tick(passCtx, p)
}

// tick 判断此刻是否该发起一轮自动签到，该发起时就地执行并返回 true。
// 未开启、时刻无效、没到点、23:30 之后、正在运行，或离上一轮不足补签间隔时都不发起。
func (s *checkinScheduler) tick(ctx context.Context, p *Provider) bool {
	now := s.timeNow()
	settings := p.loadCheckinSettings(ctx)
	if !settings.Auto || !settings.timeValid() {
		return false
	}
	if !checkinBefore(now, checkinLastRunHour, checkinLastRunMinute) {
		return false
	}
	slots := settings.times()
	runAts := checkinSlotRunAts(now, slots, p.loadRefreshSettings(ctx).ScheduleJitterMinutes)
	arrived := checkinArrivedSlots(runAts, now.Unix())
	if arrived == 0 {
		return false
	}
	if s.isRunning() {
		return false
	}
	included, _ := p.checkinSplitAccounts(ctx, settings)
	signed := s.signedToday(ctx, p)
	if !checkinDueUnsigned(included, signed, arrived, len(slots)) {
		return false
	}
	state := p.loadCheckinState(ctx)
	if state.Day == checkinDay(now) {
		if state.Done {
			// 今天已全部签完，又出现了到期还没签的账号（新纳入范围）：立即再跑一轮。
			state.LastRun = 0
		}
		if state.LastRun > 0 && now.Unix()-state.LastRun < int64(checkinRetryInterval.Seconds()) {
			return false
		}
	}
	return s.runPass(ctx, p, now) != nil
}

// runPass 给参与自动签到的账号各签到一次并返回本轮汇总；已有一轮在运行时返回 nil。
// 停用、需要重新登录、被风控或尚未确认身份的账号不参与；所在账号池关闭了自动签到的账号计入 skipped。
func (s *checkinScheduler) runPass(ctx context.Context, p *Provider, now time.Time) *checkinSummary {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return nil
	}
	s.running = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.running = false
		s.mu.Unlock()
	}()

	settings := p.loadCheckinSettings(ctx)
	included, excluded := p.checkinSplitAccounts(ctx, settings)
	signed := s.signedToday(ctx, p)
	gap, jitter := s.spacingFor(ctx, p)
	slots := settings.times()
	runAts := checkinSlotRunAts(now, slots, p.loadRefreshSettings(ctx).ScheduleJitterMinutes)
	arrived := checkinArrivedSlots(runAts, now.Unix())
	targets := checkinDueAccounts(included, arrived, len(slots))
	summary := &checkinSummary{
		At: now.Unix(), Trigger: "auto", Day: checkinDay(now), Skipped: len(excluded),
		Items: make([]checkinItem, 0, len(targets)),
	}
	for i, rec := range targets {
		if ctx.Err() != nil {
			// 这一轮超时或被取消：没处理到的账号留到下一次补签。
			break
		}
		if i > 0 {
			// 相邻账号之间错开一小段随机间隔，避免固定节奏成批请求触发上游限流。
			select {
			case <-ctx.Done():
			case <-time.After(gap + time.Duration(rand.Int64N(int64(jitter)+1))):
			}
			if ctx.Err() != nil {
				break
			}
		}
		item := checkinItem{AccountID: rec.ID, Label: checkinAccountLabel(rec)}
		if retryIn := s.cooldownRemaining(ctx, p, rec.ID, now); retryIn > 0 {
			// 冷却中的账号只登记，不请求上游。
			item.Status, item.Detail = "cooldown", fmt.Sprintf("限流冷却中，%d 分钟后再试", checkinMinutes(retryIn))
		} else {
			item.Status, item.Detail = checkinOutcome(s.checkinAccount(ctx, p, rec, signed))
		}
		switch item.Status {
		case "signed":
			summary.Signed++
		case "rate_limited", "cooldown":
			summary.RateLimited++
		default:
			summary.Failed++
		}
		summary.Items = append(summary.Items, item)
	}
	// 今天还没签成的参与账号都算待补签（包括还没轮到的时间段），全部签完才算当天完成。
	pending := 0
	for _, rec := range included {
		if !signed[rec.ID] {
			pending++
		}
	}
	summary.Total, summary.Pending = len(summary.Items), pending
	s.savePass(ctx, p, now, summary)
	return summary
}

// savePass 记录这一轮的结果：当天第一次运行时重置进度，并据此决定当天是否还需要补签。
func (s *checkinScheduler) savePass(ctx context.Context, p *Provider, now time.Time, summary *checkinSummary) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := p.loadCheckinState(ctx)
	if state.Day != summary.Day {
		state = checkinState{Day: summary.Day, Blocked: state.Blocked}
	}
	state.Last, state.LastRun = summary, summary.At
	state.Done = summary.Pending == 0
	checkinPruneBlocked(&state, now.Unix())
	_ = p.saveCheckinState(ctx, state)
}

// cooldownRemaining 返回账号限流冷却的剩余秒数，0 表示可以签到。
func (s *checkinScheduler) cooldownRemaining(ctx context.Context, p *Provider, accountID string, now time.Time) int64 {
	if until := p.loadCheckinState(ctx).Blocked[accountID]; until > now.Unix() {
		return until - now.Unix()
	}
	return 0
}

// block 让账号在 until 之前不再签到（被上游限流），冷却记录随运行状态一起保存。
func (s *checkinScheduler) block(ctx context.Context, p *Provider, accountID string, until int64, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := p.loadCheckinState(ctx)
	checkinPruneBlocked(&state, now.Unix())
	if state.Blocked == nil {
		state.Blocked = map[string]int64{}
	}
	state.Blocked[accountID] = until
	_ = p.saveCheckinState(ctx, state)
}

// checkinPruneBlocked 去掉已经到期的冷却记录。
func checkinPruneBlocked(state *checkinState, now int64) {
	for id, until := range state.Blocked {
		if until <= now {
			delete(state.Blocked, id)
		}
	}
}

// checkinAccount 给单个账号签到并记入账号日志；signed 是今天已签的账号集合，为 nil 时按签到事件查询。
// 今天已签的账号不再请求上游；令牌到了续期窗口先换票，做法与积分查询一致。
func (s *checkinScheduler) checkinAccount(ctx context.Context, p *Provider, rec account.Record, signed map[string]bool) checkinAccountResult {
	ctx = egress.WithAccount(ctx, providerID, rec.ID)
	res := checkinAccountResult{AccountID: rec.ID, AccountLabel: checkinAccountLabel(rec)}
	now := s.timeNow()
	if signed == nil {
		signed = s.signedToday(ctx, p)
	}
	if signed[rec.ID] {
		res.OK, res.Already, res.Message = true, true, "already checked in"
		return res
	}
	if retryIn := s.cooldownRemaining(ctx, p, rec.ID, now); retryIn > 0 {
		res.RateLimited, res.RetryIn = true, checkinMinutes(retryIn)
		res.Message = fmt.Sprintf("限流冷却中，%d 分钟后再试", res.RetryIn)
		s.checkinEvent(ctx, p, rec, "checkin_rate_limited", res.Message, now, signed)
		return res
	}
	if p.acctClient == nil {
		res.Message = "签到服务不可用"
		s.checkinEvent(ctx, p, rec, "checkin_failed", res.Message, now, signed)
		return res
	}
	if p.refresher != nil && p.refresher.Available() && rec.HasRefreshToken {
		if out, err := p.refresher.Refresh(ctx, rec.ID, false); err != nil || !out.OK {
			// 换票失败的原因已由续期器记入账号日志，这里不重复记录。
			res.Message = "令牌续期未完成，本次未签到"
			return res
		}
	}
	tokens, err := p.accounts.LoadTokens(ctx, rec.ID)
	if err != nil || tokens.AccessToken == "" {
		res.Message = "缺少访问令牌，无法签到"
		s.checkinEvent(ctx, p, rec, "checkin_failed", res.Message, now, signed)
		return res
	}
	// 收到 401 时强制换票一次并重试；整次签到最多恢复一次，避免反复换票。
	recovered := false
	recoverAuth := func() bool {
		if recovered {
			return false
		}
		recovered = true
		if !p.recoverBuddyAuth(ctx, rec) {
			return false
		}
		fresh, loadErr := p.accounts.LoadTokens(ctx, rec.ID)
		if loadErr != nil || fresh.AccessToken == "" {
			return false
		}
		tokens = fresh
		return true
	}
	// 先查签到活动状态：今天已经签过就不必再提交。状态查不到时照常提交，由签到接口的业务码判断。
	status, statusErr := p.acctClient.CheckinStatus(ctx, tokens.AccessToken, rec.UID, rec.EnterpriseID, rec.Domain)
	if isUpstreamUnauthorized(statusErr) && recoverAuth() {
		status, statusErr = p.acctClient.CheckinStatus(ctx, tokens.AccessToken, rec.UID, rec.EnterpriseID, rec.Domain)
	}
	if isUpstreamUnauthorized(statusErr) {
		p.markBuddyRelogin(ctx, rec.ID, statusErr.Error())
	}
	if statusErr == nil && status.TodayCheckedIn {
		res.OK, res.Already, res.Message, res.StreakDays = true, true, "already checked in", status.StreakDays
		s.checkinEvent(ctx, p, rec, "checkin_already", "今日已签", now, signed)
		return res
	}
	out, err := p.acctClient.Checkin(ctx, tokens.AccessToken, rec.UID, rec.EnterpriseID, rec.Domain)
	// 签到接口把 HTTP 状态写在结果里而不是错误里：out.Status 为 401 同样触发换票重试。
	if (isUpstreamUnauthorized(err) || out.Status == http.StatusUnauthorized) && recoverAuth() {
		out, err = p.acctClient.Checkin(ctx, tokens.AccessToken, rec.UID, rec.EnterpriseID, rec.Domain)
	}
	res.Code, res.Credit, res.StreakDays = out.Code, out.Credit, out.StreakDays
	// 签到结果带账号级错误码（鉴权失效、吊销、风控、额度耗尽等）时同步更新账号状态。
	if err == nil && !out.Claimed && !out.Already && !out.RateLimited {
		p.applyCheckinFailureStatus(ctx, rec, out.Status, out.Code, firstNonEmpty(out.Message, checkinFallbackMessage(out.Status, out.Code)))
	}
	if err != nil {
		res.Message = err.Error()
		s.checkinEvent(ctx, p, rec, "checkin_failed", res.Message, now, signed)
		return res
	}
	switch {
	case out.Already:
		res.OK, res.Already, res.Message = true, true, "already checked in"
		s.checkinEvent(ctx, p, rec, "checkin_already", "今日已签", now, signed)
	case out.RateLimited:
		until := s.blockedUntil(now, out.RetryIn)
		s.block(ctx, p, rec.ID, until, now)
		res.RateLimited, res.RetryIn = true, checkinMinutes(until-now.Unix())
		res.Message = firstNonEmpty(out.Message, checkinFallbackMessage(out.Status, out.Code))
		s.checkinEvent(ctx, p, rec, "checkin_rate_limited", res.Message, now, signed)
	case out.Claimed:
		res.OK, res.Claimed = true, true
		res.Message = firstNonEmpty(out.Message, "OK")
		detail := "签到成功"
		if out.Credit > 0 {
			detail = fmt.Sprintf("签到成功，获得 %s 积分", formatCredits(out.Credit))
		}
		s.checkinEvent(ctx, p, rec, "checkin_ok", detail, now, signed)
		// 签到后刷新这个账号的积分，让余额及时反映签到所得；增量流水原因记为 checkin。
		_ = credit.SetPendingReason(ctx, p.db, credit.ProviderBuddy, rec.ID, "checkin")
		p.refreshCreditsAsync(rec.ID, "")
	default:
		res.Message = firstNonEmpty(out.Message, checkinFallbackMessage(out.Status, out.Code))
		s.checkinEvent(ctx, p, rec, "checkin_failed", res.Message, now, signed)
	}
	return res
}

// blockedUntil 返回限流冷却的截止时间：上游给了 Retry-After 就按它，否则用默认冷却时长。
func (s *checkinScheduler) blockedUntil(now time.Time, retryIn int) int64 {
	if retryIn > 0 {
		return now.Unix() + int64(retryIn)
	}
	return now.Add(checkinCooldown).Unix()
}

// checkinEvent 把签到结果写进账号日志，并在内存里记下今天已签的账号。
func (s *checkinScheduler) checkinEvent(ctx context.Context, p *Provider, rec account.Record, event, detail string, now time.Time, signed map[string]bool) {
	_ = p.accounts.LogEvent(ctx, rec.ID, event, detail)
	if event != "checkin_ok" && event != "checkin_already" {
		return
	}
	if signed != nil {
		signed[rec.ID] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if day := checkinDay(now); s.signedDay != day {
		s.signedDay, s.signed = day, map[string]bool{}
	}
	s.signed[rec.ID] = true
}

// signedToday 返回今天已签的账号：取今天写入的签到事件，再并上内存里刚签成的账号。
func (s *checkinScheduler) signedToday(ctx context.Context, p *Provider) map[string]bool {
	out := map[string]bool{}
	now := s.timeNow()
	day := checkinDay(now)
	start, end := checkinDayWindow(now)
	if p.db != nil && p.db.Read() != nil {
		rows, err := p.db.Read().QueryContext(ctx,
			"SELECT DISTINCT account_id FROM buddy_events WHERE event IN ('checkin_ok', 'checkin_already') AND created_at >= ? AND created_at < ?",
			start, end)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var id string
				if rows.Scan(&id) == nil && id != "" {
					out[id] = true
				}
			}
		}
	}
	s.mu.Lock()
	if s.signedDay == day {
		for id := range s.signed {
			out[id] = true
		}
	}
	s.mu.Unlock()
	return out
}

// status 汇总自动签到状态，字段与 trae 的 /checkin/auto 一致。
func (s *checkinScheduler) status(ctx context.Context, p *Provider) map[string]any {
	now := s.timeNow()
	settings := p.loadCheckinSettings(ctx)
	included, excluded := p.checkinSplitAccounts(ctx, settings)
	state := p.loadCheckinState(ctx)
	signed := s.signedToday(ctx, p)
	pending, cooldown := checkinPending(state, included, signed, now)
	last := any(nil)
	if state.Last != nil {
		last = state.Last
	}
	// 不发起时 next_run 是空值（序列化成 null），而不是装着空指针的非空接口。
	jitterMinutes := p.loadRefreshSettings(ctx).ScheduleJitterMinutes
	slots := settings.times()
	runAts := checkinSlotRunAts(now, slots, jitterMinutes)
	arrived := checkinArrivedSlots(runAts, now.Unix())
	dueUnsigned := checkinDueUnsigned(included, signed, arrived, len(slots))
	laterUnsigned := checkinLaterUnsigned(included, signed, arrived, len(slots))
	nextRun := any(nil)
	if at := checkinNextRunWithJitter(now, settings, state, dueUnsigned, laterUnsigned, jitterMinutes); at != nil {
		nextRun = *at
	}
	return map[string]any{
		"ok": true, "enabled": settings.Auto, "time": settings.timeText(), "times": slots, "time_valid": settings.timeValid(),
		"next_run": nextRun,
		"running":  s.isRunning(),
		"last":     last, "pending": pending, "cooldown": cooldown,
		"eligible": len(included), "skipped": len(excluded),
	}
}

// checkinNextRun 返回下一次发起自动签到的时间；未开启或时刻无效时返回 nil。
// dueUnsigned 表示已到达时间段分到的账号里还有没签成的（该补签）；laterUnsigned 表示还没到的时间段还有待签账号。
func checkinNextRun(now time.Time, settings checkinSettings, state checkinState, dueUnsigned, laterUnsigned bool) *int64 {
	return checkinNextRunWithJitter(now, settings, state, dueUnsigned, laterUnsigned, 0)
}

func checkinNextRunWithJitter(now time.Time, settings checkinSettings, state checkinState, dueUnsigned, laterUnsigned bool, jitterMinutes int) *int64 {
	if !settings.Auto || !settings.timeValid() {
		return nil
	}
	slots := settings.times()
	todayRuns := checkinSlotRunAts(now, slots, jitterMinutes)
	if len(todayRuns) == 0 {
		return nil
	}
	arrived := checkinArrivedSlots(todayRuns, now.Unix())
	tomorrowFirst := checkinSlotRunAts(now.AddDate(0, 0, 1), slots, jitterMinutes)[0]
	switch {
	case arrived == 0:
		return &todayRuns[0]
	case dueUnsigned:
		candidate := now.Unix()
		if state.Day == checkinDay(now) && !state.Done && state.LastRun > 0 {
			candidate = state.LastRun + int64(checkinRetryInterval.Seconds())
		}
		if candidate >= checkinRunAt(now, checkinLastRunHour, checkinLastRunMinute) {
			return &tomorrowFirst
		}
		return &candidate
	case laterUnsigned && arrived < len(todayRuns):
		v := todayRuns[arrived]
		return &v
	default:
		return &tomorrowFirst
	}
}

// checkinPending 返回今天还没签成的参与账号与各账号限流冷却的剩余秒数。
// 今天还没有运行过时待补签列表为空；上一轮之后已经签成的账号不再列入。
func checkinPending(state checkinState, included []account.Record, signed map[string]bool, now time.Time) ([]string, map[string]int64) {
	pending, cooldown := []string{}, map[string]int64{}
	inScope := make(map[string]bool, len(included))
	for _, rec := range included {
		inScope[rec.ID] = true
		if until := state.Blocked[rec.ID]; until > now.Unix() {
			cooldown[rec.ID] = until - now.Unix()
		}
	}
	if state.Day != checkinDay(now) || state.Last == nil {
		return pending, cooldown
	}
	seen := map[string]bool{}
	add := func(id string) {
		if inScope[id] && !seen[id] && !signed[id] {
			seen[id] = true
			pending = append(pending, id)
		}
	}
	for _, item := range state.Last.Items {
		if item.Status != "signed" {
			add(item.AccountID)
		}
	}
	for _, rec := range included {
		add(rec.ID)
	}
	sort.Strings(pending)
	return pending, cooldown
}

// checkinAccountUsable 判断账号能否签到：停用的账号、导入后尚未确认身份的临时账号，
// 以及需要重新登录或被风控的账号都不签到；冷却只影响模型请求，不影响签到。
func checkinAccountUsable(rec account.Record) bool {
	if account.PendingAccount(rec.ID) {
		return false
	}
	switch rec.EffectiveStatus() {
	case account.StatusActive, account.StatusCooldown:
		return true
	case account.StatusDisabled:
		// 积分耗尽停用带冷却到期时间，签到照常进行；手动停用不签到。
		return rec.CooldownUntil > 0
	}
	return false
}

// checkinSplitAccounts 按自动签到的参与范围把可签到的账号分成参与与排除两组：
// 未分组的账号跟随「未分组账号参与自动签到」开关，已分组的账号跟随所在账号池的开关。
func (p *Provider) checkinSplitAccounts(ctx context.Context, settings checkinSettings) (included, excluded []account.Record) {
	if p.accounts == nil || !p.accounts.Ready() {
		return nil, nil
	}
	records, err := p.accounts.List(ctx)
	if err != nil {
		return nil, nil
	}
	poolEnabled := p.checkinPoolEnabled(ctx)
	for _, rec := range records {
		if !checkinAccountUsable(rec) {
			continue
		}
		allowed := settings.ungrouped()
		if rec.PoolID != "" {
			if enabled, ok := poolEnabled[rec.PoolID]; ok {
				allowed = enabled
			}
		}
		if allowed {
			included = append(included, rec)
		} else {
			excluded = append(excluded, rec)
		}
	}
	return included, excluded
}

// checkinPoolEnabled 返回各账号池是否参与自动签到（account_pools.checkin_enabled，默认参与）；
// 完整停用（disabled + disable_mode=full）的账号池一律不参与签到。
func (p *Provider) checkinPoolEnabled(ctx context.Context) map[string]bool {
	out := map[string]bool{}
	if p.db == nil || p.db.Read() == nil {
		return out
	}
	rows, err := p.db.Read().QueryContext(ctx, "SELECT id, checkin_enabled, COALESCE(disabled, 0), COALESCE(disable_mode, '') FROM account_pools WHERE provider = ?", providerID)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, mode string
		var enabled, disabled int
		if rows.Scan(&id, &enabled, &disabled, &mode) == nil {
			out[id] = enabled != 0 && !(disabled != 0 && mode == "full")
		}
	}
	return out
}

// checkinFallbackMessage 在上游没有给出说明时用 HTTP 状态与业务码兜底。
func checkinFallbackMessage(status, code int) string {
	msg := fmt.Sprintf("HTTP %d", status)
	if code != 0 {
		msg += fmt.Sprintf(" code=%d", code)
	}
	return msg
}

// checkinOutcome 把单账号结果归入本轮的状态与说明。
func checkinOutcome(res checkinAccountResult) (status, detail string) {
	switch {
	case res.Claimed:
		if res.Credit > 0 {
			return "signed", fmt.Sprintf("签到成功，获得 %s 积分", formatCredits(res.Credit))
		}
		return "signed", "签到成功"
	case res.Already:
		return "signed", "今日已签"
	case res.RateLimited:
		return "rate_limited", firstNonEmpty(res.Message, "rate_limited")
	}
	return "failed", firstNonEmpty(res.Message, "failed")
}

// checkinSlotRunAts 返回 day 所在日期各签到时间段的计划时刻（含每日抖动），后一个时间段不早于前一个。
func checkinSlotRunAts(day time.Time, slots []string, jitterMinutes int) []int64 {
	out := make([]int64, 0, len(slots))
	for _, slot := range slots {
		hour, minute, ok := checkinslot.Clock(slot)
		if !ok {
			continue
		}
		at := checkinRunAt(day, hour, minute) + int64(checkinslot.SlotDelay(checkinDay(day), "checkin", slot, jitterMinutes).Seconds())
		if n := len(out); n > 0 && at < out[n-1] {
			at = out[n-1]
		}
		out = append(out, at)
	}
	return out
}

// checkinArrivedSlots 返回 nowUnix 时刻已经到达的时间段数量。
func checkinArrivedSlots(runAts []int64, nowUnix int64) int {
	arrived := 0
	for _, at := range runAts {
		if nowUnix >= at {
			arrived++
		}
	}
	return arrived
}

// checkinDueAccounts 返回当前已到达时间段应该签到的账号：第一个时间段只签一半，第二个时间段起全部可签。
func checkinDueAccounts(included []account.Record, arrived, slotCount int) []account.Record {
	if arrived <= 0 {
		return nil
	}
	ids := make([]string, 0, len(included))
	for _, rec := range included {
		ids = append(ids, rec.ID)
	}
	due := checkinslot.Select(ids, arrived, slotCount)
	out := make([]account.Record, 0, len(included))
	for _, rec := range included {
		if due[rec.ID] {
			out = append(out, rec)
		}
	}
	return out
}

// checkinDueUnsigned 判断已到达时间段分到的账号里是否还有今天没签成的。
func checkinDueUnsigned(included []account.Record, signed map[string]bool, arrived, slotCount int) bool {
	for _, rec := range checkinDueAccounts(included, arrived, slotCount) {
		if !signed[rec.ID] {
			return true
		}
	}
	return false
}

// checkinLaterUnsigned 判断还没到的时间段分到的账号里是否还有今天没签成的。
func checkinLaterUnsigned(included []account.Record, signed map[string]bool, arrived, slotCount int) bool {
	if arrived >= slotCount {
		return false
	}
	ids := make([]string, 0, len(included))
	for _, rec := range included {
		ids = append(ids, rec.ID)
	}
	groups := checkinslot.Split(ids, slotCount)
	for i := arrived; i < len(groups); i++ {
		for _, id := range groups[i] {
			if !signed[id] {
				return true
			}
		}
	}
	return false
}

func checkinAccountLabel(rec account.Record) string {
	return firstNonEmpty(rec.Label, rec.Nickname, rec.UID, rec.ID)
}

// checkinMinutes 把秒数换成向上取整的分钟数，至少 1 分钟。
func checkinMinutes(seconds int64) int {
	minutes := int((seconds + 59) / 60)
	if minutes < 1 {
		return 1
	}
	return minutes
}

// checkinDay 返回时刻所在的日期（北京时间，与上游的「今天」一致）。
func checkinDay(now time.Time) string {
	return now.In(creditsLoc).Format("2006-01-02")
}

// checkinDayWindow 返回时刻所在自然日的起止时间戳（北京时间）。
func checkinDayWindow(now time.Time) (start, end int64) {
	now = now.In(creditsLoc)
	startAt := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, creditsLoc)
	return startAt.Unix(), startAt.AddDate(0, 0, 1).Unix()
}

// checkinRunAt 返回 day 所在日期的指定时刻（北京时间）。
func checkinRunAt(day time.Time, hour, minute int) int64 {
	day = day.In(creditsLoc)
	return time.Date(day.Year(), day.Month(), day.Day(), hour, minute, 0, 0, creditsLoc).Unix()
}

// checkinBefore 判断时刻是否早于当天的 hour:minute。
func checkinBefore(now time.Time, hour, minute int) bool {
	now = now.In(creditsLoc)
	return now.Hour() < hour || (now.Hour() == hour && now.Minute() < minute)
}
