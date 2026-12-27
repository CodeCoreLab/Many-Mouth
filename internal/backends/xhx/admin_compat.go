package xhx

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/checkinslot"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/credit"
)

// handleAdminRefreshAll 在后台续期范围内到期账号的令牌：与自动续期同一套轮次（到期才刷、
// 错峰+随机抖动），手动触发时到期账号允许用保存的密码重登；pool_id 限定账号池范围。
func (p *Provider) handleAdminRefreshAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	poolID := strings.TrimSpace(r.URL.Query().Get("pool_id"))
	started, pending := p.startRenewDuePass(poolID, true)
	p.refreshAllMu.Lock()
	running := p.refreshAllRunning
	p.refreshAllMu.Unlock()
	message := ""
	if !started {
		if running {
			message = "已有一轮令牌刷新在进行，完成后自动更新"
		} else {
			message = "所选范围内没有需要续期的账号"
		}
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "started": started, "pending": pending, "refreshing": running, "total": pending, "message": message,
	})
}

func (p *Provider) handleAdminCredits(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		started := false
		message := ""
		if r.URL.Query().Get("refresh") != "" {
			accountID := strings.TrimSpace(r.URL.Query().Get("account_id"))
			if p.pointsRefreshing.CompareAndSwap(false, true) {
				started = true
				go func() {
					defer p.pointsRefreshing.Store(false)
					ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
					defer cancel()
					_, _ = p.refreshPoints(ctx, accountID)
				}()
			} else {
				message = "已有一轮积分刷新在进行，完成后自动更新"
			}
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "started": started, "message": message, "refreshing": p.pointsRefreshing.Load()})
		return
	}
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	accounts, _ := p.snapshotAccounts(r.Context())
	usedByAccount := p.usedTodayByAccount(r.Context(), time.Now())
	now := time.Now()
	total := 0.0
	todayUsed := 0.0
	items := make([]map[string]any, 0, len(accounts))
	for _, item := range accounts {
		accountID := asStringValue(item["uid"])
		points := floatValue(item["points"])
		if snap, err := credit.Snapshot(r.Context(), p.db, credit.ProviderXhx, accountID); err == nil && snap != nil {
			points = math.Max(0, snap.Available)
		}
		total += points
		expiring := []map[string]any{}
		if snap, err := p.store.loadPoints(r.Context(), accountID); err == nil && snap != nil {
			expiring = expiringPacks(xhxSnapshotBills(snap["bills"]), now, 7)
		}
		usedToday := usedByAccount[accountID]
		todayUsed += usedToday
		items = append(items, map[string]any{
			"account_id": accountID, "balance": points, "used_today": xhxRound(usedToday, 4),
			"plan": "xhx", "expiring": expiring,
		})
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"supported": true, "available": total, "today_used": xhxRound(todayUsed, 4),
		"used_today": xhxRound(todayUsed, 4),
		"week_net":   xhxRound(p.creditNet(r.Context(), "week"), 4),
		"month_net":  xhxRound(p.creditNet(r.Context(), "month"), 4),
		"entries":    []any{},
		"accounts":   items, "refreshing": p.pointsRefreshing.Load(),
	})
}

// creditNet 返回指定日历范围内统一积分流水的净额（收入减支出）。
func (p *Provider) creditNet(ctx context.Context, rangeKey string) float64 {
	if p == nil || p.db == nil {
		return 0
	}
	start, end := xhxCalendarRange(rangeKey)
	income, expense, err := credit.HistoryByDay(ctx, p.db, credit.ProviderXhx, start.Format("2006-01-02"), end.Format("2006-01-02"))
	if err != nil {
		return 0
	}
	net := 0.0
	for _, v := range income {
		net += v
	}
	for _, v := range expense {
		net -= v
	}
	return net
}

// usedTodayByAccount 按账号汇总今日已消耗积分（来自 usage_events，与仪表盘一致）。
func (p *Provider) usedTodayByAccount(ctx context.Context, now time.Time) map[string]float64 {
	out := map[string]float64{}
	if p.db == nil || p.db.Read() == nil {
		return out
	}
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()
	rows, err := queryAdminRows(p.db.Read(), `SELECT account_id, COALESCE(SUM(credits),0) AS credits FROM usage_events
		WHERE COALESCE(NULLIF(provider,''),'trae')='xhx' AND created_at >= ? AND account_id <> '' GROUP BY account_id`, dayStart)
	if err != nil {
		return out
	}
	for _, row := range rows {
		accountID := asStringValue(row["account_id"])
		if accountID != "" {
			out[accountID] = floatValue(row["credits"])
		}
	}
	return out
}

