package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

func insertUsageTestKey(t *testing.T, db *store.DB, id, token string, quotaTokens, quotaRequests int64) {
	t.Helper()
	now := time.Now().Unix()
	if _, err := db.Write().Exec(`INSERT INTO api_keys(id,name,key_hash,scopes,allowed_ips,quota_tokens,quota_requests,used_tokens,used_requests,created_at,updated_at,expires_at,disabled)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, "test", security.HashToken(token), "chat,models", "127.0.0.1", quotaTokens, quotaRequests, 0, 0, now, now, now+3600, 0); err != nil {
		t.Fatalf("insert key: %v", err)
	}
}

func TestRecordUsageBatchAggregateAndCloseFlush(t *testing.T) {
	db := newTestDB(t)
	now := time.Now().Unix()
	if _, err := db.Write().Exec(`INSERT INTO api_keys(id,name,key_hash,scopes,allowed_ips,quota_tokens,quota_requests,used_tokens,used_requests,created_at,updated_at,expires_at,disabled)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, "k_batch", "test", security.HashToken("sk-batch"), "chat", "127.0.0.1", 0, 0, 0, 0, now, now, now+3600, 0); err != nil {
		t.Fatalf("insert key: %v", err)
	}
	g := New(testConfig(), db, nil, nil)
	for i := 0; i < 5; i++ {
		g.recordUsage(usageRecord{
			RequestID: "req_batch_" + string(rune('a'+i)), APIKeyID: "k_batch", AccountID: "a1", Model: "ide-x",
			Endpoint: "/v1/chat/completions", Status: 200, PromptTokens: 10, CompletionTokens: 5,
			CachedTokens: 2, FirstToken: 12, LatencyMS: 20, SourceIP: "127.0.0.1", Client: "api",
		})
	}
	// Close 必须同步刷完队列中尚未到 50ms 的记录。
	g.Close()
	var events, requests, errorsCount, prompt, completion, total, cached, ftTotal, ftCount int64
	if err := db.Read().QueryRow("SELECT COUNT(*), COALESCE(SUM(prompt_tokens),0), COALESCE(SUM(completion_tokens),0), COALESCE(SUM(total_tokens),0), COALESCE(SUM(cached_tokens),0), COALESCE(SUM(CASE WHEN first_token_ms > 0 THEN first_token_ms ELSE 0 END),0), COALESCE(SUM(CASE WHEN first_token_ms > 0 THEN 1 ELSE 0 END),0) FROM usage_events").Scan(&events, &prompt, &completion, &total, &cached, &ftTotal, &ftCount); err != nil {
		t.Fatalf("query usage_events: %v", err)
	}
	if events != 5 || prompt != 50 || completion != 25 || total != 75 || cached != 10 || ftTotal != 60 || ftCount != 5 {
		t.Fatalf("events=%d prompt=%d completion=%d total=%d cached=%d ft=%d/%d", events, prompt, completion, total, cached, ftTotal, ftCount)
	}
	if err := db.Read().QueryRow("SELECT requests, errors, prompt_tokens, completion_tokens, total_tokens, cached_tokens, first_token_total, first_token_count FROM usage_daily").Scan(&requests, &errorsCount, &prompt, &completion, &total, &cached, &ftTotal, &ftCount); err != nil {
		t.Fatalf("query usage_daily: %v", err)
	}
	if requests != 5 || errorsCount != 0 || prompt != 50 || completion != 25 || total != 75 || cached != 10 || ftTotal != 60 || ftCount != 5 {
		t.Fatalf("daily requests=%d errors=%d prompt=%d completion=%d total=%d cached=%d ft=%d/%d", requests, errorsCount, prompt, completion, total, cached, ftTotal, ftCount)
	}
	var usedTokens, usedRequests int64
	if err := db.Read().QueryRow("SELECT used_tokens, used_requests FROM api_keys WHERE id = 'k_batch'").Scan(&usedTokens, &usedRequests); err != nil {
		t.Fatalf("query api_keys: %v", err)
	}
	if usedTokens != 75 || usedRequests != 5 {
		t.Fatalf("used_tokens=%d used_requests=%d", usedTokens, usedRequests)
	}
}

