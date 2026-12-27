package buddy

import (
	"net/http"
	"sort"
	"strings"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/adminapi"
)

// checkinHandler 暴露签到接口（相对路径）：/activity/checkin/account 给单个账号签到，
// /checkin/today 返回今天已签的账号，/checkin/auto 返回自动签到状态。
func (p *Provider) checkinHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimSuffix(r.URL.Path, "/") {
		case "/activity/checkin/account":
			p.handleCheckinAccount(w, r)
		case "/checkin/today":
			p.handleCheckinToday(w, r)
		case "/checkin/auto":
			p.handleCheckinAuto(w, r)
		default:
			adminapi.WriteError(w, http.StatusNotFound, "not found")
		}
	})
}

// handleCheckinAccount 给单个账号签到。账号不存在或当前不能签到时返回 200 与 ok=false，
// 原因写在 message 里，由前端显示为「签到异常」（与 trae 一致）。
func (p *Provider) handleCheckinAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if p.accounts == nil || !p.accounts.Ready() {
		adminapi.WriteError(w, http.StatusServiceUnavailable, "buddy account pool unavailable")
		return
	}
	var body struct {
		AccountID string `json:"account_id"`
	}
	if err := adminapi.DecodeJSON(r, &body); err != nil {
		adminapi.WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	accountID := strings.TrimSpace(body.AccountID)
	if accountID == "" {
		adminapi.WriteError(w, http.StatusBadRequest, "account_id is required")
		return
	}
	rec, err := p.accounts.Get(r.Context(), accountID)
	if err != nil {
		adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if rec == nil {
		adminapi.WriteJSON(w, http.StatusOK, checkinAccountResult{AccountID: accountID, Message: "account not found"})
		return
	}
	if !checkinAccountUsable(*rec) {
		adminapi.WriteJSON(w, http.StatusOK, checkinAccountResult{
			AccountID: rec.ID, AccountLabel: checkinAccountLabel(*rec), Skipped: true, Message: checkinSkipMessage(*rec),
		})
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, p.checkinRunner().checkinAccount(r.Context(), p, *rec, nil))
}

// checkinSkipMessage 说明账号为什么没有签到。
func checkinSkipMessage(rec account.Record) string {
	switch {
	case account.PendingAccount(rec.ID):
		return "账号尚未确认身份，未签到"
	case rec.EffectiveStatus() == account.StatusRelogin:
		return "账号需要重新登录，未签到"
	case rec.EffectiveStatus() == account.StatusRisk:
		return "账号被上游风控限制，未签到"
	}
	return "账号已停用，未签到"
}

// handleCheckinToday 返回今天已签的账号 ID，按字典序排列。
func (p *Provider) handleCheckinToday(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	signed := []string{}
	if p.accounts != nil && p.accounts.Ready() {
		for id := range p.checkinRunner().signedToday(r.Context(), p) {
			signed = append(signed, id)
		}
		sort.Strings(signed)
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "signed": signed})
}

// handleCheckinAuto 返回自动签到状态：开关、签到时刻、下一次运行时间、最近一轮结果与待补签账号。
// 账号池不可用时返回关闭状态的空结果，前端拿到的仍是完整的结构。
func (p *Provider) handleCheckinAuto(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if p.accounts == nil || !p.accounts.Ready() {
		settings := p.loadCheckinSettings(r.Context())
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "enabled": settings.Auto, "time": settings.timeText(), "time_valid": settings.timeValid(),
			"next_run": nil, "running": false, "last": nil, "pending": []string{}, "cooldown": map[string]int64{},
			"eligible": 0, "skipped": 0,
		})
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, p.checkinRunner().status(r.Context(), p))
}