func (p *Provider) todayCredits(ctx context.Context) float64 {
	if p.db == nil || p.db.Read() == nil {
		return 0
	}
	now := time.Now()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()
	rows, err := queryAdminRows(p.db.Read(), "SELECT COALESCE(SUM(credits),0) AS credits FROM usage_events WHERE COALESCE(NULLIF(provider,''),'trae')='xhx' AND created_at >= ?", start)
	if err != nil || len(rows) == 0 {
		return 0
	}
	return floatValue(rows[0]["credits"])
}

func xhxRound(v float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.Round(v*p) / p
}

func parseXHXRangeDays(raw string, def int) int {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "7d", "week":
		return 7
	case "14d":
		return 14
	case "30d", "month":
		return 30
	}
	return def
}

// AccountStatusSummary 汇总账号池状态，口径与 /metrics 的 accounts 区块一致。
func (p *Provider) AccountStatusSummary(ctx context.Context) adminapi.AccountStatusSummary {
	accounts, _ := p.snapshotAccounts(ctx)
	out := adminapi.AccountStatusSummary{Total: int64(len(accounts))}
	now := time.Now().Unix()
	deadline := now + 7*config.SecondsPerDay
	for _, item := range accounts {
		if disabled, ok := item["disabled"].(bool); ok && disabled {
			out.Disabled++
			continue
		}
		switch asStringValue(item["state"]) {
		case "ok":
			out.Active++
		case "cooling", "frozen":
			out.Cooldown++
		case "error":
			out.Relogin++
		case "disabled":
			out.Disabled++
		}
		if exp := asInt64Value(item["expires_at"]) / 1000; exp > now && exp <= deadline {
			out.Expiring++
		}
	}
	return out
}

