package adminapi

import (
	"context"
	"database/sql"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
)

// AccountStatusSummary 是后端账号池的状态汇总，字段与 /metrics 响应的 accounts 区块一一对应。
// Relogin 含需要重新登录、凭据失效或被上游风控限制等无法自动恢复的账号；
// Expiring 是登录态即将过期、需要尽快处理的账号数。
type AccountStatusSummary struct {
	Total    int64
	Active   int64
	Cooldown int64
	Expiring int64
	Relogin  int64
	Disabled int64
}

// AccountStatusProvider 由带账号池的后端可选实现：返回账号状态汇总。
type AccountStatusProvider interface {
	AccountStatusSummary(ctx context.Context) AccountStatusSummary
}

// CreditBalanceProvider 由支持积分余额的后端可选实现：返回当前可用积分。
// ok 为 false 表示余额未知（存储未就绪或尚未同步），接口返回 null。
type CreditBalanceProvider interface {
	AvailableCredits(ctx context.Context) (available float64, ok bool)
}

// StickySessionProvider 由带会话粘性的后端可选实现：返回当前有效的粘性会话数。
type StickySessionProvider interface {
	StickySessionCount(ctx context.Context) int64
}

// handleRelayCompat 为 relay 后端提供与 Trae 页面兼容的只读/占位接口，
// 让三个后端共用同一套前端布局。
func handleRelayCompat(w http.ResponseWriter, r *http.Request, p RelayProvider, deps Deps) bool {
	path := strings.TrimSuffix(r.URL.Path, "/")
	if path == "" {
		path = "/"
	}
	switch {
	case path == "/metrics":
		handleRelayMetrics(w, r, p, deps)
		return true
	case path == "/credits":
		if r.Method == http.MethodPost {
			WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "refreshing": false})
			return true
		}
		WriteJSON(w, http.StatusOK, map[string]any{"supported": false, "available": nil, "today_used": 0, "week_net": 0, "month_net": 0, "entries": []any{}, "accounts": []any{}})
		return true
	case path == "/credits/history":
		handleRelayCreditsHistory(w, r, p, deps)
		return true
	case path == "/usage/history":
		handleRelayUsageHistory(w, r, p, deps)
		return true
	case path == "/usage/trend":
		handleRelayUsageTrend(w, r, p, deps)
		return true
	case path == "/accounts" || strings.HasPrefix(path, "/accounts/"):
		WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": []any{}, "account": nil, "device": nil, "items": []any{}, "total": 0, "limit": 50, "offset": 0, "counts": map[string]int{"total": 0, "disabled": 0, "cooling": 0, "ready": 0, "password_saved": 0}})
		return true
	case path == "/pools":
		WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "pools": []any{}})
		return true
	case path == "/settings":
		handleRelaySettingsCompat(w, r, p, deps)
		return true
	case path == "/maintenance":
		WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "stagger_seconds": 0, "jitter_seconds": 0, "token_refresh_margin_hours": 0,
			"keepalive_time": "", "credit_refresh_times": []any{}, "catalog_refresh_time": "",
			"catalog_account": nil, "invalid_times": map[string]any{},
			"safety":    map[string]any{"next_run": 0, "last": nil},
			"jobs":      map[string]any{"catalogs": map[string]any{"next_run": nil, "running": false, "progress": nil, "last": nil}},
			"endpoints": map[string]any{"native": 0, "legacy": 0, "unknown": 0},
		})
		return true
	case path == "/checkin/auto":
		WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "enabled": false, "auto": false, "time": ""})
		return true
	case path == "/checkin/today":
		WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": []any{}})
		return true
	}
	return false
}

func handleRelaySettingsCompat(w http.ResponseWriter, r *http.Request, p RelayProvider, deps Deps) {
	cfg := p.ConfigSnapshot()
	settings := map[string]any{
		"version": "0.1", "reasoning_as_content": true, "strict_tool_args": false,
		"native_early_tool_header": false, "global_ide": false, "prewarm_catalogs": false,
		"fingerprint_clean": true, "dialog_egress_sanitize": true, "native_tools": false, "native_v5": false,
		"prefer_expiring_credits": false, "refresh_device_info": false, "token_refresh_enabled": false,
		"models_list_ide": true, "models_list_solo": true, "models_list_remote": false, "models_list_work": false,
		"max_concurrency": 0, "billing_scan_seconds": 0, "model_catalog_ttl": 0, "refresh_interval": 0,
		"checkin_auto": false, "checkin_auto_time": "", "checkin_ungrouped": false,
	}
	if r.Method == http.MethodPatch || r.Method == http.MethodPost || r.Method == http.MethodPut {
		WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "settings": settings, "raw": settings})
		return
	}
	if r.Method != http.MethodGet {
		WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "settings": settings, "raw": settings, "provider": p.ID(), "config": map[string]any{"base_url": cfg.BaseURL}})
}

