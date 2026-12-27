package gateway

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// gatedChatStream 让测试可以按需投喂事件或阻塞在 Next 上。
type gatedChatStream struct {
	events    chan model.ChatEvent
	closed    chan struct{}
	closeOnce sync.Once
}

func newGatedChatStream() *gatedChatStream {
	return &gatedChatStream{events: make(chan model.ChatEvent, 64), closed: make(chan struct{})}
}

func (s *gatedChatStream) Next(ctx context.Context) (model.ChatEvent, error) {
	select {
	case ev, ok := <-s.events:
		if !ok {
			return model.ChatEvent{}, io.EOF
		}
		return ev, nil
	case <-ctx.Done():
		return model.ChatEvent{}, ctx.Err()
	case <-s.closed:
		return model.ChatEvent{}, io.EOF
	}
}

func (s *gatedChatStream) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}

// flushTestWriter 记录每次 Flush 带出的完整字节块，便于校验批量行为。
type flushTestWriter struct {
	mu      sync.Mutex
	header  http.Header
	status  int
	pending []byte
	body    bytes.Buffer
	flushes [][]byte
	notify  chan struct{}
}

func newFlushTestWriter() *flushTestWriter {
	return &flushTestWriter{header: make(http.Header), notify: make(chan struct{}, 1)}
}

func (w *flushTestWriter) Header() http.Header { return w.header }

func (w *flushTestWriter) WriteHeader(code int) {
	w.mu.Lock()
	w.status = code
	w.mu.Unlock()
}

func (w *flushTestWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.pending = append(w.pending, p...)
	w.mu.Unlock()
	return len(p), nil
}

func (w *flushTestWriter) Flush() {
	w.mu.Lock()
	chunk := append([]byte(nil), w.pending...)
	w.pending = w.pending[:0]
	w.body.Write(chunk)
	w.flushes = append(w.flushes, chunk)
	w.mu.Unlock()
	select {
	case w.notify <- struct{}{}:
	default:
	}
}

func (w *flushTestWriter) snapshot() (string, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.String(), len(w.flushes)
}

func (w *flushTestWriter) lastFlush() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.flushes) == 0 {
		return ""
	}
	return string(w.flushes[len(w.flushes)-1])
}

func (w *flushTestWriter) waitBody(t *testing.T, timeout time.Duration, cond func(string) bool) string {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		body, _ := w.snapshot()
		if cond(body) {
			return body
		}
		select {
		case <-w.notify:
		case <-deadline.C:
			t.Fatalf("timeout waiting for stream body, got: %q", body)
		}
	}
}

func newStreamTestGateway(cfg *config.Config) *Gateway {
	if cfg == nil {
		cfg = &config.Config{StreamHeartbeat: 1}
	}
	return &Gateway{cfg: cfg, metrics: &Metrics{}}
}

func streamTestRequest(ctx context.Context) *http.Request {
	req := &http.Request{}
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	return req
}

func startStreamResponse(
	t *testing.T,
	g *Gateway,
	ctx context.Context,
	stream model.ChatStream,
	first model.ChatEvent,
) (*flushTestWriter, *mockProvider, chan struct{}) {
	t.Helper()
	writer := newFlushTestWriter()
	prov := &mockProvider{id: "mock", order: []string{"a1"}}
	chatReq := &model.ChatRequest{RequestID: "req_stream_test", Model: "test", Stream: true}
	opts := chatOptions{endpoint: "/v1/chat/completions", responseModel: "test"}
	acct := &model.AccountRef{ID: "a1", Provider: "mock"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		g.streamResponse(writer, streamTestRequest(ctx), chatReq, prov, "mock", acct, stream, first, time.Now(), &Auth{}, opts, 1)
	}()
	return writer, prov, done
}

func waitDone(t *testing.T, done chan struct{}, timeout time.Duration) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatal("streamResponse did not return in time")
	}
}

func TestStreamResponseFirstEventFlushesImmediately(t *testing.T) {
	g := newStreamTestGateway(nil)
	stream := newGatedChatStream()
	started := time.Now()
	writer, _, done := startStreamResponse(t, g, context.Background(), stream, model.ChatEvent{Type: model.EventTextDelta, Text: "first-marker"})
	defer func() {
		stream.Close()
		waitDone(t, done, time.Second)
	}()

	// 后续事件尚未投喂，首字必须已经单独 Write+Flush。
	body := writer.waitBody(t, 300*time.Millisecond, func(b string) bool {
		return strings.Contains(b, "first-marker")
	})
	if elapsed := time.Since(started); elapsed > 200*time.Millisecond {
		t.Fatalf("first event flush delayed: %v", elapsed)
	}
	_, flushes := writer.snapshot()
	if flushes != 1 {
		t.Fatalf("expected exactly 1 immediate flush for first event, got %d", flushes)
	}

	// 后续事件按序到达，不丢失。
	stream.events <- model.ChatEvent{Type: model.EventTextDelta, Text: "second-marker"}
	stream.events <- model.ChatEvent{Type: model.EventTextDelta, Text: "third-marker"}
	writer.waitBody(t, time.Second, func(b string) bool {
		return strings.Contains(b, "second-marker") && strings.Contains(b, "third-marker")
	})
	close(stream.events)
	waitDone(t, done, time.Second)
	body, _ = writer.snapshot()
	first := strings.Index(body, "first-marker")
	second := strings.Index(body, "second-marker")
	third := strings.Index(body, "third-marker")
	if !(first >= 0 && first < second && second < third) {
		t.Fatalf("event order broken: %q", body)
	}
}