func (p *Provider) handleAdminMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	ctx := r.Context()
	rangeRaw := strings.TrimSpace(r.URL.Query().Get("range"))
	if rangeRaw == "" {
		rangeRaw = "14d"
	}
	days := parseXHXRangeDays(rangeRaw, 14)
	loc := time.FixedZone("CST", 8*3600)
	now := time.Now().In(loc)
	today := now.Format("2006-01-02")
	labels := make([]string, 0, days)
	for i := days - 1; i >= 0; i-- {
		labels = append(labels, now.AddDate(0, 0, -i).Format("2006-01-02"))
	}
	type dayStat struct {
		Requests, Errors, TotalTokens, PromptTokens, CompletionTokens, CachedTokens int64
		Credits                                                                     float64
		BilledCount, BilledPrompt, BilledCached                                     int64
		FirstTokenTotal, FirstTokenCount                                            int64
	}
	series := map[string]*dayStat{}
	for _, label := range labels {
		series[label] = &dayStat{}
	}
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -(days - 1))
	if p.db != nil && p.db.Read() != nil {
		if rows, err := queryAdminRows(p.db.Read(), `SELECT strftime('%Y-%m-%d', created_at, 'unixepoch', '+8 hours') AS day,
			COUNT(*) AS requests,
			COALESCE(SUM(CASE WHEN status >= 400 THEN 1 ELSE 0 END),0) AS errors,
			COALESCE(SUM(total_tokens),0) AS total_tokens,
			COALESCE(SUM(prompt_tokens),0) AS prompt_tokens,
			COALESCE(SUM(completion_tokens),0) AS completion_tokens,
			COALESCE(SUM(cached_tokens),0) AS cached_tokens,
			COALESCE(SUM(credits),0) AS credits,
			COALESCE(SUM(CASE WHEN billing_ok = 1 THEN 1 ELSE 0 END),0) AS billed_count,
			COALESCE(SUM(CASE WHEN billing_ok = 1 THEN prompt_tokens ELSE 0 END),0) AS billed_prompt,
			COALESCE(SUM(CASE WHEN billing_ok = 1 THEN cached_tokens ELSE 0 END),0) AS billed_cached,
			COALESCE(SUM(CASE WHEN first_token_ms > 0 THEN first_token_ms ELSE 0 END),0) AS first_total,
			COALESCE(SUM(CASE WHEN first_token_ms > 0 THEN 1 ELSE 0 END),0) AS first_count
			FROM usage_events
			WHERE COALESCE(NULLIF(provider,''),'trae')='xhx' AND created_at >= ?
			GROUP BY day ORDER BY day`, start.Unix()); err == nil {
			for _, row := range rows {
				item := series[asStringValue(row["day"])]
				if item == nil {
					continue
				}
				item.Requests = asInt64Value(row["requests"])
				item.Errors = asInt64Value(row["errors"])
				item.TotalTokens = asInt64Value(row["total_tokens"])
				item.PromptTokens = asInt64Value(row["prompt_tokens"])
				item.CompletionTokens = asInt64Value(row["completion_tokens"])
				item.CachedTokens = asInt64Value(row["cached_tokens"])
				item.Credits = xhxRound(floatValue(row["credits"]), 4)
				item.BilledCount = asInt64Value(row["billed_count"])
				item.BilledPrompt = asInt64Value(row["billed_prompt"])
				item.BilledCached = asInt64Value(row["billed_cached"])
				item.FirstTokenTotal = asInt64Value(row["first_total"])
				item.FirstTokenCount = asInt64Value(row["first_count"])
			}
		}
	}
	trend := make([]map[string]any, 0, len(labels))
	var totalRequests, totalErrors, totalTokens, promptTokens, completionTokens, cachedTokens int64
	var billedPrompt, billedCached, billedCount, totalFirst, totalFirstCount int64
	var totalCredits float64
	for _, label := range labels {
		item := series[label]
		totalRequests += item.Requests
		totalErrors += item.Errors
		totalTokens += item.TotalTokens
		promptTokens += item.PromptTokens
		completionTokens += item.CompletionTokens
		cachedTokens += item.CachedTokens
		totalCredits += item.Credits
		billedPrompt += item.BilledPrompt
		billedCached += item.BilledCached
		billedCount += item.BilledCount
		totalFirst += item.FirstTokenTotal
		totalFirstCount += item.FirstTokenCount
		trend = append(trend, map[string]any{
			"day": label, "requests": item.Requests, "errors": item.Errors,
			"total_tokens": item.TotalTokens, "prompt_tokens": item.PromptTokens,
			"completion_tokens": item.CompletionTokens, "cached_tokens": item.CachedTokens,
			"credits": item.Credits,
		})
	}
	totalCredits = xhxRound(totalCredits, 4)
	accounts, _ := p.snapshotAccounts(ctx)
	var active, cooldown, relogin, disabled, expiring int64
	var totalPoints float64
	nowUnix := now.Unix()
	for _, item := range accounts {
		if isDisabled, ok := item["disabled"].(bool); ok && isDisabled {
			disabled++
			continue
		}
		switch asStringValue(item["state"]) {
		case "ok":
			active++
		case "cooling", "frozen":
			cooldown++
		case "error":
			relogin++
		case "disabled":
			disabled++
		}
		if exp := asInt64Value(item["expires_at"]) / 1000; exp > nowUnix && exp <= nowUnix+7*config.SecondsPerDay {
			expiring++
		}
		totalPoints += floatValue(item["points"])
	}
	cacheHitRate := 0.0
	if billedPrompt > 0 {
		cacheHitRate = xhxRound(float64(billedCached)/float64(billedPrompt)*100, 2)
	}
	avgFirst := 0.0
	if totalFirstCount > 0 {
		avgFirst = xhxRound(float64(totalFirst)/float64(totalFirstCount), 1)
	}
	successRate := 100.0
	if totalRequests > 0 {
		successRate = xhxRound(float64(totalRequests-totalErrors)/float64(totalRequests)*100, 2)
	}
	upstreamStatus := "异常"
	if active > 0 {
		upstreamStatus = "正常"
	}
	todayStat := series[today]
	if todayStat == nil {
		todayStat = &dayStat{}
	}
	p.catalogMu.RLock()
	modelCount := len(p.catalog)
	p.catalogMu.RUnlock()
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"range": rangeRaw, "range_days": days, "generated_at": now.Unix(),
		"accounts": map[string]any{
			"total": len(accounts), "active": active, "cooldown": cooldown,
			"expiring": expiring, "relogin": relogin, "disabled": disabled,
		},
		"usage": map[string]any{
			"requests": totalRequests, "errors": totalErrors, "total_tokens": totalTokens,
			"prompt_tokens": promptTokens, "completion_tokens": completionTokens,
			"cached_tokens": cachedTokens, "cache_hit_rate": cacheHitRate,
			"billed_requests": billedCount, "credits": totalCredits,
			"avg_first_token_ms": avgFirst, "success_rate": successRate,
		},
		"today": map[string]any{
			"requests": todayStat.Requests, "tokens": todayStat.TotalTokens,
			"errors": todayStat.Errors, "cached_tokens": todayStat.CachedTokens,
			"credits": xhxRound(todayStat.Credits, 4),
		},
		"trend": trend,
		"credits": map[string]any{
			"available": xhxRound(totalPoints, 2), "used_today": xhxRound(todayStat.Credits, 4),
			"changed": nil, "supported": true,
		},
		"upstream": map[string]any{
			"status": upstreamStatus, "healthy_accounts": active, "cooldown_accounts": cooldown,
			"relogin_accounts": relogin, "sticky_sessions": p.store.conversationAffinityCount(ctx, "xhx:", time.Now().Unix()-p.conversationAffinityTTL()), "redis_mode": "noop",
		},
		"version": "0.1", "model_count": modelCount,
	})
}

