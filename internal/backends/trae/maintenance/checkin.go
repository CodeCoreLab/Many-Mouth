package maintenance

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/checkinslot"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/credit"
	"github.com/many-mouth/many-mouth/internal/core/egress"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

// 签到接口与设备号限流处理对齐官方客户端。
const (
	CheckinCooldownSeconds = 15 * 60
	CheckinRetrySeconds    = 30 * 60
	CheckinAccountGap      = 3
	CheckinStateKey        = "checkin_auto_state"
	DefaultCheckinTime     = checkinslot.DefaultText // 自动签到的默认两个时间段（逗号隔开）
)

var timeRe = regexp.MustCompile(`^([01]\d|2[0-3]):([0-5]\d)$`)

// NormalizeTime 校验 HH:MM，不合法返回空串。
func NormalizeTime(value string) string {
	text := strings.TrimSpace(value)
	if timeRe.MatchString(text) {
		return text
	}
	return ""
}

var checkinAmountFields = []string{"credits", "extra_credits", "total_credits", "reward"}

// CheckinAmount 从签到响应里取第一个正数奖励。
func CheckinAmount(data map[string]any) float64 {
	for _, key := range checkinAmountFields {
		switch v := data[key].(type) {
		case float64:
			if v > 0 {
				return v
			}
		case int:
			if v > 0 {
				return float64(v)
			}
		case int64:
			if v > 0 {
				return float64(v)
			}
		}
	}
	return 0
}

// CheckinService 给单个账号签到并处理设备号限流。
type CheckinService struct {
	Config     *config.Config
	DB         *store.DB
	Accounts   *account.Store
	HTTPClient *http.Client
	AfterPass  func(ctx context.Context, accountIDs []string)
}

func (s *CheckinService) activityOptions() upstream.ActivityOptions {
	opts := upstream.ActivityOptions{}
	profile := s.Config.TraeProfile()
	opts.AuthHost = profile.AuthHost
	opts.UsageAPIHost = profile.UsageAPIHost
	opts.IDEVersion = profile.IDEVersion
	return opts
}

func (s *CheckinService) getSetting(ctx context.Context, key string) string {
	if s.DB == nil {
		return ""
	}
	v, _, _ := s.DB.GetSetting(ctx, key)
	return v
}

func (s *CheckinService) setSetting(ctx context.Context, key, value string) {
	if s.DB != nil {
		_ = s.DB.SetSetting(ctx, key, value)
	}
}

// Generation 返回账号当前签到设备号代数。
func (s *CheckinService) Generation(ctx context.Context, accountID string) int {
	raw := s.getSetting(ctx, "checkin:generation:"+accountID)
	var n int
	if json.Unmarshal([]byte(raw), &n) == nil && n > 0 {
		return n
	}
	return 0
}

// Rotate 换下一代签到设备号。
func (s *CheckinService) Rotate(ctx context.Context, accountID string) int {
	generation := s.Generation(ctx, accountID) + 1
	raw, _ := json.Marshal(generation)
	s.setSetting(ctx, "checkin:generation:"+accountID, string(raw))
	return generation
}

// CooldownRemaining 返回距可再次提交的秒数。
func (s *CheckinService) CooldownRemaining(ctx context.Context, accountID string) int {
	raw := s.getSetting(ctx, "checkin:blocked_until:"+accountID)
	var until int64
	if json.Unmarshal([]byte(raw), &until) != nil {
		return 0
	}
	rem := until - time.Now().Unix()
	if rem < 0 {
		return 0
	}
	return int(rem)
}

func dayWindow(now time.Time) (int64, int64) {
	y, m, d := now.Date()
	start := time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	return start.Unix(), start.Add(config.Day).Unix()
}

