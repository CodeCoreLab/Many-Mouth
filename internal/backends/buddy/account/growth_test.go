package account

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newGrowthServer 起一个假成长中心并返回指向它的客户端；同一账号的请求间隔调到最小，测试不必等待。
func newGrowthServer(t *testing.T, respond func(w http.ResponseWriter, r *http.Request)) (*Client, *profileRecorder) {
	t.Helper()
	f := &profileRecorder{respond: respond}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return NewClient(Config{Endpoint: srv.URL, AccountMinInterval: time.Millisecond}, srv.Client()), f
}

func replyJSON(w http.ResponseWriter, status int, body string) {
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// TestGrowthTasksMapsStatusAndRewards 任务列表按官网写法解析：领取状态、进度、奖励类型，以及没有奖励的任务。
func TestGrowthTasksMapsStatusAndRewards(t *testing.T) {
	c, f := newGrowthServer(t, func(w http.ResponseWriter, r *http.Request) {
		replyJSON(w, http.StatusOK, `{"code":0,"data":{"tasks":[
			{"task_code":"first_buddy","title":"领取 Buddy","task_desc":"领取你的第一只 Buddy","task_type":"beginner",
			 "accept_status":"completed","progress":{"current":1,"target":1},"reward_buddy":true,"has_reward":true},
			{"task_code":"chat_3","title":"完成 3 次对话","accept_status":"in_progress","progress":{"current":"2","target":3},
			 "reward_credit":50,"jump_url":"workbuddy://chat"},
			{"task_code":"energy_task","title":"攒能量","accept_status":"not_accepted","reward_energy":20,"locked":true},
			{"task_code":"badge_task","title":"点亮徽章","accept_status":"claimed","badge_name":"starter"},
			{"task_code":"no_reward","title":"无奖励","accept_status":"accepted","has_reward":false,"reward_credit":9}
		]}}`)
	})
	tasks, err := c.GrowthTasks(context.Background(), "tok-growth", "uid-1", "", "")
	if err != nil {
		t.Fatalf("GrowthTasks: %v", err)
	}
	want := []GrowthTask{
		{Code: "first_buddy", Title: "领取 Buddy", Description: "领取你的第一只 Buddy", Type: "beginner", AcceptStatus: TaskCompleted, Progress: 1, Target: 1, RewardType: "buddy"},
		{Code: "chat_3", Title: "完成 3 次对话", AcceptStatus: TaskInProgress, Progress: 2, Target: 3, RewardType: "credit", RewardCredit: 50, JumpURL: "workbuddy://chat"},
		{Code: "energy_task", Title: "攒能量", AcceptStatus: TaskNotAccepted, RewardType: "energy", RewardEnergy: 20, Locked: true},
		{Code: "badge_task", Title: "点亮徽章", AcceptStatus: TaskClaimed, RewardType: "badge"},
		{Code: "no_reward", Title: "无奖励", AcceptStatus: TaskAccepted, RewardType: "none"},
	}
	if len(tasks) != len(want) {
		t.Fatalf("got %d tasks, want %d: %+v", len(tasks), len(want), tasks)
	}
	for i := range want {
		if tasks[i] != want[i] {
			t.Fatalf("tasks[%d] = %+v, want %+v", i, tasks[i], want[i])
		}
	}
	calls := f.callsFor(growthTasksPath)
	if len(calls) != 1 || calls[0].Method != http.MethodGet || calls[0].Body != "" {
		t.Fatalf("unexpected task list request: %+v", calls)
	}
	if head := calls[0].Header; head.Get("Authorization") != "Bearer tok-growth" || head.Get("X-User-Id") != "uid-1" {
		t.Fatalf("unexpected task list headers: %v", head)
	}
}

// TestGrowthTasksAcceptCollectsRejections 接受任务时把任务代码放在请求体里；被拒绝的任务带回原因，不算出错。
func TestGrowthTasksAcceptCollectsRejections(t *testing.T) {
	c, f := newGrowthServer(t, func(w http.ResponseWriter, r *http.Request) {
		replyJSON(w, http.StatusOK, `{"code":0,"data":{"results":[
			{"task_code":"chat_3","status":"ok"},
			{"task_code":"locked_one","status":"error","message":"prerequisite not met"}
		]}}`)
	})
	results, err := c.GrowthTasksAccept(context.Background(), "tok-growth", "uid-1", "", "", []string{"chat_3", "locked_one"})
	if err != nil {
		t.Fatalf("GrowthTasksAccept: %v", err)
	}
	if len(results) != 2 || !results[0].OK || results[0].Code != "chat_3" ||
		results[1].OK || results[1].Code != "locked_one" || results[1].Message != "prerequisite not met" {
		t.Fatalf("unexpected results: %+v", results)
	}
	calls := f.callsFor(growthTasksAcceptPath)
	if len(calls) != 1 || calls[0].Method != http.MethodPost || calls[0].Body != `{"task_codes":["chat_3","locked_one"]}` {
		t.Fatalf("unexpected accept request: %+v", calls)
	}
	if _, err := c.GrowthTasksAccept(context.Background(), "tok-growth", "uid-1", "", "", nil); err == nil {
		t.Fatal("accepting no task codes must fail before requesting upstream")
	}
}

// TestGrowthTaskClaimSubstitutesCode 领取任务奖励时任务代码写进路径，请求体是空对象。
func TestGrowthTaskClaimSubstitutesCode(t *testing.T) {
	c, f := newGrowthServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/activity/growth/tasks/chat_3/claim":
			replyJSON(w, http.StatusOK, `{"code":0,"data":{"credit":50,"energy":0}}`)
		case "/activity/growth/tasks/first_buddy/claim":
			replyJSON(w, http.StatusOK, `{"code":0,"data":{"energy":10,"buddy":{"instance_id":"b-1"}}}`)
		default:
			replyJSON(w, http.StatusForbidden, `{"code":14001,"msg":"task not completed"}`)
		}
	})
	reward, err := c.GrowthTaskClaim(context.Background(), "tok-growth", "uid-1", "", "", "chat_3")
	if err != nil || reward != (GrowthReward{Credit: 50}) {
		t.Fatalf("claim = %+v, %v; want 50 credits", reward, err)
	}
	if reward, err := c.GrowthTaskClaim(context.Background(), "tok-growth", "uid-1", "", "", "first_buddy"); err != nil || !reward.Buddy || reward.Energy != 10 {
		t.Fatalf("claim = %+v, %v; want a Buddy and 10 energy", reward, err)
	}
	if calls := f.callsFor("/activity/growth/tasks/chat_3/claim"); len(calls) != 1 || calls[0].Method != http.MethodPost || calls[0].Body != "{}" {
		t.Fatalf("unexpected claim request: %+v", calls)
	}
	// 上游拒绝时带回状态码与业务码；没有任务代码时不请求上游。
	_, err = c.GrowthTaskClaim(context.Background(), "tok-growth", "uid-1", "", "", "pending_one")
	var up *UpstreamError
	if !errors.As(err, &up) || up.Status != http.StatusForbidden || up.Code != 14001 {
		t.Fatalf("err = %v; want upstream error 14001", err)
	}
	before := len(f.calls)
	if _, err := c.GrowthTaskClaim(context.Background(), "tok-growth", "uid-1", "", "", " a/b "); err == nil || len(f.calls) != before {
		t.Fatalf("invalid task code must be rejected before requesting upstream: %v", err)
	}
}

