package account

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestPacerSkipsWhenIdleAndElapsed(t *testing.T) {
	ctx := context.Background()
	p := NewPacer(30 * time.Millisecond)
	p.randN = func(int64) int64 { return 0 }

	// 第一次调用没有在途请求：不等待。
	if wait, err := p.Wait(ctx, "u-1", 0); err != nil || wait != 0 {
		t.Fatalf("first call must not wait: wait=%v err=%v", wait, err)
	}
	// 间隔未到：等完剩余间隔；这一次调用被预排在约 30 毫秒之后。
	if wait := p.reserve("u-1", 0); wait <= 0 || wait > 30*time.Millisecond {
		t.Fatalf("a call inside the interval must wait for the rest of it, got %v", wait)
	}
	// 离预排的时刻也超过一个间隔之后，没有在途请求：不等待；不同账号互不影响。
	time.Sleep(70 * time.Millisecond)
	if wait, err := p.Wait(ctx, "u-1", 0); err != nil || wait != 0 {
		t.Fatalf("an idle account past the interval must not wait: wait=%v err=%v", wait, err)
	}
	if wait, err := p.Wait(ctx, "u-2", 0); err != nil || wait != 0 {
		t.Fatalf("another account must not wait: wait=%v err=%v", wait, err)
	}
}

func TestPacerStaggersConcurrentCalls(t *testing.T) {
	ctx := context.Background()
	p := NewPacer(time.Second)
	p.randN = func(int64) int64 { return p.jitter.Nanoseconds() }

	if wait, err := p.Wait(ctx, "u-1", 0); err != nil || wait != 0 {
		t.Fatalf("first call must not wait: wait=%v err=%v", wait, err)
	}
	// 间隔已过但同账号还有请求在途：只加一小段抖动。
	p.last["u-1"] = time.Now().Add(-2 * time.Second)
	if wait := p.reserve("u-1", 1); wait != p.jitter {
		t.Fatalf("a call with another request in flight must wait for the jitter only, got %v", wait)
	}
	// 间隔未到：等完剩余间隔并加抖动；并发的同账号请求依次错开。
	p.last["u-1"] = time.Now().Add(-100 * time.Millisecond)
	first := p.reserve("u-1", 1)
	second := p.reserve("u-1", 2)
	if first <= 900*time.Millisecond || first > time.Second+p.jitter || second <= first {
		t.Fatalf("concurrent calls must queue up one after another: first=%v second=%v", first, second)
	}
}

func TestPacerBoundsWaitAndHonoursContext(t *testing.T) {
	p := NewPacer(time.Hour)
	if p.Interval() != MaxPaceWait {
		t.Fatalf("interval=%v, want it capped at %v", p.Interval(), MaxPaceWait)
	}
	// 第一次调用不等待；紧接着的调用最多等 MaxPaceWait。
	if wait := p.reserve("u-1", 0); wait != 0 {
		t.Fatalf("first call must not wait, got %v", wait)
	}
	if wait := p.reserve("u-1", 0); wait != MaxPaceWait {
		t.Fatalf("no request may wait longer than %v, got %v", MaxPaceWait, wait)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	started := time.Now()
	wait, err := p.Wait(ctx, "u-1", 0)
	if !errors.Is(err, context.DeadlineExceeded) || wait != 0 {
		t.Fatalf("want deadline exceeded, got wait=%v err=%v", wait, err)
	}
	if time.Since(started) > time.Second {
		t.Fatalf("cancelling the context must end the wait promptly, took %v", time.Since(started))
	}
}

func TestNewPacerDefaults(t *testing.T) {
	p := NewPacer(0)
	if p.Interval() != DefaultAccountInterval {
		t.Fatalf("interval=%v, want %v", p.Interval(), DefaultAccountInterval)
	}
	// 间隔很大时抖动封顶。
	if NewPacer(time.Minute).jitter != paceJitterCap {
		t.Fatalf("jitter must be capped at %v", paceJitterCap)
	}
	c := NewClient(Config{Endpoint: "http://example.invalid"}, nil)
	if c.AccountMinInterval() != DefaultAccountInterval {
		t.Fatalf("client interval=%v", c.AccountMinInterval())
	}
	if wait, err := c.WaitTurn(context.Background(), "", 0); err != nil || wait != 0 {
		t.Fatalf("first turn must not wait: wait=%v err=%v", wait, err)
	}
}
