package account

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/egress"
)

// pendingLabel / pendingHint 是导入后尚未确认身份的临时账号在账号页上的展示文案。
const (
	pendingLabel = "待确认账号"
	pendingHint  = "已换票并保存，但尚未向上游确认账号身份；点击「刷新令牌」重新确认"
)

// importLookupAttempts / importLookupDelay 是导入时向上游确认账号身份的重试节奏；
// 只对非明确拒绝的失败重试。
var (
	importLookupAttempts = 3
	importLookupDelay    = 400 * time.Millisecond
)

// Import 逐条导入凭据：以上游返回的账号为准落库，单条失败不影响其它条目。
// 只有 refresh_token 或 access_token 已过期时先换票（不重试）再确认身份；
// 换到的令牌会立刻落盘，确认身份失败时以临时账号的形式保留，不会丢失凭据。
func (s *Service) Import(ctx context.Context, items []ImportItem) ([]ImportResult, error) {
	if !s.Available() {
		return nil, errors.New("buddy: login service unavailable")
	}
	out := make([]ImportResult, 0, len(items))
	for _, item := range items {
		out = append(out, s.importOne(ctx, item))
	}
	return out, nil
}

func (s *Service) importOne(ctx context.Context, item ImportItem) ImportResult {
	if uid := strings.TrimSpace(item.UID); uid != "" {
		ctx = egress.WithAccount(ctx, ProviderID, uid)
	}
	res := ImportResult{UID: item.UID}
	access, refresh := item.AccessToken, item.RefreshToken
	if access == "" && refresh == "" {
		res.Error = "no access_token or refresh_token"
		return res
	}
	domain := firstNonEmpty(item.Domain, s.client.Domain())
	now := time.Now().Unix()
	accessExp := normalizeExpiry(now, item.ExpiresIn, item.ExpiresAt)
	refreshExp := normalizeExpiry(now, item.RefreshExpiresIn, item.RefreshExpiresAt)
	var pendingID string

	// 换票会消耗一次性 refresh_token：新令牌先落盘再去确认身份，中途失败也不会丢失凭据。
	rotate := func() *Failure {
		fetched, failure := s.client.Refresh(ctx, refresh, RefreshSession{AccessToken: access, UID: item.UID, Domain: domain})
		if failure != nil {
			return failure
		}
		access = fetched.AccessToken
		refresh = firstNonEmpty(fetched.RefreshToken, refresh)
		if fetched.Domain != "" {
			domain = fetched.Domain
		}
		accessExp = normalizeExpiry(now, fetched.ExpiresIn, fetched.ExpiresAt)
		refreshExp = normalizeExpiry(now, fetched.RefreshExpiresIn, fetched.RefreshExpiresAt)
		pendingID = PendingAccountID(refresh)
		res.Refreshed = true
		return nil
	}
	tokens := func() Tokens {
		return Tokens{AccessToken: access, RefreshToken: refresh, AccessExpiresAt: accessExp, RefreshExpiresAt: refreshExp}
	}

	if access == "" || (accessExp > 0 && accessExp <= now) {
		if failure := rotate(); failure != nil {
			res.Error = failure.Error()
			return res
		}
		if err := s.savePending(ctx, pendingID, item.UID, domain, tokens()); err != nil {
			res.Error = err.Error()
			return res
		}
	}

	accounts, err := s.lookupImportAccounts(ctx, access, domain)
	if err != nil && pendingID == "" && refresh != "" && isAuthRejection(err) {
		// 导入的 access_token 已失效但 refresh_token 可能仍可用：换票一次后重试。
		if failure := rotate(); failure != nil {
			res.Error = failure.Error()
			return res
		}
		if saveErr := s.savePending(ctx, pendingID, item.UID, domain, tokens()); saveErr != nil {
			res.Error = saveErr.Error()
			return res
		}
		accounts, err = s.lookupImportAccounts(ctx, access, domain)
	}
	if err != nil {
		if pendingID != "" {
			res.OK, res.ID, res.Nickname = true, pendingID, pendingLabel
			res.Error = "已换票并保存，但暂时无法向上游确认账号身份；稍后在账号页点击「刷新令牌」重新确认"
			return res
		}
		res.Error = err.Error()
		return res
	}

	acct, err := pickImportAccount(accounts, item.UID)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	id := firstNonEmpty(acct.UID, acct.OneIDAccountID, acct.UIN)
	if id == "" {
		res.Error = "upstream account has no uid"
		return res
	}
	rec := Record{
		ID:                   id,
		UID:                  acct.UID,
		Label:                firstNonEmpty(item.Label, acct.Nickname, id),
		Nickname:             acct.Nickname,
		Domain:               domain,
		EnterpriseID:         acct.EnterpriseID,
		AccountType:          acct.Type,
		Endpoint:             firstNonEmpty(item.Endpoint, s.client.Config().Endpoint),
		Status:               StatusActive,
		ModelRequestsEnabled: true,
		TokenExpiresAt:       accessExp,
		RefreshExpiresAt:     refreshExp,
		IssuedAt:             now,
		LastLoginAt:          now,
	}
	if pendingID != "" {
		if err := s.store.Adopt(ctx, pendingID, id, rec, tokens()); err != nil {
			res.Error = err.Error()
			return res
		}
		res.OK, res.ID, res.Nickname = true, id, acct.Nickname
		return res
	}
	if existing, _ := s.store.Get(ctx, id); existing != nil && existing.HasRefreshToken && existing.TokenExpiresAt > accessExp {
		// 账号池里已有更新的凭据：用旧导出覆盖会让已经轮换过的 refresh_token 作废。
		res.OK, res.ID, res.Nickname = true, id, acct.Nickname
		res.Error = "账号已存在且凭据更新，未覆盖"
		return res
	}
	if err := s.store.Upsert(ctx, rec); err != nil {
		res.Error = err.Error()
		return res
	}
	if err := s.store.SaveTokens(ctx, id, tokens()); err != nil {
		res.Error = err.Error()
		return res
	}
	_ = s.store.LogEvent(ctx, id, "import_ok", "")
	res.OK, res.ID, res.Nickname = true, id, acct.Nickname
	return res
}

