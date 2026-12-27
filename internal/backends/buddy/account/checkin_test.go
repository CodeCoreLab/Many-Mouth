package account

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// checkinReply 是假上游对某个路径的一次应答。
type checkinReply struct {
	status     int
	retryAfter string
	body       string
}

// checkinSeen 是假上游收到的一次请求。
type checkinSeen struct {
	method string
	path   string
	body   string
	header http.Header
}

// checkinRecorder 模拟签到接口：按路径返回预设应答并记录请求，绝不连接真实上游。
type checkinRecorder struct {
	mu        sync.Mutex
	responses map[string]checkinReply
	requests  []checkinSeen
}

func (f *checkinRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, checkinSeen{method: r.Method, path: r.URL.Path, body: string(raw), header: r.Header.Clone()})
	reply, ok := f.responses[r.URL.Path]
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if reply.retryAfter != "" {
		w.Header().Set("Retry-After", reply.retryAfter)
	}
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"code":404,"msg":"not found"}`)
		return
	}
	w.WriteHeader(reply.status)
	_, _ = io.WriteString(w, reply.body)
}

func newCheckinServer(t *testing.T, cfg Config, responses map[string]checkinReply) (*Client, *checkinRecorder) {
	t.Helper()
	f := &checkinRecorder{responses: responses}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	cfg.Endpoint = srv.URL
	return NewClient(cfg, srv.Client()), f
}

func TestCheckinClaim(t *testing.T) {
	ok := http.StatusOK
	cases := []struct {
		name  string
		reply checkinReply
		want  CheckinResult
	}{
		{
			name:  "字段在顶层",
			reply: checkinReply{status: ok, body: `{"code":0,"msg":"OK","credit":50,"daily_credit":50,"bonus_credit":10,"streak_days":3,"cumulative_days":10,"is_streak_day":true,"credit_delayed":false,"message":""}`},
			want:  CheckinResult{Status: ok, OK: true, Claimed: true, Message: "OK", Credit: 50, DailyCredit: 50, BonusCredit: 10, StreakDays: 3, CumulativeDay: 10, StreakDay: true},
		},
		{
			name:  "字段在 data 且数值是字符串",
			reply: checkinReply{status: ok, body: `{"code":0,"msg":"success","data":{"credit":"80","daily_credit":"40","bonus_credit":"40","streak_days":"2","cumulative_days":5,"is_streak_day":"true","credit_delayed":"0"}}`},
			want:  CheckinResult{Status: ok, OK: true, Claimed: true, Message: "success", Credit: 80, DailyCredit: 40, BonusCredit: 40, StreakDays: 2, CumulativeDay: 5, StreakDay: true},
		},
		{
			name:  "字段嵌在 data.data",
			reply: checkinReply{status: ok, body: `{"code":0,"data":{"data":{"credit":20,"streak_days":1}}}`},
			want:  CheckinResult{Status: ok, OK: true, Claimed: true, Message: "OK", Credit: 20, StreakDays: 1},
		},
		{
			name:  "字段不全不报错",
			reply: checkinReply{status: ok, body: `{"code":0,"credit":5}`},
			want:  CheckinResult{Status: ok, OK: true, Claimed: true, Message: "OK", Credit: 5},
		},
		{
			name:  "业务码是字符串",
			reply: checkinReply{status: ok, body: `{"code":"0","msg":"ok","data":{"credit":"5"}}`},
			want:  CheckinResult{Status: ok, OK: true, Claimed: true, Message: "ok", Credit: 5},
		},
		{
			name:  "2xx 的其他状态码同样算成功",
			reply: checkinReply{status: http.StatusCreated, body: `{"code":0,"data":{"credit":1}}`},
			want:  CheckinResult{Status: http.StatusCreated, OK: true, Claimed: true, Message: "OK", Credit: 1},
		},
		{
			name:  "1001 今日已签",
			reply: checkinReply{status: ok, body: `{"code":1001,"msg":"今日已签到","data":null}`},
			want:  CheckinResult{Status: ok, OK: true, Already: true, Code: 1001, Message: "今日已签到"},
		},
		{
			name:  "1001 写在 data 里",
			reply: checkinReply{status: ok, body: `{"data":{"code":1001,"msg":"今日已签到"}}`},
			want:  CheckinResult{Status: ok, OK: true, Already: true, Code: 1001, Message: "今日已签到"},
		},
		{
			name:  "1002 不可签到",
			reply: checkinReply{status: ok, body: `{"code":1002,"msg":"当前账号不可签到"}`},
			want:  CheckinResult{Status: ok, Code: 1002, Message: "当前账号不可签到"},
		},
		{
			name:  "1003 活动结束且没有说明",
			reply: checkinReply{status: ok, body: `{"code":1003}`},
			want:  CheckinResult{Status: ok, Code: 1003, Message: "code=1003"},
		},
		{
			name:  "其他业务码",
			reply: checkinReply{status: ok, body: `{"code":11234,"msg":"denied"}`},
			want:  CheckinResult{Status: ok, Code: 11234, Message: "denied"},
		},
		{
			name:  "HTTP 429 带 Retry-After",
			reply: checkinReply{status: http.StatusTooManyRequests, retryAfter: "120", body: `{"code":11234,"msg":"too many requests"}`},
			want:  CheckinResult{Status: http.StatusTooManyRequests, RateLimited: true, RetryIn: 120, Code: 11234, Message: "too many requests"},
		},
		{
			name:  "HTTP 429 没有 Retry-After",
			reply: checkinReply{status: http.StatusTooManyRequests},
			want:  CheckinResult{Status: http.StatusTooManyRequests, RateLimited: true, Message: "HTTP 429"},
		},
		{
			name:  "HTTP 429 Retry-After 不是秒数",
			reply: checkinReply{status: http.StatusTooManyRequests, retryAfter: "soon", body: `{"code":7,"msg":"slow down"}`},
			want:  CheckinResult{Status: http.StatusTooManyRequests, RateLimited: true, Code: 7, Message: "slow down"},
		},
		{
			name:  "HTTP 500",
			reply: checkinReply{status: http.StatusInternalServerError, body: `{"code":500,"msg":"server error"}`},
			want:  CheckinResult{Status: http.StatusInternalServerError, Code: 500, Message: "server error"},
		},
		{
			name:  "HTTP 403 且正文不是 JSON",
			reply: checkinReply{status: http.StatusForbidden, body: `<html>denied</html>`},
			want:  CheckinResult{Status: http.StatusForbidden, Message: "HTTP 403"},
		},
		{
			name:  "HTTP 200 但正文不是 JSON",
			reply: checkinReply{status: ok, body: `<html>login</html>`},
			want:  CheckinResult{Status: ok, Message: "<html>login</html>"},
		},
		{
			name:  "HTTP 200 但正文为空",
			reply: checkinReply{status: ok},
			want:  CheckinResult{Status: ok, Message: "(empty)"},
		},
		{
			name:  "HTTP 200 但没有业务码",
			reply: checkinReply{status: ok, body: `{"msg":"ok","data":{"credit":50}}`},
			want:  CheckinResult{Status: ok, Message: `{"msg":"ok","data":{"credit":50}}`},
		},
		{
			name:  "业务码为 0 但认不出签到字段",
			reply: checkinReply{status: ok, body: `{"code":0,"msg":"OK","data":{}}`},
			want:  CheckinResult{Status: ok, Code: 0, Message: `{"code":0,"msg":"OK","data":{}}`},
		},
		{
			name:  "业务码为 0 但字段全是 null",
			reply: checkinReply{status: ok, body: `{"code":0,"credit":null,"streak_days":null,"is_streak_day":null}`},
			want:  CheckinResult{Status: ok, Code: 0, Message: `{"code":0,"credit":null,"streak_days":null,"is_streak_day":null}`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newCheckinServer(t, Config{}, map[string]checkinReply{checkinClaimPath: tc.reply})
			got, err := c.Checkin(context.Background(), "tok-fake-1", "u-fake-1", "", "www.example.invalid")
			if err != nil {
				t.Fatalf("Checkin error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %+v\nwant %+v", got, tc.want)
			}
			// 提交签到只请求签到接口一次。
			if len(f.requests) != 1 || f.requests[0].path != checkinClaimPath {
				t.Fatalf("unexpected requests: %+v", f.requests)
			}
		})
	}
}

func TestCheckinStatus(t *testing.T) {
	ok := http.StatusOK
	cases := []struct {
		name    string
		reply   checkinReply
		want    CheckinStatus
		wantErr string
	}{
		{
			name: "字段在 data",
			reply: checkinReply{status: ok, body: `{"code":0,"msg":"OK","data":{"active":true,"today_checked_in":true,"streak_days":2,"daily_credit":50,"today_credit":50,` +
				`"checkin_dates":["2026-12-23",{"date":"2026-12-24"},7],"total_credits":120,"cumulative_days":9,` +
				`"milestones":[{"days":3,"type":"streak","credit":30,"claimed":true},{"days":"7","type":"cumulative","credit":"70","claimed":false},"x"],` +
				`"tier_info":{"current":{"daily_credit":50,"max_credits":100},"upgrades":[{"daily_credit":60,"max_credits":120}]}}}`},
			want: CheckinStatus{
				Active: true, TodayCheckedIn: true, StreakDays: 2, DailyCredit: 50, TodayCredit: 50,
				TotalCredits: 120, CumulativeDays: 9, CheckinDates: []string{"2026-12-23"},
				Milestones: []CheckinMilestone{
					{Days: 3, Type: "streak", Credit: 30, Claimed: true},
					{Days: 7, Type: "cumulative", Credit: 70},
				},
				Tier: CheckinTier{DailyCredit: 50, MaxCredits: 100},
			},
		},
		{
			name:  "字段在顶层且布尔是字符串",
			reply: checkinReply{status: ok, body: `{"code":0,"active":false,"today_checked_in":"false","streak_days":"0"}`},
			want:  CheckinStatus{CheckinDates: []string{}, Milestones: []CheckinMilestone{}},
		},
		{
			name:  "数值是字符串、布尔是 0 和 1",
			reply: checkinReply{status: ok, body: `{"code":"0","data":{"active":1,"today_checked_in":"true","streak_days":"4","total_credits":"12.5"}}`},
			want:  CheckinStatus{Active: true, TodayCheckedIn: true, StreakDays: 4, TotalCredits: 12.5, CheckinDates: []string{}, Milestones: []CheckinMilestone{}},
		},
		{
			name:  "没有业务码但认得出签到状态",
			reply: checkinReply{status: ok, body: `{"data":{"active":true,"today_checked_in":false}}`},
			want:  CheckinStatus{Active: true, CheckinDates: []string{}, Milestones: []CheckinMilestone{}},
		},
		{
			name:    "HTTP 500",
			reply:   checkinReply{status: http.StatusInternalServerError, body: `{"code":500,"msg":"server error"}`},
			wantErr: "HTTP 500",
		},
		{
			name:    "业务码非 0",
			reply:   checkinReply{status: ok, body: `{"code":11234,"msg":"denied"}`},
			wantErr: "code=11234: denied",
		},
		{
			name:    "正文不是 JSON",
			reply:   checkinReply{status: ok, body: `<html>login</html>`},
			wantErr: "is not a checkin status",
		},
		{
			name:    "认不出签到状态字段",
			reply:   checkinReply{status: ok, body: `{"code":0,"data":{}}`},
			wantErr: "is not a checkin status",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newCheckinServer(t, Config{}, map[string]checkinReply{checkinStatusPath: tc.reply})
			got, err := c.CheckinStatus(context.Background(), "tok-fake-2", "u-fake-2", "", "www.example.invalid")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("CheckinStatus error: %v", err)
			}
			if got.Active != tc.want.Active || got.TodayCheckedIn != tc.want.TodayCheckedIn ||
				got.StreakDays != tc.want.StreakDays || got.DailyCredit != tc.want.DailyCredit ||
				got.TodayCredit != tc.want.TodayCredit || got.TotalCredits != tc.want.TotalCredits ||
				got.CumulativeDays != tc.want.CumulativeDays || got.Tier != tc.want.Tier {
				t.Fatalf("got %+v\nwant %+v", got, tc.want)
			}
			if strings.Join(got.CheckinDates, ",") != strings.Join(tc.want.CheckinDates, ",") || got.CheckinDates == nil {
				t.Fatalf("checkin dates = %#v, want %#v", got.CheckinDates, tc.want.CheckinDates)
			}
			if got.Milestones == nil || len(got.Milestones) != len(tc.want.Milestones) {
				t.Fatalf("milestones = %#v, want %#v", got.Milestones, tc.want.Milestones)
			}
			for i := range tc.want.Milestones {
				if got.Milestones[i] != tc.want.Milestones[i] {
					t.Fatalf("milestones[%d] = %+v, want %+v", i, got.Milestones[i], tc.want.Milestones[i])
				}
			}
			if len(f.requests) != 1 || f.requests[0].path != checkinStatusPath {
				t.Fatalf("unexpected requests: %+v", f.requests)
			}
		})
	}
}

func TestCheckinStatusUpstreamErrorFields(t *testing.T) {
	c, _ := newCheckinServer(t, Config{}, map[string]checkinReply{
		checkinStatusPath: {status: http.StatusForbidden, body: `{"code":11234,"msg":"denied"}`},
	})
	_, err := c.CheckinStatus(context.Background(), "tok-fake-3", "u-fake-3", "", "")
	var up *UpstreamError
	if !errors.As(err, &up) || up.Status != http.StatusForbidden || up.Code != 11234 || up.Msg != "denied" || up.Path != checkinStatusPath {
		t.Fatalf("want upstream error with status/code/msg, got %v", err)
	}
}

func TestCheckinRequestShape(t *testing.T) {
	c, f := newCheckinServer(t, Config{DeviceToken: "device-token-fake"}, map[string]checkinReply{
		checkinClaimPath:  {status: http.StatusOK, body: `{"code":0,"data":{"credit":1}}`},
		checkinStatusPath: {status: http.StatusOK, body: `{"code":0,"data":{"active":true}}`},
	})
	before := c.http.Transport
	ctx := context.Background()
	// 企业账号带账号 ID 与企业头。
	if _, err := c.Checkin(ctx, "tok-fake-ent", "u-fake-ent", "ent-fake", "www.example.invalid"); err != nil {
		t.Fatalf("Checkin error: %v", err)
	}
	if _, err := c.CheckinStatus(ctx, "tok-fake-ent", "u-fake-ent", "ent-fake", "www.example.invalid"); err != nil {
		t.Fatalf("CheckinStatus error: %v", err)
	}
	// 个人账号不带企业头，X-Domain 回落到 endpoint 的主机名。
	if _, err := c.Checkin(ctx, "tok-fake-personal", "u-fake-personal", "", ""); err != nil {
		t.Fatalf("Checkin error: %v", err)
	}

	wantPaths := []string{checkinClaimPath, checkinStatusPath, checkinClaimPath}
	if len(f.requests) != len(wantPaths) {
		t.Fatalf("unexpected requests: %+v", f.requests)
	}
	for i, req := range f.requests {
		if req.method != http.MethodPost || req.path != wantPaths[i] || req.body != "{}" {
			t.Fatalf("request[%d] = %s %s body=%q, want POST %s body={}", i, req.method, req.path, req.body, wantPaths[i])
		}
	}
	for i, token := range []string{"tok-fake-ent", "tok-fake-ent", "tok-fake-personal"} {
		head := f.requests[i].header
		if head.Get("Authorization") != "Bearer "+token || head.Get("X-User-Id") == "" || head.Get("X-Device-Token") != "device-token-fake" {
			t.Fatalf("unexpected headers for request[%d]: %v", i, head)
		}
	}
	enterprise := f.requests[0].header
	if enterprise.Get("X-User-Id") != "u-fake-ent" || enterprise.Get("X-Enterprise-Id") != "ent-fake" ||
		enterprise.Get("X-Tenant-Id") != "ent-fake" || enterprise.Get("X-Domain") != "www.example.invalid" {
		t.Fatalf("unexpected enterprise headers: %v", enterprise)
	}
	personal := f.requests[2].header
	if personal.Get("X-Enterprise-Id") != "" || personal.Get("X-Tenant-Id") != "" || personal.Get("X-Domain") != c.Domain() || c.Domain() == "" {
		t.Fatalf("unexpected personal headers: %v", personal)
	}
	// 取原始正文只作用于本次请求的副本，共享的客户端没有被改动。
	if c.http.Transport != before {
		t.Fatal("shared client transport must not be replaced")
	}
}

func TestCheckinRequiresAccessToken(t *testing.T) {
	c, f := newCheckinServer(t, Config{}, nil)
	if _, err := c.Checkin(context.Background(), "  ", "u-fake-4", "", ""); err == nil {
		t.Fatal("want error for empty access token")
	}
	if _, err := c.CheckinStatus(context.Background(), "", "u-fake-4", "", ""); err == nil {
		t.Fatal("want error for empty access token")
	}
	if len(f.requests) != 0 {
		t.Fatalf("no request should be sent, got %+v", f.requests)
	}
}

func TestCheckinTransportFailure(t *testing.T) {
	// 假上游在请求前关闭：传输错误原样返回，不会被当成签到成功。
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	c := NewClient(Config{Endpoint: srv.URL}, srv.Client())
	ctx := context.Background()
	if got, err := c.Checkin(ctx, "tok-fake-5", "u-fake-5", "", ""); err == nil || got.Claimed || got.Already || got.OK {
		t.Fatalf("want transport error, got %+v (%v)", got, err)
	}
	if _, err := c.CheckinStatus(ctx, "tok-fake-5", "u-fake-5", "", ""); err == nil {
		t.Fatal("want transport error")
	}
}
