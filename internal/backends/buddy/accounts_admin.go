package buddy

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/gateway"
)

// enableVerifyTimeout 是启用账号时校验登录态（单次换票）的等待上限。
const enableVerifyTimeout = 15 * time.Second

// accountsHandler 暴露账号页约定的 /accounts 接口（相对路径），做法与 xhx 一致：
// 列表、详情、停用/启用、删除、刷新令牌与账号日志。响应只含账号元信息，不含任何令牌。
func (p *Provider) accountsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.accounts == nil || !p.accounts.Ready() {
			adminapi.WriteError(w, http.StatusServiceUnavailable, "buddy account pool unavailable")
			return
		}
		path := strings.TrimSuffix(r.URL.Path, "/")
		switch {
		case path == "/accounts":
			p.handleAccountsList(w, r)
		case path == "/accounts/order":
			p.handleAccountsOrder(w, r)
		case path == "/accounts/refresh-all":
			p.handleAccountsRefreshAll(w, r)
		case path == "/accounts/export":
			p.handleAccountsExport(w, r)
		case strings.HasPrefix(path, "/accounts/"):
			p.handleAccountItem(w, r, strings.TrimPrefix(path, "/accounts/"))
		default:
			adminapi.WriteError(w, http.StatusNotFound, "not found")
		}
	})
}

// handleAccountsExport 按勾选的账号导出凭据，可选导出后停用；与 Trae/Xhx 的 /accounts/export 契约一致。
func (p *Provider) handleAccountsExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		AccountIDs []string `json:"account_ids"`
		Disable    bool     `json:"disable"`
	}
	if err := adminapi.DecodeJSON(r, &body); err != nil {
		adminapi.WriteError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	seen := map[string]bool{}
	ids := make([]string, 0, len(body.AccountIDs))
	for _, raw := range body.AccountIDs {
		id := strings.TrimSpace(raw)
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		adminapi.WriteError(w, http.StatusBadRequest, "未选择要导出的账号")
		return
	}
	records, err := p.accounts.List(r.Context())
	if err != nil {
		adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	byID := map[string]bool{}
	for _, rec := range records {
		byID[rec.ID] = true
	}
	for _, id := range ids {
		if !byID[id] {
			adminapi.WriteError(w, http.StatusNotFound, "account not found: "+id)
			return
		}
	}
	all, err := p.accounts.ExportAll(r.Context())
	if err != nil {
		adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	exportByID := map[string]account.ExportItem{}
	for _, item := range all {
		exportByID[item.ID] = item
	}
	exported := make([]account.ExportItem, 0, len(ids))
	for _, id := range ids {
		if item, ok := exportByID[id]; ok {
			exported = append(exported, item)
		}
	}
	for _, item := range exported {
		_ = p.accounts.LogEvent(r.Context(), item.ID, "credential_export", "")
	}
	disabled := 0
	if body.Disable {
		for _, id := range ids {
			if err := p.accounts.SetEnabled(r.Context(), id, true); err == nil {
				disabled++
			}
		}
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "filename": "buddy-accounts-" + time.Now().Format("20060102-150405") + ".json",
		"accounts": exported, "exported": len(exported), "disabled": disabled,
	})
}

// AccountLabelMap 供日志页把账号 ID 解析成账号名称，与 Trae 日志口径一致。
func (p *Provider) AccountLabelMap(ctx context.Context) map[string]string {
	out := map[string]string{}
	if p == nil || !p.nativeReady() {
		return out
	}
	records, err := p.accounts.List(ctx)
	if err != nil {
		return out
	}
	for _, rec := range records {
		out[rec.ID] = firstNonEmpty(rec.Label, rec.Nickname, rec.UID, rec.ID)
	}
	return out
}

// handleAccountsList 返回账号页使用的账号列表。
func (p *Provider) handleAccountsList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	records, err := p.accounts.List(r.Context())
	if err != nil {
		adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	items := make([]map[string]any, 0, len(records))
	counts := map[string]int{"total": len(records), "ready": 0, "cooling": 0, "relogin": 0, "risk": 0, "disabled": 0}
	for _, rec := range records {
		items = append(items, p.accountPayload(r.Context(), rec))
		switch rec.EffectiveStatus() {
		case account.StatusActive:
			counts["ready"]++
		case account.StatusCooldown:
			counts["cooling"]++
		case account.StatusRelogin:
			counts["relogin"]++
		case account.StatusRisk:
			counts["risk"]++
		case account.StatusDisabled:
			counts["disabled"]++
		}
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": items, "counts": counts})
}

// handleAccountsOrder 重排账号页顺序：不传 pool_id 写全局顺序，传了（含空串）写该池内顺序。
func (p *Provider) handleAccountsOrder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		IDs    []string `json:"ids"`
		PoolID *string  `json:"pool_id"`
	}
	if err := adminapi.DecodeJSON(r, &body); err != nil {
		adminapi.WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	var (
		ordered []string
		err     error
	)
	if body.PoolID != nil {
		ordered, err = p.accounts.SetPoolOrder(r.Context(), *body.PoolID, body.IDs)
	} else {
		ordered, err = p.accounts.SetOrder(r.Context(), body.IDs)
	}
	if err != nil {
		adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "order": ordered})
}

