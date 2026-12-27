package xhx

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/egress"
)

var errDailyClaimUnconfirmed = errors.New("daily claim result unconfirmed")

func finiteNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

func apiErrCode(err error) string {
	var ae *apiError
	if errors.As(err, &ae) {
		return strings.TrimSpace(ae.Code)
	}
	return ""
}

func apiErrMessage(err error) string {
	if err == nil {
		return ""
	}
	var ae *apiError
	if errors.As(err, &ae) && strings.TrimSpace(ae.Message) != "" {
		return strings.TrimSpace(ae.Message)
	}
	return err.Error()
}

func (c *apiClient) settingInfo(ctx context.Context, token, org string) (map[string]any, error) {
	path := "/api/web/office/v3/setting_info"
	if orgCodeHeaderValue(org) != "" {
		path = "/api/web/org/user/office/v1/setting_info"
	}
	return c.requestJSONWithTimeout(ctx, http.MethodGet, path, nil, token, c.rendererHeaders(org), nil, 25*time.Second)
}

func (c *apiClient) prepareDailyClaim(ctx context.Context, token, org string) (map[string]any, error) {
	data, err := c.requestJSONWithTimeout(ctx, http.MethodPost, pointsRoot+"/v2/daily-claim/prepare", map[string]any{}, token, c.rendererHeaders(org), nil, 60*time.Second)
	if err != nil {
		return nil, err
	}
	claimToken := strings.TrimSpace(strValue(data["claim_token"]))
	pts, ok := finiteNumber(data["points"])
	if claimToken == "" || !ok {
		return nil, errDailyClaimUnconfirmed
	}
	return map[string]any{"claim_token": claimToken, "points": pts}, nil
}

func (c *apiClient) claimDailyWithToken(ctx context.Context, token, org, claimToken, captcha string) (map[string]any, error) {
	claimToken = strings.TrimSpace(claimToken)
	captcha = strings.TrimSpace(captcha)
	if claimToken == "" || captcha == "" {
		return nil, errors.New("缺少 claim_token 或 captcha_param")
	}
	data, err := c.requestJSONWithTimeout(ctx, http.MethodPost, pointsRoot+"/v2/daily-claim", map[string]any{
		"claim_token": claimToken, "captcha_param": captcha,
	}, token, c.rendererHeaders(org), nil, 15*time.Second)
	if err != nil {
		return data, err
	}
	status := strings.TrimSpace(strValue(data["status"]))
	_, gok := finiteNumber(data["granted_points"])
	_, aok := finiteNumber(data["available_points"])
	if status != "claimed" || !gok || !aok {
		return data, errDailyClaimUnconfirmed
	}
	return data, nil
}

func parseDailyPointClaim(data map[string]any) (bool, string, float64) {
	if data == nil {
		return false, "unknown", 0
	}
	dpc, _ := data["daily_point_claim"].(map[string]any)
	enabled, _ := dpc["enabled"].(bool)
	status := strings.TrimSpace(strValue(dpc["status"]))
	if status == "" {
		status = "unknown"
	}
	points, _ := finiteNumber(dpc["points"])
	return enabled, status, points
}

func (p *Provider) refreshPointsAsync(acc *Account) {
	if acc == nil {
		return
	}
	cp := *acc
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		_, _ = p.refreshPointsFor(ctx, &cp)
	}()
}

func (p *Provider) handleAdminDailyClaimStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	uidFilter := strings.TrimSpace(r.URL.Query().Get("uid"))
	accounts, err := p.store.listAccounts(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	targets := make([]Account, 0, len(accounts))
	for _, acc := range accounts {
		if uidFilter != "" && acc.AccountID != uidFilter {
			continue
		}
		targets = append(targets, acc)
	}
	items := make([]map[string]any, len(targets))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for wkr := 0; wkr < 4; wkr++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				acc := targets[idx]
				item := map[string]any{"uid": acc.AccountID, "enabled": false, "status": "unknown", "points": 0}
				cctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				data, err := p.api.settingInfo(cctx, acc.AccessToken, orgCodeForAccount(&acc))
				cancel()
				if err != nil {
					item["error"] = apiErrMessage(err)
				} else {
					enabled, status, points := parseDailyPointClaim(data)
					item["enabled"], item["status"], item["points"] = enabled, status, points
				}
				items[idx] = item
			}
		}()
	}
	for i := range targets {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "items": items})
}

