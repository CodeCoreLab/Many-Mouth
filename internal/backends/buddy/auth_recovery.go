package buddy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/credit"
	"github.com/many-mouth/many-mouth/internal/core/egress"
)

// isUpstreamUnauthorized 判断错误是否为上游 HTTP 401：访问令牌已失效（过期或被上游作废）。
func isUpstreamUnauthorized(err error) bool {
	var up *account.UpstreamError
	return errors.As(err, &up) && up.Status == http.StatusUnauthorized
}

// recoverBuddyAuth 在业务请求收到 401 后尝试恢复：先强制换票一次，换到新令牌返回 true，
// 调用方据此重新取令牌并重试一次。换票失败时原因已由续期器写入账号状态（吊销、过期会直接
// 标为需要重新登录）；若账号仍是正常状态（刷新器不可用、没有刷新令牌或换票一时失败），
// 补记一次需要重新登录，避免账号一直停在 active 却每次请求都 401。
func (p *Provider) recoverBuddyAuth(ctx context.Context, rec account.Record) bool {
	if p == nil {
		return false
	}
	if p.refresher == nil || !p.refresher.Available() {
		p.markBuddyRelogin(ctx, rec.ID, "buddy: refresher unavailable")
		return false
	}
	if !rec.HasRefreshToken {
		p.markBuddyRelogin(ctx, rec.ID, "buddy: refresh token missing")
		return false
	}
	refreshCtx := egress.WithAccount(ctx, providerID, rec.ID)
	res, err := p.refresher.Refresh(refreshCtx, rec.ID, true)
	if err == nil && res.OK && !res.Skipped {
		return true
	}
	reason := res.Message
	if err != nil {
		reason = err.Error()
	}
	p.markBuddyRelogin(ctx, rec.ID, reason)
	return false
}

// applyCheckinFailureStatus 按签到结果里的错误码更新账号状态：鉴权、吊销类标为需要重新登录，
// 风控类标为风控，额度耗尽冷却一天并把余额压零；其余错误码不改账号状态。
// 说明只保留上游原文（必要时补上 code=），不做中文归因改写。
func (p *Provider) applyCheckinFailureStatus(ctx context.Context, rec account.Record, status, code int, message string) {
	if p == nil || p.accounts == nil {
		return
	}
	kind, accountWide := account.ClassifyFailure(status, code)
	if !accountWide {
		return
	}
	reason := strings.TrimSpace(message)
	if code != 0 && !strings.Contains(reason, strconv.Itoa(code)) {
		if reason == "" {
			reason = fmt.Sprintf("code=%d", code)
		} else {
			reason = fmt.Sprintf("code=%d: %s", code, reason)
		}
	}
	if account.IsCreditsExhausted(code, message) {
		if p.db != nil {
			_ = credit.SetZero(ctx, p.db, credit.ProviderBuddy, rec.ID)
		}
		p.saveZeroBilling(ctx, rec.ID)
		_ = p.accounts.LogEvent(ctx, rec.ID, "credit_exhausted", reason)
		_ = p.accounts.SetStatus(ctx, rec.ID, account.StatusCooldown, reason, time.Now().Unix()+p.creditExhaustedCooldownSeconds())
		return
	}
	switch kind {
	case account.FailureRevoked, account.FailureAuthExpired, account.FailureAuthForbidden:
		_ = p.accounts.SetStatus(ctx, rec.ID, account.StatusRelogin, reason, 0)
		_ = p.accounts.LogEvent(ctx, rec.ID, "login_check_failed", reason)
	case account.FailureRisk:
		_ = p.accounts.SetStatus(ctx, rec.ID, account.StatusRisk, reason, 0)
	case account.FailureQuotaExhausted:
		if p.db != nil {
			_ = credit.SetZero(ctx, p.db, credit.ProviderBuddy, rec.ID)
		}
		p.saveZeroBilling(ctx, rec.ID)
		_ = p.accounts.LogEvent(ctx, rec.ID, "credit_exhausted", reason)
		_ = p.accounts.SetStatus(ctx, rec.ID, account.StatusCooldown, reason, time.Now().Unix()+p.creditExhaustedCooldownSeconds())
	}
}

// markBuddyRelogin 把仍是正常状态的账号标记为需要重新登录；续期器已写入其他状态时不覆盖。
// 原因优先使用上游原文，拿不到时才用技术兜底。
func (p *Provider) markBuddyRelogin(ctx context.Context, accountID, reason string) {
	if p == nil || p.accounts == nil || accountID == "" {
		return
	}
	latest, err := p.accounts.Get(ctx, accountID)
	if err != nil || latest == nil || latest.Status != account.StatusActive {
		return
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "buddy: upstream unauthorized"
	}
	_ = p.accounts.SetStatus(ctx, accountID, account.StatusRelogin, reason, 0)
	_ = p.accounts.LogEvent(ctx, accountID, "login_check_failed", reason)
}
