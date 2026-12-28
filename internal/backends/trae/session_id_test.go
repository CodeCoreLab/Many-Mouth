package trae

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

var traeUUIDShape = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// TestTextSessionUUIDStable 覆盖文本通道会话 id 按账号/会话稳定；无会话键时每请求随机。
func TestTextSessionUUIDStable(t *testing.T) {
	a1 := textSessionUUID("acct-a", "conv-1")
	if a1 != textSessionUUID("acct-a", "conv-1") {
		t.Fatal("same account/conversation must keep stable session id")
	}
	if a1 == textSessionUUID("acct-b", "conv-1") || a1 == textSessionUUID("acct-a", "conv-2") {
		t.Fatal("session ids must differ across accounts/conversations")
	}
	if !traeUUIDShape.MatchString(a1) {
		t.Fatalf("session id %q must be UUID shaped", a1)
	}
	if textSessionUUID("acct-a", "") == textSessionUUID("acct-a", "") {
		t.Fatal("empty conversation must get a fresh random id")
	}
}

type traeTextCapture struct {
	Headers map[string]string
	Session string
	Conv    string
}

// TestOpenChatTextChannelSessionStable 覆盖文本通道会话 id 始终按账号/会话稳定派生；
// 请求级追踪头每请求随机，设备类头保留账号已注册设备号，req.UpstreamSessionID 与上游会话对齐。
func TestOpenChatTextChannelSessionStable(t *testing.T) {
	var mu sync.Mutex
	var captured []traeTextCapture
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "llm_raw_chat") {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			item := traeTextCapture{Headers: map[string]string{}, Session: fmt.Sprint(body["session_id"]), Conv: fmt.Sprint(body["conversation_id"])}
			for _, name := range []string{"X-Request-Id", "X-Custom-Trace-Id", "X-Flow-Traceparent", "X-Device-Id", "X-Machine-Id", "X-Web-Id", "X-Device-Brand"} {
				item.Headers[name] = r.Header.Get(name)
			}
			mu.Lock()
			captured = append(captured, item)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: text_delta\ndata: {\"delta\":\"ok\"}\n\nevent: done\ndata: {}\n\n")
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "not found")
	}))
	defer srv.Close()
	ctx := context.Background()
	run := func(provider *Provider, acct *account.AccountRecord, requestID string) *model.ChatRequest {
		t.Helper()
		req := &model.ChatRequest{
			RequestID: requestID, ConversationID: "conv-1", Model: "ide-m1", Stream: true,
			Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
		}
		stream, err := provider.OpenChat(ctx, req, &model.AccountRef{ID: acct.ID, Provider: "trae", UserID: acct.UserID})
		if err != nil {
			t.Fatalf("OpenChat %s: %v", requestID, err)
		}
		_ = drainTestStream(t, ctx, stream)
		return req
	}

	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{
		ModelGateway: srv.URL, UsageAPIHost: srv.URL,
	}, db)
	p.billing = nil
	accA := addTestAccount(t, p, "user-a", time.Now().Unix()+3600)
	accB := addTestAccount(t, p, "user-b", time.Now().Unix()+3600)
	insertTestCatalog(t, p, "m1")
	reqA1 := run(p, accA, "req-a1")
	run(p, accA, "req-a2")
	run(p, accB, "req-b1")
	mu.Lock()
	seen := append([]traeTextCapture(nil), captured...)
	mu.Unlock()
	if len(seen) != 3 {
		t.Fatalf("captured %d requests, want 3", len(seen))
	}
	wantSessionA := textSessionUUID(accA.ID, "conv-1")
	if seen[0].Session != wantSessionA || seen[0].Conv != wantSessionA || seen[1].Session != wantSessionA {
		t.Fatalf("account A session must be stable and isolated: %+v / want %q", seen[:2], wantSessionA)
	}
	if reqA1.UpstreamSessionID != wantSessionA {
		t.Fatalf("req.UpstreamSessionID = %q, want %q (billing backfill must match upstream session)", reqA1.UpstreamSessionID, wantSessionA)
	}
	wantSessionB := textSessionUUID(accB.ID, "conv-1")
	if seen[2].Session != wantSessionB || seen[2].Session == seen[0].Session {
		t.Fatalf("account B session must differ from A: %q / %q", seen[2].Session, seen[0].Session)
	}
	for name := range map[string]bool{"X-Request-Id": true, "X-Custom-Trace-Id": true, "X-Flow-Traceparent": true} {
		if seen[0].Headers[name] == "" || seen[0].Headers[name] == seen[1].Headers[name] || seen[0].Headers[name] == seen[2].Headers[name] || seen[1].Headers[name] == seen[2].Headers[name] {
			t.Fatalf("%s must be random per request: %+v", name, seen)
		}
	}
	// 设备类头保持账号已注册设备号。
	devA, err := p.accounts.Device(ctx, accA.ID)
	if err != nil || devA == nil {
		t.Fatalf("load device A: %v", err)
	}
	devB, err := p.accounts.Device(ctx, accB.ID)
	if err != nil || devB == nil {
		t.Fatalf("load device B: %v", err)
	}
	if seen[0].Headers["X-Device-Id"] != devA.DeviceID || seen[0].Headers["X-Machine-Id"] != devA.MachineID {
		t.Fatalf("account A device headers must keep registered device: %+v want %s/%s", seen[0].Headers, devA.DeviceID, devA.MachineID)
	}
	if seen[2].Headers["X-Device-Id"] != devB.DeviceID || seen[2].Headers["X-Device-Id"] == seen[0].Headers["X-Device-Id"] {
		t.Fatalf("account B device id must keep its own registered device: %+v", seen)
	}

	// 关闭开关（默认配置）：会话 id 仍按账号/会话稳定派生，不再退回每请求随机。
	mu.Lock()
	captured = nil
	mu.Unlock()
	db2 := newTestDB(t)
	p2 := newTestProvider(t, &config.Config{ModelGateway: srv.URL, UsageAPIHost: srv.URL}, db2)
	p2.billing = nil
	acc2 := addTestAccount(t, p2, "user-off", time.Now().Unix()+3600)
	insertTestCatalog(t, p2, "m1")
	run(p2, acc2, "req-off-1")
	reqOff2 := run(p2, acc2, "req-off-2")
	mu.Lock()
	offSeen := append([]traeTextCapture(nil), captured...)
	mu.Unlock()
	if len(offSeen) != 2 {
		t.Fatalf("captured %d off requests, want 2", len(offSeen))
	}
	wantOff := textSessionUUID(acc2.ID, "conv-1")
	if offSeen[0].Session != wantOff || offSeen[1].Session != wantOff {
		t.Fatalf("switch off must keep stable derived session id: %+v want %q", offSeen, wantOff)
	}
	if reqOff2.UpstreamSessionID != wantOff {
		t.Fatalf("switch off req.UpstreamSessionID = %q, want %q", reqOff2.UpstreamSessionID, wantOff)
	}
	devOff, _ := p2.accounts.Device(ctx, acc2.ID)
	if devOff == nil || offSeen[0].Headers["X-Device-Id"] != devOff.DeviceID {
		t.Fatalf("switch off must keep original device id, got %q want %+v", offSeen[0].Headers["X-Device-Id"], devOff)
	}
}
