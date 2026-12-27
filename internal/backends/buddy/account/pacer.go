package account

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"
)

// MaxPaceWait 是单次请求为账号节奏最多等待的时间，保证节奏不会把请求拖住太久。
const MaxPaceWait = 3 * time.Second

// paceJitterCap 是随机抖动的上限；抖动用来避免多个账号或请求踩着同一个节奏。
const paceJitterCap = 300 * time.Millisecond

// Pacer 控制同一个账号两次上游调用之间的最小间隔，并带少量随机抖动。
type Pacer struct {
	mu       sync.Mutex
	interval time.Duration
	jitter   time.Duration
	maxWait  time.Duration
	last     map[string]time.Time
	randN    func(n int64) int64
}

// NewPacer 构造节奏器；interval 非正时使用默认的 1 秒。
func NewPacer(interval time.Duration) *Pacer {
	if interval <= 0 {
		interval = DefaultAccountInterval
	}
	// 间隔再长，单次等待也不会超过 MaxPaceWait，所以配置值超过它时按它计，保证间隔确实能拉开。
	if interval > MaxPaceWait {
		interval = MaxPaceWait
	}
	jitter := interval / 10
	if jitter > paceJitterCap {
		jitter = paceJitterCap
	}
	return &Pacer{interval: interval, jitter: jitter, maxWait: MaxPaceWait, last: map[string]time.Time{}, randN: rand.Int64N}
}

// Interval 返回生效的最小间隔。
func (p *Pacer) Interval() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.interval
}

// SetInterval 热更新最小间隔与对应的抖动上限；非正值回落到默认间隔。
func (p *Pacer) SetInterval(interval time.Duration) {
	if interval <= 0 {
		interval = DefaultAccountInterval
	}
	if interval > MaxPaceWait {
		interval = MaxPaceWait
	}
	jitter := interval / 10
	if jitter > paceJitterCap {
		jitter = paceJitterCap
	}
	p.mu.Lock()
	p.interval = interval
	p.jitter = jitter
	p.mu.Unlock()
}

// AccountMinInterval 返回同一账号两次上游调用的最小间隔。
func (c *Client) AccountMinInterval() time.Duration { return c.pacer.Interval() }

// WaitTurn 在发起某个账号的上游调用前按节奏等待，返回实际等待的时长；见 Pacer.Wait。
func (c *Client) WaitTurn(ctx context.Context, accountID string, inflight int) (time.Duration, error) {
	return c.pacer.Wait(ctx, accountID, inflight)
}

// Wait 在必要时等待并返回实际等待的时长；inflight 是该账号当前在途的其它请求数。
// 账号没有其它在途请求且距上次调用已超过间隔时直接放行；等待总时长不超过 MaxPaceWait。
func (p *Pacer) Wait(ctx context.Context, key string, inflight int) (time.Duration, error) {
	wait := p.reserve(key, inflight)
	if wait <= 0 {
		return 0, nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-timer.C:
	}
	return wait, nil
}

// reserve 计算本次需要等待的时长，并预占下一档时间，让并发的同账号请求依次错开。
func (p *Pacer) reserve(key string, inflight int) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	wait := p.last[key].Add(p.interval).Sub(now)
	if wait <= 0 && inflight <= 0 {
		p.last[key] = now
		p.prune(now)
		return 0
	}
	if wait < 0 {
		wait = 0
	}
	wait += time.Duration(p.randN(int64(p.jitter) + 1))
	if wait > p.maxWait {
		wait = p.maxWait
	}
	p.last[key] = now.Add(wait)
	p.prune(now)
	return wait
}

// prune 清理很久没用的账号记录，避免长时间运行后无限增长。
func (p *Pacer) prune(now time.Time) {
	if len(p.last) < 1024 {
		return
	}
	stale := now.Add(-10 * p.interval)
	for key, at := range p.last {
		if at.Before(stale) {
			delete(p.last, key)
		}
	}
}