// SignedToday 判断账号今天是否已有签到记录。
func (s *CheckinService) SignedToday(ctx context.Context, accountID string) bool {
	if accountID == "" || s.DB == nil {
		return false
	}
	start, end := dayWindow(time.Now())
	var one int
	err := s.DB.Read().QueryRowContext(ctx,
		"SELECT 1 FROM account_events WHERE account_id = ? AND event IN ('checkin_ok', 'checkin_already') "+
			"AND created_at >= ? AND created_at < ? LIMIT 1", accountID, start, end).Scan(&one)
	return err == nil
}

// SignedTodayIDs 返回今天已签到的账号 ID。
func (s *CheckinService) SignedTodayIDs(ctx context.Context) []string {
	if s.DB == nil {
		return nil
	}
	start, end := dayWindow(time.Now())
	rows, err := s.DB.Read().QueryContext(ctx,
		"SELECT DISTINCT account_id FROM account_events WHERE event IN ('checkin_ok', 'checkin_already') "+
			"AND created_at >= ? AND created_at < ? AND account_id IS NOT NULL", start, end)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil && id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func (s *CheckinService) block(ctx context.Context, accountID string) int64 {
	until := time.Now().Unix() + CheckinCooldownSeconds
	raw, _ := json.Marshal(until)
	s.setSetting(ctx, "checkin:blocked_until:"+accountID, string(raw))
	return until
}

// RecordCredit 记一笔签到收入，当天只记一次，返回实际记入金额。
func (s *CheckinService) RecordCredit(ctx context.Context, accountID string, amount float64) float64 {
	if math.IsNaN(amount) || math.IsInf(amount, 0) || amount <= 0 {
		amount = 0
	}
	reason := "checkin"
	if amount <= 0 {
		reason = "checkin:unknown"
	}
	y, m, d := time.Now().Date()
	start := time.Date(y, m, d, 0, 0, 0, 0, time.Local).Unix()
	now := time.Now().Unix()
	if s.DB == nil {
		return amount
	}
	// 下一次积分刷新（AfterPass / 定时任务）将余额增量按签到收入写入统一快照。
	_ = credit.SetPendingReason(ctx, s.DB, credit.ProviderTrae, accountID, "checkin")
	exists := false
	_ = s.DB.Tx(ctx, func(tx *sql.Tx) error {
		var one int
		err := tx.QueryRowContext(ctx,
			"SELECT 1 FROM credit_events WHERE account_id = ? AND reason LIKE 'checkin%' AND created_at >= ? LIMIT 1",
			accountID, start).Scan(&one)
		if err == nil {
			exists = true
			return nil
		}
		_, err = tx.ExecContext(ctx,
			"INSERT INTO credit_events(account_id, amount, reason, created_at) VALUES(?,?,?,?)",
			accountID, amount, reason, now)
		return err
	})
	if exists {
		return 0
	}
	return amount
}

// CheckinResult 是单账号签到结果。
type CheckinResult struct {
	AccountID    string  `json:"account_id"`
	AccountLabel string  `json:"account_label"`
	OK           bool    `json:"ok"`
	Already      bool    `json:"already"`
	Claimed      bool    `json:"claimed"`
	RateLimited  bool    `json:"rate_limited"`
	Code         int     `json:"code"`
	Message      string  `json:"message"`
	Income       float64 `json:"income"`
	Generation   int     `json:"generation"`
	RetryIn      int     `json:"retry_in,omitempty"`
	Risk         bool    `json:"risk,omitempty"`
	// Skipped 为 true 表示账号本身不可签到（停用/需重登/失效），没有请求上游。
	Skipped bool `json:"skipped,omitempty"`
}

func accountLabel(rec *account.AccountRecord) string {
	if rec.Username != "" {
		return rec.Username
	}
	return rec.ID
}

// Run 查状态并在未签时提交签到，参考 checkin.py CheckinService.run。
func (s *CheckinService) Run(ctx context.Context, record *account.AccountRecord) CheckinResult {
	if record != nil {
		ctx = egress.WithAccount(ctx, "trae", record.ID)
	}
	base := CheckinResult{AccountID: record.ID, AccountLabel: accountLabel(record)}
	base.Generation = s.Generation(ctx, record.ID)
	if s.SignedToday(ctx, record.ID) {
		base.OK, base.Already, base.Message = true, true, "already checked in"
		return base
	}
	if remaining := s.CooldownRemaining(ctx, record.ID); remaining > 0 {
		retryIn := int(math.Ceil(float64(remaining) / 60))
		if retryIn < 1 {
			retryIn = 1
		}
		_ = s.Accounts.LogEvent(ctx, record.ID, "checkin_rate_limited", fmt.Sprintf("限流冷却中，%d 分钟后再试", retryIn))
		base.RateLimited, base.RetryIn, base.Message = true, retryIn, "签到设备号被限流"
		return base
	}
	secrets, err := s.Accounts.Secrets(ctx, record.ID)
	if err != nil || secrets.Token == "" {
		_ = s.Accounts.LogEvent(ctx, record.ID, "checkin_failed", "账号没有令牌")
		base.Message = "account has no token"
		return base
	}
	identity := record.UserID
	if identity == "" {
		identity = record.ID
	}
	opts := s.activityOptions()
	generation := base.Generation
	var device *account.DeviceProfile
	if d, dErr := s.Accounts.Device(ctx, record.ID); dErr == nil {
		device = d
	}
	query := func() map[string]any {
		res := upstream.CheckinStatus(ctx, s.HTTPClient, opts, secrets.Token, identity, generation, device)
		if res.Data != nil {
			return res.Data
		}
		return map[string]any{}
	}
	data := query()
	if checked, _ := data["checked_in"].(bool); checked || boolVal(data["did_checked_in"]) {
		amount := CheckinAmount(data)
		_ = s.Accounts.LogEvent(ctx, record.ID, "checkin_already", "今日已签")
		base.OK, base.Already, base.Message = true, true, "already checked in"
		base.Income = s.RecordCredit(ctx, record.ID, amount)
		return base
	}
	claim := upstream.CheckinClaim(ctx, s.HTTPClient, opts, secrets.Token, identity, generation, device)
	claimData := claim.Data
	if claimData == nil {
		claimData = map[string]any{}
	}
	if claim.RateLimited {
		generation = s.Rotate(ctx, record.ID)
		until := s.block(ctx, record.ID)
		retryIn := int(math.Ceil(float64(until-time.Now().Unix()) / 60))
		if retryIn < 1 {
			retryIn = 1
		}
		_ = s.Accounts.LogEvent(ctx, record.ID, "checkin_rate_limited", fmt.Sprintf("设备号被限流，已更换设备号，%d 分钟后再试", retryIn))
		base.RateLimited, base.Code, base.Message, base.Generation, base.RetryIn = true, intVal(claim.Code), claim.Message, generation, retryIn
		return base
	}
	// 上游返回账号级错误码时同步账号状态：鉴权失效标为需要重新登录，风控类进入冷却。
	claimCode := strconv.Itoa(intVal(claim.Code))
	claimReason := claim.Message
	if claimReason == "" {
		claimReason = fmt.Sprintf("HTTP %d code=%s", claim.Status, claimCode)
	}
	if claim.Status == http.StatusUnauthorized || claim.Status == http.StatusForbidden || account.LoginInvalidCodes[claimCode] {
		_ = s.Accounts.SetStatus(ctx, record.ID, account.StatusRelogin, claimReason, 0)
	} else if boolVal(claimData["risk"]) {
		_ = s.Accounts.SetStatus(ctx, record.ID, account.StatusCooldown, claimReason, time.Now().Unix()+CheckinCooldownSeconds)
	}
	risk := boolVal(claimData["risk"])
	claimed := claim.OK && !risk
	amount := CheckinAmount(claimData)
	if claimed && amount == 0 {
		amount = CheckinAmount(query())
	}
	income := 0.0
	if claimed {
		income = s.RecordCredit(ctx, record.ID, amount)
		_ = s.Accounts.LogEvent(ctx, record.ID, "checkin_ok", fmt.Sprintf("签到成功，获得 %g 积分", income))
	} else {
		msg := claim.Message
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d code=%s", claim.Status, claimCode)
		}
		_ = s.Accounts.LogEvent(ctx, record.ID, "checkin_failed", msg)
	}
	base.OK, base.Claimed, base.Code, base.Message, base.Risk, base.Income = claim.OK, claimed, intVal(claim.Code), claim.Message, risk, income
	return base
}

