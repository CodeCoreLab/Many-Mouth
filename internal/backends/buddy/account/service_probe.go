package account

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/many-mouth/many-mouth/internal/core/egress"
)

// Probe 用账号的访问令牌发一条只读请求验证有效性：单次、不重试、不刷新。
func (s *Service) Probe(ctx context.Context, accountID string) (ProbeResult, error) {
	if !s.Available() {
		return ProbeResult{}, errors.New("buddy: login service unavailable")
	}
	rec, err := s.store.Get(ctx, accountID)
	if err != nil {
		return ProbeResult{}, err
	}
	if rec == nil {
		return ProbeResult{}, fmt.Errorf("buddy: account %q not found", accountID)
	}
	tokens, err := s.store.LoadTokens(ctx, accountID)
	if err != nil {
		return ProbeResult{}, err
	}
	if tokens.AccessToken == "" {
		return ProbeResult{}, errors.New("buddy: account has no access token")
	}
	ctx = egress.WithAccount(ctx, ProviderID, accountID)
	out, err := s.client.ProbeAccounts(ctx, tokens.AccessToken, rec.Domain)
	if err != nil {
		return ProbeResult{}, err
	}
	// 事件名沿用账号日志弹窗的「登录态有效 / 登录态失效」。
	event := "login_check_failed"
	detail := fmt.Sprintf("status=%d code=%d", out.Status, out.Code)
	if out.Status >= http.StatusOK && out.Status < http.StatusMultipleChoices && out.Code == 0 {
		event = "login_check_ok"
	} else if kind, accountWide := ClassifyFailure(out.Status, out.Code); accountWide && isAuthKind(kind) {
		// 与官方客户端一致：收到 401 / 403 先用账号列表复核登录态，复核通过仍视为有效。
		state, _ := s.client.Revalidate(ctx, tokens.AccessToken, rec.UID, rec.EnterpriseID, rec.Domain)
		switch state {
		case SessionValid:
			event, detail = "login_check_ok", detail+" revalidated=1"
		case SessionInvalid:
			detail += " revalidated=0"
		default:
			detail += " revalidated=unknown"
		}
	}
	_ = s.store.LogEvent(ctx, accountID, event, detail)
	return out, nil
}

// isAuthKind 判断失败分类是否属于鉴权类（登录态过期或被拒，且不是风控）。
func isAuthKind(kind FailureKind) bool {
	return kind == FailureAuthExpired || kind == FailureAuthForbidden
}
