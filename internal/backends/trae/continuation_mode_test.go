package trae

import (
	"context"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// ApplyConfig 必须把「服务端续聊」开关和空闲换号阈值热更新到路由器：
// 续聊关闭时按 account_rotation_idle_seconds 空闲换号（旧规则），开启时忽略空闲阈值。
func TestApplyConfigUpdatesContinuationModeAndIdleRotation(t *testing.T) {
	db := newTestDB(t)
	cfg := &config.Config{
		NativeContinuation:         false,
		AccountRotationIdleSeconds: 1800,
		ConversationAffinityTTL:    int(config.SecondsPerDay),
	}
	p := newTestProvider(t, cfg, db)
	ctx := context.Background()
	addTestAccount(t, p, "user-mode-1", time.Now().Unix()+3600)
	rec2 := addTestAccount(t, p, "user-mode-2", time.Now().Unix()+3600)

	// 注入可控时钟：Configure 在 opts.Now 为空时沿用已有时钟，ApplyConfig 不会覆盖它。
	clock := time.Now().Unix()
	p.router.Configure(account.RouterOptions{
		AffinityTTL:         int64(config.SecondsPerDay),
		ContinuationMode:    cfg.NativeContinuation,
		RotationIdleSeconds: int64(cfg.AccountRotationIdleSeconds),
		Now:                 func() int64 { return clock },
	})

	// pickFor 通过 Pick 观察粘性：粘性生效时一定选回绑定账号。
	pickFor := func(key string) string {
		t.Helper()
		picked, err := p.router.Pick(ctx, model.PickPolicy{ConversationKey: key, Model: "ide-m"})
		if err != nil {
			t.Fatalf("pick: %v", err)
		}
		p.router.Release(ctx, picked.ID)
		return picked.ID
	}

	// 旧规则：空闲 35 分钟超过 30 分钟阈值，粘性断开并清理绑定。
	// 不断言 Pick 的落点：断开后重新选号仍可能碰巧选回同一账号。
	p.BindConversationAccount(ctx, "conv-mode", rec2.ID)
	clock += 1800 + 15*60
	pickFor("conv-mode")
	if _, _, ok := p.accounts.ConversationAffinity(ctx, "conv-mode"); ok {
		t.Fatal("legacy mode: idle rotation should unbind the conversation")
	}

	// 切到续聊开启：同样的空闲时长不再断开粘性。
	p.BindConversationAccount(ctx, "conv-mode", rec2.ID)
	p.ApplyConfig(&config.Config{
		NativeContinuation:         true,
		AccountRotationIdleSeconds: 1800,
		ConversationAffinityTTL:    int(config.SecondsPerDay),
	})
	clock += 1800 + 15*60
	if got := pickFor("conv-mode"); got != rec2.ID {
		t.Fatalf("continuation mode: idle should not break affinity, picked %q want %q", got, rec2.ID)
	}
	if bound, _, ok := p.accounts.ConversationAffinity(ctx, "conv-mode"); !ok || bound != rec2.ID {
		t.Fatalf("continuation mode: binding = %q ok=%v, want %q", bound, ok, rec2.ID)
	}

	// 再切回旧规则并改阈值：新阈值立即生效（600 秒空闲即换号）。
	p.ApplyConfig(&config.Config{
		NativeContinuation:         false,
		AccountRotationIdleSeconds: 600,
		ConversationAffinityTTL:    int(config.SecondsPerDay),
	})
	clock += 601
	pickFor("conv-mode")
	if _, _, ok := p.accounts.ConversationAffinity(ctx, "conv-mode"); ok {
		t.Fatal("legacy mode after ApplyConfig: idle rotation should unbind the conversation")
	}
}

// 路由器粘性 TTL 跟随「服务端续聊」开关：开启时取会话续聊时长（NativeHistoryTTL），
// 关闭时取会话粘性时长（ConversationAffinityTTL）；两者互不影响。
func TestRouterAffinityTTLFollowsContinuationToggle(t *testing.T) {
	db := newTestDB(t)
	const (
		affinityTTL = 3 * 3600
		historyTTL  = 6 * 3600
	)
	cfg := &config.Config{
		NativeContinuation:      true,
		NativeHistoryTTL:        historyTTL,
		ConversationAffinityTTL: affinityTTL,
	}
	p := newTestProvider(t, cfg, db)

	// NewProvider：续聊开启 → 粘性 TTL 等于续聊时长，而不是会话粘性时长。
	if got := p.router.AffinityTTL(); got != historyTTL {
		t.Fatalf("NewProvider continuation on: AffinityTTL = %d, want %d", got, int64(historyTTL))
	}

	// ApplyConfig 关闭续聊 → 回退为会话粘性时长。
	p.ApplyConfig(&config.Config{
		NativeContinuation:      false,
		NativeHistoryTTL:        historyTTL,
		ConversationAffinityTTL: affinityTTL,
	})
	if got := p.router.AffinityTTL(); got != affinityTTL {
		t.Fatalf("ApplyConfig continuation off: AffinityTTL = %d, want %d", got, int64(affinityTTL))
	}

	// 再次开启 → 跟随续聊时长，且忽略会话粘性时长的值。
	p.ApplyConfig(&config.Config{
		NativeContinuation:      true,
		NativeHistoryTTL:        historyTTL,
		ConversationAffinityTTL: 30 * 24 * 3600,
	})
	if got := p.router.AffinityTTL(); got != historyTTL {
		t.Fatalf("ApplyConfig continuation on: AffinityTTL = %d, want %d", got, int64(historyTTL))
	}

	// 续聊开启但续聊时长非法（0）→ 回退 1 天默认值，而不是误用会话粘性时长。
	p.ApplyConfig(&config.Config{
		NativeContinuation:      true,
		NativeHistoryTTL:        0,
		ConversationAffinityTTL: affinityTTL,
	})
	if got := p.router.AffinityTTL(); got != int64(config.SecondsPerDay) {
		t.Fatalf("ApplyConfig continuation on with zero history TTL: AffinityTTL = %d, want %d", got, int64(config.SecondsPerDay))
	}
}