// AutoCheckin 每天定时给启用账号签到并补签。
type AutoCheckin struct {
	Service *CheckinService
	Shared  bool
	mu      sync.Mutex
	running bool
}

func (a *AutoCheckin) sharedMode() bool {
	if a == nil {
		return false
	}
	if a.Shared {
		return true
	}
	return a.Service != nil && a.Service.Config != nil && a.Service.Config.Workers > 1
}

// Running 返回当前是否有一轮自动签到正在执行。
func (a *AutoCheckin) Running() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.running
}

func NewAutoCheckin(service *CheckinService) *AutoCheckin { return &AutoCheckin{Service: service} }

// checkinSlotDelay 按日期+时刻生成固定的每日调度延迟，避免所有实例卡在整点打上游。
func checkinSlotDelay(date, slot string, jitterMinutes int) time.Duration {
	if jitterMinutes <= 0 {
		return 0
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(date + "|checkin|" + slot))
	return time.Duration(int64(h.Sum32())%int64(jitterMinutes*60)) * time.Second
}

func (a *AutoCheckin) scheduleJitterMinutes() int {
	if a == nil || a.Service == nil || a.Service.Config == nil {
		return 0
	}
	return max(0, a.Service.Config.ScheduleJitterMinutes)
}

// scheduledSlots 返回配置的签到时间段；未配置或格式非法时返回 false。
func (a *AutoCheckin) scheduledSlots() ([]string, bool) {
	text := DefaultCheckinTime
	if a.Service != nil && a.Service.Config != nil && a.Service.Config.CheckinAutoTime != "" {
		text = a.Service.Config.CheckinAutoTime
	}
	return checkinslot.NormalizeTimes(text)
}

