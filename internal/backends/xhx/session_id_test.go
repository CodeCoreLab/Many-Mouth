package xhx

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

var xhxUUIDv7Shape = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// TestXhxSessionAndTurnIDs 覆盖会话 ID 按账号/会话稳定且跨账号不碰撞；turn_id 始终混入账号。
func TestXhxSessionAndTurnIDs(t *testing.T) {
	a1 := xhxSessionIDFor("u1", "conv-1")
	a2 := xhxSessionIDFor("u1", "conv-1")
	b := xhxSessionIDFor("u2", "conv-1")
	other := xhxSessionIDFor("u1", "conv-2")
	if a1 != a2 {
		t.Fatal("same account/conversation must keep stable session id")
	}
	if a1 == b || a1 == other || b == other {
		t.Fatalf("session ids must be isolated per account/conversation: %q %q %q", a1, b, other)
	}
	if !xhxUUIDv7Shape.MatchString(a1) {
		t.Fatalf("session id %q must be UUIDv7 shaped", a1)
	}
	if xhxSessionIDFor("u1", "") == xhxSessionIDFor("u1", "") {
		t.Fatal("empty conversation must get a fresh random session id")
	}
	turnA := xhxTurnIDFor("u1", "req-1")
	if turnA != xhxTurnIDFor("u1", "req-1") {
		t.Fatal("same account/request turn id must be deterministic")
	}
	if turnA == xhxTurnIDFor("u2", "req-1") || turnA == xhxTurnIDFor("u1", "req-2") {
		t.Fatalf("turn ids must be isolated per account/request: %q", turnA)
	}
	if turnA == xhxTurnID("req-1") {
		t.Fatal("turn id must not reuse legacy account-less derivation")
	}
	if xhxTurnIDFor("", "req-1") != xhxTurnID("req-1") {
		t.Fatal("empty account must fall back to legacy turn id derivation")
	}
}

type xhxChatCapture struct {
	SessionID string
	TurnID    string
}

// rewriteTransport 保留官方 origin 的头构造逻辑，把请求实际发到本地测试服务。
type rewriteTransport struct{ target *url.URL }

func (rt rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = rt.target.Scheme
	clone.URL.Host = rt.target.Host
	return http.DefaultTransport.RoundTrip(clone)
}

// TestOpenChatTextSessionStable 覆盖对话头里的会话标识：同账号同会话 session 稳定派生、
// 不同账号不碰撞、每次请求 turn 唯一。
func TestOpenChatTextSessionStable(t *testing.T) {
	var mu sync.Mutex
	var captured []xhxChatCapture
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			mu.Lock()
			captured = append(captured, xhxChatCapture{
				SessionID: r.Header.Get("X-RACCOON-Session-ID"),
				TurnID:    r.Header.Get("X-RACCOON-Turn-ID"),
			})
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()
	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	newLocalAPI := func() *apiClient {
		api := newAPIClient("https://xiaohuanxiong.com", 10*time.Second)
		api.http = &http.Client{Transport: rewriteTransport{target: target}}
		return api
	}
	run := func(p *Provider, accountID, requestID string) {
		t.Helper()
		req := &model.ChatRequest{
			RequestID: requestID, ConversationID: "conv-1", Model: "m1", Stream: true,
			Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
		}
		stream, err := p.OpenChat(context.Background(), req, &model.AccountRef{ID: accountID})
		if err != nil {
			t.Fatalf("OpenChat %s: %v", accountID, err)
		}
		defer stream.Close()
		for {
			if _, err := stream.Next(context.Background()); err != nil {
				break
			}
		}
	}

	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	p.ApplyConfig(&config.Config{MasterKey: cfg.MasterKey})
	p.api = newLocalAPI()
	p.mu.Lock()
	p.conf.Origin = "https://xiaohuanxiong.com"
	p.mu.Unlock()
	ctx := context.Background()
	for _, accountID := range []string{"u1", "u2"} {
		if err := p.store.saveAccount(ctx, &Account{AccountID: accountID, AccessToken: "tok-" + accountID}); err != nil {
			t.Fatal(err)
		}
	}
	run(p, "u1", "req-a1")
	run(p, "u1", "req-a2")
	run(p, "u2", "req-b1")
	mu.Lock()
	seen := append([]xhxChatCapture(nil), captured...)
	mu.Unlock()
	if len(seen) != 3 {
		t.Fatalf("captured %d requests, want 3", len(seen))
	}
	if seen[0].SessionID != xhxSessionIDFor("u1", "conv-1") || seen[0].SessionID != seen[1].SessionID {
		t.Fatalf("u1 session must be stable per conversation: %q / %q / want %q", seen[0].SessionID, seen[1].SessionID, xhxSessionIDFor("u1", "conv-1"))
	}
	if seen[2].SessionID != xhxSessionIDFor("u2", "conv-1") || seen[2].SessionID == seen[0].SessionID {
		t.Fatalf("u2 session must differ from u1: %q / %q", seen[2].SessionID, seen[0].SessionID)
	}
	if seen[0].TurnID != xhxTurnIDFor("u1", "req-a1") || seen[1].TurnID != xhxTurnIDFor("u1", "req-a2") || seen[2].TurnID != xhxTurnIDFor("u2", "req-b1") {
		t.Fatalf("unexpected turn ids: %+v", seen)
	}
	if seen[0].TurnID == seen[1].TurnID || seen[0].TurnID == seen[2].TurnID || seen[1].TurnID == seen[2].TurnID {
		t.Fatalf("turn ids must be unique per request/account: %+v", seen)
	}

	// 关闭开关（默认配置）：会话标识同样按账号/会话稳定派生，不再退回每请求随机。
	captured = nil
	db2, cfg2 := adminTestStore(t)
	p2 := New(cfg2, db2).(*Provider)
	p2.api = newLocalAPI()
	p2.mu.Lock()
	p2.conf.Origin = "https://xiaohuanxiong.com"
	p2.mu.Unlock()
	if err := p2.store.saveAccount(ctx, &Account{AccountID: "u1", AccessToken: "tok-u1"}); err != nil {
		t.Fatal(err)
	}
	run(p2, "u1", "req-off-1")
	run(p2, "u1", "req-off-2")
	mu.Lock()
	offSeen := append([]xhxChatCapture(nil), captured...)
	mu.Unlock()
	if len(offSeen) != 2 {
		t.Fatalf("captured %d off requests, want 2", len(offSeen))
	}
	wantOff := xhxSessionIDFor("u1", "conv-1")
	if offSeen[0].SessionID != wantOff || offSeen[1].SessionID != wantOff {
		t.Fatalf("switch off must keep stable derived session id: %+v want %q", offSeen, wantOff)
	}
	if offSeen[0].TurnID != xhxTurnIDFor("u1", "req-off-1") || offSeen[1].TurnID != xhxTurnIDFor("u1", "req-off-2") {
		t.Fatalf("switch off turn ids must mix account: %+v", offSeen)
	}
}