func (p *Provider) handleAdminUsageTrend(w http.ResponseWriter, r *http.Request) {
	rangeKey := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("range")))
	if rangeKey != "year" {
		rangeKey = "month"
	}
	rows, _ := queryAdminRows(p.db.Read(), "SELECT created_at, total_tokens, credits FROM usage_events WHERE COALESCE(NULLIF(provider,''),'trae')='xhx'")
	type bucket struct{ requests, tokens, credits int64 }
	buckets := map[string]*bucket{}
	loc := time.FixedZone("CST", 8*3600)
	now := time.Now().In(loc)
	labelFor := func(t time.Time) string { return t.In(loc).Format("01-02") }
	if rangeKey == "year" {
		labelFor = func(t time.Time) string { return t.In(loc).Format("2006-01") }
	}
	for _, row := range rows {
		t := time.Unix(asInt64Value(row["created_at"]), 0).In(loc)
		if rangeKey == "year" && t.Year() != now.Year() {
			continue
		}
		if rangeKey == "month" && (t.Month() != now.Month() || t.Year() != now.Year()) {
			continue
		}
		key := labelFor(t)
		b := buckets[key]
		if b == nil {
			b = &bucket{}
			buckets[key] = b
		}
		b.requests++
		b.tokens += asInt64Value(row["total_tokens"])
		b.credits += int64(floatValue(row["credits"]) * 10000)
	}
	keys := make([]string, 0, len(buckets))
	for k := range buckets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	series := make([]map[string]any, 0, len(keys))
	var totalTokens, totalCredits, totalRequests int64
	for _, k := range keys {
		b := buckets[k]
		series = append(series, map[string]any{
			"label": k, "tokens": b.tokens, "credits": float64(b.credits) / 10000,
			"requests": b.requests, "prompt_tokens": b.tokens, "completion_tokens": 0, "cached_tokens": 0,
		})
		totalTokens += b.tokens
		totalCredits += b.credits
		totalRequests += b.requests
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "range": rangeKey, "series": series,
		"totals": map[string]any{"tokens": totalTokens, "credits": float64(totalCredits) / 10000, "requests": totalRequests},
	})
}

func xhxCalendarRange(value string) (time.Time, time.Time) {
	loc := time.FixedZone("CST", 8*3600)
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	raw := strings.ToLower(strings.TrimSpace(value))
	if raw == "" {
		raw = "week"
	}
	switch raw {
	case "today", "1d":
		return today, today
	case "month", "30d":
		start := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, loc)
		return start, start.AddDate(0, 1, -1)
	case "week", "7d":
		weekday := int(today.Weekday())
		if weekday == 0 {
			weekday = 7
		}
		start := today.AddDate(0, 0, -(weekday - 1))
		return start, start.AddDate(0, 0, 6)
	}
	days := parseXHXRangeDays(raw, 7)
	return today.AddDate(0, 0, -(days - 1)), today
}

