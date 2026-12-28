package admin

import (
	"context"
	"database/sql"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/gateway"
)

// handleUsageLive 只返回用量页顶部实时指标，供前端高频轮询而不重新拉取明细。
func (a *Admin) handleUsageLive(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	period := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("period")))
	if period != "month" && period != "year" {
		period = "day"
	}
	providerFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("provider")))
	if providerFilter == "all" || providerFilter == "default" {
		providerFilter = ""
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"live": a.usageLivePayload(r.Context(), period, providerFilter),
	})
}

// usageLivePayload 计算并发占用、Token 速率与请求速率，不扫描 usage_events 明细。
func (a *Admin) usageLivePayload(ctx context.Context, period, providerFilter string) map[string]any {
	now := time.Now()
	today := now.Format("2006-01-02")
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	start := dayStart
	switch period {
	case "month":
		start = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	case "year":
		start = time.Date(now.Year(), 1, 1, 0, 0, 0, 0, now.Location())
	}
	until := now.Unix()
	perMinute := make([]int, 24)
	todayAvg, todayPeak, maxPeak, minPeak := 0.0, 0, 0, 0
	avgTokenPerSecond := 0.0
	if a.db != nil && a.db.Read() != nil {
		db := a.db.Read()
		genQuery := "SELECT COALESCE(SUM(generation_tokens),0) AS generation_tokens, COALESCE(SUM(generation_ms),0) AS generation_ms " +
			"FROM usage_daily WHERE day >= ? AND day <= ?"
		genArgs := []any{start.Format("2006-01-02"), today}
		if providerFilter != "" {
			genQuery += " AND provider = ?"
			genArgs = append(genArgs, providerFilter)
		}
		if row, err := queryRowMap(db, genQuery, genArgs...); err == nil {
			if genMs := asInt64(row["generation_ms"]); genMs > 0 {
				avgTokenPerSecond = round1(float64(asInt64(row["generation_tokens"])) * 1000 / float64(genMs))
			}
		}

		// 最近 24 分钟（含当前分钟）每分钟请求数（读 usage_minutes 预聚合表）
		minuteNow := now.Unix() / 60
		firstMinute := minuteNow - 23
		if rows, err := queryRowsMap(db,
			"SELECT minute, requests FROM usage_minutes WHERE minute >= ? AND minute <= ?", firstMinute, minuteNow); err == nil {
			for _, row := range rows {
				idx := int(asInt64(row["minute"]) - firstMinute)
				if idx >= 0 && idx < len(perMinute) {
					perMinute[idx] = int(asInt64(row["requests"]))
				}
			}
		}

		// 今日每分钟请求数，用于今日峰值与今日均值（读 usage_minutes）
		todayStartMinute := dayStart.Unix() / 60
		todayTotal := 0
		if rows, err := queryRowsMap(db,
			"SELECT minute, requests FROM usage_minutes WHERE minute >= ? AND minute <= ?", todayStartMinute, minuteNow); err == nil {
			for _, row := range rows {
				count := int(asInt64(row["requests"]))
				if count <= 0 {
					continue
				}
				todayTotal += count
				if count > todayPeak {
					todayPeak = count
				}
				if minPeak == 0 || count < minPeak {
					minPeak = count
				}
			}
		}
		elapsedMinutes := float64(now.Unix()-todayStartMinute*60)/60.0 + 1
		if elapsedMinutes < 1 {
			elapsedMinutes = 1
		}
		todayAvg = round1(float64(todayTotal) / elapsedMinutes)
		if row, err := queryRowMap(db, "SELECT COALESCE(MAX(requests),0) AS n FROM usage_minutes"); err == nil {
			maxPeak = int(asInt64(row["n"]))
		}
		if maxPeak < todayPeak {
			maxPeak = todayPeak
		}
	}

	// 并发占用
	type providerLive struct {
		active, limit, accounts, models int
		avgTokensPerSecond              float64
	}
	liveByProvider := map[string]*providerLive{
		"trae": {}, "xhx": {}, "buddy": {},
	}
	activeConcurrency, concurrencyLimit, activeAccounts := 0, 0, 0
	inflight := a.inflightCounts(ctx)
	var providerInflight inflightProvider
	if a.trae != nil {
		if p, ok := any(a.trae).(inflightProvider); ok {
			providerInflight = p
		}
		traeLive := liveByProvider["trae"]
		if records, err := a.trae.ListAccounts(ctx); err == nil {
			for _, rec := range records {
				if rec.Status == account.StatusDisabled || rec.Status == account.StatusInvalid || rec.Status == account.StatusRelogin {
					continue
				}
				current := inflight[rec.ID]
				if providerInflight != nil {
					current = providerInflight.Inflight(rec.ID)
				}
				traeLive.active += current
				if current > 0 {
					traeLive.accounts++
				}
				if rec.ConcurrencyLimit > 0 {
					traeLive.limit += rec.ConcurrencyLimit
				}
			}
		}
		activeConcurrency += traeLive.active
		concurrencyLimit += traeLive.limit
		activeAccounts += traeLive.accounts
	}
	// 汇总其他后端的在途并发与容量（Xhx / Buddy）。
	if a.reg != nil {
		for _, prov := range a.reg.List() {
			if prov == nil || prov.ID() == "trae" {
				continue
			}
			if stats, ok := prov.(interface{ InflightStats() (int, int, int) }); ok {
				active, accounts, limit := stats.InflightStats()
				entry := liveByProvider[prov.ID()]
				if entry == nil {
					entry = &providerLive{}
					liveByProvider[prov.ID()] = entry
				}
				entry.active, entry.accounts, entry.limit = active, accounts, limit
				activeConcurrency += active
				activeAccounts += accounts
				concurrencyLimit += limit
			}
		}
	}
	_, inflightModels, inflightByProvider := gateway.InflightSnapshot()
	for pid, item := range inflightByProvider {
		entry := liveByProvider[pid]
		if entry == nil {
			entry = &providerLive{}
			liveByProvider[pid] = entry
		}
		entry.models = item.Models
	}
	if a.db != nil && a.db.Read() != nil {
		for pid, entry := range liveByProvider {
			entry.avgTokensPerSecond = usageProviderTokenRate(a.db.Read(), pid, dayStart.Unix(), until)
		}
	}
	byProvider := make(map[string]any, len(liveByProvider))
	for pid, entry := range liveByProvider {
		byProvider[pid] = map[string]any{
			"active": entry.active, "limit": entry.limit, "accounts": entry.accounts,
			"models": entry.models, "avg_tokens_per_second": entry.avgTokensPerSecond,
		}
	}
	return map[string]any{
		"concurrency": map[string]any{
			"active": activeConcurrency, "limit": concurrencyLimit,
			"accounts": activeAccounts, "models": inflightModels,
		},
		"avg_tokens_per_second": avgTokenPerSecond,
		"by_provider":           byProvider,
		"request_rate": map[string]any{
			"per_minute": perMinute, "today_avg": todayAvg,
			"today_peak": todayPeak, "max_peak": maxPeak, "min_peak": minPeak,
		},
	}
}