// relayMetricsRange 解析 /metrics 的 range（7d / 14d / 30d），缺省或无法识别时按 14 天。
func relayMetricsRange(raw string) (string, int) {
	switch key := strings.ToLower(strings.TrimSpace(raw)); key {
	case "7d":
		return key, 7
	case "30d":
		return key, 30
	default:
		return "14d", 14
	}
}

// relayDayLabels 生成 start 到 end（均含）之间每一天的日期标签。
func relayDayLabels(start, end time.Time) []string {
	labels := make([]string, 0, 32)
	for day := start; !day.After(end); day = day.AddDate(0, 0, 1) {
		labels = append(labels, day.Format("2006-01-02"))
	}
	return labels
}

// relayUsageBucket 是一个时间分桶（按天或按月）的用量汇总。
type relayUsageBucket struct {
	Requests, Errors, Tokens, Prompt, Completion, Cached int64
	BilledCount, BilledPrompt, BilledCached              int64
	FirstTotal, FirstCount                               int64
	Credits                                              float64
}

func (b *relayUsageBucket) add(other *relayUsageBucket) {
	if other == nil {
		return
	}
	b.Requests += other.Requests
	b.Errors += other.Errors
	b.Tokens += other.Tokens
	b.Prompt += other.Prompt
	b.Completion += other.Completion
	b.Cached += other.Cached
	b.BilledCount += other.BilledCount
	b.BilledPrompt += other.BilledPrompt
	b.BilledCached += other.BilledCached
	b.FirstTotal += other.FirstTotal
	b.FirstCount += other.FirstCount
	b.Credits += other.Credits
}

// relayBucketAt 返回指定标签的汇总，没有数据时返回零值。
func relayBucketAt(buckets map[string]*relayUsageBucket, key string) *relayUsageBucket {
	if item := buckets[key]; item != nil {
		return item
	}
	return &relayUsageBucket{}
}

// 分桶表达式是固定字面量，不接收外部输入。
const (
	// relayBucketLocalDay 按服务器本地时区的自然日分桶，与 /metrics、/usage/history 的日期标签一致。
	relayBucketLocalDay = "strftime('%Y-%m-%d', created_at, 'unixepoch', 'localtime')"
	// relayBucketCSTDay / relayBucketCSTMonth 按北京时间（UTC+8）分桶，/usage/trend 使用。
	relayBucketCSTDay   = "strftime('%m-%d', created_at + 28800, 'unixepoch')"
	relayBucketCSTMonth = "strftime('%Y-%m', created_at + 28800, 'unixepoch')"
)

// relayUsageBuckets 按给定表达式分桶，汇总 since（含）到 until（不含，0 表示不限）之间
// 该后端的用量；按 provider 过滤，兼容早期未写 provider 的记录。
func relayUsageBuckets(db *sql.DB, providerID string, since, until int64, bucket string) map[string]*relayUsageBucket {
	out := map[string]*relayUsageBucket{}
	if db == nil {
		return out
	}
	query := "SELECT " + bucket + " AS bucket_key, COUNT(*) AS requests, " +
		"COALESCE(SUM(CASE WHEN status >= 400 THEN 1 ELSE 0 END),0) AS errors, " +
		"COALESCE(SUM(total_tokens),0) AS tokens, COALESCE(SUM(prompt_tokens),0) AS prompt, " +
		"COALESCE(SUM(completion_tokens),0) AS completion, COALESCE(SUM(cached_tokens),0) AS cached, " +
		"COALESCE(SUM(credits),0) AS credits, " +
		"COALESCE(SUM(CASE WHEN billing_ok <> 0 THEN 1 ELSE 0 END),0) AS billed_count, " +
		"COALESCE(SUM(CASE WHEN billing_ok <> 0 THEN prompt_tokens ELSE 0 END),0) AS billed_prompt, " +
		"COALESCE(SUM(CASE WHEN billing_ok <> 0 THEN cached_tokens ELSE 0 END),0) AS billed_cached, " +
		"COALESCE(SUM(CASE WHEN first_token_ms > 0 THEN first_token_ms ELSE 0 END),0) AS first_total, " +
		"COALESCE(SUM(CASE WHEN first_token_ms > 0 THEN 1 ELSE 0 END),0) AS first_count " +
		"FROM usage_events WHERE COALESCE(NULLIF(provider,''),'trae') = ? AND created_at >= ?"
	args := []any{providerID, since}
	if until > 0 {
		query += " AND created_at < ?"
		args = append(args, until)
	}
	rows, err := relayQueryRows(db, query+" GROUP BY bucket_key", args...)
	if err != nil {
		return out
	}
	for _, row := range rows {
		key := relayStr(row["bucket_key"])
		if key == "" {
			continue
		}
		out[key] = &relayUsageBucket{
			Requests: relayInt(row["requests"]), Errors: relayInt(row["errors"]),
			Tokens: relayInt(row["tokens"]), Prompt: relayInt(row["prompt"]),
			Completion: relayInt(row["completion"]), Cached: relayInt(row["cached"]),
			BilledCount: relayInt(row["billed_count"]), BilledPrompt: relayInt(row["billed_prompt"]),
			BilledCached: relayInt(row["billed_cached"]), FirstTotal: relayInt(row["first_total"]),
			FirstCount: relayInt(row["first_count"]), Credits: relayRound(relayFloat(row["credits"]), 4),
		}
	}
	return out
}