// slotRunAts 返回 day 所在日期各时间段的计划时刻（含每日固定抖动），后一个时间段不早于前一个。
func (a *AutoCheckin) slotRunAts(day time.Time, slots []string) []int64 {
	jitter := a.scheduleJitterMinutes()
	out := make([]int64, 0, len(slots))
	for _, slot := range slots {
		hour, minute, ok := checkinslot.Clock(slot)
		if !ok {
			continue
		}
		at := runAt(day, hour, minute) + int64(checkinSlotDelay(day.Format("2006-01-02"), slot, jitter).Seconds())
		if n := len(out); n > 0 && at < out[n-1] {
			at = out[n-1]
		}
		out = append(out, at)
	}
	return out
}

// arrivedSlots 返回 nowUnix 时刻已经到达的时间段数量。
func arrivedSlots(runAts []int64, nowUnix int64) int {
	arrived := 0
	for _, at := range runAts {
		if nowUnix >= at {
			arrived++
		}
	}
	return arrived
}

// accountGap 返回相邻账号的错峰间隔：账号间隔 + 随机抖动，均取设置值。
func (a *AutoCheckin) accountGap() time.Duration {
	base, jitter := CheckinAccountGap, 0
	if a != nil && a.Service != nil && a.Service.Config != nil {
		base = max(0, a.Service.Config.AccountStaggerSeconds)
		jitter = max(0, a.Service.Config.AccountJitterSeconds)
	}
	gap := time.Duration(base) * time.Second
	if jitter > 0 {
		gap += time.Duration(rand.Float64() * float64(jitter) * float64(time.Second))
	}
	return gap
}

func (a *AutoCheckin) Enabled() bool {
	return a.Service != nil && a.Service.Config != nil && a.Service.Config.CheckinAuto
}

// poolCheckinPolicy 描述一个账号池对自动签到的影响。
type poolCheckinPolicy struct {
	checkin      bool
	fullDisabled bool
}

