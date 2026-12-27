package buddy

import (
	"context"
	"database/sql"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"errors"
	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/credit"
	"io"
)

// creditsHandler 暴露仪表盘与账号页使用的 /credits 接口（相对路径），响应结构与 trae / xhx 一致。
func (p *Provider) creditsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.accounts == nil || !p.accounts.Ready() {
			adminapi.WriteError(w, http.StatusServiceUnavailable, "buddy account pool unavailable")
			return
		}
		switch strings.TrimSuffix(r.URL.Path, "/") {
		case "/credits":
			p.handleCredits(w, r)
		case "/credits/refresh":
			p.handleCreditsRefresh(w, r)
		case "/credits/history":
			p.handleCreditsHistory(w, r)
		default:
			adminapi.WriteError(w, http.StatusNotFound, "not found")
		}
	})
}

// handleCreditsRefresh 是统一的积分刷新入口：POST {account_id?, pool_id?}，批量后台执行并立即返回。
func (p *Provider) handleCreditsRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		AccountID string `json:"account_id"`
		PoolID    string `json:"pool_id"`
	}
	if err := adminapi.DecodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
		adminapi.WriteError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	accountID := strings.TrimSpace(firstNonEmpty(body.AccountID, r.URL.Query().Get("account_id")))
	poolID := strings.TrimSpace(firstNonEmpty(body.PoolID, r.URL.Query().Get("pool_id")))
	// 单账号刷新同步返回结果，与 xhx 一致，供账号页立即提示成功/失败。
	if accountID != "" {
		rec, err := p.accounts.Get(r.Context(), accountID)
		if err != nil {
			adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if rec == nil {
			adminapi.WriteError(w, http.StatusNotFound, "account not found")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), creditsTimeout)
		ok, errText := p.refreshAccountCreditsWith(ctx, *rec, true)
		cancel()
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "started": true,
			"refreshed": []map[string]any{{"uid": rec.ID, "ok": ok, "error": errText}},
		})
		return
	}
	started := p.refreshCreditsAsync(accountID, poolID)
	message := ""
	if !started {
		message = "已有一轮积分刷新在进行，完成后自动更新"
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "started": started, "message": message, "refreshing": p.creditsRefreshing.Load(),
	})
}

// handleCredits 返回剩余积分与各账号明细；POST 时在后台触发一次刷新并立即返回：
// account_id 指定单个账号，pool_id 限定账号池范围，都没有时刷新全部账号。
// 账号明细另带最近一次同步的套餐资料（plan / is_pro / edition / plan_expire_at / auto_renew）与资源包摘要 packages。
func (p *Provider) handleCredits(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		started, message := false, ""
		if r.URL.Query().Get("refresh") != "" {
			started = p.refreshCreditsAsync(r.URL.Query().Get("account_id"), r.URL.Query().Get("pool_id"))
			if !started {
				message = "已有一轮积分刷新在进行，完成后自动更新"
			}
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "started": started, "message": message, "refreshing": p.creditsRefreshing.Load(),
		})
		return
	}
	if r.Method != http.MethodGet {
		adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	ctx := r.Context()
	records, err := p.accounts.List(ctx)
	if err != nil {
		adminapi.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	snaps, _ := credit.Snapshots(ctx, p.db, credit.ProviderBuddy)
	// 套餐资料与资源包列表来自最近一次同步（随积分刷新一起更新），这里不请求上游。
	profiles, _ := p.accounts.LoadProfileRecords(ctx)
	usedByAccount := p.usedTodayByAccount(ctx)
	todayUsed := 0.0
	for _, used := range usedByAccount {
		todayUsed += used
	}
	total := 0.0
	items := make([]map[string]any, 0, len(records))
	for _, rec := range records {
		balance := 0.0
		if snap, ok := snaps[rec.ID]; ok && snap.SyncedAt > 0 {
			balance = math.Max(0, snap.Available)
		}
		total += balance
		expiring := []map[string]any{}
		unlimited := false
		if billing, err := p.accounts.LoadBilling(ctx, rec.ID); err == nil && billing != nil {
			unlimited = billing.Unlimited
			for _, pack := range billing.Expiring {
				expiring = append(expiring, map[string]any{
					"name": pack.Name, "remaining": pack.Remaining, "expire_at": pack.ExpireAt,
				})
			}
		}
		items = append(items, creditsAccountItem(rec, profiles[rec.ID], balance, usedByAccount[rec.ID], unlimited, expiring))
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"supported": true, "available": roundCredits(total), "today_used": roundCredits(todayUsed),
		"used_today": roundCredits(todayUsed),
		"week_net":   roundCredits(p.creditNet(ctx, "week")),
		"month_net":  roundCredits(p.creditNet(ctx, "month")),
		"entries":    []any{},
		"refreshing": p.creditsRefreshing.Load(),
		"accounts":   items,
	})
}