// savePending 把刚换到的令牌先存为临时账号，身份确认后再归位到真实账号。
func (s *Service) savePending(ctx context.Context, pendingID, uid, domain string, tokens Tokens) error {
	now := time.Now().Unix()
	if err := s.store.Upsert(ctx, Record{
		ID: pendingID, UID: uid, Label: pendingLabel, Domain: domain, Endpoint: s.client.Config().Endpoint,
		Status: StatusActive, ModelRequestsEnabled: true,
		TokenExpiresAt: tokens.AccessExpiresAt, RefreshExpiresAt: tokens.RefreshExpiresAt,
		IssuedAt: now, LastLoginAt: now, LastError: pendingHint,
	}); err != nil {
		return err
	}
	if err := s.store.SaveTokens(ctx, pendingID, tokens); err != nil {
		return err
	}
	return s.store.LogEvent(ctx, pendingID, "import_pending", "")
}

// ConfirmIdentity 向上游确认临时账号的身份，成功后归位到真实账号主键并返回新主键。
func (s *Service) ConfirmIdentity(ctx context.Context, pendingID string) (string, error) {
	if !s.Available() {
		return "", errors.New("buddy: login service unavailable")
	}
	rec, err := s.store.Get(ctx, pendingID)
	if err != nil {
		return "", err
	}
	if rec == nil {
		return "", errors.New("buddy: pending account not found")
	}
	tokens, err := s.store.LoadTokens(ctx, pendingID)
	if err != nil {
		return "", err
	}
	if tokens.AccessToken == "" {
		return "", errors.New("buddy: pending account has no access token")
	}
	accounts, err := s.lookupImportAccounts(ctx, tokens.AccessToken, rec.Domain)
	if err != nil {
		return "", err
	}
	acct, err := pickImportAccount(accounts, rec.UID)
	if err != nil {
		return "", err
	}
	id := firstNonEmpty(acct.UID, acct.OneIDAccountID, acct.UIN)
	if id == "" {
		return "", errors.New("upstream account has no uid")
	}
	next := *rec
	next.ID, next.UID = id, acct.UID
	next.Label = firstNonEmpty(acct.Nickname, id)
	next.Nickname, next.EnterpriseID, next.AccountType = acct.Nickname, acct.EnterpriseID, acct.Type
	next.Status, next.LastError = StatusActive, ""
	if err := s.store.Adopt(ctx, pendingID, id, next, tokens); err != nil {
		return "", err
	}
	return id, nil
}

// lookupImportAccounts 向上游确认凭据所属的账号；上游明确拒绝时不重试，其余失败按固定节奏重试。
func (s *Service) lookupImportAccounts(ctx context.Context, accessToken, domain string) ([]Account, error) {
	var lastErr error
	for attempt := 1; ; attempt++ {
		accounts, err := s.client.FetchAccounts(ctx, accessToken, domain)
		if err == nil {
			return accounts, nil
		}
		lastErr = err
		if isAuthRejection(err) || attempt >= importLookupAttempts {
			return nil, lastErr
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(importLookupDelay):
		}
	}
}

// isAuthRejection 判断上游是否明确拒绝了凭据（4xx，且不是限流或超时）。
func isAuthRejection(err error) bool {
	var up *UpstreamError
	if !errors.As(err, &up) {
		return false
	}
	return up.Status >= http.StatusBadRequest && up.Status < http.StatusInternalServerError &&
		up.Status != http.StatusTooManyRequests && up.Status != http.StatusRequestTimeout
}
