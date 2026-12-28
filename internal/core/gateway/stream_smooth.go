package gateway

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

const (
	streamSmoothLargeRunes          = 24
	streamSmoothClusterDeltaGap     = 8 * time.Millisecond
	streamSmoothClusterBreakSilence = 130 * time.Millisecond
	streamSmoothHoldWindow          = 60 * time.Millisecond
	streamSmoothPieceRunes          = 16
	streamSmoothMaxBufferedBytes    = 32 << 10
	streamSmoothOpeningSpread       = 420 * time.Millisecond
	streamSmoothMinMeasuredGap      = 50 * time.Millisecond
	streamSmoothMaxMeasuredGap      = 10 * time.Second
	streamSmoothSpreadFactor        = 1.18
	streamSmoothMinSpread           = 120 * time.Millisecond
	streamSmoothMaxSpread           = 2000 * time.Millisecond
	streamSmoothMinHorizon          = 60 * time.Millisecond
	streamSmoothMinEmitRunes        = 2
	streamSmoothMaxEmitRunesPerTick = 48
	streamSmoothMaxCarryRunes       = 48.0
	streamSmoothTickInterval        = 16 * time.Millisecond
	streamSmoothMaxTickDt           = 100 * time.Millisecond
	streamSmoothMaxTickLag          = 50 * time.Millisecond
	streamSmoothUpstreamBuffer      = 64
)

type smoothPiece struct {
	text      string
	runes     int
	reasoning bool
	meta      *model.ChatEvent
}

func (p smoothPiece) event() model.ChatEvent {
	if p.meta != nil {
		ev := *p.meta
		if p.reasoning {
			ev.Reasoning = p.text
		} else {
			ev.Text = p.text
		}
		return ev
	}
	if p.reasoning {
		return model.ChatEvent{Type: model.EventReasoningDelta, Reasoning: p.text}
	}
	return model.ChatEvent{Type: model.EventTextDelta, Text: p.text}
}

// streamSmoother 识别并抚平密集到达的小分片簇与大块 delta：
// 非簇内的小 delta 且队列无积压时原样直通（均匀细流零附加延迟）；
// 进入爆发簇后整簇收入队列，按实测簇间隔铺匀速出，避免一波流光后干等。
// EOF/工具/错误边界立即排空，不改变结束时间。仅在 Next 调用方单 goroutine 内使用。
type streamSmoother struct {
	queue          []smoothPiece
	head           int
	bufferedBytes  int
	bufferedRunes  int
	nextAt         time.Time
	lastTickAt     time.Time
	carryRunes     float64
	holdUntil      time.Time
	prevDeltaAt    time.Time
	clusterStartAt time.Time
	gapEWMA        time.Duration
}

func (s *streamSmoother) len() int { return len(s.queue) - s.head }

func (s *streamSmoother) nextDelay(now time.Time) time.Duration {
	if s.len() == 0 || s.nextAt.IsZero() {
		return 0
	}
	return max(s.nextAt.Sub(now), 0)
}

func smoothBoundaryEvent(ev model.ChatEvent) bool {
	switch ev.Type {
	case model.EventToolCallDelta, model.EventToolCallDone, model.EventUsage, model.EventFinish, model.EventError:
		return true
	}
	return ev.Usage != nil || ev.ToolCall != nil || ev.Err != nil || ev.FinishReason != ""
}

func (s *streamSmoother) pop() smoothPiece {
	p := s.queue[s.head]
	s.queue[s.head] = smoothPiece{}
	s.head++
	s.bufferedBytes -= len(p.text)
	s.bufferedRunes -= p.runes
	if s.head >= len(s.queue) {
		s.queue = s.queue[:0]
		s.head = 0
		s.bufferedBytes = 0
		s.bufferedRunes = 0
	} else if s.head >= 256 && s.head*2 >= len(s.queue) {
		n := copy(s.queue, s.queue[s.head:])
		clear(s.queue[n:])
		s.queue = s.queue[:n]
		s.head = 0
	}
	return p
}