// handleAccountsRefreshAll 在后台依次刷新临期账号的令牌，立即返回；pool_id 限定账号池范围。
// 范围内没有临期账号，或已有一轮在跑时，started 为 false 并在 message 里说明原因。
func (p *Provider) handleAccountsRefreshAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if p.refresher == nil || !p.refresher.Available() {
		adminapi.WriteError(w, http.StatusServiceUnavailable, "buddy refresher unavailable")
		return
	}
	started, pending := p.refresher.RefreshDueMatching(poolScopeMatch(r.URL.Query().Get("pool_id")))
	message := "所选范围内没有需要续期的账号，或已有一轮令牌刷新在进行"
	if started {
		message = fmt.Sprintf("已开始刷新 %d 个临期账号的令牌，按错峰间隔在后台进行", pending)
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "started": started, "pending": pending, "message": message})
}

// handleAccountItem 处理单账号操作：GET 详情、PATCH 停用/启用、模型请求开关、账号池与备注，
// DELETE 删除本地记录、POST refresh 换票、GET events 账号日志。
func (p *Provider) handleAccountItem(w http.ResponseWriter, r *http.Request, rest string) {
	parts := strings.Split(rest, "/")
	accountID := strings.TrimSpace(parts[0])
	if accountID == "" {
		adminapi.WriteError(w, http.StatusNotFound, "account not found")
		return
	}
	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
			rec, err := p.accounts.Get(r.Context(), accountID)
			if err != nil {
				adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if rec == nil {
				adminapi.WriteError(w, http.StatusNotFound, "account not found")
				return
			}
			device, _ := p.accounts.EnsureDevice(r.Context(), accountID, p.effectiveNativeConfig(r.Context()).IDEVersion)
			adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "account": p.accountPayload(r.Context(), *rec), "device": device})
		case http.MethodPatch:
			p.handleAccountPatch(w, r, accountID)
		case http.MethodDelete:
			if err := p.accounts.Delete(r.Context(), accountID); err != nil {
				adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
				return
			}
			adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "id": accountID, "deleted": true})
		default:
			adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}
	switch {
	case parts[1] == "refresh" && r.Method == http.MethodPost:
		p.handleAccountRefresh(w, r, accountID)
	case parts[1] == "events" && r.Method == http.MethodGet:
		p.handleAccountEvents(w, r, accountID)
	default:
		adminapi.WriteError(w, http.StatusNotFound, "not found")
	}
}

