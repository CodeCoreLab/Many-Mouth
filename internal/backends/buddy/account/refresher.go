package account

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/egress"
)

// 续期相关的时间常量：只刷临期账号，不做周期保活。
const (
	DefaultRefreshWindow = config.Day
	refreshLeaseTTL      = 120 * time.Second
	refreshLeaseWait     = 45 * time.Second
	attemptCooldown      = 30 * time.Second
)

// RefreshResult 描述一次刷新结果，不含任何令牌。
type RefreshResult struct {
	AccountID  string
	OK         bool
	Skipped    bool
	Joined     bool
	Message    string
	Kind       FailureKind
	RetryAfter int64
}

type inflightCall struct {
	done chan struct{}
	res  RefreshResult
	err  error
}

// Refresher 负责 buddy 账号令牌续期：单飞、跨进程租约、成功立刻落盘、最多一次尝试。
type Refresher struct {
	store  *Store
	client *Client
	window time.Duration

	// spacing / jitter 是批量刷新时两个账号之间的最小间隔与抖动上限。
	spacing time.Duration
	jitter  time.Duration
	// creditCooldown 是积分耗尽停用的冷却时长（秒，默认 7 天）。
	creditCooldown int64

	mu          sync.Mutex
	inflight    map[string]*inflightCall
	lastAttempt map[string]int64

	enabled           atomic.Bool
	refreshAllRunning atomic.Bool
}

// NewRefresher 构造刷新器；window 非正时使用官方默认的 24 小时临期窗口。
func NewRefresher(store *Store, client *Client, window time.Duration) *Refresher {
	if window <= 0 {
		window = DefaultRefreshWindow
	}
	r := &Refresher{
		store: store, client: client, window: window,
		spacing: DefaultRefreshSpacing, jitter: DefaultRefreshJitter,
		creditCooldown: config.DefaultCreditExhaustedCooldownSeconds,
		inflight:       map[string]*inflightCall{}, lastAttempt: map[string]int64{},
	}
	r.enabled.Store(true)
	return r
}

// SetCreditCooldown 设置积分耗尽停用的冷却时长（秒）；非正数忽略。
func (r *Refresher) SetCreditCooldown(seconds int64) {
	if r != nil && seconds > 0 {
		r.creditCooldown = seconds
	}
}

func (r *Refresher) creditCooldownSeconds() int64 {
	if r != nil && r.creditCooldown > 0 {
		return r.creditCooldown
	}
	return config.DefaultCreditExhaustedCooldownSeconds
}

// Available 返回刷新器是否可用。
func (r *Refresher) Available() bool {
	return r != nil && r.store != nil && r.client != nil && r.store.Ready()
}

// Enabled 返回是否允许自动换票。
func (r *Refresher) Enabled() bool {
	return r != nil && r.enabled.Load()
}

// SetEnabled 设置是否允许自动换票；手动刷新接口可忽略该开关。
func (r *Refresher) SetEnabled(enabled bool) {
	if r != nil {
		r.enabled.Store(enabled)
	}
}

// Running 返回是否有批量刷新轮次在进行。
func (r *Refresher) Running() bool {
	return r != nil && r.refreshAllRunning.Load()
}