// relayRound 把浮点数四舍五入到指定小数位。
func relayRound(value float64, digits int) float64 {
	scale := 1.0
	for i := 0; i < digits; i++ {
		scale *= 10
	}
	return math.Round(value*scale) / scale
}

func relayPercent(part, total int64, digits int) float64 {
	if total <= 0 {
		return 0
	}
	return relayRound(float64(part)/float64(total)*100, digits)
}

// handleRelayMetrics 返回仪表盘指标：usage 与 trend 覆盖 range 指定的天数，
// 账号状态与可用积分来自后端可选实现的 AccountStatusProvider / CreditBalanceProvider，
// 未实现时保持零值。
func handleRelayMetrics(w http.ResponseWriter, r *http.Request, p RelayProvider, deps Deps) {
	now := time.Now()
	rangeKey, days := relayMetricsRange(r.URL.Query().Get("range"))
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	rangeStart := todayStart.AddDate(0, 0, -(days - 1))
	labels := relayDayLabels(rangeStart, todayStart)
	byDay := map[string]*relayUsageBucket{}
	if deps.DB != nil && deps.DB.Read() != nil {
		byDay = relayUsageBuckets(deps.DB.Read(), p.ID(), rangeStart.Unix(), 0, relayBucketLocalDay)
	}
	var usage, today relayUsageBucket
	for _, label := range labels {
		usage.add(byDay[label])
	}
	today.add(byDay[labels[len(labels)-1]])
	// 固定补齐区间内每一天（没有数据时补 0），与 trae / xhx 一致，前端始终画出 0 线。
	trend := make([]map[string]any, 0, len(labels))
	for _, label := range labels {
		item := relayBucketAt(byDay, label)
		trend = append(trend, map[string]any{
			"day": label, "requests": item.Requests, "errors": item.Errors, "total_tokens": item.Tokens,
			"prompt_tokens": item.Prompt, "completion_tokens": item.Completion, "cached_tokens": item.Cached,
			"credits": relayRound(item.Credits, 4),
		})
	}

	accounts := map[string]any{"total": int64(0), "active": int64(0), "cooldown": int64(0), "expiring": int64(0), "relogin": int64(0), "disabled": int64(0)}
	upstream := map[string]any{"status": "healthy", "healthy_accounts": int64(0), "cooldown_accounts": int64(0), "relogin_accounts": int64(0), "sticky_sessions": int64(0), "redis_mode": "noop"}
	if source, ok := p.(AccountStatusProvider); ok {
		summary := source.AccountStatusSummary(r.Context())
		accounts = map[string]any{
			"total": summary.Total, "active": summary.Active, "cooldown": summary.Cooldown,
			"expiring": summary.Expiring, "relogin": summary.Relogin, "disabled": summary.Disabled,
		}
		upstream["healthy_accounts"], upstream["cooldown_accounts"], upstream["relogin_accounts"] = summary.Active, summary.Cooldown, summary.Relogin
		if summary.Total > 0 && summary.Active == 0 {
			upstream["status"] = "unhealthy"
		}
	}
	if source, ok := p.(StickySessionProvider); ok {
		upstream["sticky_sessions"] = source.StickySessionCount(r.Context())
	}
	var available any
	supported := false
	if source, ok := p.(CreditBalanceProvider); ok {
		supported = true
		if value, known := source.AvailableCredits(r.Context()); known {
			available = relayRound(value, 4)
		}
	}
	// 平均首字只统计有首字耗时的请求；没有请求时成功率按 100% 显示，与 trae / xhx 一致。
	avgFirstToken := 0.0
	if usage.FirstCount > 0 {
		avgFirstToken = relayRound(float64(usage.FirstTotal)/float64(usage.FirstCount), 1)
	}
	successRate := 100.0
	if usage.Requests > 0 {
		successRate = relayRound(float64(usage.Requests-usage.Errors)/float64(usage.Requests)*100, 2)
	}

	WriteJSON(w, http.StatusOK, map[string]any{
		"range": rangeKey, "range_days": days, "generated_at": now.Unix(),
		"accounts": accounts,
		"usage": map[string]any{
			"requests": usage.Requests, "errors": usage.Errors, "total_tokens": usage.Tokens,
			"prompt_tokens": usage.Prompt, "completion_tokens": usage.Completion,
			"cached_tokens": usage.Cached, "cache_hit_rate": relayPercent(usage.BilledCached, usage.BilledPrompt, 2),
			"credits": relayRound(usage.Credits, 4), "billed_requests": usage.BilledCount,
			"avg_first_token_ms": avgFirstToken,
			"success_rate":       successRate,
		},
		"today": map[string]any{
			"requests": today.Requests, "tokens": today.Tokens, "errors": today.Errors,
			"cached_tokens": today.Cached, "credits": relayRound(today.Credits, 4),
		},
		"trend": trend,
		"credits": map[string]any{
			"available": available, "used_today": relayRound(today.Credits, 4), "changed": nil, "supported": supported,
		},
		"upstream": upstream,
		"version":  relayMetricVersion(deps),
	})
}

