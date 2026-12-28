package account

import (
	"context"
	"errors"
	"strings"
	"time"
)

// refresh 执行一次真实换票：最多一次尝试，成功立刻落盘。
func (r *Refresher) refresh(ctx context.Context, accountID string, force bool) (RefreshResult, error) {
	res := RefreshResult{AccountID: accountID}
	rec, err := r.store.Get(ctx, accountID)
	if err != nil {
		return res, err
	}
	if rec == nil {
		res.Message = "account not found"
		return res, nil
	}
	if rec.Status == StatusDisabled && rec.CooldownUntil <= 0 {
		// 手动停用不续期；积分耗尽停用带冷却到期时间，令牌续期照常进行。
		res.OK, res.Skipped, res.Message = true, true, "disabled"
		return res, nil
	}
	now := time.Now().Unix()
	if !force && rec.TokenExpiresAt > 0 && rec.TokenExpiresAt-now > int64(r.window.Seconds()) {
		res.OK, res.Skipped, res.Message = true, true, "not due"
		return res, nil
	}
	if !force {
		if last := r.lastAttemptAt(accountID); last > 0 && now-last < int64(attemptCooldown.Seconds()) {
			res.OK, res.Skipped, res.Message = true, true, "waiting to retry"
			return res, nil
		}
	}
	tokens, err := r.store.LoadTokens(ctx, accountID)
	if err != nil {
		return res, err
	}
	if tokens.RefreshToken == "" {
		res.Message = "refresh token missing"
		_ = r.store.SetStatus(ctx, accountID, StatusRelogin, res.Message, 0)
		return res, nil
	}

	// 跨进程租约：同一账号的刷新跨进程串行。
	leaseName := "buddy:refresh:" + accountID
	owner := OwnerID("buddy-refresh-" + accountID + ":")
	if !r.store.AcquireLease(ctx, leaseName, owner, refreshLeaseTTL, refreshLeaseWait) {
		res.OK, res.Skipped, res.Message = true, true, "refresh already running"
		return res, nil
	}
	defer r.store.ReleaseLease(context.Background(), leaseName, owner)

	// 锁内重读：若已被其他进程轮换（issued_at 变新），直接复用，不再发请求。
	latest, err := r.store.Get(ctx, accountID)
	if err != nil {
		return res, err
	}
	if latest == nil {
		res.Message = "account removed"
		return res, nil
	}
	if latest.IssuedAt > rec.IssuedAt {
		res.OK, res.Skipped, res.Message = true, true, "already rotated by another process"
		return res, nil
	}
	if tokens, err = r.store.LoadTokens(ctx, accountID); err != nil {
		return res, err
	}
	if tokens.RefreshToken == "" {
		res.Message = "refresh token missing"
		_ = r.store.SetStatus(ctx, accountID, StatusRelogin, res.Message, 0)
		return res, nil
	}

	r.markAttempt(accountID)
	fetched, failure := r.client.Refresh(ctx, tokens.RefreshToken, RefreshSession{
		AccessToken:        tokens.AccessToken,
		UID:                latest.UID,
		EnterpriseID:       latest.EnterpriseID,
		DepartmentFullName: latest.DepartmentFullName,
		Domain:             firstNonEmpty(latest.Domain, rec.Domain),
	})
	if failure != nil {
		res.Kind, res.Message, res.RetryAfter = failure.Kind, failure.Error(), failure.RetryAfter
		r.applyFailure(ctx, accountID, failure)
		return res, nil
	}

	issuedAt := time.Now().Unix()
	next := Tokens{
		AccessToken:      fetched.AccessToken,
		RefreshToken:     firstNonEmpty(fetched.RefreshToken, tokens.RefreshToken),
		AccessExpiresAt:  normalizeExpiry(issuedAt, fetched.ExpiresIn, fetched.ExpiresAt),
		RefreshExpiresAt: normalizeExpiry(issuedAt, fetched.RefreshExpiresIn, fetched.RefreshExpiresAt),
	}
	if next.AccessExpiresAt == 0 {
		next.AccessExpiresAt = latest.TokenExpiresAt
	}
	if next.RefreshExpiresAt == 0 {
		next.RefreshExpiresAt = latest.RefreshExpiresAt
	}
	if err := r.store.SaveRefreshed(ctx, accountID, next, issuedAt); err != nil {
		if errors.Is(err, ErrStaleSnapshot) {
			res.OK, res.Skipped, res.Message = true, true, "stale snapshot rejected"
			return res, nil
		}
		return res, err
	}
	_ = r.store.LogEvent(ctx, accountID, "token_refresh_ok", "")
	// 刷新成功后轻量重拉账号资料并合并；这一步失败不影响本次刷新结果。
	r.refreshAccountProfile(ctx, accountID, next.AccessToken, fetched.Domain)
	res.OK, res.Message = true, "refreshed"
	return res, nil
}