// handleUsageOverview 提供用量页所需的汇总、实时速率与按 Key/模型/账号的占比。
func (a *Admin) handleUsageOverview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	period := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("period")))
	if period != "month" && period != "year" {
		period = "day"
	}
	breakdownRange := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("range")))
	if breakdownRange != "week" && breakdownRange != "month" && breakdownRange != "all" {
		breakdownRange = "day"
	}
	providerFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("provider")))
	if providerFilter == "all" || providerFilter == "default" {
		providerFilter = ""
	}
	now := time.Now()
	today := now.Format("2006-01-02")
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	yearStart := time.Date(now.Year(), 1, 1, 0, 0, 0, 0, now.Location())
	start := dayStart
	switch period {
	case "month":
		start = monthStart
	case "year":
		start = yearStart
	}
	since := start.Unix()
	until := now.Unix()

	summary := map[string]any{
		"requests": int64(0), "errors": int64(0), "prompt_tokens": int64(0),
		"completion_tokens": int64(0), "tokens": int64(0), "credits": 0.0, "models": int64(0),
	}
	monthTokens, monthCredits := int64(0), 0.0
	monthModels := int64(0)
	if a.db != nil && a.db.Read() != nil {
		db := a.db.Read()
		if providerFilter == "" {
			if row, err := queryRowMap(db,
				"SELECT COALESCE(SUM(requests),0) AS requests, COALESCE(SUM(errors),0) AS errors, "+
					"COALESCE(SUM(prompt_tokens),0) AS prompt_tokens, COALESCE(SUM(completion_tokens),0) AS completion_tokens, "+
					"COALESCE(SUM(total_tokens),0) AS total_tokens, COALESCE(SUM(credits),0) AS credits "+
					"FROM usage_daily WHERE day >= ? AND day <= ?", start.Format("2006-01-02"), today); err == nil {
				summary["requests"] = asInt64(row["requests"])
				summary["errors"] = asInt64(row["errors"])
				summary["prompt_tokens"] = asInt64(row["prompt_tokens"])
				summary["completion_tokens"] = asInt64(row["completion_tokens"])
				summary["tokens"] = asInt64(row["total_tokens"])
				summary["credits"] = round4(asFloat(row["credits"]))
			}
			if period == "day" {
				// 今日积分消耗与仪表盘/账号页保持同一口径：usage_events 当日逐请求汇总。
				todayCredits := 0.0
				for _, v := range a.todayUsageCreditsByAccount(r.Context(), now, providerFilter) {
					todayCredits += v
				}
				summary["credits"] = round4(todayCredits)
			}
			if row, err := queryRowMap(db,
				"SELECT COALESCE(SUM(total_tokens),0) AS tokens, COALESCE(SUM(credits),0) AS credits "+
					"FROM usage_daily WHERE day >= ? AND day <= ?", monthStart.Format("2006-01-02"), today); err == nil {
				monthTokens = asInt64(row["tokens"])
				monthCredits = round4(asFloat(row["credits"]))
			}
		} else {
			// usage_daily 按 (day, provider) 存储；指定后端时直接扫描 usage_events，与模型/密钥排行口径一致。
			if row, err := queryRowMap(db,
				"SELECT COUNT(*) AS requests, COALESCE(SUM(CASE WHEN status >= 400 THEN 1 ELSE 0 END),0) AS errors, "+
					"COALESCE(SUM(prompt_tokens),0) AS prompt_tokens, COALESCE(SUM(completion_tokens),0) AS completion_tokens, "+
					"COALESCE(SUM(total_tokens),0) AS total_tokens, COALESCE(SUM(credits),0) AS credits "+
					"FROM usage_events WHERE created_at >= ? AND created_at <= ? AND COALESCE(NULLIF(provider,''),'trae') = ?",
				since, until, providerFilter); err == nil {
				summary["requests"] = asInt64(row["requests"])
				summary["errors"] = asInt64(row["errors"])
				summary["prompt_tokens"] = asInt64(row["prompt_tokens"])
				summary["completion_tokens"] = asInt64(row["completion_tokens"])
				summary["tokens"] = asInt64(row["total_tokens"])
				summary["credits"] = round4(asFloat(row["credits"]))
			}
			if row, err := queryRowMap(db,
				"SELECT COALESCE(SUM(total_tokens),0) AS tokens, COALESCE(SUM(credits),0) AS credits "+
					"FROM usage_events WHERE created_at >= ? AND created_at <= ? AND COALESCE(NULLIF(provider,''),'trae') = ?",
				monthStart.Unix(), until, providerFilter); err == nil {
				monthTokens = asInt64(row["tokens"])
				monthCredits = round4(asFloat(row["credits"]))
			}
		}
		monthModelsQuery := "SELECT COUNT(DISTINCT CASE WHEN model <> '' THEN model END) AS n FROM usage_events " +
			"WHERE created_at >= ? AND created_at <= ?"
		monthModelsArgs := []any{monthStart.Unix(), until}
		if providerFilter != "" {
			monthModelsQuery += " AND COALESCE(NULLIF(provider,''),'trae') = ?"
			monthModelsArgs = append(monthModelsArgs, providerFilter)
		}
		if row, err := queryRowMap(db, monthModelsQuery, monthModelsArgs...); err == nil {
			monthModels = asInt64(row["n"])
		}
	}

	var breakdownSince int64
	switch breakdownRange {
	case "week":
		offset := (int(now.Weekday()) + 6) % 7
		breakdownSince = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).AddDate(0, 0, -offset).Unix()
	case "month":
		breakdownSince = monthStart.Unix()
	case "all":
		breakdownSince = 0
	default:
		breakdownSince = dayStart.Unix()
	}
	// 按 Key / 模型明细：一次扫描事件表同时汇总两者，支持今日/本周/本月/全部。
	type agg struct {
		requests int64
		tokens   int64
		credits  float64
	}
	keyAgg, modelAgg := map[string]*agg{}, map[string]*agg{}
	periodModels := map[string]bool{}
	var totalTokens, totalRequests int64
	var totalCredits float64
	add := func(target map[string]*agg, id string, tokens int64, credits float64) {
		item := target[id]
		if item == nil {
			item = &agg{}
			target[id] = item
		}
		item.requests++
		item.tokens += tokens
		item.credits += credits
	}
	if a.db != nil && a.db.Read() != nil {
		query := "SELECT api_key_id, model, COALESCE(total_tokens,0) AS tokens, COALESCE(credits,0) AS credits, created_at " +
			"FROM usage_events WHERE created_at >= ? AND created_at <= ?"
		args := []any{breakdownSince, until}
		if providerFilter != "" {
			query += " AND COALESCE(NULLIF(provider, ''), 'trae') = ?"
			args = append(args, providerFilter)
		}
		if rows, err := queryRowsMap(a.db.Read(), query, args...); err == nil {
			for _, row := range rows {
				tokens := asInt64(row["tokens"])
				credits := asFloat(row["credits"])
				modelID := asString(row["model"])
				add(keyAgg, asString(row["api_key_id"]), tokens, credits)
				add(modelAgg, modelID, tokens, credits)
				totalTokens += tokens
				totalCredits += credits
				totalRequests++
				if asInt64(row["created_at"]) >= since && modelID != "" {
					periodModels[modelID] = true
				}
			}
		}
	}
	toRows := func(source map[string]*agg) []map[string]any {
		out := make([]map[string]any, 0, len(source))
		for id, item := range source {
			out = append(out, map[string]any{
				"id": id, "requests": item.requests, "tokens": item.tokens, "credits": item.credits,
			})
		}
		return out
	}
	keyRows, modelRows := toRows(keyAgg), toRows(modelAgg)
	keyNames := a.usageNameMap(r.Context(), "SELECT id, name FROM api_keys")

	buildBreakdown := func(rows []map[string]any, kind string) []map[string]any {
		totalTokens := int64(0)
		totalCredits := 0.0
		for _, row := range rows {
			totalTokens += asInt64(row["tokens"])
			totalCredits += asFloat(row["credits"])
		}
		out := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			id := asString(row["id"])
			name := id
			switch kind {
			case "key":
				if v := keyNames[id]; v != "" {
					name = v
				} else if id == "" {
					name = "未绑定 Key"
				}
			default:
				if id == "" {
					name = "未知模型"
				}
			}
			tokenCount := asInt64(row["tokens"])
			creditValue := round4(asFloat(row["credits"]))
			tokenShare := 0.0
			creditShare := 0.0
			if totalTokens > 0 {
				tokenShare = round2(float64(tokenCount) / float64(totalTokens) * 100)
			}
			if totalCredits > 0 {
				creditShare = round2(creditValue / totalCredits * 100)
			}
			out = append(out, map[string]any{
				"id": id, "name": name, "requests": asInt64(row["requests"]),
				"tokens": tokenCount, "credits": creditValue,
				"token_share": tokenShare, "credit_share": creditShare,
			})
		}
		sort.SliceStable(out, func(i, j int) bool {
			return asInt64(out[i]["tokens"])+int64(asFloat(out[i]["credits"])*1000) >
				asInt64(out[j]["tokens"])+int64(asFloat(out[j]["credits"])*1000)
		})
		return out
	}

	byKey := buildBreakdown(keyRows, "key")
	byModel := buildBreakdown(modelRows, "model")
	summary["models"] = int64(len(periodModels))

	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "period": period, "generated_at": now.Unix(),
		"range":           map[string]any{"start": since, "end": until, "start_day": start.Format("2006-01-02"), "end_day": today},
		"live":            a.usageLivePayload(r.Context(), period, providerFilter),
		"month":           map[string]any{"tokens": monthTokens, "credits": monthCredits, "models": monthModels},
		"summary":         summary,
		"breakdown_range": breakdownRange,
		"breakdown_totals": map[string]any{
			"tokens": totalTokens, "credits": round4(totalCredits), "requests": totalRequests,
		},
		"by_key":   byKey,
		"by_model": byModel,
	})
}