func TestStreamResponseFlushesSmallEventsOnInterval(t *testing.T) {
	oldBytes, oldInterval := streamFlushBytes, streamFlushInterval
	streamFlushBytes = 1 << 30
	streamFlushInterval = 80 * time.Millisecond
	t.Cleanup(func() {
		streamFlushBytes, streamFlushInterval = oldBytes, oldInterval
	})

	g := newStreamTestGateway(nil)
	stream := newGatedChatStream()
	writer, _, done := startStreamResponse(t, g, context.Background(), stream, model.ChatEvent{Type: model.EventTextDelta, Text: "first"})
	defer func() {
		stream.Close()
		waitDone(t, done, time.Second)
	}()
	writer.waitBody(t, 300*time.Millisecond, func(b string) bool { return strings.Contains(b, "first") })
	_, flushesBefore := writer.snapshot()

	stream.events <- model.ChatEvent{Type: model.EventTextDelta, Text: "alpha"}
	stream.events <- model.ChatEvent{Type: model.EventTextDelta, Text: "beta"}
	stream.events <- model.ChatEvent{Type: model.EventTextDelta, Text: "gamma"}
	// 流仍未结束，小事件由定时器批量 Flush。
	writer.waitBody(t, time.Second, func(b string) bool {
		return strings.Contains(b, "alpha") && strings.Contains(b, "beta") && strings.Contains(b, "gamma")
	})
	_, flushesAfter := writer.snapshot()
	if flushesAfter-flushesBefore > 2 {
		t.Fatalf("small events were not batched: %d flushes for 3 events", flushesAfter-flushesBefore)
	}
	last := writer.lastFlush()
	for _, marker := range []string{"alpha", "beta", "gamma"} {
		if !strings.Contains(last, marker) {
			t.Fatalf("last batch flush missing %s: %q", marker, last)
		}
	}
	if strings.Index(last, "alpha") > strings.Index(last, "beta") || strings.Index(last, "beta") > strings.Index(last, "gamma") {
		t.Fatalf("batched event order broken: %q", last)
	}
	close(stream.events)
	waitDone(t, done, time.Second)
}

func TestStreamResponseFlushesAtByteThreshold(t *testing.T) {
	oldBytes, oldInterval := streamFlushBytes, streamFlushInterval
	streamFlushBytes = 4096
	streamFlushInterval = 5 * time.Second
	t.Cleanup(func() {
		streamFlushBytes, streamFlushInterval = oldBytes, oldInterval
	})

	g := newStreamTestGateway(nil)
	stream := newGatedChatStream()
	writer, _, done := startStreamResponse(t, g, context.Background(), stream, model.ChatEvent{Type: model.EventTextDelta, Text: "first"})
	defer func() {
		stream.Close()
		waitDone(t, done, time.Second)
	}()
	writer.waitBody(t, 300*time.Millisecond, func(b string) bool { return strings.Contains(b, "first") })

	stream.events <- model.ChatEvent{Type: model.EventTextDelta, Text: "small-pending"}
	time.Sleep(50 * time.Millisecond)
	if body, _ := writer.snapshot(); strings.Contains(body, "small-pending") {
		t.Fatalf("small event flushed before threshold/interval: %q", body)
	}

	big := strings.Repeat("x", 5000)
	stream.events <- model.ChatEvent{Type: model.EventTextDelta, Text: big}
	body := writer.waitBody(t, time.Second, func(b string) bool {
		return strings.Contains(b, "small-pending") && strings.Contains(b, big)
	})
	if strings.Index(body, "small-pending") > strings.Index(body, big) {
		t.Fatalf("threshold flush order broken")
	}
	close(stream.events)
	waitDone(t, done, time.Second)
}

func TestStreamResponseFinishFlushesBufferedEvents(t *testing.T) {
	oldBytes, oldInterval := streamFlushBytes, streamFlushInterval
	streamFlushBytes = 1 << 30
	streamFlushInterval = 5 * time.Second
	t.Cleanup(func() {
		streamFlushBytes, streamFlushInterval = oldBytes, oldInterval
	})

	g := newStreamTestGateway(nil)
	stream := &mockStream{events: []model.ChatEvent{
		{Type: model.EventTextDelta, Text: "buf-1"},
		{Type: model.EventTextDelta, Text: "buf-2"},
		{Type: model.EventFinish, FinishReason: "stop"},
	}}
	writer, _, done := startStreamResponse(t, g, context.Background(), stream, model.ChatEvent{Type: model.EventTextDelta, Text: "buf-0"})
	waitDone(t, done, time.Second)

	body, _ := writer.snapshot()
	for _, marker := range []string{"buf-0", "buf-1", "buf-2", "data: [DONE]"} {
		if !strings.Contains(body, marker) {
			t.Fatalf("finished stream missing %q: %q", marker, body)
		}
	}
	last := writer.lastFlush()
	if !strings.Contains(last, "data: [DONE]") {
		t.Fatalf("final flush should contain [DONE], got: %q", last)
	}
	if strings.Index(body, "buf-0") > strings.Index(body, "buf-1") ||
		strings.Index(body, "buf-1") > strings.Index(body, "buf-2") ||
		strings.Index(body, "buf-2") > strings.Index(body, "data: [DONE]") {
		t.Fatalf("finished stream order broken: %q", body)
	}
}