// TestGrowthStreakOrdersTiers 连登状态始终按 7d、14d、28d 返回；上游没有给出某一档的状态时按天数推算。
func TestGrowthStreakOrdersTiers(t *testing.T) {
	c, _ := newGrowthServer(t, func(w http.ResponseWriter, r *http.Request) {
		replyJSON(w, http.StatusOK, `{"code":0,"data":{
			"streak":{"days":8,"next_tier":"14d","launch_date":"2026-12-01"},
			"redemption_status":{"tier_7d_status":"claimed","tier_14d_status":"available",
				"tiers":[{"tier":"28d","credit":300,"energy":30,"cards":4,"chances":3},
				         {"tier":"7d","credit":100,"energy":10,"cards":1,"chances":1},
				         {"tier":"14d","credit":200,"energy":20,"cards":2,"chances":2}]},
			"makeup_cards":{"balance":1,"max":4}}}`)
	})
	streak, err := c.GrowthStreak(context.Background(), "tok-growth", "uid-1", "", "")
	if err != nil {
		t.Fatalf("GrowthStreak: %v", err)
	}
	if streak.Days != 8 || streak.NextTier != "14d" || streak.MakeupCards != 1 || streak.MakeupCardsMax != 4 || streak.LaunchDate != "2026-12-01" {
		t.Fatalf("unexpected streak: %+v", streak)
	}
	wantStatus := []string{TierClaimed, TierAvailable, TierLocked}
	for i, tier := range streak.Tiers {
		if tier.Tier != GrowthTiers[i] || tier.Days != GrowthTierDays[tier.Tier] || tier.Status != wantStatus[i] {
			t.Fatalf("tiers[%d] = %+v; want %s with status %s", i, tier, GrowthTiers[i], wantStatus[i])
		}
	}
	if last := streak.Tiers[2]; last.Credit != 300 || last.Energy != 30 || last.Cards != 4 || last.Chances != 3 {
		t.Fatalf("unexpected top tier: %+v", last)
	}
	if tiers := streak.AvailableTiers(); len(tiers) != 1 || tiers[0] != "14d" {
		t.Fatalf("available tiers = %v; want only 14d", tiers)
	}
}