// refreshProfileTimeout 是刷新后重拉账号资料的短超时。
const refreshProfileTimeout = 5 * time.Second

// refreshAccountProfile 在换票成功后重新拉取账号列表/当前账号并合并资料（部门、身份来源、认证方式、企业等），
// 失败时静默返回，保留原有已保存的令牌与账号状态。
func (r *Refresher) refreshAccountProfile(ctx context.Context, accountID, accessToken, domain string) {
	if strings.TrimSpace(accessToken) == "" {
		return
	}
	latest, err := r.store.Get(ctx, accountID)
	if err != nil || latest == nil {
		return
	}
	profileCtx, cancel := context.WithTimeout(ctx, refreshProfileTimeout)
	defer cancel()
	lookupDomain := firstNonEmpty(domain, latest.Domain)
	var acct *Account
	if accounts, listErr := r.client.FetchAccounts(profileCtx, accessToken, lookupDomain); listErr == nil {
		for i := range accounts {
			item := accounts[i]
			if (latest.UID != "" && item.UID == latest.UID) || item.UID == latest.ID {
				acct = &item
				break
			}
		}
	}
	if acct == nil {
		if current, currentErr := r.client.FetchCurrentAccount(profileCtx, accessToken, lookupDomain); currentErr == nil {
			acct = &current
		}
	}
	if acct == nil {
		return
	}
	fresh, err := r.store.Get(ctx, accountID)
	if err != nil || fresh == nil {
		return
	}
	merged := *fresh
	if acct.UID != "" {
		merged.UID = acct.UID
	}
	if acct.Nickname != "" {
		if merged.Label == "" || merged.Label == fresh.Nickname || merged.Label == merged.ID {
			merged.Label = acct.Nickname
		}
		merged.Nickname = acct.Nickname
	}
	if acct.EnterpriseID != "" {
		merged.EnterpriseID = acct.EnterpriseID
	}
	if acct.Type != "" {
		merged.AccountType = acct.Type
	}
	if acct.DepartmentFullName != "" {
		merged.DepartmentFullName = acct.DepartmentFullName
	}
	if acct.IDSource != "" {
		merged.IDSource = acct.IDSource
	}
	if acct.AuthMethod != "" {
		merged.AuthMethod = acct.AuthMethod
	}
	if domain = strings.TrimSpace(domain); domain != "" {
		merged.Domain = domain
	}
	_ = r.store.Upsert(ctx, merged)
}

// applyFailure 按失败分类落地状态；渠道校验与非终态错误不改状态、不判死。
func (r *Refresher) applyFailure(ctx context.Context, accountID string, failure *Failure) {
	now := time.Now().Unix()
	// 无论终态与否都记录最近一次错误，便于排障时不误判为“从未失败”。
	// 只保存上游原文（HTTP 状态、业务码与说明），不做中文归因改写，避免排障时看不到原始错误码。
	message := failure.Error()
	_ = r.store.MarkError(ctx, accountID, message)
	switch failure.Kind {
	case FailureRevoked, FailureAuthExpired, FailureAuthForbidden:
		// 换票本身已被上游以凭据失效为由拒绝：没有再换一次的余地，只能重新登录。
		_ = r.store.SetStatus(ctx, accountID, StatusRelogin, message, 0)
	case FailureRisk:
		_ = r.store.SetStatus(ctx, accountID, StatusRisk, message, 0)
	case FailureRateLimit, FailureQuotaExhausted:
		until := now + failure.RetryAfter
		if failure.RetryAfter <= 0 {
			until = now + DefaultRetryAfterSeconds
		}
		if isLicenseExpiredCode(failure.Code) {
			// 许可过期 / 席位已满 / 试用到期：冷却无法恢复，直接停用。
			_ = r.store.SetStatus(ctx, accountID, StatusDisabled, message, 0)
		} else if failure.Kind == FailureQuotaExhausted && IsCreditsExhausted(failure.Code, failure.Message) {
			// 积分/额度耗尽：按停用保存并记录冷却到期时间，到期自动恢复，可手动启用。
			_ = r.store.SetStatus(ctx, accountID, StatusDisabled, message, now+r.creditCooldownSeconds())
		} else {
			_ = r.store.SetStatus(ctx, accountID, StatusCooldown, message, until)
		}
	default:
		// 渠道校验（11128）与非终态错误（含 refresh 侧 invalid_token）都不是凭据作废证据。
		_ = r.store.MarkError(ctx, accountID, message)
	}
	_ = r.store.LogEvent(ctx, accountID, "token_refresh_failed", message)
}

// isLicenseExpiredCode 判断业务码是否属于许可席位已满 / 许可过期 / 试用到期，需要直接停用。
func isLicenseExpiredCode(code int) bool {
	return code == CodeLicenseSeatLimit || code == CodeLicenseExpired || code == CodeTrialExpired
}