func (p *Provider) handleAccountDailyClaimPrepare(w http.ResponseWriter, r *http.Request, accountID string) {
	r = r.WithContext(egress.WithAccount(r.Context(), providerID, accountID))
	ctx := r.Context()
	acc, _ := p.store.getAccount(ctx, accountID)
	if acc == nil {
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": false, "status": "error", "message": "账号不存在"})
		return
	}
	data, err := p.api.prepareDailyClaim(ctx, acc.AccessToken, orgCodeForAccount(acc))
	if err != nil {
		code := apiErrCode(err)
		msg := apiErrMessage(err)
		if code == "1000204" {
			p.markCheckinDone(ctx, accountID)
			p.refreshPointsAsync(acc)
			adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": false, "already": true, "status": "already", "code": code, "message": firstNonEmptyString(msg, code)})
			return
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": false, "status": "error", "code": code, "message": msg})
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "claim_token": data["claim_token"], "points": data["points"]})
}

func (p *Provider) handleAccountDailyClaim(w http.ResponseWriter, r *http.Request, accountID, claimToken, captcha string) {
	r = r.WithContext(egress.WithAccount(r.Context(), providerID, accountID))
	ctx := r.Context()
	acc, _ := p.store.getAccount(ctx, accountID)
	if acc == nil {
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": false, "status": "failed", "message": "账号不存在"})
		return
	}
	res, err := p.api.claimDailyWithToken(ctx, acc.AccessToken, orgCodeForAccount(acc), claimToken, captcha)
	if err == nil {
		p.markCheckinDone(ctx, accountID)
		p.store.addEvent(ctx, "checkin", accountID, "ok", "领取每日积分成功")
		p.refreshPointsAsync(acc)
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "claimed", "result": res})
		return
	}
	code := apiErrCode(err)
	msg := apiErrMessage(err)
	switch code {
	case "1000204":
		p.markCheckinDone(ctx, accountID)
		p.refreshPointsAsync(acc)
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "already", "code": code, "message": firstNonEmptyString(msg, code)})
	case "1000201":
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": false, "status": "captcha_invalid", "action": "retry_ticket", "code": code, "message": firstNonEmptyString(msg, code)})
	case "1000202":
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": false, "status": "captcha_unavailable", "action": "stop", "code": code, "message": firstNonEmptyString(msg, code)})
	case "1000203", "1000207":
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": false, "status": "expired", "action": "reprepare", "code": code, "message": firstNonEmptyString(msg, code)})
	case "1000206":
		p.store.addEvent(ctx, "checkin", accountID, "failed", msg)
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": false, "status": "failed", "action": "stop", "code": code, "message": firstNonEmptyString(msg, code)})
	default:
		vctx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
		defer cancel()
		select {
		case <-time.After(2 * time.Second):
		case <-vctx.Done():
		}
		data, verr := p.api.settingInfo(vctx, acc.AccessToken, orgCodeForAccount(acc))
		if verr == nil {
			_, status, _ := parseDailyPointClaim(data)
			if status == "claimed" {
				p.markCheckinDone(ctx, accountID)
				p.store.addEvent(ctx, "checkin", accountID, "ok", "领取已通过对账确认入账")
				p.refreshPointsAsync(acc)
				adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "claimed", "verified": true, "message": "已确认到账"})
				return
			}
		}
		p.store.addEvent(ctx, "checkin", accountID, "failed", "结果未确认 "+code+" "+msg)
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": false, "status": "unconfirmed", "action": "stop", "code": firstNonEmptyString(code, "unknown"), "message": firstNonEmptyString(msg, "claim result unconfirmed")})
	}
}