// handleUsageTrend 提供用量页「使用趋势」卡片数据：按月（每日）或按年（每月）。
func (a *Admin) handleUsageTrend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rangeKey := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("range")))
	if rangeKey != "year" {
		rangeKey = "month"
	}
	providerFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("provider")))
	if providerFilter == "all" || providerFilter == "default" {
		providerFilter = ""
	}
	now := time.Now()
	today := now.Format("2006-01-02")
	type point struct {
		Label                                                     string
		Tokens, Credits, Requests                                 float64
		PromptTokens, CompletionTokens, CachedTokens, BilledCount int64
		BilledCached, BilledPrompt                                int64
	}
	points := []*point{}
	if rangeKey == "month" {
		start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
		byDay := map[string]*point{}
		for d := start; !d.After(now); d = d.AddDate(0, 0, 1) {
			label := d.Format("2006-01-02")
			p := &point{Label: label}
			points = append(points, p)
			byDay[label] = p
		}
		if a.db != nil && a.db.Read() != nil {
			var rows []map[string]any
			var err error
			if providerFilter == "" {
				rows, err = queryRowsMap(a.db.Read(),
					"SELECT day, SUM(requests) AS requests, SUM(prompt_tokens) AS prompt_tokens, SUM(completion_tokens) AS completion_tokens, "+
						"SUM(total_tokens) AS total_tokens, SUM(cached_tokens) AS cached_tokens, SUM(credits) AS credits, "+
						"SUM(billed_cached) AS billed_cached, SUM(billed_prompt) AS billed_prompt, SUM(billed_count) AS billed_count "+
						"FROM usage_daily WHERE day >= ? AND day <= ? GROUP BY day ORDER BY day",
					start.Format("2006-01-02"), today)
			} else {
				rows, err = queryRowsMap(a.db.Read(),
					"SELECT strftime('%Y-%m-%d', created_at, 'unixepoch', 'localtime') AS day, COUNT(*) AS requests, "+
						"COALESCE(SUM(prompt_tokens),0) AS prompt_tokens, COALESCE(SUM(completion_tokens),0) AS completion_tokens, "+
						"COALESCE(SUM(total_tokens),0) AS total_tokens, COALESCE(SUM(cached_tokens),0) AS cached_tokens, "+
						"COALESCE(SUM(credits),0) AS credits, "+
						"COALESCE(SUM(CASE WHEN billing_ok <> 0 THEN 1 ELSE 0 END),0) AS billed_count, "+
						"COALESCE(SUM(CASE WHEN billing_ok <> 0 THEN cached_tokens ELSE 0 END),0) AS billed_cached, "+
						"COALESCE(SUM(CASE WHEN billing_ok <> 0 THEN prompt_tokens ELSE 0 END),0) AS billed_prompt "+
						"FROM usage_events WHERE created_at >= ? AND created_at <= ? AND COALESCE(NULLIF(provider,''),'trae') = ? GROUP BY day",
					start.Unix(), now.Unix(), providerFilter)
			}
			if err == nil {
				for _, row := range rows {
					p := byDay[asString(row["day"])]
					if p == nil {
						continue
					}
					p.Requests = float64(asInt64(row["requests"]))
					p.PromptTokens = asInt64(row["prompt_tokens"])
					p.CompletionTokens = asInt64(row["completion_tokens"])
					p.Tokens = float64(asInt64(row["total_tokens"]))
					p.CachedTokens = asInt64(row["cached_tokens"])
					p.Credits = asFloat(row["credits"])
					p.BilledCached = asInt64(row["billed_cached"])
					p.BilledPrompt = asInt64(row["billed_prompt"])
					p.BilledCount = asInt64(row["billed_count"])
				}
			}
		}
	} else {
		byMonth := map[string]*point{}
		for m := 1; m <= int(now.Month()); m++ {
			label := time.Date(now.Year(), time.Month(m), 1, 0, 0, 0, 0, now.Location()).Format("2006-01")
			p := &point{Label: label}
			points = append(points, p)
			byMonth[label] = p
		}
		if a.db != nil && a.db.Read() != nil {
			var rows []map[string]any
			var err error
			if providerFilter == "" {
				rows, err = queryRowsMap(a.db.Read(),
					"SELECT substr(day,1,7) AS month, SUM(requests) AS requests, SUM(prompt_tokens) AS prompt_tokens, "+
						"SUM(completion_tokens) AS completion_tokens, SUM(total_tokens) AS total_tokens, "+
						"SUM(cached_tokens) AS cached_tokens, SUM(credits) AS credits, "+
						"SUM(billed_cached) AS billed_cached, SUM(billed_prompt) AS billed_prompt, SUM(billed_count) AS billed_count "+
						"FROM usage_daily WHERE day >= ? AND day <= ? GROUP BY month ORDER BY month",
					time.Date(now.Year(), 1, 1, 0, 0, 0, 0, now.Location()).Format("2006-01-02"), today)
			} else {
				rows, err = queryRowsMap(a.db.Read(),
					"SELECT strftime('%Y-%m', created_at, 'unixepoch', 'localtime') AS month, COUNT(*) AS requests, "+
						"COALESCE(SUM(prompt_tokens),0) AS prompt_tokens, COALESCE(SUM(completion_tokens),0) AS completion_tokens, "+
						"COALESCE(SUM(total_tokens),0) AS total_tokens, COALESCE(SUM(cached_tokens),0) AS cached_tokens, "+
						"COALESCE(SUM(credits),0) AS credits, "+
						"COALESCE(SUM(CASE WHEN billing_ok <> 0 THEN 1 ELSE 0 END),0) AS billed_count, "+
						"COALESCE(SUM(CASE WHEN billing_ok <> 0 THEN cached_tokens ELSE 0 END),0) AS billed_cached, "+
						"COALESCE(SUM(CASE WHEN billing_ok <> 0 THEN prompt_tokens ELSE 0 END),0) AS billed_prompt "+
						"FROM usage_events WHERE created_at >= ? AND created_at <= ? AND COALESCE(NULLIF(provider,''),'trae') = ? GROUP BY month",
					time.Date(now.Year(), 1, 1, 0, 0, 0, 0, now.Location()).Unix(), now.Unix(), providerFilter)
			}
			if err == nil {
				for _, row := range rows {
					p := byMonth[asString(row["month"])]
					if p == nil {
						continue
					}
					p.Requests = float64(asInt64(row["requests"]))
					p.PromptTokens = asInt64(row["prompt_tokens"])
					p.CompletionTokens = asInt64(row["completion_tokens"])
					p.Tokens = float64(asInt64(row["total_tokens"]))
					p.CachedTokens = asInt64(row["cached_tokens"])
					p.Credits = asFloat(row["credits"])
					p.BilledCached = asInt64(row["billed_cached"])
					p.BilledPrompt = asInt64(row["billed_prompt"])
					p.BilledCount = asInt64(row["billed_count"])
				}
			}
		}
	}
	var totalTokens, totalCredits, totalRequests float64
	var totalPrompt, totalCompletion, totalCached, totalBilled, totalBilledCached, totalBilledPrompt int64
	series := make([]map[string]any, 0, len(points))
	for _, p := range points {
		totalTokens += p.Tokens
		totalCredits += p.Credits
		totalRequests += p.Requests
		totalPrompt += p.PromptTokens
		totalCompletion += p.CompletionTokens
		totalCached += p.CachedTokens
		totalBilled += p.BilledCount
		totalBilledCached += p.BilledCached
		totalBilledPrompt += p.BilledPrompt
		series = append(series, map[string]any{
			"label": p.Label, "tokens": int64(p.Tokens), "credits": round4(p.Credits),
			"requests": int64(p.Requests), "prompt_tokens": p.PromptTokens,
			"completion_tokens": p.CompletionTokens, "cached_tokens": p.CachedTokens,
		})
	}
	cacheHitRate := 0.0
	if totalBilledPrompt > 0 {
		cacheHitRate = round2(float64(totalBilledCached) / float64(totalBilledPrompt) * 100)
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "range": rangeKey, "generated_at": now.Unix(),
		"series": series,
		"totals": map[string]any{
			"tokens": int64(totalTokens), "credits": round4(totalCredits), "requests": int64(totalRequests),
			"prompt_tokens": totalPrompt, "completion_tokens": totalCompletion, "cached_tokens": totalCached,
			"cache_hit_rate": cacheHitRate, "billed_count": totalBilled,
		},
	})
}