func (p *Provider) handleAdminUsageHistory(w http.ResponseWriter, r *http.Request) {
	rangeRaw := strings.TrimSpace(r.URL.Query().Get("range"))
	if rangeRaw == "" {
		rangeRaw = "week"
	}
	start, end := xhxCalendarRange(rangeRaw)
	loc := time.FixedZone("CST", 8*3600)
	labels := make([]string, 0, 31)
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		labels = append(labels, d.Format("2006-01-02"))
	}
	rows, _ := queryAdminRows(p.db.Read(), `SELECT created_at, status, total_tokens, prompt_tokens, completion_tokens, cached_tokens, credits, first_token_ms, billing_ok
		FROM usage_events WHERE COALESCE(NULLIF(provider,''),'trae')='xhx' AND created_at >= ? AND created_at < ?`, start.Unix(), end.AddDate(0, 0, 1).Unix())
	type agg struct {
		requests, errors, prompt, completion, tokens, cached int64
		credits                                              int64
		firstTotal, firstCount                               int64
		billedCount, billedPrompt, billedCached              int64
	}
	byDay := map[string]*agg{}
	totals := &agg{}
	for _, row := range rows {
		t := time.Unix(asInt64Value(row["created_at"]), 0).In(loc).Format("2006-01-02")
		a := byDay[t]
		if a == nil {
			a = &agg{}
			byDay[t] = a
		}
		firstToken := asInt64Value(row["first_token_ms"])
		billed := asInt64Value(row["billing_ok"]) != 0
		for _, target := range []*agg{a, totals} {
			target.requests++
			if asInt64Value(row["status"]) >= 400 {
				target.errors++
			}
			prompt := asInt64Value(row["prompt_tokens"])
			cached := asInt64Value(row["cached_tokens"])
			target.prompt += prompt
			target.completion += asInt64Value(row["completion_tokens"])
			target.tokens += asInt64Value(row["total_tokens"])
			target.cached += cached
			target.credits += int64(floatValue(row["credits"]) * 10000)
			if firstToken > 0 {
				target.firstTotal += firstToken
				target.firstCount++
			}
			if billed {
				target.billedCount++
				target.billedPrompt += prompt
				target.billedCached += cached
			}
		}
	}
	series := make([]map[string]any, 0, len(labels))
	for _, d := range labels {
		a := byDay[d]
		if a == nil {
			a = &agg{}
		}
		series = append(series, map[string]any{
			"date": d, "requests": a.requests, "prompt_tokens": a.prompt, "completion_tokens": a.completion,
			"tokens": a.tokens, "cached_tokens": a.cached, "credits": float64(a.credits) / 10000,
		})
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "range": rangeRaw, "range_days": len(labels),
		"start": start.Format("2006-01-02"), "end": end.Format("2006-01-02"),
		"series": series,
		"totals": map[string]any{
			"requests": totals.requests, "errors": totals.errors, "prompt_tokens": totals.prompt,
			"completion_tokens": totals.completion, "tokens": totals.tokens, "credits": float64(totals.credits) / 10000,
			"first_token_total": totals.firstTotal, "first_token_count": totals.firstCount,
			"billed_cached": totals.billedCached, "billed_prompt": totals.billedPrompt, "billed_count": totals.billedCount,
		},
	})
}

