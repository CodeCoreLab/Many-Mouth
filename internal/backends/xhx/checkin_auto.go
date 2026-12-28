package xhx

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/checkinslot"
	"github.com/many-mouth/many-mouth/internal/core/egress"
)

const (
	checkinSettingsKey  = "backend:xhx:checkin"
	checkinStateKey     = "backend:xhx:checkin_state"
	checkinRetrySeconds = 30 * 60
	checkinCutoffHHMM   = "23:30"
)

var checkinZone = time.FixedZone("Asia/Shanghai", 8*3600)

type checkinSettings struct {
	Enabled     bool            `json:"enabled"`
	Time        string          `json:"time"`
	Ungrouped   bool            `json:"ungrouped"`
	PoolEnabled map[string]bool `json:"pool_enabled,omitempty"`
}

func defaultCheckinSettings() checkinSettings {
	return checkinSettings{Enabled: false, Time: checkinslot.DefaultText, Ungrouped: true}
}

// normalizeCheckinTimeText 校验并规范化签到时间段：逗号分隔的 HH:MM，最多两个，只给一个时补上默认的另一段。
func normalizeCheckinTimeText(value string) (string, bool) {
	slots, ok := checkinslot.NormalizeTimes(value)
	if !ok {
		return "", false
	}
	return strings.Join(slots, ","), true
}

func (p *Provider) loadCheckinSettings(ctx context.Context) checkinSettings {
	s := defaultCheckinSettings()
	if p.db == nil || p.db.Read() == nil {
		return s
	}
	raw, ok, err := p.db.GetSetting(ctx, checkinSettingsKey)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return s
	}
	var stored checkinSettings
	if json.Unmarshal([]byte(raw), &stored) != nil {
		return s
	}
	if normalized, ok := normalizeCheckinTimeText(stored.Time); ok {
		stored.Time = normalized
	} else {
		stored.Time = s.Time
	}
	return stored
}

func (p *Provider) saveCheckinSettings(ctx context.Context, s checkinSettings) error {
	normalized, ok := normalizeCheckinTimeText(s.Time)
	if !ok {
		return errors.New("签到时间段格式无效，请使用 HH:MM，多个用逗号隔开（最多两个）")
	}
	s.Time = normalized
	if p.db == nil || p.db.Write() == nil {
		return nil
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return p.db.SetSetting(ctx, checkinSettingsKey, string(raw))
}

type checkinAutoState struct {
	Day           string          `json:"day"`
	LastAttemptAt int64           `json:"last_attempt_at"`
	Done          map[string]bool `json:"done"`
	Last          map[string]any  `json:"last"`
}

func (p *Provider) loadCheckinState(ctx context.Context) checkinAutoState {
	st := checkinAutoState{Done: map[string]bool{}}
	if p.db == nil || p.db.Read() == nil {
		return st
	}
	raw, ok, err := p.db.GetSetting(ctx, checkinStateKey)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return st
	}
	if json.Unmarshal([]byte(raw), &st) != nil {
		return checkinAutoState{Done: map[string]bool{}}
	}
	if st.Done == nil {
		st.Done = map[string]bool{}
	}
	return st
}

func (p *Provider) saveCheckinState(ctx context.Context, st checkinAutoState) {
	if p.db == nil || p.db.Write() == nil {
		return
	}
	if st.Done == nil {
		st.Done = map[string]bool{}
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return
	}
	_ = p.db.SetSetting(ctx, checkinStateKey, string(raw))
}

func (p *Provider) saveCheckinStateDetached(st checkinAutoState) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p.saveCheckinState(ctx, st)
}

// markCheckinDone 供兼容旧的手动领取流程调用；今日是否已签最终仍以账单延期事实为准。
func (p *Provider) markCheckinDone(ctx context.Context, accountID string) {
	today := time.Now().In(checkinZone).Format("2006-01-02")
	p.checkinMu.Lock()
	defer p.checkinMu.Unlock()
	state := p.loadCheckinState(ctx)
	if state.Day != today {
		state.Day = today
		state.Done = map[string]bool{}
		state.LastAttemptAt = 0
	}
	if state.Done == nil {
		state.Done = map[string]bool{}
	}
	state.Done[accountID] = true
	p.saveCheckinState(ctx, state)
}