func (s *streamSmoother) pushPieces(pieces []smoothPiece) {
	for _, p := range pieces {
		s.bufferedBytes += len(p.text)
		s.bufferedRunes += p.runes
	}
	s.queue = append(s.queue, pieces...)
}

func cutByteIndex(text string, runeN int) int {
	cnt := 0
	for i := range text {
		if cnt == runeN {
			return i
		}
		cnt++
	}
	return len(text)
}

func (s *streamSmoother) popRunes(n int) []model.ChatEvent {
	var out []model.ChatEvent
	for n > 0 && s.len() > 0 {
		if s.queue[s.head].runes <= n {
			n -= s.queue[s.head].runes
			out = append(out, s.pop().event())
			continue
		}
		p := &s.queue[s.head]
		cut := cutByteIndex(p.text, n)
		headText := strings.Clone(p.text[:cut])
		restText := strings.Clone(p.text[cut:])
		out = append(out, smoothPiece{text: headText, runes: n, reasoning: p.reasoning}.event())
		p.text = restText
		p.runes -= n
		s.bufferedBytes -= len(headText)
		s.bufferedRunes -= n
		n = 0
	}
	return out
}

func splitSmoothPieces(ev model.ChatEvent) []smoothPiece {
	isReasoning := ev.Type == model.EventReasoningDelta
	text := ev.Text
	if isReasoning {
		text = ev.Reasoning
	}
	meta := ev
	totalRunes := utf8.RuneCountInString(text)
	pieces := make([]smoothPiece, 0, totalRunes/streamSmoothPieceRunes+1)
	start, cnt := 0, 0
	for i := 0; i < len(text); {
		_, w := utf8.DecodeRuneInString(text[i:])
		i += w
		cnt++
		if cnt == streamSmoothPieceRunes {
			pieces = append(pieces, smoothPiece{text: strings.Clone(text[start:i]), runes: cnt, reasoning: isReasoning})
			start = i
			cnt = 0
		}
	}
	if start < len(text) {
		pieces = append(pieces, smoothPiece{text: strings.Clone(text[start:]), runes: cnt, reasoning: isReasoning, meta: &meta})
	} else if len(pieces) > 0 {
		pieces[len(pieces)-1].meta = &meta
	}
	return pieces
}

func (s *streamSmoother) spreadWindow() time.Duration {
	if s.gapEWMA <= 0 {
		return streamSmoothOpeningSpread
	}
	w := time.Duration(float64(s.gapEWMA) * streamSmoothSpreadFactor)
	return min(max(w, streamSmoothMinSpread), streamSmoothMaxSpread)
}

func (s *streamSmoother) runesPerSec(now time.Time) float64 {
	if s.bufferedRunes <= 0 {
		return 0
	}
	base := s.clusterStartAt
	if base.IsZero() {
		base = now
	}
	h := max(base.Add(s.spreadWindow()).Sub(now), streamSmoothMinHorizon)
	return float64(s.bufferedRunes) / h.Seconds()
}