// TestGrowthRedeemOutcomes 兑换时带上档位与防重复标记；本月已兑换、天数不足分别返回可区分的结果。
func TestGrowthRedeemOutcomes(t *testing.T) {
	status, body := http.StatusOK, `{"code":0,"data":{"credit_granted":200,"energy_granted":20,"cards_granted":2,"chances_granted":2}}`
	c, f := newGrowthServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		replyJSON(w, status, body)
	})
	result, err := c.GrowthRedeem(context.Background(), "tok-growth", "uid-1", "", "", "14d")
	if err != nil || result != (GrowthRedeemResult{Credit: 200, Energy: 20, Cards: 2, Chances: 2}) {
		t.Fatalf("redeem = %+v, %v", result, err)
	}
	calls := f.callsFor(growthRedeemPath)
	if len(calls) != 1 || !strings.HasPrefix(calls[0].Body, `{"client_token":"redeem-`) || !strings.Contains(calls[0].Body, `"tier":"14d"`) {
		t.Fatalf("unexpected redeem request: %+v", calls)
	}

	status, body = http.StatusConflict, `{"code":40901,"msg":"duplicate request"}`
	if result, err := c.GrowthRedeem(context.Background(), "tok-growth", "uid-1", "", "", "14d"); err != nil || !result.Already {
		t.Fatalf("duplicate redeem = %+v, %v; want Already", result, err)
	}
	status, body = http.StatusForbidden, `{"code":40301,"msg":"streak not enough"}`
	if _, err := c.GrowthRedeem(context.Background(), "tok-growth", "uid-1", "", "", "28d"); !errors.Is(err, ErrStreakNotEnough) {
		t.Fatalf("err = %v; want ErrStreakNotEnough", err)
	}
	before := len(f.calls)
	if _, err := c.GrowthRedeem(context.Background(), "tok-growth", "uid-1", "", "", "90d"); err == nil || len(f.calls) != before {
		t.Fatalf("unknown tier must be rejected before requesting upstream: %v", err)
	}
}

// TestTravelFlow 旅行的查询、派出与领取：三种状态的解析，以及派出被拒绝时的几种原因。
func TestTravelFlow(t *testing.T) {
	c, f := newGrowthServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case travelConfigPath:
			replyJSON(w, http.StatusOK, `{"code":0,"data":{"locations":[{"id":"coffee","name":"咖啡馆","description":"放空的好地方","expire_at":"2027-01-31 23:59:59"},
				{"id":7,"name":"健身房"}]}}`)
		case travelStatusPath:
			replyJSON(w, http.StatusOK, `{"code":0,"data":{"state":"arrived","location":{"id":"coffee","name":"咖啡馆"},"depart_at":1790000000,
				"arrive_at":1790010800,"server_now":1790011000,"daily_limit_reached":true,"reward_type":"credit","reward_credit":8}}`)
		case travelDepartPath:
			body := readBody(r)
			if strings.Contains(body, `"coffee"`) {
				replyJSON(w, http.StatusTooManyRequests, `{"code":42901,"msg":"daily limit reached"}`)
				return
			}
			if strings.Contains(body, `"park"`) {
				replyJSON(w, http.StatusBadRequest, `{"code":40002,"msg":"location not available"}`)
				return
			}
			replyJSON(w, http.StatusBadRequest, `{"code":40001,"msg":"no active buddy"}`)
		case travelClaimPath:
			replyJSON(w, http.StatusOK, `{"code":0,"data":{"reward_type":"credit","reward_credit":8}}`)
		default:
			replyJSON(w, http.StatusNotFound, `{"code":404}`)
		}
	})
	locations, err := c.TravelConfig(context.Background(), "tok-growth", "uid-1", "", "")
	if err != nil || len(locations) != 2 || locations[0].ID != "coffee" || locations[0].Name != "咖啡馆" || locations[0].ExpireAt == 0 || locations[1].ID != "7" {
		t.Fatalf("locations = %+v, %v", locations, err)
	}
	status, err := c.TravelStatus(context.Background(), "tok-growth", "uid-1", "", "")
	if err != nil || status.State != TravelArrived || status.Location == nil || status.Location.Name != "咖啡馆" ||
		!status.DailyLimitReached || status.RewardType != "credit" || status.RewardCredit != 8 || status.ArriveAt != 1790010800 {
		t.Fatalf("status = %+v, %v", status, err)
	}
	if _, err := c.TravelDepart(context.Background(), "tok-growth", "uid-1", "", "", "coffee"); !errors.Is(err, ErrTravelDailyLimit) {
		t.Fatalf("err = %v; want ErrTravelDailyLimit", err)
	}
	if _, err := c.TravelDepart(context.Background(), "tok-growth", "uid-1", "", "", "gym"); !errors.Is(err, ErrNoBuddy) {
		t.Fatalf("err = %v; want ErrNoBuddy", err)
	}
	if _, err := c.TravelDepart(context.Background(), "tok-growth", "uid-1", "", "", "park"); !errors.Is(err, ErrTravelLocationUnavailable) {
		t.Fatalf("err = %v; want ErrTravelLocationUnavailable", err)
	}
	reward, err := c.TravelClaim(context.Background(), "tok-growth", "uid-1", "", "", 0)
	if err != nil || reward != (TravelReward{Type: "credit", Credit: 8}) {
		t.Fatalf("claim = %+v, %v", reward, err)
	}
	if calls := f.callsFor(travelClaimPath); len(calls) != 1 || calls[0].Body != "{}" {
		t.Fatalf("unexpected claim request: %+v", calls)
	}
}