// signedTodaySet 今日已完成的账号集合（由领取成功或自动资格核对写入 state.Done）。
func (p *Provider) signedTodaySet(ctx context.Context) map[string]bool {
	today := time.Now().In(checkinZone).Format("2006-01-02")
	signed := map[string]bool{}
	state := p.loadCheckinState(ctx)
	if state.Day != today {
		return signed
	}
	for accountID, done := range state.Done {
		if done {
			signed[accountID] = true
		}
	}
	return signed
}

func (s checkinSettings) poolAllowed(poolID string) bool {
	if poolID == "" {
		return s.Ungrouped
	}
	if s.PoolEnabled != nil {
		if v, ok := s.PoolEnabled[poolID]; ok {
			return v
		}
	}
	return true
}

func (p *Provider) checkinEligible(accounts []Account, settings checkinSettings) (eligible []Account, skipped int) {
	for _, acc := range accounts {
		if acc.Disabled && !p.quotaDisabled(acc.AccountID) {
			continue
		}
		if !settings.poolAllowed(acc.PoolID) {
			skipped++
			continue
		}
		eligible = append(eligible, acc)
	}
	return eligible, skipped
}

func (p *Provider) checkinAutoStatus(ctx context.Context) map[string]any {
	settings := p.loadCheckinSettings(ctx)
	accounts, _ := p.store.listAccounts(ctx)
	eligible, skipped := p.checkinEligible(accounts, settings)
	signed := p.signedTodaySet(ctx)
	pending := []string{}
	for _, acc := range eligible {
		if !signed[acc.AccountID] {
			pending = append(pending, acc.AccountID)
		}
	}
	today := time.Now().In(checkinZone).Format("2006-01-02")
	state := p.loadCheckinState(ctx)
	var last any
	if state.Last != nil && state.Day == today {
		last = state.Last
	}
	p.checkinMu.Lock()
	running := p.checkinRunning
	p.checkinMu.Unlock()
	slots, timeValid := checkinslot.NormalizeTimes(settings.Time)
	if !timeValid {
		slots = checkinslot.DefaultTimes()
	}
	var nextRun any
	if settings.Enabled && timeValid {
		local := time.Now().In(checkinZone)
		nextRun = p.checkinNextRun(local, slots, eligible, signed, state)
	}
	return map[string]any{
		"ok": true, "enabled": settings.Enabled, "time": strings.Join(slots, ","), "times": slots, "time_valid": timeValid,
		"next_run": nextRun, "running": running, "last": last,
		"pending": pending, "cooldown": map[string]any{},
		"eligible": len(eligible), "skipped": skipped, "ungrouped": settings.Ungrouped,
	}
}

// checkinSlotRunTimes 返回 local 所在日期各时间段实际执行时刻（含每日固定抖动），后一个不早于前一个。
func (p *Provider) checkinSlotRunTimes(local time.Time, slots []string) []time.Time {
	jitterMinutes := p.configSnapshot().ScheduleJitterMinutes
	date := local.Format("2006-01-02")
	out := make([]time.Time, 0, len(slots))
	var prev time.Time
	for _, slot := range slots {
		at := checkinslot.SlotRunAt(local, slot, checkinslot.SlotDelay(date, "checkin", slot, jitterMinutes))
		if at.IsZero() {
			continue
		}
		if !prev.IsZero() && at.Before(prev) {
			at = prev
		}
		out = append(out, at)
		prev = at
	}
	return out
}

// checkinNextSlotRun 返回 local 之后的下一个配置时段；当天没有时取次日第一个时段。
func (p *Provider) checkinNextSlotRun(local time.Time, slots []string) any {
	for _, at := range p.checkinSlotRunTimes(local, slots) {
		if at.After(local) {
			return at.Unix()
		}
	}
	if tomorrow := p.checkinSlotRunTimes(local.AddDate(0, 0, 1), slots); len(tomorrow) > 0 {
		return tomorrow[0].Unix()
	}
	return nil
}

