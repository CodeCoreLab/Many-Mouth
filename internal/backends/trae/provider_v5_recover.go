package trae

import (
	"context"
	"errors"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// v5RecoverStream 处理首事件 300ms 窗口之后才返回的 V5 回退错误。
// busy 退避续试原上下文、rebuild 清理本地旧上下文后重建 V5；只有非上下文类原生不可用才回退 V3/文本。
type v5RecoverStream struct {
	inner           model.ChatStream
	openCtx         context.Context
	p               *Provider
	req             *model.ChatRequest
	acct            *model.AccountRef
	token           string
	device          account.DeviceProfile
	resolved        *upstream.ResolvedModel
	fullFallback    func() (model.ChatStream, error)
	fellBack        bool
	emittedVisible  bool
	busyDelays      []time.Duration
	transientDelays []time.Duration
	rebuildsLeft    int
}

func newV5RecoverStream(inner model.ChatStream, openCtx context.Context, p *Provider, req *model.ChatRequest, acct *model.AccountRef, token string, device account.DeviceProfile, resolved *upstream.ResolvedModel, fullFallback func() (model.ChatStream, error)) *v5RecoverStream {
	return &v5RecoverStream{
		inner: inner, openCtx: openCtx, p: p, req: req, acct: acct, token: token, device: device, resolved: resolved, fullFallback: fullFallback,
		busyDelays:      []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second},
		transientDelays: []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond},
		rebuildsLeft:    2,
	}
}

func (s *v5RecoverStream) Next(ctx context.Context) (model.ChatEvent, error) {
	const maxRecoveries = 16
	recoveries := 0
	for {
		ev, err := s.inner.Next(ctx)
		if err != nil {
			return ev, err
		}
		if s.fellBack || ev.Type != model.EventError || !isFallbackError(ev.Err) || s.emittedVisible {
			if v5StreamVisibleEvent(ev) {
				s.emittedVisible = true
			}
			return ev, nil
		}
		_ = s.inner.Close()
		kind := upstream.V5ErrorKind(errors.New(ev.Err.Message))
		recoveries++
		if recoveries > maxRecoveries {
			return s.stopWithError(503, "context_unavailable", "native v5 context recovery limit reached")
		}
		switch kind {
		case "busy":
			if len(s.busyDelays) == 0 {
				return s.stopWithError(503, "context_busy", ev.Err.Message)
			}
			delay := s.busyDelays[0]
			s.busyDelays = s.busyDelays[1:]
			if !sleepCtx(ctx, delay) {
				return model.ChatEvent{}, ctx.Err()
			}
			if s.reopenInner(false) {
				continue
			}
			return s.stopWithError(503, "context_busy", ev.Err.Message)
		case "transient":
			if len(s.transientDelays) == 0 {
				return s.stopWithError(503, "context_unavailable", ev.Err.Message)
			}
			delay := s.transientDelays[0]
			s.transientDelays = s.transientDelays[1:]
			if !sleepCtx(ctx, delay) {
				return model.ChatEvent{}, ctx.Err()
			}
			if s.reopenInner(false) {
				continue
			}
			return s.stopWithError(503, "context_unavailable", ev.Err.Message)
		case "rebuild":
			if s.rebuildsLeft <= 0 {
				return s.stopWithError(503, "context_unavailable", ev.Err.Message)
			}
			s.rebuildsLeft--
			s.clearLocalV5Sessions(ctx)
			if s.reopenInner(true) {
				continue
			}
			return s.stopWithError(503, "context_unavailable", ev.Err.Message)
		default:
			if s.fullFallback != nil {
				if fb, ferr := s.fullFallback(); ferr == nil && fb != nil {
					s.inner = fb
					s.fellBack = true
					continue
				}
			}
			s.fellBack = true
			s.inner = &firstErrorStream{err: ev.Err}
			return s.inner.Next(ctx)
		}
	}
}

func (s *v5RecoverStream) reopenInner(rebuild bool) bool {
	if s.p == nil || s.req == nil || s.acct == nil {
		return false
	}
	next, ok := s.p.openNativeV5ChatWith(s.openCtx, s.req, s.acct, s.token, s.device, s.resolved, nil, rebuild, "", 0, nil, nil, nil)
	if !ok || next == nil {
		return false
	}
	s.inner = next
	return true
}

func (s *v5RecoverStream) clearLocalV5Sessions(ctx context.Context) {
	if s.p == nil || s.acct == nil {
		return
	}
	convKey := s.req.ConversationID
	if convKey == "" {
		convKey = s.req.RequestID
	}
	if convKey != "" {
		s.p.clearNativeSessions(ctx, convKey, s.acct.ID, "v5")
	}
}

func (s *v5RecoverStream) stopWithError(status int, code, msg string) (model.ChatEvent, error) {
	fault := false
	apiErr := model.NewAPIError(status, code, msg)
	apiErr.AccountFault = &fault
	s.fellBack = true
	s.inner = &firstErrorStream{err: apiErr}
	return s.inner.Next(context.Background())
}

func v5StreamVisibleEvent(ev model.ChatEvent) bool {
	switch ev.Type {
	case model.EventTextDelta:
		return ev.Text != ""
	case model.EventReasoningDelta:
		return ev.Reasoning != "" && !ev.Synthetic
	case model.EventToolCallDelta, model.EventToolCallDone, model.EventFinish:
		return true
	}
	return false
}

func (s *v5RecoverStream) Close() error {
	if s.inner == nil {
		return nil
	}
	return s.inner.Close()
}

func (s *v5RecoverStream) ChannelHint() string {
	if s.fellBack {
		if hs, ok := s.inner.(interface{ ChannelHint() string }); ok {
			return hs.ChannelHint()
		}
		return "text"
	}
	return "v5"
}

func (s *v5RecoverStream) AfterCompaction() bool {
	if hs, ok := s.inner.(interface{ AfterCompaction() bool }); ok {
		return hs.AfterCompaction()
	}
	return false
}

func pruneReplacedV5Sessions(p *Provider, ctx context.Context, convKey, accountID, modelKey, keepConvID string) {
	if p == nil || p.nativeSessions == nil || convKey == "" {
		return
	}
	list, err := p.nativeSessions.ListMeta(ctx, convKey)
	if err != nil {
		return
	}
	for _, item := range list {
		if item != nil && item.Protocol == "v5" && item.AccountID == accountID && item.Model == modelKey && item.ConversationID != keepConvID {
			_ = p.nativeSessions.Clear(ctx, convKey, item.ConversationID)
		}
	}
}

func (s *v5RecoverStream) UsageSessionID() string {
	if hs, ok := s.inner.(interface{ UsageSessionID() string }); ok {
		return hs.UsageSessionID()
	}
	return ""
}

func stopV5OnIncomplete(p *Provider, token, userID string, device account.DeviceProfile, turn *upstream.NativeTurn) bool {
	if turn == nil || turn.ContextID == "" || turn.Completed {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	upstream.V5Stop(ctx, p.client, p.cfg, p.endpoints, token, userID, device, turn.ContextID, "cancel")
	return true
}