func (s *streamSmoother) push(ev model.ChatEvent, now time.Time) []model.ChatEvent {
	isTextDelta := ev.Type == model.EventTextDelta && ev.Text != ""
	isReasoningDelta := ev.Type == model.EventReasoningDelta && ev.Reasoning != ""
	if !isTextDelta && !isReasoningDelta {
		if s.len() > 0 && smoothBoundaryEvent(ev) {
			return append(s.flush(), ev)
		}
		return []model.ChatEvent{ev}
	}

	text := ev.Text
	if isReasoningDelta {
		text = ev.Reasoning
	}
	nRunes := utf8.RuneCountInString(text)

	dt := time.Duration(-1)
	if !s.prevDeltaAt.IsZero() {
		dt = max(now.Sub(s.prevDeltaAt), 0)
	}
	isLarge := nRunes >= streamSmoothLargeRunes
	tightClusterDelta := dt >= 0 && dt <= streamSmoothClusterDeltaGap
	inHold := now.Before(s.holdUntil)
	hasBacklog := s.len() > 0

	isNewCluster := s.prevDeltaAt.IsZero() || dt > streamSmoothClusterBreakSilence || (isLarge && !hasBacklog && !inHold)
	if isNewCluster {
		if !s.clusterStartAt.IsZero() && dt > streamSmoothClusterBreakSilence {
			interval := now.Sub(s.clusterStartAt)
			if interval >= streamSmoothMinMeasuredGap && interval <= streamSmoothMaxMeasuredGap {
				if s.gapEWMA == 0 {
					s.gapEWMA = interval
				} else {
					s.gapEWMA = (s.gapEWMA + interval) / 2
				}
			} else if interval > streamSmoothMaxMeasuredGap {
				s.gapEWMA = 0
			}
		}
		s.clusterStartAt = now
	}
	s.prevDeltaAt = now

	if !hasBacklog && !inHold && !isLarge && !tightClusterDelta {
		return []model.ChatEvent{ev}
	}

	s.pushPieces(splitSmoothPieces(ev))
	s.holdUntil = now.Add(streamSmoothHoldWindow)

	var out []model.ChatEvent
	if isLarge && !inHold && !hasBacklog {
		if firstN := min(streamSmoothPieceRunes, s.bufferedRunes); firstN > 0 {
			out = append(out, s.popRunes(firstN)...)
		}
		s.carryRunes = 0
	}

	for s.bufferedBytes > streamSmoothMaxBufferedBytes && s.len() > 0 {
		out = append(out, s.pop().event())
	}

	if s.len() == 0 {
		s.nextAt = time.Time{}
		s.carryRunes = 0
	} else if s.nextAt.IsZero() {
		s.lastTickAt = now
		s.nextAt = now.Add(streamSmoothTickInterval)
	}
	return out
}

func (s *streamSmoother) tick(now time.Time) []model.ChatEvent {
	if s.len() == 0 {
		s.nextAt = time.Time{}
		return nil
	}
	dt := streamSmoothTickInterval
	if !s.lastTickAt.IsZero() {
		dt = min(max(now.Sub(s.lastTickAt), time.Millisecond), streamSmoothMaxTickDt)
	}
	s.lastTickAt = now

	s.carryRunes = min(s.carryRunes+s.runesPerSec(now)*dt.Seconds(), streamSmoothMaxCarryRunes)
	need := min(streamSmoothMinEmitRunes, s.bufferedRunes)
	var out []model.ChatEvent
	if emitN := min(int(s.carryRunes), streamSmoothMaxEmitRunesPerTick, s.bufferedRunes); emitN >= need && emitN > 0 {
		out = s.popRunes(emitN)
		s.carryRunes = max(s.carryRunes-float64(emitN), 0)
	}

	if s.len() == 0 {
		s.nextAt = time.Time{}
		s.carryRunes = 0
	} else if s.nextAt.IsZero() {
		s.nextAt = now.Add(streamSmoothTickInterval)
	} else {
		s.nextAt = s.nextAt.Add(streamSmoothTickInterval)
		if now.Sub(s.nextAt) > streamSmoothMaxTickLag {
			s.nextAt = now.Add(streamSmoothTickInterval)
		}
	}
	return out
}

// flush 立即按原顺序排空全部剩余文本，用于 EOF、错误与工具调用等不能延迟的边界。
func (s *streamSmoother) flush() []model.ChatEvent {
	var out []model.ChatEvent
	for s.len() > 0 {
		out = append(out, s.pop().event())
	}
	s.nextAt = time.Time{}
	s.lastTickAt = time.Time{}
	s.carryRunes = 0
	s.holdUntil = time.Time{}
	s.prevDeltaAt = time.Time{}
	s.clusterStartAt = time.Time{}
	s.gapEWMA = 0
	s.bufferedBytes = 0
	s.bufferedRunes = 0
	return out
}