// relayMetricVersion 返回指标里展示的程序版本；未注入版本时沿用占位值。
func relayMetricVersion(deps Deps) string {
	if version := strings.TrimSpace(deps.Version); version != "" {
		return version
	}
	return "0.1"
}

// handleRelayUsageTrend 按北京时间返回本月每日（month）或本年每月（year）的用量趋势，totals 为同期合计。
func handleRelayUsageTrend(w http.ResponseWriter, r *http.Request, p RelayProvider, deps Deps) {
	rangeKey := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("range")))
	if rangeKey != "year" {
		rangeKey = "month"
	}
	loc := time.FixedZone("CST", 8*3600)
	now := time.Now().In(loc)
	var labels []string
	var since, until int64
	var bucket string
	if rangeKey == "year" {
		since = time.Date(now.Year(), 1, 1, 0, 0, 0, 0, loc).Unix()
		until = time.Date(now.Year()+1, 1, 1, 0, 0, 0, 0, loc).Unix()
		bucket = relayBucketCSTMonth
		for month := 1; month <= int(now.Month()); month++ {
			labels = append(labels, time.Date(now.Year(), time.Month(month), 1, 0, 0, 0, 0, loc).Format("2006-01"))
		}
	} else {
		since = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc).Unix()
		until = time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, loc).Unix()
		bucket = relayBucketCSTDay
		for day := 1; day <= now.Day(); day++ {
			labels = append(labels, time.Date(now.Year(), now.Month(), day, 0, 0, 0, 0, loc).Format("01-02"))
		}
	}
	byKey := map[string]*relayUsageBucket{}
	if deps.DB != nil && deps.DB.Read() != nil {
		byKey = relayUsageBuckets(deps.DB.Read(), p.ID(), since, until, bucket)
	}
	var total relayUsageBucket
	for _, label := range labels {
		total.add(byKey[label])
	}
	// 与 /metrics 的 trend 一致：固定补齐每个分桶（没有数据时补 0）。
	series := make([]map[string]any, 0, len(labels))
	for _, label := range labels {
		item := relayBucketAt(byKey, label)
		series = append(series, map[string]any{
			"label": label, "tokens": item.Tokens, "credits": relayRound(item.Credits, 4), "requests": item.Requests,
			"prompt_tokens": item.Prompt, "completion_tokens": item.Completion, "cached_tokens": item.Cached,
		})
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "range": rangeKey, "series": series,
		"totals": map[string]any{
			"tokens": total.Tokens, "credits": relayRound(total.Credits, 4), "requests": total.Requests,
			"prompt_tokens": total.Prompt, "completion_tokens": total.Completion, "cached_tokens": total.Cached,
			"cache_hit_rate": relayPercent(total.BilledCached, total.BilledPrompt, 2), "billed_count": total.BilledCount,
		},
	})
}

