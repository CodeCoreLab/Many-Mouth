package trae

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

func channelHintOf(stream model.ChatStream) string {
	if hs, ok := stream.(interface{ ChannelHint() string }); ok {
		return hs.ChannelHint()
	}
	return ""
}

// V5 首事件迟到后回退 V3 原生成功时，ChannelHint 必须保留 v3，避免网关按文本账单覆盖。
func TestV5DelayedFallbackToV3KeepsV3Hint(t *testing.T) {
	var v5Hits, v3Hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch {
		case strings.Contains(r.URL.Path, "/api/agent/v5/generate"):
			v5Hits.Add(1)
			time.Sleep(500 * time.Millisecond)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: error\ndata: {\"code\":\"4001\",\"message\":\"invalid parameter\"}\n\n")
		case strings.Contains(r.URL.Path, "/api/agent/v5/stop"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"code":0}`)
		case strings.Contains(r.URL.Path, "/api/agent/v3/"):
			v3Hits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: text_delta\ndata: {\"delta\":\"v3-fallback-ok\"}\n\nevent: done\ndata: {}\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{
		ModelGateway: server.URL, UsageAPIHost: server.URL, NativeTools: true, NativeV5: true,
		NativeV5SkipCompaction: true, NativeRetries: 0,
	}, db)
	p.billing = nil
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	rec := addTestAccount(t, p, "user-v5-v3-hint", time.Now().Unix()+3600)
	insertTestCatalog(t, p, "m1")
	tool := model.Tool{Type: "function", Function: model.ToolFunctionDefinition{
		Name: "echo", Parameters: []byte(`{"type":"object","properties":{}}`),
	}}
	req := &model.ChatRequest{
		RequestID: "req-v5-v3-hint", ConversationID: "conv-v5-v3-hint", Model: "ide-m1", Stream: true,
		Tools:    []model.Tool{tool},
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
	}
	acct := &model.AccountRef{ID: rec.ID, Provider: "trae", UserID: rec.UserID}
	stream, err := p.OpenChat(ctx, req, acct)
	if err != nil {
		t.Fatalf("OpenChat: %v", err)
	}
	if hint := channelHintOf(stream); hint != "v5" {
		t.Fatalf("channel hint before delayed fallback = %q, want v5", hint)
	}
	text := drainTestStream(t, ctx, stream)
	if hint := channelHintOf(stream); hint != "v3" {
		t.Fatalf("channel hint after V5->V3 fallback = %q, want v3", hint)
	}
	if !strings.Contains(text, "v3-fallback-ok") {
		t.Fatalf("text = %q, want v3-fallback-ok", text)
	}
	if v5Hits.Load() != 1 || v3Hits.Load() != 1 {
		t.Fatalf("v5Hits=%d v3Hits=%d, want 1/1", v5Hits.Load(), v3Hits.Load())
	}
}

func TestProviderDynamicResponseHeaderTimeout(t *testing.T) {
	p := newTestProvider(t, &config.Config{FirstTokenTimeout: 120}, nil)
	dt, ok := p.client.Transport.(*upstream.DynamicTransport)
	if !ok {
		t.Fatalf("provider transport = %T, want *upstream.DynamicTransport", p.client.Transport)
	}
	if got, want := dt.ResponseHeaderTimeout(), upstream.ResponseHeaderTimeoutForFirstToken(120); got != want {
		t.Fatalf("timeout = %v, want %v", got, want)
	}
	if dt.ResponseHeaderTimeout() <= 120*time.Second {
		t.Fatalf("timeout = %v, want > 120s safe margin", dt.ResponseHeaderTimeout())
	}
	p.ApplyConfig(&config.Config{FirstTokenTimeout: 300})
	if got, want := dt.ResponseHeaderTimeout(), upstream.ResponseHeaderTimeoutForFirstToken(300); got != want {
		t.Fatalf("timeout after update = %v, want %v", got, want)
	}
	p.ApplyConfig(&config.Config{})
	if got := dt.ResponseHeaderTimeout(); got != 60*time.Second {
		t.Fatalf("timeout with unset config = %v, want 60s", got)
	}
}

func TestProviderBillingRetryAfterUsageEventInserted(t *testing.T) {
	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{}, db)
	p.billing = nil
	// 模拟 billing inject 先于 usage_events 落库（网关异步记录用量）。
	p.attachBillingWithRetry("req-late", 30, 1.5, false)
	time.Sleep(20 * time.Millisecond)
	ctx := context.Background()
	now := time.Now().Unix()
	day := time.Now().Format("2006-01-02")
	if _, err := db.Write().ExecContext(ctx,
		"INSERT INTO usage_events(request_id, account_id, prompt_tokens, cached_tokens, credits, billing_ok, billing_type, created_at) VALUES(?,?,?,?,?,?,?,?)",
		"req-late", "acct-late", 100, 0, 0, 0, "unknown", now); err != nil {
		t.Fatalf("insert usage: %v", err)
	}
	if _, err := db.Write().ExecContext(ctx,
		"INSERT INTO credit_balance(account_id, balance, spent, updated_at) VALUES(?,?,?,?)",
		"acct-late", 100.0, 0.0, now); err != nil {
		t.Fatalf("insert balance: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	var cached int
	var credits float64
	var billingOK int
	var billingType string
	for {
		err := db.Read().QueryRowContext(ctx,
			"SELECT cached_tokens, credits, billing_ok, billing_type FROM usage_events WHERE request_id = ?", "req-late",
		).Scan(&cached, &credits, &billingOK, &billingType)
		if err == nil && cached == 30 && math.Abs(credits-1.5) < 1e-9 && billingOK == 1 && billingType == "bill" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("billing retry did not apply: cached=%d credits=%v ok=%d type=%s err=%v", cached, credits, billingOK, billingType, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	var dailyCredits, billedCached float64
	var billedPrompt, billedCount int
	if err := db.Read().QueryRowContext(ctx,
		"SELECT credits, billed_cached, billed_prompt, billed_count FROM usage_daily WHERE day = ?", day,
	).Scan(&dailyCredits, &billedCached, &billedPrompt, &billedCount); err != nil {
		t.Fatalf("read daily: %v", err)
	}
	if math.Abs(dailyCredits-1.5) > 1e-9 || billedCached != 30 || billedPrompt != 100 || billedCount != 1 {
		t.Fatalf("daily = credits %v cached %v prompt %d count %d", dailyCredits, billedCached, billedPrompt, billedCount)
	}
	var spent float64
	if err := db.Read().QueryRowContext(ctx, "SELECT spent FROM credit_balance WHERE account_id = ?", "acct-late").Scan(&spent); err != nil {
		t.Fatalf("read spent: %v", err)
	}
	if math.Abs(spent-1.5) > 1e-9 {
		t.Fatalf("spent = %v, want 1.5", spent)
	}
	// 后续注入仍保持幂等 delta 更新。
	p.attachBillingWithRetry("req-late", 40, 2.0, false)
	if err := db.Read().QueryRowContext(ctx,
		"SELECT credits, billed_cached, billed_prompt, billed_count FROM usage_daily WHERE day = ?", day,
	).Scan(&dailyCredits, &billedCached, &billedPrompt, &billedCount); err != nil {
		t.Fatalf("read daily 2: %v", err)
	}
	if math.Abs(dailyCredits-2.0) > 1e-9 || billedCached != 40 || billedPrompt != 100 || billedCount != 1 {
		t.Fatalf("daily2 = credits %v cached %v prompt %d count %d", dailyCredits, billedCached, billedPrompt, billedCount)
	}
}

func TestProviderBillingRetryStopsOnClose(t *testing.T) {
	db := newTestDB(t)
	p := NewProvider(&config.Config{}, db)
	p.billing = nil
	p.attachBillingWithRetry("req-close", 10, 1.0, false)
	time.Sleep(20 * time.Millisecond)
	p.Close()
	ctx := context.Background()
	now := time.Now().Unix()
	if _, err := db.Write().ExecContext(ctx,
		"INSERT INTO usage_events(request_id, account_id, prompt_tokens, cached_tokens, credits, billing_ok, billing_type, created_at) VALUES(?,?,?,?,?,?,?,?)",
		"req-close", "acct-close", 100, 0, 0, 0, "unknown", now); err != nil {
		t.Fatalf("insert usage: %v", err)
	}
	time.Sleep(250 * time.Millisecond)
	var cached int
	if err := db.Read().QueryRowContext(ctx, "SELECT cached_tokens FROM usage_events WHERE request_id = ?", "req-close").Scan(&cached); err != nil {
		t.Fatalf("read usage: %v", err)
	}
	if cached != 0 {
		t.Fatalf("cached_tokens = %d after Close, want 0 (retry worker stopped)", cached)
	}
}