// TestTravelDepartReportsCurrentStatus 已在旅行中时派出接口被拒绝，这时改为返回当前状态而不是报错。
func TestTravelDepartReportsCurrentStatus(t *testing.T) {
	c, f := newGrowthServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == travelDepartPath {
			replyJSON(w, http.StatusConflict, `{"code":40901,"msg":"already traveling"}`)
			return
		}
		replyJSON(w, http.StatusOK, `{"code":0,"data":{"state":"traveling","location":{"id":"mall","name":"商场"}}}`)
	})
	status, err := c.TravelDepart(context.Background(), "tok-growth", "uid-1", "", "", "mall")
	if err != nil || status.State != TravelTraveling || status.Location == nil || status.Location.ID != "mall" {
		t.Fatalf("status = %+v, %v; want the current traveling status", status, err)
	}
	if len(f.callsFor(travelStatusPath)) != 1 {
		t.Fatalf("already traveling must re-read the status, calls=%+v", f.calls)
	}
	// 空状态按在家处理。
	c, _ = newGrowthServer(t, func(w http.ResponseWriter, r *http.Request) {
		replyJSON(w, http.StatusOK, `{"code":0,"data":{}}`)
	})
	if status, err := c.TravelStatus(context.Background(), "tok-growth", "uid-1", "", ""); err != nil || status.State != TravelIdle {
		t.Fatalf("status = %+v, %v; want idle", status, err)
	}
}

// TestGiftAndCompensation 礼包与补偿先查状态再领取，两个接口的请求体都是空对象。
func TestGiftAndCompensation(t *testing.T) {
	c, f := newGrowthServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case giftStatusPath:
			replyJSON(w, http.StatusOK, `{"code":0,"data":{"active":true,"claimed":false,"end_time":"2027-01-31 23:59:59","badge_text":"新人礼包"}}`)
		case compensationStatusPath:
			replyJSON(w, http.StatusOK, `{"code":0,"data":{"active":true,"claimed":true}}`)
		default:
			if readBody(r) != "{}" {
				replyJSON(w, http.StatusBadRequest, `{"code":40001,"msg":"body required"}`)
				return
			}
			replyJSON(w, http.StatusOK, `{"code":0,"data":null}`)
		}
	})
	gift, err := c.GiftStatus(context.Background(), "tok-growth", "uid-1", "", "")
	if err != nil || !gift.Active || gift.Claimed || gift.EndAt == 0 || gift.BadgeText != "新人礼包" {
		t.Fatalf("gift = %+v, %v", gift, err)
	}
	if err := c.ClaimGift(context.Background(), "tok-growth", "uid-1", "", ""); err != nil {
		t.Fatalf("ClaimGift: %v", err)
	}
	compensation, err := c.CompensationStatus(context.Background(), "tok-growth", "uid-1", "", "")
	if err != nil || !compensation.Active || !compensation.Claimed {
		t.Fatalf("compensation = %+v, %v", compensation, err)
	}
	if err := c.ClaimCompensation(context.Background(), "tok-growth", "uid-1", "", ""); err != nil {
		t.Fatalf("ClaimCompensation: %v", err)
	}
	for _, path := range []string{giftClaimPath, compensationClaimPath} {
		if calls := f.callsFor(path); len(calls) != 1 || calls[0].Method != http.MethodPost {
			t.Fatalf("unexpected request to %s: %+v", path, calls)
		}
	}
}