type smoothUpstreamResult struct {
	ev  model.ChatEvent
	err error
}

// streamSmoothStream 把 streamSmoother 包装为标准 ChatStream（与 postProcessStream 同一抽象）：
// 上游读取 goroutine 只负责搬运到 inCh，push/tick/flush 全部在 Next 调用方 goroutine 内串行执行；
// 边界事件与 EOF/错误先把队列排空再下发，确保不丢字、不乱序、不延迟收尾。
type streamSmoothStream struct {
	inner     model.ChatStream
	sm        streamSmoother
	inCh      chan smoothUpstreamResult
	cancel    context.CancelFunc
	closeOnce sync.Once
	closeErr  error
	pending   []model.ChatEvent
	done      bool
	termErr   error
}

func newStreamSmoothStream(ctx context.Context, inner model.ChatStream) *streamSmoothStream {
	runCtx, cancel := context.WithCancel(ctx)
	s := &streamSmoothStream{
		inner:  inner,
		inCh:   make(chan smoothUpstreamResult, streamSmoothUpstreamBuffer),
		cancel: cancel,
	}
	go func() {
		defer close(s.inCh)
		for {
			ev, err := inner.Next(runCtx)
			select {
			case s.inCh <- smoothUpstreamResult{ev: ev, err: err}:
			case <-runCtx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return s
}

func (s *streamSmoothStream) Next(ctx context.Context) (model.ChatEvent, error) {
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		if len(s.pending) > 0 {
			ev := s.pending[0]
			s.pending[0] = model.ChatEvent{}
			s.pending = s.pending[1:]
			return ev, nil
		}
		if s.termErr != nil {
			return model.ChatEvent{}, s.termErr
		}
		if s.done {
			return model.ChatEvent{}, io.EOF
		}

		var tickC <-chan time.Time
		if s.sm.len() > 0 {
			if timer == nil {
				timer = time.NewTimer(s.sm.nextDelay(time.Now()))
			} else {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(s.sm.nextDelay(time.Now()))
			}
			tickC = timer.C
		}

		select {
		case <-ctx.Done():
			return model.ChatEvent{}, ctx.Err()
		case <-tickC:
			s.pending = append(s.pending, s.sm.tick(time.Now())...)
		case res, ok := <-s.inCh:
			if !ok {
				s.pending = append(s.pending, s.sm.flush()...)
				s.done = true
				continue
			}
			if res.err != nil {
				s.pending = append(s.pending, s.sm.flush()...)
				if errors.Is(res.err, io.EOF) {
					s.done = true
				} else {
					s.termErr = res.err
				}
				continue
			}
			s.pending = append(s.pending, s.sm.push(res.ev, time.Now())...)
		}
	}
}

func (s *streamSmoothStream) Close() error {
	s.closeOnce.Do(func() {
		s.cancel()
		if s.inner != nil {
			s.closeErr = s.inner.Close()
		}
	})
	return s.closeErr
}

// UsageSessionID 透传底层流给出的计费会话 ID。
func (s *streamSmoothStream) UsageSessionID() string {
	if p, ok := s.inner.(interface{ UsageSessionID() string }); ok {
		return p.UsageSessionID()
	}
	return ""
}

// ChannelHint 透传底层流选择的通道（v5/v3/text）。
func (s *streamSmoothStream) ChannelHint() string {
	if p, ok := s.inner.(interface{ ChannelHint() string }); ok {
		return p.ChannelHint()
	}
	return ""
}

// AfterCompaction 透传底层流是否带压缩标记。
func (s *streamSmoothStream) AfterCompaction() bool {
	if p, ok := s.inner.(interface{ AfterCompaction() bool }); ok {
		return p.AfterCompaction()
	}
	return false
}