// creditNet 返回指定日历范围内统一积分流水的净额（收入减支出）。
func (p *Provider) creditNet(ctx context.Context, rangeKey string) float64 {
	if p == nil || p.db == nil {
		return 0
	}
	start, end := calendarRange(rangeKey)
	income, expense, err := credit.HistoryByDay(ctx, p.db, credit.ProviderBuddy, start.Format("2006-01-02"), end.Format("2006-01-02"))
	if err != nil {
		return 0
	}
	net := 0.0
	for _, value := range income {
		net += value
	}
	for _, value := range expense {
		net -= value
	}
	return net
}

// creditsAccountItem 组装 /credits 里单个账号的那一项。套餐资料与资源包列表取自最近一次同步：
// 同步过套餐资料时 plan 是套餐名称，否则退回账号类型；没有同步过的套餐字段为空值。
// 原有字段保持不变，account_type 与 packages 等为新增字段；packages[] 只带摘要（名称、剩余、总量、到期、自动续费）。
func creditsAccountItem(rec account.Record, stored account.ProfileRecord, balance, usedToday float64, unlimited bool, expiring []map[string]any) map[string]any {
	packs := []account.Package{}
	packages := []map[string]any{}
	if stored.Packages != nil {
		packs = stored.Packages.Packages
		for _, pack := range packs {
			packages = append(packages, map[string]any{
				"name": pack.Name, "remaining": pack.Remaining, "total": pack.Total,
				"expire_at": pack.ExpireAt, "auto_renew": pack.AutoRenew,
			})
		}
	}
	plan, isPro, edition, planExpireAt, autoRenew := rec.AccountType, any(nil), "", any(nil), any(nil)
	if stored.Profile != nil {
		plan, isPro, edition, planExpireAt, autoRenew = stored.Profile.PlanName(packs), stored.Profile.IsPro,
			stored.Profile.Edition, profileUnix(stored.Profile.ExpireAt), stored.Profile.AutoRenew
	}
	return map[string]any{
		"account_id": rec.ID, "balance": roundCredits(balance), "used_today": roundCredits(usedToday),
		"plan": plan, "unlimited": unlimited, "expiring": expiring,
		"account_type": rec.AccountType, "is_pro": isPro, "edition": edition,
		"plan_expire_at": planExpireAt, "auto_renew": autoRenew, "packages": packages,
	}
}

// profileUnix 把 Unix 秒换成接口字段：没有有效时间（不大于 0）时为 null。
func profileUnix(value int64) any {
	if value <= 0 {
		return nil
	}
	return value
}

// usedTodayByAccount 按账号汇总今日已消耗积分（来自 usage_events，与仪表盘一致）。
func (p *Provider) usedTodayByAccount(ctx context.Context) map[string]float64 {
	out := map[string]float64{}
	if p.db == nil || p.db.Read() == nil {
		return out
	}
	now := time.Now().In(creditsLoc)
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, creditsLoc).Unix()
	rows, err := p.db.Read().QueryContext(ctx,
		`SELECT account_id, COALESCE(SUM(credits), 0) FROM usage_events
		 WHERE COALESCE(NULLIF(provider,''),'trae') = ? AND created_at >= ? GROUP BY account_id`,
		providerID, todayStart)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var accountID string
		var used float64
		if rows.Scan(&accountID, &used) == nil {
			out[accountID] = used
		}
	}
	return out
}