// DueAccounts 返回进入续期窗口的账号（默认剩余有效期不足 24 小时）。
func (r *Refresher) DueAccounts(ctx context.Context) ([]Record, error) {
	if !r.Available() {
		return nil, errors.New("buddy: refresher unavailable")
	}
	records, err := r.store.List(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	var due []Record
	for _, rec := range records {
		if rec.Status == StatusDisabled && rec.CooldownUntil > 0 {
			// 积分耗尽停用的账号仍参与令牌续期，避免停用期间令牌过期。
		} else if rec.Status != StatusActive && rec.Status != StatusCooldown {
			continue
		}
		if !rec.HasRefreshToken {
			continue
		}
		if rec.TokenExpiresAt == 0 || rec.TokenExpiresAt-now <= int64(r.window.Seconds()) {
			due = append(due, rec)
		}
	}
	return due, nil
}

// Refresh 刷新指定账号令牌；force 为 false 时只刷临期账号。
// 同一账号的并发调用只在首个请求上真正执行，后来者等待并复用同一结果（单飞）。
func (r *Refresher) Refresh(ctx context.Context, accountID string, force bool) (RefreshResult, error) {
	return r.refreshWithPolicy(ctx, accountID, force, false)
}

// RefreshIgnoringEnabled 与 Refresh 行为一致，但不受全局 token_refresh_enabled 开关限制。
// 供手动刷新、批量刷新与账号确认等显式操作使用。
func (r *Refresher) RefreshIgnoringEnabled(ctx context.Context, accountID string, force bool) (RefreshResult, error) {
	return r.refreshWithPolicy(ctx, accountID, force, true)
}

func (r *Refresher) refreshWithPolicy(ctx context.Context, accountID string, force, ignoreEnabled bool) (RefreshResult, error) {
	ctx = egress.WithAccount(ctx, "buddy", accountID)
	res := RefreshResult{AccountID: accountID}
	if !r.Available() {
		return res, errors.New("buddy: refresher unavailable")
	}
	if accountID == "" {
		return res, errors.New("buddy: account id is required")
	}
	if !ignoreEnabled && !r.Enabled() {
		res.OK, res.Skipped, res.Message = true, true, "token refresh disabled"
		return res, nil
	}

	r.mu.Lock()
	if call, ok := r.inflight[accountID]; ok {
		r.mu.Unlock()
		select {
		case <-call.done:
			out := call.res
			out.Joined = true
			return out, call.err
		case <-ctx.Done():
			return res, ctx.Err()
		}
	}
	call := &inflightCall{done: make(chan struct{})}
	r.inflight[accountID] = call
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		delete(r.inflight, accountID)
		r.mu.Unlock()
		close(call.done)
	}()

	out, err := r.refresh(ctx, accountID, force)
	call.res, call.err = out, err
	return out, err
}

func (r *Refresher) lastAttemptAt(accountID string) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastAttempt[accountID]
}

func (r *Refresher) markAttempt(accountID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastAttempt[accountID] = time.Now().Unix()
}

// 批量刷新的默认节奏：两个账号之间至少间隔 6 秒并加随机抖动，
// 避免固定节奏成批换票触发上游限流或风控；单次换票的请求超时与官方 8 秒截止时间对齐并留余量。
const (
	DefaultRefreshSpacing = 6 * time.Second
	DefaultRefreshJitter  = 3 * time.Second
	refreshTimeout        = 20 * time.Second
)

// SetRefreshSpacing 设置批量刷新时两个账号之间的最小间隔与抖动上限；非正值使用默认节奏。
func (r *Refresher) SetRefreshSpacing(spacing, jitter time.Duration) {
	if spacing <= 0 {
		spacing = DefaultRefreshSpacing
	}
	if jitter <= 0 {
		jitter = DefaultRefreshJitter
	}
	r.spacing, r.jitter = spacing, jitter
}

// RefreshDue 在后台依次刷新全部进入续期窗口的账号（不做周期保活）。
// 已有一轮在跑时不重复启动；返回是否启动了新一轮。
func (r *Refresher) RefreshDue() bool {
	started, _ := r.RefreshDueMatching(nil)
	return started
}

// RefreshDueMatching 与 RefreshDue 相同，只处理 match 返回 true 的临期账号（match 为空时不过滤）。
// 返回是否启动了新一轮，以及这一轮会处理的账号数；范围内没有临期账号时不启动。
func (r *Refresher) RefreshDueMatching(match func(Record) bool) (started bool, pending int) {
	if !r.Available() {
		return false, 0
	}
	if !r.refreshAllRunning.CompareAndSwap(false, true) {
		return false, 0
	}
	due, err := r.DueAccounts(context.Background())
	if err != nil {
		r.refreshAllRunning.Store(false)
		return false, 0
	}
	scoped := make([]Record, 0, len(due))
	for _, rec := range due {
		if match == nil || match(rec) {
			scoped = append(scoped, rec)
		}
	}
	if len(scoped) == 0 {
		r.refreshAllRunning.Store(false)
		return false, 0
	}
	spacing, jitter := r.spacing, r.jitter
	go func() {
		defer r.refreshAllRunning.Store(false)
		for i, rec := range scoped {
			if i > 0 {
				// 这一轮的账号数量有限，等待时间有上界；进程退出时未完成的账号留到下一轮。
				time.Sleep(spacing + time.Duration(rand.Int64N(int64(jitter))))
			}
			refreshCtx, cancel := context.WithTimeout(context.Background(), refreshTimeout)
			_, _ = r.RefreshIgnoringEnabled(refreshCtx, rec.ID, false)
			cancel()
		}
	}()
	return true, len(scoped)
}