func (a *AutoCheckin) poolPolicyMap(ctx context.Context) map[string]poolCheckinPolicy {
	out := map[string]poolCheckinPolicy{}
	if a.Service.DB == nil {
		return out
	}
	rows, err := a.Service.DB.Read().QueryContext(ctx, "SELECT id, checkin_enabled, COALESCE(disabled, 0), COALESCE(disable_mode, '') FROM account_pools")
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, mode string
		var enabled, disabled int
		if rows.Scan(&id, &enabled, &disabled, &mode) == nil {
			out[id] = poolCheckinPolicy{checkin: enabled != 0, fullDisabled: disabled != 0 && mode == "full"}
		}
	}
	return out
}

// AutoCheckinEligible 判断账号是否参与自动签到。
//
// 积分用尽的账号由 MarkCreditsExhaustedIfZero / MarkFailure 标为 status=disabled 且带
// cooldown_until（到期自动恢复，默认 7 天；余额刷新大于 500 时也会提前解除），面板上显示为「用尽·仅签到」，因此仍要自动签到；
// 手动停用（disabled 且无 cooldown_until）、待重登、已失效的账号不签到。
func AutoCheckinEligible(status string, cooldownUntil int64) bool {
	switch status {
	case account.StatusActive, account.StatusCooldown:
		return true
	case account.StatusDisabled:
		return cooldownUntil > 0
	default:
		// relogin_required / invalid / 未知状态一律跳过。
		return false
	}
}

func (a *AutoCheckin) splitAccounts(ctx context.Context) (included, excluded []account.AccountRecord) {
	poolPolicy := a.poolPolicyMap(ctx)
	ungrouped := true
	if a.Service.Config != nil {
		ungrouped = a.Service.Config.CheckinUngrouped
	}
	records, _ := a.Service.Accounts.List(ctx)
	for _, rec := range records {
		if !AutoCheckinEligible(rec.Status, rec.CooldownUntil) {
			continue
		}
		allowed := ungrouped
		if rec.PoolID != "" {
			if v, ok := poolPolicy[rec.PoolID]; ok {
				allowed = v.checkin && !v.fullDisabled
			} else {
				allowed = ungrouped
			}
		}
		if allowed {
			included = append(included, rec)
		} else {
			excluded = append(excluded, rec)
		}
	}
	return
}

// AutoState 是自动签到持久化状态。
type AutoState struct {
	Day     string         `json:"day"`
	LastRun int64          `json:"last_run"`
	Done    bool           `json:"done"`
	Last    map[string]any `json:"last"`
}

func (a *AutoCheckin) loadState(ctx context.Context) AutoState {
	state := AutoState{}
	if raw := a.Service.getSetting(ctx, CheckinStateKey); raw != "" {
		_ = json.Unmarshal([]byte(raw), &state)
	}
	return state
}

func (a *AutoCheckin) saveState(ctx context.Context, state AutoState) {
	raw, _ := json.Marshal(state)
	a.Service.setSetting(ctx, CheckinStateKey, string(raw))
}

// signedTodaySet 返回今天已有签到记录的账号集合。
func (a *AutoCheckin) signedTodaySet(ctx context.Context) map[string]bool {
	out := map[string]bool{}
	if a == nil || a.Service == nil {
		return out
	}
	for _, id := range a.Service.SignedTodayIDs(ctx) {
		out[id] = true
	}
	return out
}

// dueAccounts 返回当前已到达时间段应该签到的账号：第一个时间段只签一半，第二个时间段起全部可签。
func dueAccounts(included []account.AccountRecord, arrived, slotCount int) []account.AccountRecord {
	if arrived <= 0 {
		return nil
	}
	ids := make([]string, 0, len(included))
	for _, rec := range included {
		ids = append(ids, rec.ID)
	}
	due := checkinslot.Select(ids, arrived, slotCount)
	out := make([]account.AccountRecord, 0, len(included))
	for _, rec := range included {
		if due[rec.ID] {
			out = append(out, rec)
		}
	}
	return out
}