func TestRecordUsageAfterCloseWritesSynchronously(t *testing.T) {
	db := newTestDB(t)
	g := New(testConfig(), db, nil, nil)
	g.Close()
	g.recordUsage(usageRecord{
		RequestID: "req_after_close", AccountID: "a1", Model: "ide-x",
		Endpoint: "/v1/chat/completions", Status: 200, PromptTokens: 3, CompletionTokens: 2,
	})
	row, err := queryRowMap(db.Read(), "SELECT total_tokens FROM usage_events WHERE request_id = 'req_after_close'")
	if err != nil || asInt64(row["total_tokens"]) != 5 {
		t.Fatalf("row=%v err=%v", row, err)
	}
	// 再次 Close 应为幂等空操作。
	g.Close()
}

func TestUsageWorkerRetriesWriteFailureAndClearsPending(t *testing.T) {
	db := newTestDB(t)
	insertUsageTestKey(t, db, "k_retry", "sk-retry", 0, 0)
	g := New(testConfig(), db, nil, nil)
	defer g.Close()

	var mu sync.Mutex
	attempts := 0
	g.usageWriteHook = func(records []usageRecord) error {
		mu.Lock()
		attempts++
		n := attempts
		mu.Unlock()
		if n <= 2 {
			return errors.New("injected write failure")
		}
		return g.writeUsageBatchDB(records, usageWriteTimeout)
	}
	g.recordUsage(usageRecord{
		RequestID: "req_retry", APIKeyID: "k_retry", AccountID: "a1", Model: "ide-x",
		Endpoint: "/v1/chat/completions", Status: 200, PromptTokens: 10, CompletionTokens: 5,
	})
	if tokens, reqs := g.pendingUsageFor("k_retry"); tokens != 15 || reqs != 1 {
		t.Fatalf("pending before commit tokens=%d requests=%d", tokens, reqs)
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		if tokens, reqs := g.pendingUsageFor("k_retry"); tokens == 0 && reqs == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pending usage was not cleared after successful retry")
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	gotAttempts := attempts
	mu.Unlock()
	if gotAttempts < 3 {
		t.Fatalf("attempts=%d want >=3", gotAttempts)
	}
	if g.metrics.UsageWriteFailures.Load() < 2 {
		t.Fatalf("usage write failures metric=%d", g.metrics.UsageWriteFailures.Load())
	}
	var events int64
	if err := db.Read().QueryRow("SELECT COUNT(*) FROM usage_events WHERE request_id = 'req_retry'").Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 1 {
		t.Fatalf("events=%d want 1", events)
	}
	var usedTokens, usedRequests int64
	if err := db.Read().QueryRow("SELECT used_tokens, used_requests FROM api_keys WHERE id = 'k_retry'").Scan(&usedTokens, &usedRequests); err != nil {
		t.Fatal(err)
	}
	if usedTokens != 15 || usedRequests != 1 {
		t.Fatalf("key usage tokens=%d requests=%d", usedTokens, usedRequests)
	}
}

func TestUsageUnboundedQueueCloseDrainsAll(t *testing.T) {
	db := newTestDB(t)
	insertUsageTestKey(t, db, "k_queue", "sk-queue", 0, 0)
	g := New(testConfig(), db, nil, nil)
	const total = 1500
	started := time.Now()
	for i := 0; i < total; i++ {
		g.recordUsage(usageRecord{
			RequestID: "req_queue_" + strconv.Itoa(i),
			APIKeyID:  "k_queue", AccountID: "a1", Model: "ide-x", Endpoint: "/v1/chat/completions",
			Status: 200, PromptTokens: 2, CompletionTokens: 1,
		})
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("recordUsage blocked for %v", elapsed)
	}
	g.Close()
	var events int64
	if err := db.Read().QueryRow("SELECT COUNT(*) FROM usage_events").Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != total {
		t.Fatalf("events=%d want %d", events, total)
	}
	if tokens, reqs := g.pendingUsageFor("k_queue"); tokens != 0 || reqs != 0 {
		t.Fatalf("pending after close tokens=%d requests=%d", tokens, reqs)
	}
	var usedTokens, usedRequests int64
	if err := db.Read().QueryRow("SELECT used_tokens, used_requests FROM api_keys WHERE id = 'k_queue'").Scan(&usedTokens, &usedRequests); err != nil {
		t.Fatal(err)
	}
	if usedTokens != total*3 || usedRequests != total {
		t.Fatalf("key usage tokens=%d requests=%d", usedTokens, usedRequests)
	}
}

func TestUsageCloseTimesOutOnPersistentFailure(t *testing.T) {
	oldTimeout := usageCloseTimeout
	usageCloseTimeout = 300 * time.Millisecond
	defer func() { usageCloseTimeout = oldTimeout }()

	db := newTestDB(t)
	insertUsageTestKey(t, db, "k_fail", "sk-fail", 0, 0)
	g := New(testConfig(), db, nil, nil)
	g.usageWriteHook = func([]usageRecord) error { return errors.New("persistent failure") }
	g.recordUsage(usageRecord{
		RequestID: "req_close_fail", APIKeyID: "k_fail", AccountID: "a1", Model: "ide-x",
		Endpoint: "/v1/chat/completions", Status: 200, PromptTokens: 3, CompletionTokens: 2,
	})
	start := time.Now()
	g.Close()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Close blocked for %v", elapsed)
	}
	if g.metrics.UsageWriteFailures.Load() == 0 {
		t.Fatal("expected write failure metric")
	}
	if g.metrics.UsageRecordsDropped.Load() != 1 {
		t.Fatalf("dropped=%d want 1", g.metrics.UsageRecordsDropped.Load())
	}
	if tokens, reqs := g.pendingUsageFor("k_fail"); tokens != 5 || reqs != 1 {
		t.Fatalf("failed pending should be retained tokens=%d requests=%d", tokens, reqs)
	}
}

