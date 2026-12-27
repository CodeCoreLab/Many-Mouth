package adminapi

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

// fakeRelayProvider 只实现 RelayProvider，不实现账号状态 / 积分余额的可选接口。
type fakeRelayProvider struct {
	id string
}

// fakeRelayStatsProvider 在基础能力之外实现账号状态与积分余额接口。
type fakeRelayStatsProvider struct {
	fakeRelayProvider
	summary      AccountStatusSummary
	balance      float64
	balanceKnown bool
}

var (
	_ RelayProvider         = (*fakeRelayProvider)(nil)
	_ RelayProvider         = (*fakeRelayStatsProvider)(nil)
	_ AccountStatusProvider = (*fakeRelayStatsProvider)(nil)
	_ CreditBalanceProvider = (*fakeRelayStatsProvider)(nil)
)

func (f *fakeRelayProvider) ID() string          { return f.id }
func (f *fakeRelayProvider) DisplayName() string { return "fake-" + f.id }

func (f *fakeRelayProvider) Capabilities() model.ProviderCapabilities {
	return model.ProviderCapabilities{}
}

func (f *fakeRelayProvider) Models(context.Context) ([]model.Model, error) { return nil, nil }

func (f *fakeRelayProvider) ConfigSnapshot() RelayConfig { return RelayConfig{} }

func (f *fakeRelayProvider) ApplyRelayConfig(RelayConfig) {}

func (f *fakeRelayStatsProvider) AccountStatusSummary(context.Context) AccountStatusSummary {
	return f.summary
}

func (f *fakeRelayStatsProvider) AvailableCredits(context.Context) (float64, bool) {
	return f.balance, f.balanceKnown
}

func newRelayTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// relayTestEvent 是一条用于测试的用量记录，全部取明显的假值。
type relayTestEvent struct {
	id, provider, endpoint, ip, key string
	status                          int64
	prompt, completion, cached      int64
	firstToken, latency             int64
	credits                         float64
	billed                          bool
	at                              time.Time
}

