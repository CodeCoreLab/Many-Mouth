package buddy

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestCheckinAdminEndpoints(t *testing.T) {
	p, up, h := newCheckinProvider(t, "60")
	ctx := context.Background()
	endpoint := "http://example.invalid"

	// 今天已签的账号初始为空数组；自动签到默认关闭，签到时刻合法，待补签列表是数组。
	code, body := adminJSON(t, h, http.MethodGet, "/checkin/today", "")
	if code != http.StatusOK || body["ok"] != true || len(body["signed"].([]any)) != 0 {
		t.Fatalf("GET /checkin/today: code=%d body=%v", code, body)
	}
	code, body = adminJSON(t, h, http.MethodGet, "/checkin/auto", "")
	if code != http.StatusOK || body["ok"] != true || body["enabled"] != false || body["time_valid"] != true ||
		body["time"] != "09:00,21:00" || body["next_run"] != nil || body["running"] != false || body["last"] != nil ||
		len(body["pending"].([]any)) != 0 || body["skipped"] != float64(0) || body["eligible"] != float64(0) {
		t.Fatalf("GET /checkin/auto: code=%d body=%v", code, body)
	}

	// 单账号签到：先查状态再提交，返回与 trae 一致的结果字段。
	seedCheckinAccount(t, p, "u-admin", "tok-admin", endpoint)
	up.claim("tok-admin", 0, checkinTestClaimOK)
	code, body = adminJSON(t, h, http.MethodPost, "/activity/checkin/account", `{"account_id":"u-admin"}`)
	if code != http.StatusOK || body["ok"] != true || body["claimed"] != true || body["already"] != false ||
		body["rate_limited"] != false || body["account_id"] != "u-admin" || body["account_label"] != "tester" ||
		body["code"] != float64(0) || body["credit"] != float64(50) {
		t.Fatalf("POST /activity/checkin/account: code=%d body=%v", code, body)
	}
	// 今天已签的列表包含这个账号；再签一次不再请求上游，直接返回今日已签。
	code, body = adminJSON(t, h, http.MethodGet, "/checkin/today", "")
	if signed := body["signed"].([]any); code != http.StatusOK || len(signed) != 1 || signed[0] != "u-admin" {
		t.Fatalf("GET /checkin/today after check-in: code=%d body=%v", code, body)
	}
	code, body = adminJSON(t, h, http.MethodPost, "/activity/checkin/account", `{"account_id":"u-admin"}`)
	if code != http.StatusOK || body["ok"] != true || body["already"] != true || body["claimed"] != false ||
		up.count(checkinTestClaimPath) != 1 || up.count(checkinTestStatusPath) != 1 {
		t.Fatalf("second check-in: code=%d body=%v claims=%d", code, body, up.count(checkinTestClaimPath))
	}

	// 账号不存在时返回 200 与 ok=false，由前端显示原因。
	code, body = adminJSON(t, h, http.MethodPost, "/activity/checkin/account", `{"account_id":"u-missing"}`)
	if code != http.StatusOK || body["ok"] != false || body["message"] != "account not found" || body["claimed"] != false {
		t.Fatalf("unknown account: code=%d body=%v", code, body)
	}

	// 停用的账号不签到，也不请求上游。
	seedCheckinAccount(t, p, "u-off", "tok-off", endpoint)
	up.claim("tok-off", 0, checkinTestClaimOK)
	if err := p.accounts.SetEnabled(ctx, "u-off", true); err != nil {
		t.Fatalf("disable account: %v", err)
	}
	statusCalls := up.count(checkinTestStatusPath)
	code, body = adminJSON(t, h, http.MethodPost, "/activity/checkin/account", `{"account_id":"u-off"}`)
	if code != http.StatusOK || body["ok"] != false || body["skipped"] != true || body["message"] != "账号已停用，未签到" ||
		up.count(checkinTestStatusPath) != statusCalls {
		t.Fatalf("disabled account: code=%d body=%v", code, body)
	}

	// 签到结果写入账号日志，事件名与前端一致。
	events, err := p.accounts.Events(ctx, "u-admin", 10)
	if err != nil || len(events) == 0 || events[len(events)-1].Event != "checkin_ok" {
		t.Fatalf("unexpected events: %+v (%v)", events, err)
	}

	// 参数错误与方法错误。
	for _, tc := range []struct {
		method, target, body string
		want                 int
	}{
		{http.MethodPost, "/activity/checkin/account", `{}`, http.StatusBadRequest},
		{http.MethodPost, "/activity/checkin/account", `{"account_id":"   "}`, http.StatusBadRequest},
		{http.MethodPost, "/activity/checkin/account", `not json`, http.StatusBadRequest},
		{http.MethodGet, "/activity/checkin/account", "", http.StatusMethodNotAllowed},
		{http.MethodPost, "/checkin/auto", "", http.StatusMethodNotAllowed},
		{http.MethodPost, "/checkin/today", "", http.StatusMethodNotAllowed},
		{http.MethodGet, "/checkin/unknown", "", http.StatusNotFound},
	} {
		if code, body := adminJSON(t, h, tc.method, tc.target, tc.body); code != tc.want {
			t.Fatalf("%s %s: code=%d want %d body=%v", tc.method, tc.target, code, tc.want, body)
		}
	}
}