// checkinNextRun 计算下一次自动签到时间：已到时段里还有未签账号且当天未过 23:30 时按 30 分钟补签间隔，
// 否则等下一个配置时段（含每日固定抖动）。
func (p *Provider) checkinNextRun(local time.Time, slots []string, eligible []Account, signed map[string]bool, state checkinAutoState) any {
	runs := p.checkinSlotRunTimes(local, slots)
	if len(runs) == 0 {
		return nil
	}
	arrived := 0
	for _, at := range runs {
		if !local.Before(at) {
			arrived++
		}
	}
	if arrived == 0 {
		return runs[0].Unix()
	}
	ids := make([]string, 0, len(eligible))
	for _, acc := range eligible {
		ids = append(ids, acc.AccountID)
	}
	due := checkinslot.Select(ids, arrived, len(slots))
	dueUnsigned := false
	for _, acc := range eligible {
		if due[acc.AccountID] && !signed[acc.AccountID] {
			dueUnsigned = true
			break
		}
	}
	if !dueUnsigned {
		return p.checkinNextSlotRun(local, slots)
	}
	cutoff := time.Date(local.Year(), local.Month(), local.Day(), 23, 30, 0, 0, local.Location())
	if !local.Before(cutoff) {
		return p.checkinNextSlotRun(local, slots)
	}
	candidate := local
	if state.Day == local.Format("2006-01-02") && state.LastAttemptAt > 0 {
		retryAt := time.Unix(state.LastAttemptAt, 0).In(local.Location()).Add(checkinRetrySeconds * time.Second)
		if retryAt.After(local) {
			candidate = retryAt
		}
	}
	if !candidate.Before(cutoff) {
		return p.checkinNextSlotRun(local, slots)
	}
	return candidate.Unix()
}

func (p *Provider) handleAdminCheckinAuto(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		adminapi.WriteJSON(w, http.StatusOK, p.checkinAutoStatus(r.Context()))
	case http.MethodPatch, http.MethodPost, http.MethodPut:
		var body struct {
			Enabled   *bool   `json:"enabled"`
			Time      *string `json:"time"`
			Ungrouped *bool   `json:"ungrouped"`
		}
		if err := decodeAdminJSON(r, &body); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		settings := p.loadCheckinSettings(r.Context())
		if body.Enabled != nil {
			settings.Enabled = *body.Enabled
		}
		if body.Time != nil {
			value, ok := normalizeCheckinTimeText(*body.Time)
			if !ok {
				writeAdminError(w, http.StatusBadRequest, "签到时间段格式无效，请使用 HH:MM，多个用逗号隔开（最多两个）")
				return
			}
			settings.Time = value
		}
		if body.Ungrouped != nil {
			settings.Ungrouped = *body.Ungrouped
		}
		if err := p.saveCheckinSettings(r.Context(), settings); err != nil {
			writeAdminError(w, http.StatusInternalServerError, err.Error())
			return
		}
		adminapi.WriteJSON(w, http.StatusOK, p.checkinAutoStatus(r.Context()))
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (p *Provider) handleAdminCheckinToday(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	today := time.Now().In(checkinZone).Format("2006-01-02")
	signedSet := p.signedTodaySet(r.Context())
	accounts, _ := p.store.listAccounts(r.Context())
	signed := make([]string, 0)
	for _, acc := range accounts {
		if signedSet[acc.AccountID] {
			signed = append(signed, acc.AccountID)
		}
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "day": today, "signed": signed})
}