// handleCreditsHistory 返回日历口径的每日积分收支；流水为空时退回按请求记录估算的支出。
func (p *Provider) handleCreditsHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rangeRaw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("range")))
	if rangeRaw == "" {
		rangeRaw = "week"
	}
	start, end := calendarRange(rangeRaw)
	labels := make([]string, 0, 31)
	daySet := map[string]bool{}
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		label := d.Format("2006-01-02")
		labels = append(labels, label)
		daySet[label] = true
	}
	incomeByDay, expenseByDay := map[string]float64{}, map[string]float64{}
	totalIncome, totalExpense := 0.0, 0.0
	if p.db != nil && p.db.Read() != nil {
		income, expense, err := credit.HistoryByDay(r.Context(), p.db, credit.ProviderBuddy, labels[0], labels[len(labels)-1])
		if err == nil {
			for day, value := range income {
				if daySet[day] {
					incomeByDay[day] = value
					totalIncome += value
				}
			}
			for day, value := range expense {
				if daySet[day] {
					expenseByDay[day] = value
					totalExpense += value
				}
			}
		}
		if totalIncome == 0 && totalExpense == 0 {
			estimateCreditsByDay(r.Context(), p.db.Read(), start, end, expenseByDay, &totalExpense)
		}
	}
	series := make([]map[string]any, 0, len(labels))
	for _, day := range labels {
		series = append(series, map[string]any{
			"date": day, "income": roundCredits(incomeByDay[day]), "expense": roundCredits(expenseByDay[day]),
		})
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"range": rangeRaw, "range_days": len(labels),
		"start": start.Format("2006-01-02"), "end": end.Format("2006-01-02"),
		"series": series,
		"totals": map[string]any{
			"income": roundCredits(totalIncome), "expense": roundCredits(totalExpense),
			"net": roundCredits(totalIncome - totalExpense),
		},
	})
}

// estimateCreditsByDay 按请求记录的估算积分汇总每日支出。
func estimateCreditsByDay(ctx context.Context, db *sql.DB, start, end time.Time, byDay map[string]float64, total *float64) {
	rows, err := db.QueryContext(ctx,
		`SELECT created_at, credits FROM usage_events
		 WHERE COALESCE(NULLIF(provider,''),'trae') = ? AND created_at >= ? AND created_at < ?`,
		providerID, start.Unix(), end.AddDate(0, 0, 1).Unix())
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var createdAt int64
		var value sql.NullFloat64
		if rows.Scan(&createdAt, &value) != nil || !value.Valid {
			continue
		}
		day := time.Unix(createdAt, 0).In(creditsLoc).Format("2006-01-02")
		byDay[day] += value.Float64
		*total += value.Float64
	}
}

// calendarRange 把 range 参数换算为日历口径的起止日期（北京时间）：today / week / month / 最近 N 天。
func calendarRange(value string) (time.Time, time.Time) {
	now := time.Now().In(creditsLoc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, creditsLoc)
	switch value {
	case "today", "1d":
		return today, today
	case "month", "30d":
		start := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, creditsLoc)
		return start, start.AddDate(0, 1, -1)
	case "week", "7d":
		weekday := int(today.Weekday())
		if weekday == 0 {
			weekday = 7
		}
		start := today.AddDate(0, 0, -(weekday - 1))
		return start, start.AddDate(0, 0, 6)
	}
	days := 7
	if n, err := strconv.Atoi(strings.TrimSuffix(value, "d")); err == nil && n > 0 {
		days = n
	}
	return today.AddDate(0, 0, -(days - 1)), today
}

func roundCredits(value float64) float64 {
	return math.Round(value*10000) / 10000
}