func TestStreamResponseHeartbeatFlushesPendingEvents(t *testing.T) {
	oldBytes, oldInterval := streamFlushBytes, streamFlushInterval
	streamFlushBytes = 1 << 30
	streamFlushInterval = 5 * time.Second
	t.Cleanup(func() {
		streamFlushBytes, streamFlushInterval = oldBytes, oldInterval
	})

	g := newStreamTestGateway(&config.Config{StreamHeartbeat: 1})
	stream := newGatedChatStream()
	writer, _, done := startStreamResponse(t, g, context.Background(), stream, model.ChatEvent{Type: model.EventTextDelta, Text: "hb-first"})
	defer func() {
		stream.Close()
		waitDone(t, done, time.Second)
	}()
	writer.waitBody(t, 300*time.Millisecond, func(b string) bool { return strings.Contains(b, "hb-first") })
	stream.events <- model.ChatEvent{Type: model.EventTextDelta, Text: "hb-pending"}
	body := writer.waitBody(t, 2*time.Second, func(b string) bool { return strings.Contains(b, ": ping") })
	if !strings.Contains(body, "hb-pending") {
		t.Fatalf("heartbeat did not flush pending event: %q", body)
	}
	close(stream.events)
	waitDone(t, done, time.Second)
}

func TestStreamHeartbeatDoesNotPolluteFirstToken(t *testing.T) {
	oldBytes, oldInterval := streamFlushBytes, streamFlushInterval
	streamFlushBytes = 1 << 30
	streamFlushInterval = 5 * time.Second
	t.Cleanup(func() {
		streamFlushBytes, streamFlushInterval = oldBytes, oldInterval
	})

	db := newTestDB(t)
	g := New(testConfig(), db, nil, nil)
	stream := newGatedChatStream()
	t0 := time.Now()
	writer, _, done := startStreamResponse(t, g, context.Background(), stream,
		model.ChatEvent{Type: model.EventUsage, Usage: &model.Usage{PromptTokens: 10}})
	defer func() {
		stream.Close()
		waitDone(t, done, time.Second)
		g.Close()
	}()

	// 首事件 EventUsage 不产出可见内容，等待心跳 ping 先 flush。
	writer.waitBody(t, 2*time.Second, func(b string) bool { return strings.Contains(b, ": ping") })
	_, flushesAfterPing := writer.snapshot()

	time.Sleep(150 * time.Millisecond)
	sentAt := time.Now()
	stream.events <- model.ChatEvent{Type: model.EventTextDelta, Text: "real-first"}
	// 后续真正首 token 仍应立即 flush，不能被 5s 批处理间隔拖住。
	writer.waitBody(t, 300*time.Millisecond, func(b string) bool { return strings.Contains(b, "real-first") })
	_, flushesAfterContent := writer.snapshot()
	if flushesAfterContent <= flushesAfterPing {
		t.Fatalf("content flush count=%d after ping=%d", flushesAfterContent, flushesAfterPing)
	}
	close(stream.events)
	waitDone(t, done, time.Second)
	g.Close()

	row, err := queryRowMap(db.Read(), "SELECT first_token_ms FROM usage_events WHERE request_id = 'req_stream_test'")
	if err != nil {
		t.Fatalf("query usage: %v", err)
	}
	got := asInt64(row["first_token_ms"])
	sentElapsed := sentAt.Sub(t0).Milliseconds()
	if sentElapsed > 0 && got < sentElapsed-100 {
		t.Fatalf("first_token_ms=%d looks polluted by heartbeat (sentElapsed=%d)", got, sentElapsed)
	}
}

func TestStreamResponseClientDisconnectReleasesStream(t *testing.T) {
	g := newStreamTestGateway(nil)
	stream := newGatedChatStream()
	ctx, cancel := context.WithCancel(context.Background())
	writer, prov, done := startStreamResponse(t, g, ctx, stream, model.ChatEvent{Type: model.EventTextDelta, Text: "disconnect-first"})
	writer.waitBody(t, 300*time.Millisecond, func(b string) bool { return strings.Contains(b, "disconnect-first") })
	cancel()
	waitDone(t, done, time.Second)
	select {
	case <-stream.closed:
	default:
		t.Fatal("stream was not closed after client disconnect")
	}
	prov.mu.Lock()
	released := append([]string(nil), prov.released...)
	prov.mu.Unlock()
	if len(released) != 1 || released[0] != "a1" {
		t.Fatalf("account not released on disconnect: %+v", released)
	}
}