// TestLottery 抽奖概况区分活动未开启与没有次数；抽奖被拒绝时带回可区分的原因。
func TestLottery(t *testing.T) {
	status, body := http.StatusOK, `{"code":0,"data":{"chances":2,"module":{"enabled":true}}}`
	drawStatus, drawBody := http.StatusOK, `{"code":0,"data":{"reward_type":"credit","reward_credit":30,"prize_name":"30 积分"}}`
	c, f := newGrowthServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == lotterySummaryPath {
			replyJSON(w, status, body)
			return
		}
		replyJSON(w, drawStatus, drawBody)
	})
	summary, err := c.LotterySummary(context.Background(), "tok-growth", "uid-1", "", "")
	if err != nil || summary != (LotterySummary{Enabled: true, Chances: 2}) {
		t.Fatalf("summary = %+v, %v", summary, err)
	}
	status, body = http.StatusOK, `{"code":0,"data":{"chances":0,"module":null}}`
	if summary, err := c.LotterySummary(context.Background(), "tok-growth", "uid-1", "", ""); err != nil || summary.Enabled || summary.Chances != 0 {
		t.Fatalf("summary = %+v, %v; want a closed lottery", summary, err)
	}
	prize, err := c.LotteryDraw(context.Background(), "tok-growth", "uid-1", "", "")
	if err != nil || prize.Type != "credit" || prize.Credit != 30 || prize.Name != "30 积分" || len(prize.Raw) == 0 {
		t.Fatalf("prize = %+v, %v", prize, err)
	}
	if calls := f.callsFor(lotteryDrawPath); len(calls) != 1 || !strings.HasPrefix(calls[0].Body, `{"client_token":"draw-`) {
		t.Fatalf("unexpected draw request: %+v", calls)
	}
	drawStatus, drawBody = http.StatusBadRequest, `{"code":40001,"msg":"lottery disabled"}`
	if _, err := c.LotteryDraw(context.Background(), "tok-growth", "uid-1", "", ""); !errors.Is(err, ErrLotteryClosed) {
		t.Fatalf("err = %v; want ErrLotteryClosed", err)
	}
	drawStatus, drawBody = http.StatusBadRequest, `{"code":40002,"msg":"insufficient lottery chance balance"}`
	if _, err := c.LotteryDraw(context.Background(), "tok-growth", "uid-1", "", ""); !errors.Is(err, ErrLotteryNoChance) {
		t.Fatalf("err = %v; want ErrLotteryNoChance", err)
	}
}

// TestInviteProgress 邀请进度只读，数值同时接受数字与字符串。
func TestInviteProgress(t *testing.T) {
	c, _ := newGrowthServer(t, func(w http.ResponseWriter, r *http.Request) {
		replyJSON(w, http.StatusOK, `{"code":0,"data":{"invite_code":"INV-1","invite_count":3,"valid_invite_count":"2","max_invite_count":10,
			"total_credits":300,"inviter_reward_credits":100,"invitee_reward_credits":50,"welcome_credits":200}}`)
	})
	progress, err := c.InviteProgress(context.Background(), "tok-growth", "uid-1", "", "")
	if err != nil || progress.InviteCode != "INV-1" || progress.InviteCount != 3 || progress.ValidInviteCount != 2 ||
		progress.MaxInviteCount != 10 || progress.TotalCredits != 300 || progress.WelcomeCredits != 200 {
		t.Fatalf("progress = %+v, %v", progress, err)
	}
}

// TestEndpointForPathMatchesTaskCode 接口清单能认出带任务代码的领取地址，领取请求才会带上清单规定的鉴权方式。
func TestEndpointForPathMatchesTaskCode(t *testing.T) {
	spec, ok := EndpointForPath("/plugin", "/activity/growth/tasks/chat_3/claim")
	if !ok || spec.ID != EndpointGrowthTaskClaim || spec.Failover {
		t.Fatalf("claim path resolved to %+v, %v; want the non-failover claim endpoint", spec, ok)
	}
	if _, ok := EndpointForPath("/plugin", "/activity/growth/tasks/chat_3/retry"); ok {
		t.Fatal("a path that only differs in the last segment must not match the claim endpoint")
	}
	if _, ok := EndpointForPath("/plugin", "/activity/growth/tasks//claim"); ok {
		t.Fatal("an empty task code must not match the claim endpoint")
	}
}
