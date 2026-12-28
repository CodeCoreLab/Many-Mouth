package account

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/egress"
)

// 默认轮询节奏与官方一致：1 秒一次，整链 300 秒超时。
const (
	DefaultPollInterval = time.Second
	DefaultLoginTimeout = 300 * time.Second
)

// Service 编排登录态建立：建态 → 轮询令牌 → 拉当前账号 → 落盘。
type Service struct {
	store    *Store
	client   *Client
	interval time.Duration
	timeout  time.Duration

	mu      sync.Mutex
	pending map[string]AuthTokens
	running map[string]struct{}
	onReady func(accountID string)
}

// NewService 构造登录服务；interval/timeout 非正时使用官方默认值。
func NewService(store *Store, client *Client, interval, timeout time.Duration) *Service {
	if interval <= 0 {
		interval = DefaultPollInterval
	}
	if timeout <= 0 {
		timeout = DefaultLoginTimeout
	}
	return &Service{
		store: store, client: client, interval: interval, timeout: timeout,
		pending: map[string]AuthTokens{}, running: map[string]struct{}{},
	}
}

// Available 返回登录服务是否可用。
func (s *Service) Available() bool {
	return s != nil && s.store != nil && s.client != nil && s.store.Ready()
}

// SetOnReady 注册账号登录落盘后的回调，用于立即为新增账号建立积分快照。
func (s *Service) SetOnReady(fn func(accountID string)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onReady = fn
	s.mu.Unlock()
}

// Start 建态并落库，随后在后台按固定间隔轮询；不打开浏览器，由调用方把 auth_url 交给用户。
// poolID 非空时，登录建态与后续轮询经该号池绑定的出口发出，登录成功后账号进该池。
func (s *Service) Start(ctx context.Context, poolID string) (LoginSession, error) {
	if !s.Available() {
		return LoginSession{}, errors.New("buddy: login service unavailable")
	}
	poolID = strings.TrimSpace(poolID)
	loginCtx := ctx
	if poolID != "" {
		loginCtx = egress.WithPool(ctx, ProviderID, poolID)
	}
	// 登录建态尚无上游账号身份：为本次登录绑定独立设备账号键，避免多个账号共用安装级设备标识。
	state, err := s.client.CreateState(withDeviceAccount(loginCtx, "login-"+newUUID()))
	if err != nil {
		return LoginSession{}, err
	}
	if err := validateAuthURL(state.AuthURL); err != nil {
		return LoginSession{}, err
	}
	now := time.Now().Unix()
	sess := LoginSession{
		State:     state.State,
		AuthURL:   state.AuthURL,
		Endpoint:  s.client.Config().Endpoint,
		Status:    SessionPending,
		PoolID:    poolID,
		CreatedAt: now,
		ExpiresAt: now + int64(s.timeout.Seconds()),
	}
	if err := s.store.CreateSession(ctx, sess); err != nil {
		return LoginSession{}, err
	}
	s.startPoller(sess.State)
	return sess, nil
}

// Status 只读登录态会话，不触发任何上游请求。
func (s *Service) Status(ctx context.Context, state string) (*LoginSession, error) {
	if !s.Available() {
		return nil, errors.New("buddy: login service unavailable")
	}
	return s.store.Session(ctx, state)
}

// PollOnce 推进一次登录态：轮询令牌 → 拉当前账号 → 落盘。
// 上游返回继续等待时返回的会话仍是 pending；上游失败时返回错误且不重试。
func (s *Service) PollOnce(ctx context.Context, state string) (*LoginSession, error) {
	if !s.Available() {
		return nil, errors.New("buddy: login service unavailable")
	}
	sess, err := s.store.Session(ctx, state)
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, fmt.Errorf("buddy: login session %q not found", state)
	}
	if sess.Status != SessionPending {
		return sess, nil
	}
	// 登录会话记录了选定的号池：轮询与拉账号也经该池绑定的出口发出，与建态保持同一出口。
	if strings.TrimSpace(sess.PoolID) != "" {
		ctx = egress.WithPool(ctx, ProviderID, sess.PoolID)
	}
	if sess.ExpiresAt > 0 && sess.ExpiresAt <= time.Now().Unix() {
		if err := s.store.UpdateSession(ctx, state, SessionExpired, "", "login session expired"); err != nil {
			return nil, err
		}
		return s.store.Session(ctx, state)
	}
	tokens, ok := s.takeTokens(state)
	if !ok {
		fetched, pending, err := s.client.PollToken(ctx, state)
		if err != nil {
			// 许可类终止码（席位已满、许可过期、试用到期）换成明确的说明，轮询随之结束。
			return nil, WrapLoginError(err)
		}
		if pending {
			return sess, nil
		}
		tokens = fetched
		s.putTokens(state, tokens)
	}
	acct, pending, err := s.client.FetchAccount(ctx, state, tokens.AccessToken, tokens.Domain)
	if err != nil {
		return nil, err
	}
	if pending {
		return sess, nil
	}
	accountID, err := s.persist(ctx, tokens, acct)
	if err != nil {
		return nil, err
	}
	if poolID := strings.TrimSpace(sess.PoolID); poolID != "" {
		if err := s.store.SetPool(ctx, accountID, poolID); err != nil {
			return nil, err
		}
	}
	s.dropTokens(state)
	if err := s.store.UpdateSession(ctx, state, SessionDone, accountID, ""); err != nil {
		return nil, err
	}
	return s.store.Session(ctx, state)
}