func insertRelayEvents(t *testing.T, db *store.DB, events ...relayTestEvent) {
	t.Helper()
	for _, ev := range events {
		billingType, billingOK := "unknown", 0
		if ev.billed {
			billingType, billingOK = "bill", 1
		}
		if _, err := db.Write().Exec(
			`INSERT INTO usage_events(request_id, api_key_id, provider, model, endpoint, status, prompt_tokens, completion_tokens,
				total_tokens, cached_tokens, credits, billing_ok, billing_type, first_token_ms, latency_ms, source_ip, error, created_at)
				VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			ev.id, ev.key, ev.provider, "fake-model", ev.endpoint, ev.status, ev.prompt, ev.completion,
			ev.prompt+ev.completion, ev.cached, ev.credits, billingOK, billingType, ev.firstToken, ev.latency, ev.ip, ev.errorText(),
			ev.at.Unix(),
		); err != nil {
			t.Fatalf("insert usage event %s: %v", ev.id, err)
		}
	}
}

func (ev relayTestEvent) errorText() string {
	if ev.status >= 400 {
		return "fake upstream error"
	}
	return ""
}

func relayTestGet(t *testing.T, h http.Handler, target string) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", target, rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode GET %s: %v", target, err)
	}
	return out
}

// relayTestValue 按路径取出嵌套字段，缺失时让测试失败。
func relayTestValue(t *testing.T, payload map[string]any, path ...string) any {
	t.Helper()
	var current any = payload
	for _, key := range path {
		node, ok := current.(map[string]any)
		if !ok {
			t.Fatalf("payload is not an object at %v: %v", path, payload)
		}
		if current, ok = node[key]; !ok {
			t.Fatalf("payload is missing %v: %v", path, payload)
		}
	}
	return current
}

func relayTestNumber(t *testing.T, payload map[string]any, path ...string) float64 {
	t.Helper()
	value, ok := relayTestValue(t, payload, path...).(float64)
	if !ok {
		t.Fatalf("payload %v = %#v, want a number", path, relayTestValue(t, payload, path...))
	}
	return value
}

func relayTestEqual(t *testing.T, got, want float64, path ...string) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Fatalf("%v = %v, want %v", path, got, want)
	}
}

func relayTestArray(t *testing.T, payload map[string]any, path ...string) []map[string]any {
	t.Helper()
	items, ok := relayTestValue(t, payload, path...).([]any)
	if !ok {
		t.Fatalf("payload %v = %#v, want an array", path, relayTestValue(t, payload, path...))
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("payload %v = %#v, want an array of objects", path, items)
		}
		out = append(out, entry)
	}
	return out
}

// relayTestToday 返回本地时间的今天零点；恰好跨在零点时跳过，避免日期归属随执行时刻漂移。
func relayTestToday(t *testing.T) time.Time {
	t.Helper()
	now := time.Now()
	if now.Hour() == 23 && now.Minute() == 59 || now.Hour() == 0 && now.Minute() == 0 {
		t.Skip("测试恰好跨在零点，跳过")
	}
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
}

// relayTestSum 按窗口汇总测试记录，作为接口返回值的独立预期。
type relayTestSum struct {
	requests     float64
	errors       float64
	tokens       float64
	prompt       float64
	completion   float64
	cached       float64
	credits      float64
	billed       float64
	billedPrompt float64
	billedCached float64
	firstTotal   float64
	firstCount   float64
}

func relayTestWindow(events []relayTestEvent, provider string, from, to time.Time) relayTestSum {
	var sum relayTestSum
	for _, ev := range events {
		if ev.provider != provider || ev.at.Before(from) || !ev.at.Before(to) {
			continue
		}
		sum.requests++
		if ev.status >= 400 {
			sum.errors++
		}
		sum.tokens += float64(ev.prompt + ev.completion)
		sum.prompt += float64(ev.prompt)
		sum.completion += float64(ev.completion)
		sum.cached += float64(ev.cached)
		sum.credits += ev.credits
		if ev.firstToken > 0 {
			sum.firstTotal += float64(ev.firstToken)
			sum.firstCount++
		}
		if ev.billed {
			sum.billed++
			sum.billedPrompt += float64(ev.prompt)
			sum.billedCached += float64(ev.cached)
		}
	}
	return sum
}

// relayTestCacheHitRate 是已结算请求的缓存命中百分比，保留两位小数。
func relayTestCacheHitRate(sum relayTestSum) float64 {
	if sum.billedPrompt == 0 {
		return 0
	}
	return math.Round(sum.billedCached/sum.billedPrompt*100*100) / 100
}

func relayTestCheckTotals(t *testing.T, out map[string]any, label string, want relayTestSum) {
	t.Helper()
	relayTestEqual(t, relayTestNumber(t, out, "totals", "requests"), want.requests, label, "requests")
	relayTestEqual(t, relayTestNumber(t, out, "totals", "prompt_tokens"), want.prompt, label, "prompt_tokens")
	relayTestEqual(t, relayTestNumber(t, out, "totals", "completion_tokens"), want.completion, label, "completion_tokens")
	relayTestEqual(t, relayTestNumber(t, out, "totals", "tokens"), want.tokens, label, "tokens")
	relayTestEqual(t, relayTestNumber(t, out, "totals", "credits"), want.credits, label, "credits")
}

func TestRelayMetricsAggregatesSelectedRange(t *testing.T) {
	db := newRelayTestDB(t)
	today := relayTestToday(t)
	noon := today.Add(12 * time.Hour)
	insertRelayEvents(t, db,
		relayTestEvent{id: "a-today", provider: "buddy", endpoint: "/v1/chat/completions", status: 200,
			prompt: 60, completion: 40, cached: 30, firstToken: 200, latency: 900, credits: 1.5, billed: true, at: noon},
		relayTestEvent{id: "b-today-error", provider: "buddy", endpoint: "/v1/chat/completions", status: 500,
			prompt: 10, completion: 0, firstToken: 0, latency: 50, at: noon.Add(time.Minute)},
		// 本地时间凌晨的记录：按本地时区归到今天，而不是按 UTC 归到昨天。
		relayTestEvent{id: "e-early-today", provider: "buddy", endpoint: "/v1/chat/completions", status: 200,
			prompt: 5, completion: 5, firstToken: 50, latency: 300, credits: 0.25, billed: true, at: today.Add(30 * time.Minute)},
		relayTestEvent{id: "c-two-days-ago", provider: "buddy", endpoint: "/v1/chat/completions", status: 200,
			prompt: 200, completion: 100, firstToken: 400, latency: 2000, credits: 2, billed: true, at: noon.AddDate(0, 0, -2)},
		relayTestEvent{id: "d-twenty-days-ago", provider: "buddy", endpoint: "/v1/chat/completions", status: 200,
			prompt: 1000, completion: 0, firstToken: 100, latency: 500, credits: 5, billed: true, at: noon.AddDate(0, 0, -20)},
		// 其他后端与早期未写 provider 的记录不能混入。
		relayTestEvent{id: "x-other-provider", provider: "xhx", endpoint: "/v1/chat/completions", status: 200,
			prompt: 999, completion: 0, at: noon},
		relayTestEvent{id: "l-legacy-no-provider", endpoint: "/v1/chat/completions", status: 200,
			prompt: 7, completion: 0, at: noon},
	)
	plain := &fakeRelayProvider{id: "buddy"}
	if _, ok := any(plain).(AccountStatusProvider); ok {
		t.Fatal("plain provider must not implement AccountStatusProvider")
	}
	if _, ok := any(plain).(CreditBalanceProvider); ok {
		t.Fatal("plain provider must not implement CreditBalanceProvider")
	}
	h := NewRelayHandler(plain, Deps{DB: db})

	for _, tc := range []struct {
		query    string
		rangeKey string
		days     int
		requests float64
		tokens   float64
		credits  float64
	}{
		{query: "range=7d", rangeKey: "7d", days: 7, requests: 4, tokens: 420, credits: 3.75},
		{query: "range=14d", rangeKey: "14d", days: 14, requests: 4, tokens: 420, credits: 3.75},
		{query: "range=30d", rangeKey: "30d", days: 30, requests: 5, tokens: 1420, credits: 8.75},
		// 无法识别的 range 回落到 14 天。
		{query: "range=bogus", rangeKey: "14d", days: 14, requests: 4, tokens: 420, credits: 3.75},
	} {
		out := relayTestGet(t, h, "/metrics?"+tc.query)
		if got := relayTestValue(t, out, "range"); got != tc.rangeKey {
			t.Fatalf("%s range = %v, want %q", tc.query, got, tc.rangeKey)
		}
		relayTestEqual(t, relayTestNumber(t, out, "range_days"), float64(tc.days), tc.query, "range_days")
		// usage 覆盖整个区间，而不是只统计今天。
		relayTestEqual(t, relayTestNumber(t, out, "usage", "requests"), tc.requests, tc.query, "usage.requests")
		relayTestEqual(t, relayTestNumber(t, out, "usage", "errors"), 1, tc.query, "usage.errors")
		relayTestEqual(t, relayTestNumber(t, out, "usage", "total_tokens"), tc.tokens, tc.query, "usage.total_tokens")
		relayTestEqual(t, relayTestNumber(t, out, "usage", "credits"), tc.credits, tc.query, "usage.credits")
		// today 仍只统计当天，含凌晨的那条。
		relayTestEqual(t, relayTestNumber(t, out, "today", "requests"), 3, tc.query, "today.requests")
		relayTestEqual(t, relayTestNumber(t, out, "today", "tokens"), 120, tc.query, "today.tokens")
		relayTestEqual(t, relayTestNumber(t, out, "today", "errors"), 1, tc.query, "today.errors")
		relayTestEqual(t, relayTestNumber(t, out, "today", "cached_tokens"), 30, tc.query, "today.cached_tokens")
		relayTestEqual(t, relayTestNumber(t, out, "today", "credits"), 1.75, tc.query, "today.credits")
		relayTestEqual(t, relayTestNumber(t, out, "credits", "used_today"), 1.75, tc.query, "credits.used_today")

		// 趋势长度跟随 range，并补齐没有数据的日期。
		trend := relayTestArray(t, out, "trend")
		if len(trend) != tc.days {
			t.Fatalf("%s trend has %d points, want %d", tc.query, len(trend), tc.days)
		}
		if got := trend[0]["day"]; got != today.AddDate(0, 0, -(tc.days-1)).Format("2006-01-02") {
			t.Fatalf("%s trend starts at %v", tc.query, got)
		}
		if trend[0]["requests"] != float64(0) {
			t.Fatalf("%s first day has %v requests, want 0", tc.query, trend[0]["requests"])
		}
		last := trend[len(trend)-1]
		if last["day"] != today.Format("2006-01-02") || last["requests"] != float64(3) || last["errors"] != float64(1) {
			t.Fatalf("%s today point = %v", tc.query, last)
		}
		twoDaysAgo := trend[len(trend)-3]
		if twoDaysAgo["day"] != today.AddDate(0, 0, -2).Format("2006-01-02") ||
			twoDaysAgo["requests"] != float64(1) || twoDaysAgo["total_tokens"] != float64(300) || twoDaysAgo["credits"] != float64(2) {
			t.Fatalf("%s two-days-ago point = %v", tc.query, twoDaysAgo)
		}

		// 未实现可选接口时保持默认值。
		for _, key := range []string{"total", "active", "cooldown", "expiring", "relogin", "disabled"} {
			relayTestEqual(t, relayTestNumber(t, out, "accounts", key), 0, "accounts."+key)
		}
		for _, key := range []string{"healthy_accounts", "cooldown_accounts", "relogin_accounts", "sticky_sessions"} {
			relayTestEqual(t, relayTestNumber(t, out, "upstream", key), 0, "upstream."+key)
		}
		if got := relayTestValue(t, out, "credits", "available"); got != nil {
			t.Fatalf("%s credits.available = %#v, want null", tc.query, got)
		}
		if got := relayTestValue(t, out, "credits", "supported"); got != false {
			t.Fatalf("%s credits.supported = %#v, want false", tc.query, got)
		}
	}

	out := relayTestGet(t, h, "/metrics?range=7d")
	relayTestEqual(t, relayTestNumber(t, out, "usage", "prompt_tokens"), 275, "usage.prompt_tokens")
	relayTestEqual(t, relayTestNumber(t, out, "usage", "completion_tokens"), 145, "usage.completion_tokens")
	relayTestEqual(t, relayTestNumber(t, out, "usage", "cached_tokens"), 30, "usage.cached_tokens")
	relayTestEqual(t, relayTestNumber(t, out, "usage", "billed_requests"), 3, "usage.billed_requests")
	// 缓存命中率只看已结算的请求：(30 + 0 + 0) / (60 + 200 + 5)。
	relayTestEqual(t, relayTestNumber(t, out, "usage", "cache_hit_rate"), 11.32, "usage.cache_hit_rate")
	// 平均首字只统计有首字耗时的请求：(200 + 400 + 50) / 3。
	relayTestEqual(t, relayTestNumber(t, out, "usage", "avg_first_token_ms"), 216.7, "usage.avg_first_token_ms")
	relayTestEqual(t, relayTestNumber(t, out, "usage", "success_rate"), 75, "usage.success_rate")
}

func TestRelayMetricsWithoutData(t *testing.T) {
	for _, deps := range []Deps{{DB: newRelayTestDB(t)}, {}} {
		out := relayTestGet(t, NewRelayHandler(&fakeRelayProvider{id: "buddy"}, deps), "/metrics?range=14d")
		// 没有数据时 trend 仍补齐 14 天且数值为 0，与 trae / xhx 一致。
		trend := relayTestArray(t, out, "trend")
		if len(trend) != 14 {
			t.Fatalf("trend has %d points, want 14", len(trend))
		}
		if trend[0]["requests"] != float64(0) || trend[len(trend)-1]["total_tokens"] != float64(0) {
			t.Fatalf("trend should be zero-filled, got first=%v last=%v", trend[0], trend[len(trend)-1])
		}
		relayTestEqual(t, relayTestNumber(t, out, "usage", "requests"), 0, "usage.requests")
		relayTestEqual(t, relayTestNumber(t, out, "usage", "avg_first_token_ms"), 0, "usage.avg_first_token_ms")
		relayTestEqual(t, relayTestNumber(t, out, "usage", "cache_hit_rate"), 0, "usage.cache_hit_rate")
		relayTestEqual(t, relayTestNumber(t, out, "usage", "success_rate"), 100, "usage.success_rate")
		relayTestEqual(t, relayTestNumber(t, out, "today", "requests"), 0, "today.requests")
	}
}

func TestRelayMetricsUsesOptionalProviders(t *testing.T) {
	db := newRelayTestDB(t)
	summary := AccountStatusSummary{Total: 9, Active: 5, Cooldown: 2, Expiring: 1, Relogin: 3, Disabled: 1}

	stats := &fakeRelayStatsProvider{fakeRelayProvider: fakeRelayProvider{id: "buddy"}, summary: summary, balance: 800.123456, balanceKnown: true}
	out := relayTestGet(t, NewRelayHandler(stats, Deps{DB: db}), "/metrics?range=7d")
	for key, want := range map[string]int64{"total": 9, "active": 5, "cooldown": 2, "expiring": 1, "relogin": 3, "disabled": 1} {
		relayTestEqual(t, relayTestNumber(t, out, "accounts", key), float64(want), "accounts."+key)
	}
	relayTestEqual(t, relayTestNumber(t, out, "upstream", "healthy_accounts"), 5, "upstream.healthy_accounts")
	relayTestEqual(t, relayTestNumber(t, out, "upstream", "cooldown_accounts"), 2, "upstream.cooldown_accounts")
	relayTestEqual(t, relayTestNumber(t, out, "upstream", "relogin_accounts"), 3, "upstream.relogin_accounts")
	if got := relayTestValue(t, out, "upstream", "status"); got != "healthy" {
		t.Fatalf("upstream.status = %v", got)
	}
	relayTestEqual(t, relayTestNumber(t, out, "credits", "available"), 800.1235, "credits.available")
	if got := relayTestValue(t, out, "credits", "supported"); got != true {
		t.Fatalf("credits.supported = %v, want true", got)
	}

	// 实现了接口但余额未知时返回 null。
	unknown := &fakeRelayStatsProvider{fakeRelayProvider: fakeRelayProvider{id: "buddy"}, balanceKnown: false}
	out = relayTestGet(t, NewRelayHandler(unknown, Deps{DB: db}), "/metrics")
	if got := relayTestValue(t, out, "credits", "available"); got != nil {
		t.Fatalf("credits.available = %#v, want null", got)
	}
	if got := relayTestValue(t, out, "credits", "supported"); got != true {
		t.Fatalf("credits.supported = %v, want true", got)
	}
}

func TestRelayUsageHistoryRanges(t *testing.T) {
	db := newRelayTestDB(t)
	today := relayTestToday(t)
	noon := today.Add(12 * time.Hour)
	monthStart := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.Local)
	events := []relayTestEvent{
		{id: "today", provider: "buddy", status: 200, prompt: 10, completion: 5, cached: 2, firstToken: 100, credits: 0.5, billed: true, at: noon},
		{id: "six-days", provider: "buddy", status: 200, prompt: 20, completion: 6, credits: 1, billed: true, at: noon.AddDate(0, 0, -6)},
		{id: "seven-days", provider: "buddy", status: 500, prompt: 30, completion: 7, firstToken: 250, at: noon.AddDate(0, 0, -7)},
		{id: "thirteen-days", provider: "buddy", status: 200, prompt: 40, completion: 8, firstToken: 300, at: noon.AddDate(0, 0, -13)},
		{id: "twenty-days", provider: "buddy", status: 200, prompt: 50, completion: 9, at: noon.AddDate(0, 0, -20)},
		// 本月 1 日零点的记录：week 不包含，month 一定包含。
		{id: "month-start", provider: "buddy", status: 200, prompt: 60, completion: 10, cached: 4, credits: 3, billed: true, at: monthStart},
		{id: "other-provider", provider: "xhx", status: 200, prompt: 800, completion: 80, at: noon},
	}
	insertRelayEvents(t, db, events...)
	h := NewRelayHandler(&fakeRelayProvider{id: "buddy"}, Deps{DB: db})

	// week 是自然周：从本周一到今天；7d 是最近 7 天。现有的 7d / 30d 与缺省 14 天保持不变。
	weekDay := int(today.Weekday())
	if weekDay == 0 {
		weekDay = 7
	}
	weekStart := today.AddDate(0, 0, -(weekDay - 1))
	for _, tc := range []struct {
		query    string
		rangeKey string
		start    time.Time
	}{
		{query: "range=week", rangeKey: "week", start: weekStart},
		{query: "range=7d", rangeKey: "7d", start: today.AddDate(0, 0, -6)},
		{query: "", rangeKey: "14d", start: today.AddDate(0, 0, -13)},
		{query: "range=30d", rangeKey: "30d", start: today.AddDate(0, 0, -29)},
		// month 是自然月：从本月 1 日到今天。
		{query: "range=month", rangeKey: "month", start: monthStart},
	} {
		out := relayTestGet(t, h, "/usage/history?"+tc.query)
		if got := relayTestValue(t, out, "range"); got != tc.rangeKey {
			t.Fatalf("%q range = %v, want %q", tc.query, got, tc.rangeKey)
		}
		if got := relayTestValue(t, out, "start"); got != tc.start.Format("2006-01-02") {
			t.Fatalf("%q start = %v, want %s", tc.query, got, tc.start.Format("2006-01-02"))
		}
		if got := relayTestValue(t, out, "end"); got != today.Format("2006-01-02") {
			t.Fatalf("%q end = %v, want today", tc.query, got)
		}
		series := relayTestArray(t, out, "series")
		if want := int(today.Sub(tc.start).Hours()/24) + 1; len(series) != want {
			t.Fatalf("%q series has %d points, want %d", tc.query, len(series), want)
		}
		if series[0]["date"] != tc.start.Format("2006-01-02") || series[len(series)-1]["date"] != today.Format("2006-01-02") {
			t.Fatalf("%q series runs %v .. %v", tc.query, series[0]["date"], series[len(series)-1]["date"])
		}
		want := relayTestWindow(events, "buddy", tc.start, today.AddDate(0, 0, 1))
		relayTestCheckTotals(t, out, tc.query, want)
		relayTestEqual(t, relayTestNumber(t, out, "totals", "errors"), want.errors, tc.query, "errors")
		relayTestEqual(t, relayTestNumber(t, out, "totals", "billed_count"), want.billed, tc.query, "billed_count")
		relayTestEqual(t, relayTestNumber(t, out, "totals", "billed_cached"), want.billedCached, tc.query, "billed_cached")
		relayTestEqual(t, relayTestNumber(t, out, "totals", "billed_prompt"), want.billedPrompt, tc.query, "billed_prompt")
		relayTestEqual(t, relayTestNumber(t, out, "totals", "first_token_total"), want.firstTotal, tc.query, "first_token_total")
		relayTestEqual(t, relayTestNumber(t, out, "totals", "first_token_count"), want.firstCount, tc.query, "first_token_count")
	}

	// 固定的抽样值，确认上面的预期不是空转：7d 恰好包含 today 与 six-days。
	out := relayTestGet(t, h, "/usage/history?range=7d")
	relayTestEqual(t, relayTestNumber(t, out, "totals", "requests"), 2, "7d totals.requests")
	relayTestEqual(t, relayTestNumber(t, out, "totals", "prompt_tokens"), 30, "7d totals.prompt_tokens")
	relayTestEqual(t, relayTestNumber(t, out, "totals", "completion_tokens"), 11, "7d totals.completion_tokens")
	relayTestEqual(t, relayTestNumber(t, out, "totals", "billed_count"), 2, "7d totals.billed_count")
	relayTestEqual(t, relayTestNumber(t, out, "totals", "first_token_total"), 100, "7d totals.first_token_total")
	month := relayTestGet(t, h, "/usage/history?range=month")
	if got := relayTestNumber(t, month, "totals", "requests"); got < 2 {
		t.Fatalf("month totals.requests = %v, want at least today and month-start", got)
	}
}

func TestRelayUsageHistoryWithoutData(t *testing.T) {
	out := relayTestGet(t, NewRelayHandler(&fakeRelayProvider{id: "buddy"}, Deps{DB: newRelayTestDB(t)}), "/usage/history?range=week")
	series := relayTestArray(t, out, "series")
	if len(series) == 0 || series[len(series)-1]["date"] != time.Now().Format("2006-01-02") {
		t.Fatalf("series = %v, want zero-filled days ending today", series)
	}
	if series[0]["requests"] != float64(0) || series[0]["tokens"] != float64(0) {
		t.Fatalf("series should be zero-filled, got %v", series[0])
	}
	relayTestEqual(t, relayTestNumber(t, out, "totals", "requests"), 0, "totals.requests")
	relayTestEqual(t, relayTestNumber(t, out, "totals", "prompt_tokens"), 0, "totals.prompt_tokens")
}

func TestRelayUsageTrendTotals(t *testing.T) {
	db := newRelayTestDB(t)
	cst := time.FixedZone("CST", 8*3600)
	now := time.Now().In(cst)
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, cst)
	yearStart := time.Date(now.Year(), 1, 1, 0, 0, 0, 0, cst)
	events := []relayTestEvent{
		// 本月 1 日的记录：一定落在本月，且对应的日期标签一定存在。
		{id: "m1", provider: "buddy", status: 200, prompt: 100, completion: 50, cached: 20, firstToken: 120, credits: 1.25, billed: true,
			at: monthStart.Add(30 * time.Minute)},
	}
	if now.Day() >= 2 {
		events = append(events,
			relayTestEvent{id: "m2", provider: "buddy", status: 200, prompt: 200, completion: 60, cached: 40, credits: 2, billed: true,
				at: monthStart.AddDate(0, 0, 1).Add(time.Hour)},
			relayTestEvent{id: "m3-error", provider: "buddy", status: 502, prompt: 30, completion: 0, credits: 0.5,
				at: monthStart.AddDate(0, 0, 1).Add(2 * time.Hour)},
		)
	}
	events = append(events,
		relayTestEvent{id: "last-month", provider: "buddy", status: 200, prompt: 400, completion: 400, credits: 4, billed: true,
			at: monthStart.AddDate(0, -1, 0).Add(time.Hour)},
		relayTestEvent{id: "last-year", provider: "buddy", status: 200, prompt: 1000, completion: 1000,
			at: time.Date(now.Year()-1, 6, 1, 0, 0, 0, 0, cst)},
		relayTestEvent{id: "other-provider", provider: "xhx", status: 200, prompt: 700, completion: 70,
			at: monthStart.Add(time.Hour)},
	)
	insertRelayEvents(t, db, events...)
	h := NewRelayHandler(&fakeRelayProvider{id: "buddy"}, Deps{DB: db})

	monthWant := relayTestWindow(events, "buddy", monthStart, monthStart.AddDate(0, 1, 0))
	month := relayTestGet(t, h, "/usage/trend?range=month")
	relayTestCheckTotals(t, month, "month", monthWant)
	relayTestEqual(t, relayTestNumber(t, month, "totals", "cached_tokens"), monthWant.cached, "month totals.cached_tokens")
	relayTestEqual(t, relayTestNumber(t, month, "totals", "billed_count"), monthWant.billed, "month totals.billed_count")
	relayTestEqual(t, relayTestNumber(t, month, "totals", "cache_hit_rate"), relayTestCacheHitRate(monthWant), "month totals.cache_hit_rate")
	series := relayTestArray(t, month, "series")
	if len(series) != now.Day() {
		t.Fatalf("month series has %d points, want %d", len(series), now.Day())
	}
	if got := series[0]["label"]; got != monthStart.Format("01-02") {
		t.Fatalf("month series starts at %v, want %s", got, monthStart.Format("01-02"))
	}
	// 每个分桶的输入 / 输出 token 是真实拆分，不再沿用总 token。
	if first := series[0]; first["prompt_tokens"] != float64(100) || first["completion_tokens"] != float64(50) || first["cached_tokens"] != float64(20) {
		t.Fatalf("first month point = %v", first)
	}
	if last := series[len(series)-1]; last["label"] != now.Format("01-02") {
		t.Fatalf("month series ends at %v, want today", last["label"])
	}
	// m1 一定落在本月：合计不能是零。
	relayTestEqual(t, relayTestNumber(t, month, "totals", "requests"), monthWant.requests, "month totals.requests")
	if monthWant.requests == 0 {
		t.Fatal("test setup must keep at least one event in the current month")
	}

	yearWant := relayTestWindow(events, "buddy", yearStart, yearStart.AddDate(1, 0, 0))
	year := relayTestGet(t, h, "/usage/trend?range=year")
	relayTestCheckTotals(t, year, "year", yearWant)
	relayTestEqual(t, relayTestNumber(t, year, "totals", "billed_count"), yearWant.billed, "year totals.billed_count")
	relayTestEqual(t, relayTestNumber(t, year, "totals", "cache_hit_rate"), relayTestCacheHitRate(yearWant), "year totals.cache_hit_rate")
	yearSeries := relayTestArray(t, year, "series")
	if len(yearSeries) != int(now.Month()) {
		t.Fatalf("year series has %d points, want %d", len(yearSeries), int(now.Month()))
	}
	if got := yearSeries[0]["label"]; got != yearStart.Format("2006-01") {
		t.Fatalf("year series starts at %v", got)
	}
	if got := yearSeries[len(yearSeries)-1]["label"]; got != now.Format("2006-01") {
		t.Fatalf("year series ends at %v, want the current month", got)
	}
}

func TestRelayUsageTrendWithoutData(t *testing.T) {
	db := newRelayTestDB(t)
	// 只有其他后端的数据时，该后端的趋势与合计都为空。
	insertRelayEvents(t, db, relayTestEvent{id: "x", provider: "xhx", status: 200, prompt: 5, completion: 5, at: time.Now()})
	out := relayTestGet(t, NewRelayHandler(&fakeRelayProvider{id: "buddy"}, Deps{DB: db}), "/usage/trend?range=year")
	series := relayTestArray(t, out, "series")
	cstNow := time.Now().In(time.FixedZone("CST", 8*3600))
	if len(series) != int(cstNow.Month()) || series[0]["tokens"] != float64(0) {
		t.Fatalf("series = %v, want zero-filled months up to now", series)
	}
	relayTestEqual(t, relayTestNumber(t, out, "totals", "requests"), 0, "totals.requests")
	relayTestEqual(t, relayTestNumber(t, out, "totals", "tokens"), 0, "totals.tokens")
	relayTestEqual(t, relayTestNumber(t, out, "totals", "prompt_tokens"), 0, "totals.prompt_tokens")
}