// relayHistoryRange 解析 /usage/history 的 range：week 为本周（周一至今，与积分收支的自然周一致），
// 7d 为最近 7 天，month 为本月（1 日至今），另支持 14d / 30d；缺省或无法识别时沿用 14 天。
// 返回规范化后的 range 与起始日零点。
func relayHistoryRange(raw string, now time.Time) (string, time.Time) {
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	switch key := strings.ToLower(strings.TrimSpace(raw)); key {
	case "week":
		weekday := int(now.Weekday())
		if weekday == 0 {
			weekday = 7
		}
		return key, todayStart.AddDate(0, 0, -(weekday - 1))
	case "7d":
		return key, todayStart.AddDate(0, 0, -6)
	case "14d":
		return key, todayStart.AddDate(0, 0, -13)
	case "30d":
		return key, todayStart.AddDate(0, 0, -29)
	case "month":
		return key, time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	default:
		return "14d", todayStart.AddDate(0, 0, -13)
	}
}

// handleRelayUsageHistory 按天返回所选区间内该后端的用量，totals 为同期合计。
func handleRelayUsageHistory(w http.ResponseWriter, r *http.Request, p RelayProvider, deps Deps) {
	now := time.Now()
	rangeKey, start := relayHistoryRange(r.URL.Query().Get("range"), now)
	labels := relayDayLabels(start, time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()))
	byDay := map[string]*relayUsageBucket{}
	if deps.DB != nil && deps.DB.Read() != nil {
		byDay = relayUsageBuckets(deps.DB.Read(), p.ID(), start.Unix(), 0, relayBucketLocalDay)
	}
	var total relayUsageBucket
	for _, label := range labels {
		total.add(byDay[label])
	}
	// 与 /metrics 的 trend 一致：固定补齐每一天（没有数据时补 0）。
	series := make([]map[string]any, 0, len(labels))
	for _, label := range labels {
		item := relayBucketAt(byDay, label)
		series = append(series, map[string]any{
			"date": label, "requests": item.Requests, "errors": item.Errors,
			"prompt_tokens": item.Prompt, "completion_tokens": item.Completion,
			"tokens": item.Tokens, "cached_tokens": item.Cached, "credits": relayRound(item.Credits, 4),
		})
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "range": rangeKey, "range_days": len(labels),
		"start": labels[0], "end": labels[len(labels)-1], "series": series,
		"totals": map[string]any{
			"requests": total.Requests, "errors": total.Errors,
			"prompt_tokens": total.Prompt, "completion_tokens": total.Completion,
			"tokens": total.Tokens, "credits": relayRound(total.Credits, 4),
			"first_token_total": total.FirstTotal, "first_token_count": total.FirstCount,
			"billed_cached": total.BilledCached, "billed_prompt": total.BilledPrompt, "billed_count": total.BilledCount,
		},
	})
}

func handleRelayCreditsHistory(w http.ResponseWriter, r *http.Request, p RelayProvider, deps Deps) {
	days := 7
	if strings.Contains(r.URL.Query().Get("range"), "month") {
		days = 30
	}
	now := time.Now()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).AddDate(0, 0, -(days - 1))
	series := []map[string]any{}
	total := 0.0
	if deps.DB != nil && deps.DB.Read() != nil {
		rows, _ := relayQueryRows(deps.DB.Read(), "SELECT created_at, credits FROM usage_events WHERE COALESCE(NULLIF(provider,''),'trae') = ? AND created_at >= ?", p.ID(), start.Unix())
		byDay := map[string]float64{}
		for _, row := range rows {
			day := time.Unix(relayInt(row["created_at"]), 0).Format("2006-01-02")
			byDay[day] += relayFloat(row["credits"])
			total += relayFloat(row["credits"])
		}
		dates := make([]string, 0, len(byDay))
		for d := range byDay {
			dates = append(dates, d)
		}
		sort.Strings(dates)
		for _, d := range dates {
			series = append(series, map[string]any{"date": d, "income": 0.0, "expense": byDay[d]})
		}
	}
	WriteJSON(w, http.StatusOK, map[string]any{"series": series, "totals": map[string]any{"income": 0.0, "expense": total, "net": -total}})
}