func TestRecordUsageAfterDBClosedDoesNotPanic(t *testing.T) {
	db := newTestDB(t)
	g := New(testConfig(), db, nil, nil)
	g.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		g.recordUsage(usageRecord{
			RequestID: "req_after_db_close", APIKeyID: "k_closed", AccountID: "a1", Model: "ide-x",
			Endpoint: "/v1/chat/completions", Status: 200, PromptTokens: 1, CompletionTokens: 1,
		})
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("recordUsage blocked after db closed")
	}
}

func TestAuthorizeDBKeyIncludesPendingUsage(t *testing.T) {
	db := newTestDB(t)
	token := "sk-pending-quota"
	insertUsageTestKey(t, db, "k_pending", token, 101, 0)
	g := New(testConfig(), db, nil, nil)
	block := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(block) }) }
	defer g.Close()
	defer release()
	g.usageWriteHook = func(records []usageRecord) error {
		<-block
		return g.writeUsageBatchDB(records, usageWriteTimeout)
	}
	g.recordUsage(usageRecord{
		RequestID: "req_pending_1", APIKeyID: "k_pending", AccountID: "a1", Model: "ide-x",
		Endpoint: "/v1/chat/completions", Status: 200, TotalTokens: 100,
	})
	req := httptest.NewRequest("GET", "/v1/models", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("x-api-key", token)
	if _, apiErr := g.authorize(req); apiErr != nil {
		t.Fatalf("pending 100 < quota 101 should pass: %v", apiErr)
	}
	g.recordUsage(usageRecord{
		RequestID: "req_pending_2", APIKeyID: "k_pending", AccountID: "a1", Model: "ide-x",
		Endpoint: "/v1/chat/completions", Status: 200, TotalTokens: 2,
	})
	if tokens, reqs := g.pendingUsageFor("k_pending"); tokens != 102 || reqs != 2 {
		t.Fatalf("pending tokens=%d requests=%d", tokens, reqs)
	}
	if _, apiErr := g.authorize(req); apiErr == nil || apiErr.Status != http.StatusTooManyRequests {
		t.Fatalf("expected pending quota exceeded, got %v", apiErr)
	}
	release()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if tokens, reqs := g.pendingUsageFor("k_pending"); tokens == 0 && reqs == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pending usage not cleared after commit")
		}
		time.Sleep(20 * time.Millisecond)
	}
	var usedTokens, usedRequests int64
	if err := db.Read().QueryRow("SELECT used_tokens, used_requests FROM api_keys WHERE id = 'k_pending'").Scan(&usedTokens, &usedRequests); err != nil {
		t.Fatal(err)
	}
	if usedTokens != 102 || usedRequests != 2 {
		t.Fatalf("key usage tokens=%d requests=%d", usedTokens, usedRequests)
	}
}