// checkinOneAccount 自动签到后台单号逻辑：核对上游 daily_point_claim 状态；未领则做免滑块登录报到保活。
// 300 积分（daily-claim）上游强制验滑块，后台不虚报已领，真实领取由前端批量无感/滑块流程完成。
func (p *Provider) checkinOneAccount(ctx context.Context, acc *Account) (bool, string, string) {
	if acc != nil {
		ctx = egress.WithAccount(ctx, providerID, acc.AccountID)
	}
	// 优先走官方活动签到链（社区日历 -> 今日案例 -> local_turns）；
	// 活动未开启/接口不可用时自动回退旧的每日积分领取与登录报到路径。
	if done, handled, detail := p.tryActivityCheckin(ctx, acc); handled {
		if done {
			p.markCheckinDone(ctx, acc.AccountID)
			return true, "signed", detail
		}
		return false, "pending", detail
	}
	org := orgCodeForAccount(acc)
	queryStatus := func() (enabled bool, claimed bool, err error) {
		data, err := p.api.settingInfo(ctx, acc.AccessToken, org)
		if err != nil {
			return false, false, err
		}
		enabled, status, _ := parseDailyPointClaim(data)
		return enabled, status == "claimed", nil
	}
	if _, claimed, qerr := queryStatus(); claimed {
		p.markCheckinDone(ctx, acc.AccountID)
		return true, "signed", "今日每日积分已领取"
	} else if qerr != nil {
		// 上游返回错误码时同步账号状态（冷却、停用等由 ReportFailure 按错误码表处理）。
		p.ReportFailure(acc.AccountID, qerr)
	}
	_, grantErr := p.api.desktopLoginGrant(ctx, acc.AccessToken, org)
	if enabled, claimed, qerr := queryStatus(); claimed {
		p.markCheckinDone(ctx, acc.AccountID)
		return true, "signed", "今日每日积分已领取"
	} else if grantErr != nil {
		p.ReportFailure(acc.AccountID, grantErr)
		detail := apiErrMessage(grantErr)
		p.store.addEvent(ctx, "checkin", acc.AccountID, "failed", detail)
		return false, "failed", detail
	} else {
		if qerr != nil {
			p.ReportFailure(acc.AccountID, qerr)
		}
		detail := "今日 300 积分待滑块领取（打开签到窗口可自动无感领取）"
		if !enabled {
			detail = "该账号暂未开放每日积分领取资格"
		}
		return false, "pending", detail
	}
}

// startCheckinBatch 串行、错峰跑一批账号。启动前先同步落库运行状态，避免接口返回后前端立即查询看到旧状态。
func (p *Provider) startCheckinBatch(targets []Account) bool {
	p.checkinMu.Lock()
	if p.checkinRunning {
		p.checkinMu.Unlock()
		return false
	}
	p.checkinRunning = true
	now := time.Now()
	today := now.In(checkinZone).Format("2006-01-02")
	state := p.loadCheckinState(context.Background())
	if state.Day != today {
		state.Day = today
		state.Done = map[string]bool{}
	}
	if state.Done == nil {
		state.Done = map[string]bool{}
	}
	state.LastAttemptAt = now.Unix()
	items := make([]map[string]any, 0, len(targets))
	state.Last = map[string]any{
		"at": now.Unix(), "signed": 0, "rate_limited": 0, "failed": 0,
		"total": len(targets), "skipped": 0, "running": true, "items": items,
	}
	p.saveCheckinState(context.Background(), state)
	p.checkinMu.Unlock()

	go func() {
		// 每个账号预留 50 秒（含错峰等待），杜绝固定 150s 截断后半批账号。
		runCtx, cancel := context.WithTimeout(context.Background(), time.Duration(len(targets)*50+60)*time.Second)
		defer cancel()
		defer func() {
			p.checkinMu.Lock()
			p.checkinRunning = false
			p.checkinMu.Unlock()
		}()

		signedCount, failedCount := 0, 0
		cfg := p.configSnapshot()
		base, jitter := xhxNonNeg(cfg.AccountStaggerSeconds), xhxNonNeg(cfg.AccountJitterSeconds)
		for i := range targets {
			if i > 0 && !checkinslot.WaitStagger(runCtx, base, jitter) {
				break
			}
			if runCtx.Err() != nil {
				break
			}
			acc := targets[i]
			acctCtx, acctCancel := context.WithTimeout(runCtx, 35*time.Second)
			ok, status, detail := p.checkinOneAccount(acctCtx, &acc)
			acctCancel()
			if ok {
				signedCount++
			} else {
				failedCount++
			}
			items = append(items, map[string]any{
				"account_id": acc.AccountID, "uid": acc.AccountID,
				"label": firstNonEmptyString(acc.Nickname, acc.AccountID), "status": status, "detail": detail,
			})

			p.checkinMu.Lock()
			st := p.loadCheckinState(context.Background())
			if st.Day != today {
				st.Day = today
				st.Done = map[string]bool{}
			}
			if ok {
				st.Done[acc.AccountID] = true
			}
			st.Last = map[string]any{
				"at": time.Now().Unix(), "signed": signedCount, "rate_limited": 0,
				"failed": failedCount, "total": len(targets), "skipped": 0,
				"running": true, "items": append([]map[string]any(nil), items...),
			}
			p.saveCheckinStateDetached(st)
			p.checkinMu.Unlock()
		}

		p.checkinMu.Lock()
		st := p.loadCheckinState(context.Background())
		if st.Day != today {
			st.Day = today
			st.Done = map[string]bool{}
		}
		st.LastAttemptAt = time.Now().Unix()
		st.Last = map[string]any{
			"at": time.Now().Unix(), "signed": signedCount, "rate_limited": 0,
			"failed": failedCount, "total": len(targets), "skipped": 0,
			"running": false, "items": items,
		}
		p.saveCheckinStateDetached(st)
		p.checkinRunning = false
		p.checkinMu.Unlock()
	}()
	return true
}

