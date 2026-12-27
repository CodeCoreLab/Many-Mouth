package buddy

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

// TestBuddyLiveProbe 是单项真实接口探测，默认跳过；每项只发少量只读请求，用来确认返回结构：
//
//	BUDDY_LIVE_PROBE=checkin_status go test ./internal/backends/buddy -run TestBuddyLiveProbe -v
//	BUDDY_LIVE_PROBE=growth_tasks  同上，成长任务列表（1 个请求，不领取）
//	BUDDY_LIVE_PROBE=growth_streak 同上，连登状态（1 个请求，不兑换）
//	BUDDY_LIVE_PROBE=travel        同上，旅行地点与状态（2 个请求，不派出、不领取）
//	BUDDY_LIVE_PROBE=lottery       同上，抽奖概况（1 个请求，不抽奖）
//	BUDDY_LIVE_PROBE=gift          同上，新人礼包与补偿的状态（2 个请求，不领取）
//	BUDDY_LIVE_PROBE=invite        同上，邀请进度（1 个请求）
//	BUDDY_LIVE_PROBE=chat          同上，发一条最短的流式对话，走正式的对话链路与完整请求头
//
// BUDDY_LIVE_SMOKE_ROOT、BUDDY_LIVE_SMOKE_ACCOUNT_ID、BUDDY_LIVE_SMOKE_MODEL 的含义与 TestBuddyLiveSmoke 相同。
// 进程里关闭积分刷新与自动活动，除探测本身外不发其他请求；对话会写入账号日志与最近使用时间。
func TestBuddyLiveProbe(t *testing.T) {
	probe := os.Getenv("BUDDY_LIVE_PROBE")
	switch probe {
	case "checkin_status", "growth_tasks", "growth_streak", "travel", "lottery", "gift", "invite", "chat":
	default:
		t.Skip("set BUDDY_LIVE_PROBE=checkin_status|growth_tasks|growth_streak|travel|lottery|gift|invite|chat to run a single live probe")
	}
	root := os.Getenv("BUDDY_LIVE_SMOKE_ROOT")
	if root == "" {
		root = filepath.Join("..", "..", "..")
	}
	t.Setenv("BUDDY_CREDITS_REFRESH", "0")
	t.Setenv("BUDDY_CHECKIN", "0")
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	db, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()
	p := New(cfg, db).(*Provider)
	if p.acctClient == nil || p.accounts == nil || !p.accounts.Ready() {
		t.Fatal("native account pool unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	records, err := p.accounts.List(ctx)
	if err != nil {
		t.Fatalf("list accounts: %v", err)
	}
	wantID := os.Getenv("BUDDY_LIVE_SMOKE_ACCOUNT_ID")
	var rec *account.Record
	var tokens account.Tokens
	for i := range records {
		item := &records[i]
		if account.PendingAccount(item.ID) || item.EffectiveStatus() != account.StatusActive {
			continue
		}
		if wantID != "" && item.ID != wantID {
			continue
		}
		loaded, err := p.accounts.LoadTokens(ctx, item.ID)
		// 只用访问令牌还没到期的账号，探测前不需要换票。
		if err != nil || loaded.AccessToken == "" || loaded.AccessExpiresAt <= time.Now().Unix() {
			continue
		}
		rec, tokens = item, loaded
		break
	}
	if rec == nil {
		t.Fatalf("no usable account found (set BUDDY_LIVE_SMOKE_ACCOUNT_ID to pick one)")
	}
	t.Logf("probe=%s account=%s endpoint=%s", probe, maskID(rec.ID), rec.Endpoint)

	switch probe {
	case "checkin_status":
		status, err := p.acctClient.CheckinStatus(ctx, tokens.AccessToken, rec.UID, rec.EnterpriseID, rec.Domain)
		if err != nil {
			t.Fatalf("checkin status: %v", err)
		}
		t.Logf("checkin status: active=%v today_checked_in=%v streak_days=%d daily_credit=%g today_credit=%g cumulative_days=%d total_credits=%g milestones=%d tier=%+v",
			status.Active, status.TodayCheckedIn, status.StreakDays, status.DailyCredit, status.TodayCredit,
			status.CumulativeDays, status.TotalCredits, len(status.Milestones), status.Tier)
		for i, item := range status.Milestones {
			t.Logf("milestone[%d]: days=%d type=%s credit=%g claimed=%v", i, item.Days, item.Type, item.Credit, item.Claimed)
		}
	case "growth_tasks":
		tasks, err := p.acctClient.GrowthTasks(ctx, tokens.AccessToken, rec.UID, rec.EnterpriseID, rec.Domain)
		if err != nil {
			t.Fatalf("growth tasks: %v", err)
		}
		t.Logf("growth tasks: %d", len(tasks))
		for i, task := range tasks {
			t.Logf("task[%d]: code=%s type=%s accept_status=%s progress=%d/%d locked=%v reward=%s credit=%g energy=%g manual_url=%v",
				i, task.Code, task.Type, task.AcceptStatus, task.Progress, task.Target, task.Locked, task.RewardType,
				task.RewardCredit, task.RewardEnergy, task.JumpURL != "")
		}
	case "growth_streak":
		streak, err := p.acctClient.GrowthStreak(ctx, tokens.AccessToken, rec.UID, rec.EnterpriseID, rec.Domain)
		if err != nil {
			t.Fatalf("growth streak: %v", err)
		}
		t.Logf("growth streak: days=%d next_tier=%q makeup_cards=%d/%d", streak.Days, streak.NextTier, streak.MakeupCards, streak.MakeupCardsMax)
		for _, tier := range streak.Tiers {
			t.Logf("tier %s: days=%d status=%s credit=%g energy=%g cards=%d chances=%d",
				tier.Tier, tier.Days, tier.Status, tier.Credit, tier.Energy, tier.Cards, tier.Chances)
		}
	case "travel":
		locations, err := p.acctClient.TravelConfig(ctx, tokens.AccessToken, rec.UID, rec.EnterpriseID, rec.Domain)
		if err != nil {
			t.Fatalf("travel config: %v", err)
		}
		t.Logf("travel locations: %d", len(locations))
		for i, location := range locations {
			t.Logf("location[%d]: id=%s name=%s expire_at=%d", i, location.ID, location.Name, location.ExpireAt)
		}
		status, err := p.acctClient.TravelStatus(ctx, tokens.AccessToken, rec.UID, rec.EnterpriseID, rec.Domain)
		if err != nil {
			t.Fatalf("travel status: %v", err)
		}
		locationName := ""
		if status.Location != nil {
			locationName = status.Location.Name
		}
		t.Logf("travel status: state=%s location=%s depart_at=%d arrive_at=%d daily_limit_reached=%v reward_type=%s credit=%g energy=%g",
			status.State, locationName, status.DepartAt, status.ArriveAt, status.DailyLimitReached,
			status.RewardType, status.RewardCredit, status.RewardEnergy)
	case "lottery":
		summary, err := p.acctClient.LotterySummary(ctx, tokens.AccessToken, rec.UID, rec.EnterpriseID, rec.Domain)
		if err != nil {
			t.Fatalf("lottery summary: %v", err)
		}
		t.Logf("lottery: enabled=%v chances=%d", summary.Enabled, summary.Chances)
	case "gift":
		gift, err := p.acctClient.GiftStatus(ctx, tokens.AccessToken, rec.UID, rec.EnterpriseID, rec.Domain)
		if err != nil {
			t.Fatalf("gift status: %v", err)
		}
		t.Logf("gift: active=%v claimed=%v end_at=%d badge=%q", gift.Active, gift.Claimed, gift.EndAt, gift.BadgeText)
		compensation, err := p.acctClient.CompensationStatus(ctx, tokens.AccessToken, rec.UID, rec.EnterpriseID, rec.Domain)
		if err != nil {
			t.Fatalf("compensation status: %v", err)
		}
		t.Logf("compensation: active=%v claimed=%v end_at=%d", compensation.Active, compensation.Claimed, compensation.EndAt)
	case "invite":
		progress, err := p.acctClient.InviteProgress(ctx, tokens.AccessToken, rec.UID, rec.EnterpriseID, rec.Domain)
		if err != nil {
			t.Fatalf("invite progress: %v", err)
		}
		t.Logf("invite: count=%d valid=%d max=%d total_credits=%g code_present=%v",
			progress.InviteCount, progress.ValidInviteCount, progress.MaxInviteCount, progress.TotalCredits, progress.InviteCode != "")
	case "chat":
		modelName := os.Getenv("BUDDY_LIVE_SMOKE_MODEL")
		if modelName == "" {
			modelName = "deepseek-v4.1-flash"
		}
		stream, err := p.openNativeChat(ctx, &model.ChatRequest{
			Model:     modelName,
			MaxTokens: 16,
			Messages:  []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
		}, &model.AccountRef{ID: rec.ID, Provider: providerID})
		if err != nil {
			t.Fatalf("open chat: %v", err)
		}
		text, usage, finish := readNativeStream(t, stream)
		t.Logf("chat: model=%s finish=%q usage=%+v text=%q", modelName, finish, usage, text)
	}
}