func TestAttachBillingRetriesBeforeUsageRecorded(t *testing.T) {
	db := newTestDB(t)
	g := New(testConfig(), db, nil, nil)
	defer g.Close()
	start := time.Now()
	g.attachBilling(context.Background(), "req_attach_async", 3, 1.5, false)
	g.attachBilling(context.Background(), "req_attach_async", 3, 1.5, false)
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("attachBilling blocked caller for %v", elapsed)
	}
	g.recordUsage(usageRecord{
		RequestID: "req_attach_async", AccountID: "a1", Model: "ide-x",
		Endpoint: "/v1/chat/completions", Status: 200, PromptTokens: 10, CompletionTokens: 5,
	})
	deadline := time.Now().Add(3 * time.Second)
	for {
		row, err := queryRowMap(db.Read(), "SELECT cached_tokens, credits, billing_ok FROM usage_events WHERE request_id = 'req_attach_async'")
		daily, derr := queryRowMap(db.Read(), "SELECT COALESCE(SUM(credits),0) AS credits, COALESCE(SUM(cached_tokens),0) AS cached FROM usage_daily")
		if err == nil && derr == nil && row != nil && daily != nil &&
			asInt64(row["cached_tokens"]) == 3 && asFloat(row["credits"]) == 1.5 && asInt64(row["billing_ok"]) == 1 &&
			asFloat(daily["credits"]) == 1.5 && asInt64(daily["cached"]) == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("attach retry did not apply: row=%v err=%v daily=%v derr=%v", row, err, daily, derr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func insertUsageEventRow(t *testing.T, db *store.DB, requestID string, prompt int) {
	t.Helper()
	now := time.Now().Unix()
	if _, err := db.Write().Exec(`INSERT INTO usage_events(request_id, account_id, model, endpoint, status, prompt_tokens, completion_tokens, total_tokens, cached_tokens, credits, billing_ok, billing_type, created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		requestID, "a1", "ide-x", "/v1/chat/completions", 200, prompt, 5, prompt+5, 0, 0.0, 0, "unknown", now); err != nil {
		t.Fatalf("insert usage event: %v", err)
	}
}

func TestCloseStopsBackgroundBillingAndKeyUsage(t *testing.T) {
	oldSleep := billingSleep
	oldTimeout := attachBillingRetryTimeout
	oldInterval := attachBillingRetryInterval
	t.Cleanup(func() {
		billingSleep = oldSleep
		attachBillingRetryTimeout = oldTimeout
		attachBillingRetryInterval = oldInterval
	})

	cfg := testConfig()
	cfg.BillingWindowSeconds = 60
	cfg.BillingScanSeconds = 1
	db := newTestDB(t)
	insertUsageTestKey(t, db, "k_close", "sk-close", 0, 0)
	g := New(cfg, db, nil, nil)
	attachBillingRetryTimeout = 5 * time.Second
	attachBillingRetryInterval = 50 * time.Millisecond

	var mu sync.Mutex
	sleepCalls := 0
	entered := make(chan struct{}, 4)
	billingSleep = func(ctx context.Context, _ time.Duration) bool {
		mu.Lock()
		sleepCalls++
		mu.Unlock()
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return false
	}

	g.scheduleBilling(nil, "token", "sess", "req_sched_close", 10, 0, "a1", "ide-x")
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduleBilling did not start")
	}
	g.attachBilling(context.Background(), "req_retry_close", 1, 2.0, false)
	g.attachRetryMu.Lock()
	_, retryPending := g.attachRetrying["req_retry_close"]
	g.attachRetryMu.Unlock()
	if !retryPending {
		t.Fatal("attachBilling retry was not scheduled")
	}

	g.recordKeyUsage("k_close")
	deadline := time.Now().Add(2 * time.Second)
	for {
		var used int64
		if err := db.Read().QueryRow("SELECT used_requests FROM api_keys WHERE id = 'k_close'").Scan(&used); err == nil && used == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("recordKeyUsage did not run before close")
		}
		time.Sleep(20 * time.Millisecond)
	}

	start := time.Now()
	g.Close()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Close blocked for %v", elapsed)
	}
	if _, open := g.lifecycleContext(); open {
		t.Fatal("gateway still reports open after Close")
	}
	g.attachRetryMu.Lock()
	remainingRetries := len(g.attachRetrying)
	g.attachRetryMu.Unlock()
	if remainingRetries != 0 {
		t.Fatalf("retry map not cleaned after Close: %d", remainingRetries)
	}

	// Close 后的调用不应再启动后台任务或访问 DB。
	g.scheduleBilling(nil, "token", "sess", "req_sched_after", 10, 0, "a1", "ide-x")
	g.attachBilling(context.Background(), "req_retry_after", 1, 2.0, false)
	g.recordKeyUsage("k_close")
	time.Sleep(120 * time.Millisecond)
	mu.Lock()
	callsAfter := sleepCalls
	mu.Unlock()
	if callsAfter != 1 {
		t.Fatalf("scheduleBilling ran after Close: sleep calls=%d", callsAfter)
	}
	g.attachRetryMu.Lock()
	afterRetries := len(g.attachRetrying)
	g.attachRetryMu.Unlock()
	if afterRetries != 0 {
		t.Fatalf("attachBilling scheduled retry after Close: %d", afterRetries)
	}
	var used int64
	if err := db.Read().QueryRow("SELECT used_requests FROM api_keys WHERE id = 'k_close'").Scan(&used); err != nil || used != 1 {
		t.Fatalf("recordKeyUsage wrote after Close: used=%d err=%v", used, err)
	}

	secondStart := time.Now()
	g.Close()
	if elapsed := time.Since(secondStart); elapsed > time.Second {
		t.Fatalf("second Close blocked for %v", elapsed)
	}
}

func TestAttachBillingAfterCloseDoesNotTouchDB(t *testing.T) {
	db := newTestDB(t)
	insertUsageEventRow(t, db, "req_attach_closed", 10)
	insertUsageTestKey(t, db, "k_attach_closed", "sk-attach-closed", 0, 0)
	g := New(testConfig(), db, nil, nil)
	g.Close()

	g.attachBilling(context.Background(), "req_attach_closed", 4, 2.5, false)
	g.attachBilling(context.Background(), "req_attach_missing", 4, 2.5, false)
	g.recordKeyUsage("k_attach_closed")
	g.scheduleBilling(nil, "token", "sess", "req_attach_sched", 10, 0, "a1", "ide-x")
	time.Sleep(100 * time.Millisecond)

	row, err := queryRowMap(db.Read(), "SELECT cached_tokens, credits FROM usage_events WHERE request_id = 'req_attach_closed'")
	if err != nil || row == nil || asInt64(row["cached_tokens"]) != 0 || asFloat(row["credits"]) != 0 {
		t.Fatalf("attachBilling touched DB after Close: row=%v err=%v", row, err)
	}
	var used int64
	if err := db.Read().QueryRow("SELECT used_requests FROM api_keys WHERE id = 'k_attach_closed'").Scan(&used); err != nil || used != 0 {
		t.Fatalf("recordKeyUsage touched DB after Close: used=%d err=%v", used, err)
	}
	g.attachRetryMu.Lock()
	pending := len(g.attachRetrying)
	g.attachRetryMu.Unlock()
	if pending != 0 {
		t.Fatalf("retry goroutine scheduled after Close: %d", pending)
	}
}

func TestAttachBillingRetryUsesUpdatedParams(t *testing.T) {
	oldTimeout := attachBillingRetryTimeout
	oldInterval := attachBillingRetryInterval
	t.Cleanup(func() {
		attachBillingRetryTimeout = oldTimeout
		attachBillingRetryInterval = oldInterval
	})
	attachBillingRetryTimeout = 2 * time.Second
	attachBillingRetryInterval = 20 * time.Millisecond

	db := newTestDB(t)
	g := New(testConfig(), db, nil, nil)
	defer g.Close()

	g.attachBilling(context.Background(), "req_params", 1, 1.0, false)
	g.attachRetryMu.Lock()
	first := g.attachRetrying["req_params"]
	g.attachRetryMu.Unlock()
	if first == nil {
		t.Fatal("retry entry not scheduled")
	}
	g.attachBilling(context.Background(), "req_params", 3, 2.5, false)
	g.attachRetryMu.Lock()
	latest := g.attachRetrying["req_params"]
	count := len(g.attachRetrying)
	params := attachBillingParams{}
	if latest != nil {
		params = latest.params
	}
	g.attachRetryMu.Unlock()
	if latest != first || count != 1 || params.cachedTokens != 3 || params.credits != 2.5 || params.estimated {
		t.Fatalf("updated params not kept in place: first=%p latest=%p count=%d params=%+v", first, latest, count, params)
	}

	insertUsageEventRow(t, db, "req_params", 10)
	deadline := time.Now().Add(2 * time.Second)
	for {
		row, err := queryRowMap(db.Read(), "SELECT cached_tokens, credits, billing_ok FROM usage_events WHERE request_id = 'req_params'")
		if err == nil && row != nil && asInt64(row["cached_tokens"]) == 3 && asFloat(row["credits"]) == 2.5 && asInt64(row["billing_ok"]) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("updated params not applied: row=%v err=%v", row, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	var dailyCredits float64
	var dailyCached int64
	if err := db.Read().QueryRow("SELECT credits, cached_tokens FROM usage_daily").Scan(&dailyCredits, &dailyCached); err != nil {
		t.Fatal(err)
	}
	if dailyCredits != 2.5 || dailyCached != 3 {
		t.Fatalf("daily double applied: credits=%v cached=%d", dailyCredits, dailyCached)
	}
	deadline = time.Now().Add(time.Second)
	for {
		g.attachRetryMu.Lock()
		_, still := g.attachRetrying["req_params"]
		g.attachRetryMu.Unlock()
		if !still {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("retry entry not cleared after success")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAttachBillingStaleRetryDoesNotDeleteNewEntry(t *testing.T) {
	oldTimeout := attachBillingRetryTimeout
	oldInterval := attachBillingRetryInterval
	t.Cleanup(func() {
		attachBillingRetryTimeout = oldTimeout
		attachBillingRetryInterval = oldInterval
	})
	attachBillingRetryInterval = 20 * time.Millisecond

	db := newTestDB(t)
	g := New(testConfig(), db, nil, nil)
	defer g.Close()

	attachBillingRetryTimeout = 100 * time.Millisecond
	g.scheduleAttachBillingRetry(attachBillingParams{cachedTokens: 1, credits: 1.0}, "req_stale")
	attachBillingRetryTimeout = 3 * time.Second
	g.clearAttachBillingRetry("req_stale")
	g.scheduleAttachBillingRetry(attachBillingParams{cachedTokens: 7, credits: 3.5}, "req_stale")

	// 等待旧重试协程超时退出；旧逻辑会在退出时误删新条目。
	time.Sleep(250 * time.Millisecond)
	g.attachRetryMu.Lock()
	entry := g.attachRetrying["req_stale"]
	params := attachBillingParams{}
	if entry != nil {
		params = entry.params
	}
	g.attachRetryMu.Unlock()
	if entry == nil || params.cachedTokens != 7 || params.credits != 3.5 {
		t.Fatalf("new retry entry was removed by stale goroutine: entry=%v params=%+v", entry, params)
	}

	insertUsageEventRow(t, db, "req_stale", 10)
	deadline := time.Now().Add(2 * time.Second)
	for {
		row, err := queryRowMap(db.Read(), "SELECT cached_tokens, credits FROM usage_events WHERE request_id = 'req_stale'")
		if err == nil && row != nil && asInt64(row["cached_tokens"]) == 7 && asFloat(row["credits"]) == 3.5 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("new retry params not applied: row=%v err=%v", row, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func insertEstimateCatalog(t *testing.T, db *store.DB, now int64) {
	t.Helper()
	payload := `{"groups":{"ide":{"models":[{"config_name":"deepseek-x","usage_cost":2.0}]}}}`
	if _, err := db.Write().Exec(
		"INSERT INTO model_catalog_snapshot(scope,payload,fetched_at,account_id) VALUES(?,?,?,?)",
		"ide", payload, now, "a1"); err != nil {
		t.Fatalf("insert catalog: %v", err)
	}
}

func insertEstimateUsageEvent(t *testing.T, db *store.DB, requestID string, createdAt int64, cached int, credits float64, billingType string) {
	t.Helper()
	if _, err := db.Write().Exec(`INSERT INTO usage_events(request_id,account_id,model,endpoint,status,prompt_tokens,completion_tokens,total_tokens,cached_tokens,credits,billing_ok,billing_type,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		requestID, "a1", "ide-deepseek-x", "/v1/chat/completions", 200, 1000, 500, 1500, cached, credits, 0, billingType, createdAt); err != nil {
		t.Fatalf("insert usage event: %v", err)
	}
}

func TestEstimateStaleCreditsDoesNotOverwriteAttachedBilling(t *testing.T) {
	db := newTestDB(t)
	g := New(testConfig(), db, nil, nil)
	defer g.Close()
	now := time.Now().Unix()
	insertEstimateCatalog(t, db, now)
	created := now - 120
	insertEstimateUsageEvent(t, db, "req_stale_billed", created, 0, 0, "unknown")

	if err := g.applyBilling(context.Background(), "req_stale_billed", 50, 7.5, false); err != nil {
		t.Fatalf("applyBilling: %v", err)
	}
	if n := g.estimateStaleCredits(context.Background(), 60); n != 0 {
		t.Fatalf("estimateStaleCredits updated %d rows, want 0", n)
	}
	row, err := queryRowMap(db.Read(), "SELECT cached_tokens, credits, billing_ok, billing_type FROM usage_events WHERE request_id = 'req_stale_billed'")
	if err != nil {
		t.Fatal(err)
	}
	if asInt64(row["cached_tokens"]) != 50 || asFloat(row["credits"]) != 7.5 || asInt64(row["billing_ok"]) != 1 || asString(row["billing_type"]) != "bill" {
		t.Fatalf("attached billing overwritten: %+v", row)
	}
	daily, err := queryRowMap(db.Read(), "SELECT COALESCE(SUM(credits),0) AS credits, COALESCE(SUM(cached_tokens),0) AS cached FROM usage_daily")
	if err != nil {
		t.Fatal(err)
	}
	if asFloat(daily["credits"]) != 7.5 || asInt64(daily["cached"]) != 50 {
		t.Fatalf("daily duplicated: %+v", daily)
	}
}

func TestEstimateStaleCreditsOnlyAddsCachedDelta(t *testing.T) {
	db := newTestDB(t)
	g := New(testConfig(), db, nil, nil)
	defer g.Close()
	now := time.Now().Unix()
	insertEstimateCatalog(t, db, now)
	created := now - 120
	day := time.Unix(created, 0).Format("2006-01-02")
	insertEstimateUsageEvent(t, db, "req_stale_cached", created, 300, 0, "unknown")
	if _, err := db.Write().Exec("INSERT INTO usage_daily(day, requests, cached_tokens, credits, updated_at) VALUES(?,?,?,?,?)",
		day, 1, 300, 0.0, created); err != nil {
		t.Fatal(err)
	}
	if n := g.estimateStaleCredits(context.Background(), 60); n != 1 {
		t.Fatalf("estimateStaleCredits updated %d rows, want 1", n)
	}
	row, err := queryRowMap(db.Read(), "SELECT cached_tokens, credits, billing_type FROM usage_events WHERE request_id = 'req_stale_cached'")
	if err != nil {
		t.Fatal(err)
	}
	// 2.0 * (570*700 + 14*300 + 1600*500) * 1e-6 = 2.4064
	if asInt64(row["cached_tokens"]) != 300 || asString(row["billing_type"]) != "estimated" {
		t.Fatalf("row mismatch: %+v", row)
	}
	if got := asFloat(row["credits"]); got < 2.40 || got > 2.41 {
		t.Fatalf("credits=%v want ~2.4064", got)
	}
	daily, err := queryRowMap(db.Read(), "SELECT cached_tokens, credits FROM usage_daily WHERE day = ?", day)
	if err != nil {
		t.Fatal(err)
	}
	if asInt64(daily["cached_tokens"]) != 300 {
		t.Fatalf("existing cached_tokens double counted: %+v", daily)
	}
	if got := asFloat(daily["credits"]); got < 2.40 || got > 2.41 {
		t.Fatalf("daily credits=%v want ~2.4064", got)
	}
}

func TestEstimateStaleCreditsNoGhostDailyWhenUpdateMisses(t *testing.T) {
	db := newTestDB(t)
	g := New(testConfig(), db, nil, nil)
	defer g.Close()
	now := time.Now().Unix()
	insertEstimateCatalog(t, db, now)
	insertEstimateUsageEvent(t, db, "req_stale_gone", now-120, 0, 0, "unknown")
	// 模拟候选行读取后已不可更新（如被 attachBilling 抢改或被 trim 删除）。
	if _, err := db.Write().Exec("CREATE TRIGGER skip_stale_update BEFORE UPDATE ON usage_events " +
		"WHEN NEW.billing_type = 'estimated' BEGIN SELECT RAISE(IGNORE); END"); err != nil {
		t.Fatal(err)
	}
	if n := g.estimateStaleCredits(context.Background(), 60); n != 0 {
		t.Fatalf("estimateStaleCredits updated %d rows, want 0", n)
	}
	var dailyCount int
	if err := db.Read().QueryRow("SELECT COUNT(*) FROM usage_daily").Scan(&dailyCount); err != nil {
		t.Fatal(err)
	}
	if dailyCount != 0 {
		t.Fatalf("ghost usage_daily rows created: %d", dailyCount)
	}
	row, err := queryRowMap(db.Read(), "SELECT billing_type, credits FROM usage_events WHERE request_id = 'req_stale_gone'")
	if err != nil {
		t.Fatal(err)
	}
	if asString(row["billing_type"]) != "unknown" || asFloat(row["credits"]) != 0 {
		t.Fatalf("row changed unexpectedly: %+v", row)
	}
}

func TestTrimUsageEventsKeepsRecentUnknownAndTrimsSettled(t *testing.T) {
	db := newTestDB(t)
	g := New(testConfig(), db, nil, nil)
	defer g.Close()
	now := time.Now().Unix()
	tx, err := db.Write().Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO usage_events(request_id, billing_type, created_at) VALUES(?,?,?)`)
	if err != nil {
		t.Fatal(err)
	}
	// 近期 unknown 行（id 最小，落在已结算裁剪阈值之前）必须保留。
	if _, err := stmt.Exec("unknown_recent", "unknown", now); err != nil {
		t.Fatal(err)
	}
	// 超过账单窗口+安全余量的孤儿 unknown 行允许清理。
	if _, err := stmt.Exec("unknown_stale", "unknown", now-7200); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < usageEventLimit+50; i++ {
		if _, err := stmt.Exec("settled_"+strconv.Itoa(i), "bill", now); err != nil {
			t.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	g.trimUsageEvents()

	var settled, recentUnknown, staleUnknown int
	if err := db.Read().QueryRow("SELECT COUNT(*) FROM usage_events WHERE billing_type <> 'unknown'").Scan(&settled); err != nil {
		t.Fatal(err)
	}
	if err := db.Read().QueryRow("SELECT COUNT(*) FROM usage_events WHERE request_id = 'unknown_recent'").Scan(&recentUnknown); err != nil {
		t.Fatal(err)
	}
	if err := db.Read().QueryRow("SELECT COUNT(*) FROM usage_events WHERE request_id = 'unknown_stale'").Scan(&staleUnknown); err != nil {
		t.Fatal(err)
	}
	if settled != usageEventLimit {
		t.Fatalf("settled rows=%d want %d", settled, usageEventLimit)
	}
	if recentUnknown != 1 {
		t.Fatal("recent unknown row was trimmed")
	}
	if staleUnknown != 0 {
		t.Fatal("stale unknown row should be cleaned")
	}
}