// handleAccountPatch 修改账号的启用状态、模型请求开关、所属账号池与备注。
// 重新启用时用一次换票校验登录态：被吊销的账号会立刻回到「需重登」，而不是显示为正常。
func (p *Provider) handleAccountPatch(w http.ResponseWriter, r *http.Request, accountID string) {
	var body struct {
		Disabled             *bool   `json:"disabled"`
		ModelRequestsEnabled *bool   `json:"model_requests_enabled"`
		PoolID               *string `json:"pool_id"`
		Note                 *string `json:"note"`
	}
	if err := adminapi.DecodeJSON(r, &body); err != nil ||
		(body.Disabled == nil && body.ModelRequestsEnabled == nil && body.PoolID == nil && body.Note == nil) {
		adminapi.WriteError(w, http.StatusBadRequest, "只支持修改 disabled / model_requests_enabled / pool_id / note")
		return
	}
	if body.PoolID != nil {
		poolID := strings.TrimSpace(*body.PoolID)
		if poolID != "" && !p.poolExists(r.Context(), poolID) {
			adminapi.WriteError(w, http.StatusBadRequest, "账号池不存在")
			return
		}
		if err := p.accounts.SetPool(r.Context(), accountID, poolID); err != nil {
			adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	rec, err := p.accounts.Get(r.Context(), accountID)
	if err != nil {
		adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if rec == nil {
		adminapi.WriteError(w, http.StatusNotFound, "account not found")
		return
	}
	// 由号池管理停用的账号（所在号池已停用）不支持单个启用，要先移出该号池。
	enabling := (body.Disabled != nil && !*body.Disabled) || (body.ModelRequestsEnabled != nil && *body.ModelRequestsEnabled)
	if enabling && p.buddyPoolDisabled(r.Context(), rec.PoolID) {
		adminapi.WriteError(w, http.StatusConflict, adminapi.PoolDisabledEnableMessage)
		return
	}
	if body.Note != nil {
		if err := p.accounts.SetNote(r.Context(), accountID, *body.Note); err != nil {
			adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if body.Disabled != nil {
		if err := p.accounts.SetEnabled(r.Context(), accountID, *body.Disabled); err != nil {
			adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if body.ModelRequestsEnabled != nil {
		if err := p.accounts.SetModelRequests(r.Context(), accountID, *body.ModelRequestsEnabled); err != nil {
			adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if rec, err = p.accounts.Get(r.Context(), accountID); err != nil || rec == nil {
		adminapi.WriteError(w, http.StatusNotFound, "account not found")
		return
	}
	if body.Disabled != nil && !*body.Disabled && rec.HasRefreshToken && p.refresher != nil && p.refresher.Available() {
		verifyCtx, cancel := context.WithTimeout(r.Context(), enableVerifyTimeout)
		_, _ = p.refresher.RefreshIgnoringEnabled(verifyCtx, accountID, true)
		cancel()
		if rec, err = p.accounts.Get(r.Context(), accountID); err != nil || rec == nil {
			adminapi.WriteError(w, http.StatusNotFound, "account not found")
			return
		}
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "id": accountID,
		"disabled":               rec.Status == account.StatusDisabled,
		"model_requests_enabled": rec.ModelRequestsEnabled,
		"account":                p.accountPayload(r.Context(), *rec),
	})
}

// handleAccountRefresh 刷新账号令牌：默认只刷临期账号，?force=1 才强制；失败时不重试、不换号。
func (p *Provider) handleAccountRefresh(w http.ResponseWriter, r *http.Request, accountID string) {
	if p.refresher == nil || !p.refresher.Available() {
		adminapi.WriteError(w, http.StatusServiceUnavailable, "buddy refresher unavailable")
		return
	}
	requestedID := accountID
	accountID = p.resolvePendingAccount(r.Context(), accountID)
	if accountID != requestedID {
		// 临时账号刚确认身份并归位：补刷一次积分，让新账号立即有快照。
		p.scheduleNewAccountCredits(accountID)
	}
	res, err := p.refresher.RefreshIgnoringEnabled(r.Context(), accountID, isTruthy(r.URL.Query().Get("force")))
	if err != nil {
		adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !res.OK {
		adminapi.WriteError(w, http.StatusBadGateway, refreshFailureMessage(res))
		return
	}
	payload := map[string]any{"ok": true, "skipped": res.Skipped, "message": res.Message}
	if rec, err := p.accounts.Get(r.Context(), accountID); err == nil && rec != nil {
		payload["account"] = p.accountPayload(r.Context(), *rec)
	}
	adminapi.WriteJSON(w, http.StatusOK, payload)
}

// handleAccountEvents 返回账号页日志弹窗使用的一页账号日志。
func (p *Provider) handleAccountEvents(w http.ResponseWriter, r *http.Request, accountID string) {
	q := r.URL.Query()
	limit := 50
	if n, err := strconv.Atoi(q.Get("limit")); err == nil {
		limit = n
	}
	var before int64
	if n, err := strconv.ParseInt(q.Get("before"), 10, 64); err == nil {
		before = n
	}
	page, err := p.accounts.EventPage(r.Context(), accountID, strings.TrimSpace(q.Get("category")), limit, before)
	if err != nil {
		adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	events := make([]map[string]any, 0, len(page.Events))
	for _, ev := range page.Events {
		events = append(events, map[string]any{
			"id": ev.ID, "event": ev.Event, "detail": ev.Detail, "created_at": ev.CreatedAt,
		})
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "events": events, "counts": page.Counts, "has_more": page.HasMore,
	})
}

// resolvePendingAccount 为导入后尚未确认身份的临时账号补做身份确认，返回实际使用的账号主键。
func (p *Provider) resolvePendingAccount(ctx context.Context, accountID string) string {
	if !account.PendingAccount(accountID) || p.auth == nil || !p.auth.Available() {
		return accountID
	}
	if id, err := p.auth.ConfirmIdentity(ctx, accountID); err == nil {
		return id
	}
	// 访问令牌可能已过期：强制换票一次后再确认。
	if p.refresher == nil || !p.refresher.Available() {
		return accountID
	}
	if res, err := p.refresher.RefreshIgnoringEnabled(ctx, accountID, true); err != nil || !res.OK {
		return accountID
	}
	if id, err := p.auth.ConfirmIdentity(ctx, accountID); err == nil {
		return id
	}
	return accountID
}

// accountPagePayload 把 buddy 账号映射为账号页使用的字段；状态取冷却结束后的实际状态。
func accountPagePayload(rec account.Record) map[string]any {
	status := rec.EffectiveStatus()
	label := firstNonEmpty(rec.Label, rec.Nickname, rec.UID, rec.ID)
	return map[string]any{
		"id": rec.ID, "user_id": rec.UID, "label": label, "username": label, "provider": providerID,
		"status": status, "status_reason": rec.StatusReason,
		"cooldown_until":         optionalUnix(rec.CooldownUntil, status == account.StatusCooldown || status == account.StatusDisabled),
		"concurrency_limit":      0,
		"last_used_at":           optionalUnix(rec.LastUsedAt, true),
		"last_refreshed_at":      optionalUnix(rec.LastRefreshedAt, true),
		"last_error":             rec.LastError,
		"created_at":             rec.CreatedAt,
		"updated_at":             rec.UpdatedAt,
		"token_expires_at":       optionalUnix(rec.TokenExpiresAt, true),
		"refresh_expires_at":     optionalUnix(rec.RefreshExpiresAt, true),
		"has_refresh_token":      rec.HasRefreshToken,
		"model_requests_enabled": rec.ModelRequestsEnabled,
		"pool_id":                rec.PoolID,
		"sort_order":             rec.SortOrder,
		"pool_sort_order":        rec.PoolSortOrder,
		"note":                   rec.Note,
		"detached_models":        gateway.DetachedModelsFor(rec.ID),
		"detached_until":         gateway.DetachedUntilFor(rec.ID),
		"account_type":           rec.AccountType,
		"domain":                 rec.Domain,
		"endpoint":               rec.Endpoint,
	}
}

func optionalUnix(value int64, enabled bool) any {
	if value <= 0 || !enabled {
		return nil
	}
	return value
}

// accountPayload 在 accountPagePayload 的基础上补充最近一次同步的套餐资料；
// 没有同步过时 plan 退回账号类型，其余套餐字段保持空值。只读本地数据，不请求上游。
func (p *Provider) effectiveConcurrency(ctx context.Context) int {
	if settings := p.loadRefreshSettings(ctx); settings.DefaultConcurrency != nil && *settings.DefaultConcurrency > 0 {
		return *settings.DefaultConcurrency
	}
	return p.defaultDefaultConcurrency()
}

func (p *Provider) accountPayload(ctx context.Context, rec account.Record) map[string]any {
	payload := accountPagePayload(rec)
	payload["concurrency_limit"] = p.effectiveConcurrency(ctx)
	payload["host"] = rec.Endpoint
	payload["source"] = firstNonEmpty(rec.AccountType, "oauth")
	payload["renew"] = rec.HasRefreshToken
	payload["plan"] = rec.AccountType
	payload["edition"] = ""
	payload["is_pro"] = false
	payload["auto_renew"] = false
	payload["plan_expire_at"] = nil
	payload["enterprise_name"] = ""
	prof := p.StoredProfile(ctx, rec.ID)
	if prof == nil {
		return payload
	}
	var packs []account.Package
	if snap := p.StoredPackages(ctx, rec.ID); snap != nil {
		packs = snap.Packages
	}
	payload["plan"] = prof.PlanName(packs)
	payload["edition"] = prof.Edition
	payload["is_pro"] = prof.IsPro
	payload["auto_renew"] = prof.AutoRenew
	payload["plan_expire_at"] = optionalUnix(prof.ExpireAt, true)
	payload["enterprise_name"] = prof.EnterpriseName
	return payload
}

// refreshFailureMessage 直出刷新失败的上游原文；上游没有说明时用失败分类或技术兜底。
func refreshFailureMessage(res account.RefreshResult) string {
	if msg := strings.TrimSpace(res.Message); msg != "" {
		return msg
	}
	if res.Kind != "" {
		return string(res.Kind)
	}
	return "刷新失败"
}