// hasDueUnsigned 判断已到达时间段分到的账号里是否还有今天没签成的。
func hasDueUnsigned(included []account.AccountRecord, signed map[string]bool, arrived, slotCount int) bool {
	for _, rec := range dueAccounts(included, arrived, slotCount) {
		if !signed[rec.ID] {
			return true
		}
	}
	return false
}

// hasLaterUnsigned 判断还没到的时间段分到的账号里是否还有今天没签成的。
func hasLaterUnsigned(included []account.AccountRecord, signed map[string]bool, arrived, slotCount int) bool {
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

func runAt(day time.Time, hour, minute int) int64 {
	y, m, d := day.Date()
	return time.Date(y, m, d, hour, minute, 0, 0, day.Location()).Unix()
}

// NextRun 返回下一次发起签到的时间。
// 已到达时间段分到的账号都签完时等下一个时间段；还有没签成的按补签间隔重试，23:30 之后等明天第一个时间段。
func (a *AutoCheckin) NextRun(ctx context.Context, now time.Time) *int64 {
	if !a.Enabled() {
		return nil
	}
	slots, ok := a.scheduledSlots()
	if !ok {
		return nil
	}
	runAts := a.slotRunAts(now, slots)
	if len(runAts) == 0 {
		return nil
	}
	arrived := arrivedSlots(runAts, now.Unix())
	included, _ := a.splitAccounts(ctx)
	signed := a.signedTodaySet(ctx)
	tomorrowFirst := a.slotRunAts(now.AddDate(0, 0, 1), slots)[0]
	if !hasDueUnsigned(included, signed, arrived, len(slots)) {
		if arrived < len(runAts) && hasLaterUnsigned(included, signed, arrived, len(slots)) {
			v := runAts[arrived]
			return &v
		}
		return &tomorrowFirst
	}
	state := a.loadState(ctx)
	candidate := now.Unix()
	if state.Day == now.Format("2006-01-02") && !state.Done && state.LastRun > 0 {
		candidate = state.LastRun + CheckinRetrySeconds
	}
	if candidate >= runAt(now, 23, 30) {
		return &tomorrowFirst
	}
	return &candidate
}

// Tick 定时调用，到点跑一轮，返回是否发起。
// 第一个时间段只给分到前半的账号签到，第二个时间段再给剩下的账号签到；失败或限流的按补签间隔重试。
func (a *AutoCheckin) Tick(ctx context.Context, now time.Time) bool {
	if !a.Enabled() {
		return false
	}
	slots, ok := a.scheduledSlots()
	if !ok {
		return false
	}
	runAts := a.slotRunAts(now, slots)
	if len(runAts) == 0 {
		return false
	}
	arrived := arrivedSlots(runAts, now.Unix())
	if arrived == 0 {
		return false
	}
	if now.Hour() == 23 && now.Minute() >= 30 {
		return false
	}
	a.mu.Lock()
	if a.running {
		a.mu.Unlock()
		return false
	}
	a.mu.Unlock()
	included, _ := a.splitAccounts(ctx)
	signed := a.signedTodaySet(ctx)
	if !hasDueUnsigned(included, signed, arrived, len(slots)) {
		return false
	}
	state := a.loadState(ctx)
	today := now.Format("2006-01-02")
	if state.Day == today {
		if state.Done {
			// 今天已全部签完，又出现了到期还没签的账号（新纳入范围）：立即再跑一轮。
			state.LastRun = 0
		}
		if state.LastRun > 0 && now.Unix()-state.LastRun < CheckinRetrySeconds {
			return false
		}
	}
	summary := a.RunPass(ctx, "auto", now)
	if busy, _ := summary["busy"].(bool); busy {
		return false
	}
	return true
}

// RunPass 给参与自动签到的启用账号各签到一次。
func (a *AutoCheckin) RunPass(ctx context.Context, trigger string, now time.Time) map[string]any {
	if a.sharedMode() && a.Service != nil && a.Service.DB != nil {
		owner := account.RuntimeOwnerID("checkin:")
		if !acquireRuntimeLock(ctx, a.Service.DB, "maintenance:checkin", owner, 1800*time.Second, 0) {
			return map[string]any{
				"at": now.Unix(), "trigger": trigger, "day": now.Format("2006-01-02"),
				"total": 0, "signed": 0, "rate_limited": 0, "failed": 0,
				"pending": 0, "skipped": 0, "items": []map[string]any{}, "busy": true,
			}
		}
		defer releaseRuntimeLock(context.Background(), a.Service.DB, "maintenance:checkin", owner)
	}
	a.mu.Lock()
	a.running = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.running = false
		a.mu.Unlock()
	}()
	started := now.Unix()
	today := now.Format("2006-01-02")
	items := []map[string]any{}
	included, excluded := a.splitAccounts(ctx)
	slots, ok := a.scheduledSlots()
	if !ok {
		slots = checkinslot.DefaultTimes()
	}
	runAts := a.slotRunAts(now, slots)
	arrived := arrivedSlots(runAts, now.Unix())
	targets := dueAccounts(included, arrived, len(slots))
	var signedIDs []string
	for i, rec := range targets {
		if i > 0 {
			if gap := a.accountGap(); gap > 0 {
				select {
				case <-ctx.Done():
				case <-time.After(gap):
				}
			}
		}
		if remaining := a.Service.CooldownRemaining(ctx, rec.ID); remaining > 0 {
			items = append(items, map[string]any{
				"account_id": rec.ID, "label": accountLabel(&rec), "status": "cooldown",
				"detail": fmt.Sprintf("限流冷却中，%d 分钟后再试", int(math.Ceil(float64(remaining)/60))),
			})
			continue
		}
		result := a.Service.Run(ctx, &rec)
		status, detail := "failed", result.Message
		if result.Claimed || result.Already {
			status = "signed"
			if result.Already {
				detail = "今日已签"
			} else {
				detail = fmt.Sprintf("签到成功，获得 %g 积分", result.Income)
			}
			signedIDs = append(signedIDs, rec.ID)
		} else if result.RateLimited {
			status = "rate_limited"
			detail = fmt.Sprintf("设备号被限流，已更换设备号，%d 分钟后再试", result.RetryIn)
		} else if detail == "" {
			detail = "签到失败"
		}
		items = append(items, map[string]any{
			"account_id": rec.ID, "label": accountLabel(&rec), "status": status, "detail": detail,
		})
	}
	// 今天还没签成的参与账号都算待补签（包括还没轮到的时间段），全部签完才算当天完成。
	signed := a.signedTodaySet(ctx)
	for _, id := range signedIDs {
		signed[id] = true
	}
	pendingCount := 0
	for _, rec := range included {
		if !signed[rec.ID] {
			pendingCount++
		}
	}
	rateLimited := 0
	failed := 0
	for _, item := range items {
		switch item["status"] {
		case "rate_limited", "cooldown":
			rateLimited++
		case "failed":
			failed++
		}
	}
	summary := map[string]any{
		"at": started, "trigger": trigger, "day": today,
		"total": len(items), "signed": len(signedIDs),
		"rate_limited": rateLimited, "failed": failed, "pending": pendingCount,
		"skipped": len(excluded), "items": items,
	}
	state := a.loadState(ctx)
	if state.Day != today {
		state = AutoState{Day: today, LastRun: 0, Done: false}
	}
	state.Last = summary
	if trigger == "auto" {
		state.LastRun = started
		state.Done = pendingCount == 0
	} else {
		state.Day = today
	}
	a.saveState(ctx, state)
	if a.Service.AfterPass != nil {
		a.Service.AfterPass(ctx, signedIDs)
	}
	return summary
}

func boolVal(v any) bool {
	b, _ := v.(bool)
	return b
}

func intVal(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	}
	return 0
}