func TestCheckinAdminAutoStatusScope(t *testing.T) {
	p, up, h := newCheckinProvider(t, "60")
	ctx := context.Background()
	disableCheckinScheduleJitter(t, p)
	clock := newCheckinClock(t)
	s := p.checkinRunner()
	s.setClock(clock.Now)
	s.setSpacing(time.Hour, time.Millisecond, time.Millisecond)
	endpoint := "http://example.invalid"
	for _, id := range []string{"u-free", "u-in", "u-out"} {
		seedCheckinAccount(t, p, id, "tok-"+id, endpoint)
		up.claim("tok-"+id, 0, checkinTestClaimOK)
	}
	_, body := adminJSON(t, h, http.MethodPost, "/pools", `{"name":"开启自动签到"}`)
	poolOn, _ := body["pool"].(map[string]any)["id"].(string)
	_, body = adminJSON(t, h, http.MethodPost, "/pools", `{"name":"关闭自动签到"}`)
	poolOff, _ := body["pool"].(map[string]any)["id"].(string)
	for id, poolID := range map[string]string{"u-in": poolOn, "u-out": poolOff} {
		if code, body := adminJSON(t, h, http.MethodPatch, "/accounts/"+id, `{"pool_id":"`+poolID+`"}`); code != http.StatusOK {
			t.Fatalf("move %s: code=%d body=%v", id, code, body)
		}
	}
	if code, _ := adminJSON(t, h, http.MethodPatch, "/pools/"+poolOff, `{"checkin_enabled":false}`); code != http.StatusOK {
		t.Fatalf("disable pool checkin: %d", code)
	}
	autoStatus := func() map[string]any {
		t.Helper()
		code, body := adminJSON(t, h, http.MethodGet, "/checkin/auto", "")
		if code != http.StatusOK {
			t.Fatalf("GET /checkin/auto: %d", code)
		}
		return body
	}

	// 未分组账号与开启自动签到的账号池参与，关闭自动签到的账号池计入 skipped。
	status := autoStatus()
	if status["eligible"] != float64(2) || status["skipped"] != float64(1) {
		t.Fatalf("unexpected scope: %v", status)
	}
	// 关闭「未分组账号参与自动签到」后未分组账号被排除。
	if code, body := adminJSON(t, h, http.MethodPatch, "/settings", `{"values":{"checkin_ungrouped":false}}`); code != http.StatusOK {
		t.Fatalf("PATCH /settings: code=%d body=%v", code, body)
	}
	if status = autoStatus(); status["eligible"] != float64(1) || status["skipped"] != float64(2) {
		t.Fatalf("unexpected scope after disabling ungrouped: %v", status)
	}
	if code, _ := adminJSON(t, h, http.MethodPatch, "/settings", `{"values":{"checkin_ungrouped":true}}`); code != http.StatusOK {
		t.Fatalf("PATCH /settings: %d", code)
	}

	// 打开自动签到并跑一轮：被限流的账号进入待补签列表与冷却表，最近一轮结果原样返回。
	up.claim("tok-u-free", http.StatusTooManyRequests, `{"code":7,"msg":"slow down"}`)
	if err := p.saveCheckinSettings(ctx, checkinSettings{Auto: true, AutoTime: "09:00"}); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	now := clock.at(9, 5)
	if summary := s.runPass(ctx, p, now); summary == nil {
		t.Fatal("pass did not run")
	}
	status = autoStatus()
	if status["enabled"] != true || status["running"] != false || status["next_run"] != float64(now.Add(checkinRetryInterval).Unix()) {
		t.Fatalf("unexpected status: %v", status)
	}
	// 第一个时间段只签一半：两个参与账号里只有 u-free 被处理，u-in 留给第二个时间段。
	if pending := status["pending"].([]any); len(pending) != 2 || pending[0] != "u-free" || pending[1] != "u-in" {
		t.Fatalf("unexpected pending: %v", status["pending"])
	}
	if cooldown := status["cooldown"].(map[string]any); cooldown["u-free"] == nil {
		t.Fatalf("unexpected cooldown: %v", status["cooldown"])
	}
	last := status["last"].(map[string]any)
	if last["total"] != float64(1) || last["signed"] != float64(0) || last["rate_limited"] != float64(1) ||
		last["failed"] != float64(0) || last["skipped"] != float64(1) || last["at"] != float64(now.Unix()) {
		t.Fatalf("unexpected last summary: %v", last)
	}
	// 冷却中手动签到：返回限流与等待分钟数，不请求上游。
	claims := up.count(checkinTestClaimPath)
	code, body := adminJSON(t, h, http.MethodPost, "/activity/checkin/account", `{"account_id":"u-free"}`)
	if code != http.StatusOK || body["ok"] != false || body["rate_limited"] != true || body["retry_in"] != float64(15) ||
		up.count(checkinTestClaimPath) != claims {
		t.Fatalf("check-in during cooldown: code=%d body=%v", code, body)
	}
	// 第二个时间段到达后，剩下的 u-in 与第一段没签成的 u-free 一起补签。
	up.claim("tok-u-free", 0, checkinTestClaimOK)
	up.claim("tok-u-in", 0, checkinTestClaimOK)
	second := clock.at(21, 0)
	if summary := s.runPass(ctx, p, second); summary == nil || summary.Total != 2 || summary.Signed != 2 || summary.Pending != 0 {
		t.Fatalf("unexpected second slot summary: %+v", summary)
	}
	if state := p.loadCheckinState(ctx); !state.Done {
		t.Fatalf("state should be done after the second slot: %+v", state)
	}
}