// maybeRunAutoCheckin 由后台定时器每分钟调用：到点后对今日 300 积分尚未延期的账号执行登录延期，
// 未成功的按 30 分钟冷却补签到 23:30。
func (p *Provider) maybeRunAutoCheckin(ctx context.Context) {
	settings := p.loadCheckinSettings(ctx)
	slots, ok := checkinslot.NormalizeTimes(settings.Time)
	if !settings.Enabled || !ok {
		return
	}
	local := time.Now().In(checkinZone)
	if local.Format("15:04") > checkinCutoffHHMM {
		return
	}
	cfg := p.configSnapshot()
	date := local.Format("2006-01-02")
	// 已到达的时间段数量：每个时间段带按日固定抖动，后一个时间段不早于前一个。
	arrived := 0
	var prev time.Time
	for _, slot := range slots {
		at := checkinslot.SlotRunAt(local, slot, checkinslot.SlotDelay(date, "checkin", slot, cfg.ScheduleJitterMinutes))
		if at.IsZero() {
			continue
		}
		if !prev.IsZero() && at.Before(prev) {
			at = prev
		}
		if local.Before(at) {
			break
		}
		arrived++
		prev = at
	}
	if arrived == 0 {
		return
	}
	accounts, err := p.store.listAccounts(ctx)
	if err != nil {
		return
	}
	eligible, _ := p.checkinEligible(accounts, settings)
	signed := p.signedTodaySet(ctx)
	ids := make([]string, 0, len(eligible))
	for _, acc := range eligible {
		ids = append(ids, acc.AccountID)
	}
	// 第一个时间段只签一半账号，剩下的留给第二个时间段。
	due := checkinslot.Select(ids, arrived, len(slots))
	pending := make([]Account, 0)
	for _, acc := range eligible {
		if due[acc.AccountID] && !signed[acc.AccountID] {
			pending = append(pending, acc)
		}
	}
	if len(pending) == 0 {
		return
	}
	today := local.Format("2006-01-02")
	nowUnix := time.Now().Unix()
	p.checkinMu.Lock()
	state := p.loadCheckinState(ctx)
	inCooldown := state.Day == today && state.LastAttemptAt > 0 && nowUnix-state.LastAttemptAt < checkinRetrySeconds
	p.checkinMu.Unlock()
	if inCooldown {
		return
	}
	p.startCheckinBatch(pending)
}