// Revoke 向上游吊销会话：单次请求、不重试，不修改本地记录。
func (s *Service) Revoke(ctx context.Context, accountID string) error {
	if !s.Available() {
		return errors.New("buddy: login service unavailable")
	}
	rec, err := s.store.Get(ctx, accountID)
	if err != nil {
		return err
	}
	if rec == nil {
		return fmt.Errorf("buddy: account %q not found", accountID)
	}
	tokens, err := s.store.LoadTokens(ctx, accountID)
	if err != nil {
		return err
	}
	if tokens.RefreshToken == "" {
		return errors.New("buddy: account has no refresh token")
	}
	ctx = egress.WithAccount(ctx, ProviderID, accountID)
	if err := s.client.Logout(ctx, tokens.RefreshToken, rec.Domain); err != nil {
		return err
	}
	return s.store.LogEvent(ctx, accountID, "logout_ok", "")
}

func (s *Service) persist(ctx context.Context, tokens AuthTokens, acct Account) (string, error) {
	id := firstNonEmpty(acct.UID, acct.OneIDAccountID, acct.UIN)
	if id == "" {
		return "", errors.New("buddy: account response has no uid")
	}
	now := time.Now().Unix()
	domain := tokens.Domain
	if domain == "" {
		domain = s.client.Domain()
	}
	rec := Record{
		ID:                   id,
		UID:                  acct.UID,
		Label:                firstNonEmpty(acct.Nickname, id),
		Nickname:             acct.Nickname,
		Domain:               domain,
		EnterpriseID:         acct.EnterpriseID,
		AccountType:          acct.Type,
		DepartmentFullName:   acct.DepartmentFullName,
		IDSource:             acct.IDSource,
		AuthMethod:           acct.AuthMethod,
		Endpoint:             s.client.Config().Endpoint,
		Status:               StatusActive,
		ModelRequestsEnabled: true,
		TokenExpiresAt:       normalizeExpiry(now, tokens.ExpiresIn, tokens.ExpiresAt),
		RefreshExpiresAt:     normalizeExpiry(now, tokens.RefreshExpiresIn, tokens.RefreshExpiresAt),
		IssuedAt:             now,
		LastLoginAt:          now,
	}
	if err := s.store.Upsert(ctx, rec); err != nil {
		return "", err
	}
	if err := s.store.SaveTokens(ctx, id, Tokens{
		AccessToken:      tokens.AccessToken,
		RefreshToken:     tokens.RefreshToken,
		AccessExpiresAt:  rec.TokenExpiresAt,
		RefreshExpiresAt: rec.RefreshExpiresAt,
	}); err != nil {
		return "", err
	}
	if err := s.store.LogEvent(ctx, id, "login_ok", "endpoint="+rec.Endpoint); err != nil {
		return "", err
	}
	s.mu.Lock()
	onReady := s.onReady
	s.mu.Unlock()
	if onReady != nil {
		onReady(id)
	}
	return id, nil
}

// startPoller 先等待一个间隔再轮询，与官方“打开浏览器后每秒轮询”一致。
func (s *Service) startPoller(state string) {
	s.mu.Lock()
	if _, ok := s.running[state]; ok {
		s.mu.Unlock()
		return
	}
	s.running[state] = struct{}{}
	s.mu.Unlock()
	go func() {
		defer func() {
			s.mu.Lock()
			delete(s.running, state)
			delete(s.pending, state)
			s.mu.Unlock()
		}()
		deadline := time.Now().Add(s.timeout)
		ticker := time.NewTicker(s.interval)
		defer ticker.Stop()
		for range ticker.C {
			ctx, cancel := context.WithTimeout(context.Background(), s.timeout)
			sess, err := s.PollOnce(ctx, state)
			cancel()
			if err != nil {
				// 网络抖动、超时与上游 5xx 都可能只是一时故障：与官方客户端一致，
				// 继续轮询直到整链超时；只有上游明确拒绝才立即判定失败。
				if !transientLoginError(err) || time.Now().After(deadline) {
					_ = s.store.UpdateSession(context.Background(), state, SessionFailed, "", err.Error())
					return
				}
				continue
			}
			if sess == nil || sess.Status != SessionPending {
				return
			}
			if time.Now().After(deadline) {
				_ = s.store.UpdateSession(context.Background(), state, SessionExpired, "", "login session expired")
				return
			}
		}
	}()
}

func (s *Service) takeTokens(state string) (AuthTokens, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tokens, ok := s.pending[state]
	return tokens, ok
}

func (s *Service) putTokens(state string, tokens AuthTokens) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending[state] = tokens
}

func (s *Service) dropTokens(state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pending, state)
}

// transientLoginError 判断登录链路的错误是否为瞬时错误（可以继续轮询）。
// 上游明确拒绝（4xx，且不是限流或超时）视为终态；网络错误、超时与 5xx 继续等待。
// 许可类终止码（席位已满、许可过期、试用到期）与“继续等待”的业务码都不在瞬时之列。
func transientLoginError(err error) bool {
	var login *LoginError
	if errors.As(err, &login) {
		return false
	}
	var up *UpstreamError
	if errors.As(err, &up) {
		if IsLoginPendingCode(up.Code) {
			return true
		}
		return !isAuthRejection(err)
	}
	return true
}

func validateAuthURL(raw string) error {
	if raw == "" {
		return errors.New("buddy: auth state response has no authUrl")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("buddy: invalid auth url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("buddy: unsupported auth url scheme %q", u.Scheme)
	}
	return nil
}