func xhxSnapshotBills(raw any) []map[string]any {
	switch list := raw.(type) {
	case []map[string]any:
		return list
	case []any:
		out := make([]map[string]any, 0, len(list))
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

func (p *Provider) handleAdminCreditsHistory(w http.ResponseWriter, r *http.Request) {
	rangeRaw := strings.TrimSpace(r.URL.Query().Get("range"))
	if rangeRaw == "" {
		rangeRaw = "week"
	}
	start, end := xhxCalendarRange(rangeRaw)
	loc := time.FixedZone("CST", 8*3600)
	labels := make([]string, 0, 31)
	daySet := map[string]bool{}
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		label := d.Format("2006-01-02")
		labels = append(labels, label)
		daySet[label] = true
	}
	expenseByDay := map[string]float64{}
	totalExpense := 0.0
	incomeByDay := map[string]float64{}
	totalIncome := 0.0
	if len(labels) > 0 {
		if inc, exp, err := credit.HistoryByDay(r.Context(), p.db, credit.ProviderXhx, labels[0], labels[len(labels)-1]); err == nil && (len(inc) > 0 || len(exp) > 0) {
			for day, v := range inc {
				if daySet[day] {
					incomeByDay[day] = v
					totalIncome += v
				}
			}
			for day, v := range exp {
				if daySet[day] {
					expenseByDay[day] = v
					totalExpense += v
				}
			}
		}
	}
	if totalExpense == 0 && totalIncome == 0 {
		if rows, err := queryAdminRows(p.db.Read(), "SELECT created_at, credits FROM usage_events WHERE COALESCE(NULLIF(provider,''),'trae')='xhx' AND created_at >= ? AND created_at < ?", start.Unix(), end.AddDate(0, 0, 1).Unix()); err == nil {
			for _, row := range rows {
				day := time.Unix(asInt64Value(row["created_at"]), 0).In(loc).Format("2006-01-02")
				v := floatValue(row["credits"])
				expenseByDay[day] += v
				totalExpense += v
			}
		}
		if rows, err := queryAdminRows(p.db.Read(), "SELECT snapshot_json FROM xhx_points"); err == nil {
			for _, row := range rows {
				var snap map[string]any
				if json.Unmarshal([]byte(asStringValue(row["snapshot_json"])), &snap) != nil {
					continue
				}
				for _, bill := range xhxSnapshotBills(snap["bills"]) {
					points := floatValue(bill["points"])
					if points <= 0 {
						continue
					}
					day := dayOf(bill["created_at"])
					if !daySet[day] {
						continue
					}
					incomeByDay[day] += points
					totalIncome += points
				}
			}
		}
	}
	series := make([]map[string]any, 0, len(labels))
	for _, d := range labels {
		series = append(series, map[string]any{
			"date": d, "income": xhxRound(incomeByDay[d], 4), "expense": xhxRound(expenseByDay[d], 4),
		})
	}
	totalIncome = xhxRound(totalIncome, 4)
	totalExpense = xhxRound(totalExpense, 4)
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"range": rangeRaw, "range_days": len(labels),
		"start": start.Format("2006-01-02"), "end": end.Format("2006-01-02"),
		"series": series,
		"totals": map[string]any{"income": totalIncome, "expense": totalExpense, "net": xhxRound(totalIncome-totalExpense, 4)},
	})
}

// handleAdminMaintenance 返回设置页「账号设置」卡片底部维护状态所需的定时刷新信息，
// 字段结构与 trae 的 /maintenance 保持一致。
func (p *Provider) handleAdminMaintenance(w http.ResponseWriter, r *http.Request) {
	cfg := p.configSnapshot()
	local := time.Now().In(time.FixedZone("CST", 8*3600))
	tokenSlots := checkinslot.ScheduleTimeSlots(cfg.TokenRefreshTimes)
	if tokenSlots == nil {
		tokenSlots = []string{}
	}
	creditSlots := checkinslot.ScheduleTimeSlots(cfg.CreditRefreshTimes)
	if creditSlots == nil {
		creditSlots = []string{}
	}
	catalogSlots := []string{}
	var catalogNext any
	if cfg.CatalogRefreshTime != "" {
		catalogSlots = []string{cfg.CatalogRefreshTime}
		catalogNext = xhxNextExactRun(local, cfg.CatalogRefreshTime)
	}
	p.refreshAllMu.Lock()
	tokenRunning := p.refreshAllRunning
	p.refreshAllMu.Unlock()
	jobs := map[string]any{
		"token": map[string]any{
			"label": "令牌刷新", "slots": tokenSlots,
			"next_run": checkinslot.NextSlotRun(local, "renew", tokenSlots, cfg.ScheduleJitterMinutes),
			"running":  tokenRunning, "progress": nil, "last": nil,
		},
		"credits": map[string]any{
			"label": "积分刷新", "slots": creditSlots,
			"next_run": checkinslot.NextSlotRun(local, "points", creditSlots, cfg.ScheduleJitterMinutes),
			"running":  p.pointsRefreshing.Load(), "progress": nil, "last": nil,
		},
		"catalogs": map[string]any{
			"label": "模型目录", "slots": catalogSlots, "next_run": catalogNext,
			"running": p.catalogIsLoading(), "progress": nil, "last": nil,
		},
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "stagger_seconds": cfg.AccountStaggerSeconds, "jitter_seconds": cfg.AccountJitterSeconds,
		"token_refresh_margin_hours": int(cfg.RefreshDays * 24), "keepalive_time": "",
		"credit_refresh_times": creditSlots, "catalog_refresh_time": cfg.CatalogRefreshTime,
		"catalog_account": nil, "invalid_times": map[string]bool{},
		"safety": map[string]any{"next_run": nil, "last": nil},
		"jobs":   jobs, "endpoints": map[string]any{"native": 0, "legacy": 0, "unknown": 0},
	})
}