func usageProviderTokenRate(db *sql.DB, provider string, since, until int64) float64 {
	row, err := queryRowMap(db,
		"SELECT COALESCE(SUM(completion_tokens),0) AS tokens, "+
			"COALESCE(SUM(CASE WHEN latency_ms > first_token_ms THEN latency_ms - first_token_ms ELSE latency_ms END),0) AS ms "+
			"FROM usage_events WHERE created_at >= ? AND created_at <= ? AND COALESCE(NULLIF(provider,''),'trae') = ?",
		since, until, provider)
	if err != nil || row == nil {
		return 0
	}
	tokens, ms := asInt64(row["tokens"]), asInt64(row["ms"])
	if tokens <= 0 || ms <= 0 {
		return 0
	}
	return round1(float64(tokens) * 1000 / float64(ms))
}

func (a *Admin) usageNameMap(ctx context.Context, query string) map[string]string {
	out := map[string]string{}
	if a.db == nil || a.db.Read() == nil {
		return out
	}
	rows, err := queryRowsMap(a.db.Read(), query)
	if err != nil {
		return out
	}
	for _, row := range rows {
		id := asString(row["id"])
		name := asString(row["name"])
		if id != "" && name != "" {
			out[id] = name
		}
	}
	return out
}

func (a *Admin) usageAccountNameMap(ctx context.Context) map[string]string {
	out := map[string]string{}
	if a.db == nil || a.db.Read() == nil {
		return out
	}
	rows, err := queryRowsMap(a.db.Read(), "SELECT id, label, username, user_id FROM accounts")
	if err != nil {
		return out
	}
	for _, row := range rows {
		id := asString(row["id"])
		name := asString(row["label"])
		if name == "" {
			name = asString(row["username"])
		}
		if name == "" {
			name = asString(row["user_id"])
		}
		if id != "" && name != "" {
			out[id] = name
		}
	}
	return out
}
