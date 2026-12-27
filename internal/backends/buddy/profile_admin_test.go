package buddy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
)

// 套餐资料测试涉及的上游路径。
const (
	profileTestAccountsPath   = "/console/accounts"
	profileTestSummaryPath    = "/billing/meter/get-user-resource-summary"
	profileTestEnterprisePath = "/billing/meter/get-enterprise-user-usage"
	profileTestPaidPath       = "/billing/meter/get-user-resource-paid-packages"
	profileTestFreePath       = "/billing/meter/get-user-resource-free-packages"
)

// profileUpstream 是套餐资料测试用的假上游：模拟账号列表、资源包列表与积分接口并记录请求，绝不连真实上游。
// fail 按路径让接口返回 500；failFullList 让「取完整资源包列表」的请求（每页 200 条）返回 500，临期资源包查询不受影响。
type profileUpstream struct {
	mu           sync.Mutex
	requests     []recordedRequest
	bodies       []string
	fail         map[string]bool
	failFullList bool
}

// newProfileUpstream 起假上游。账号列表里目标账号排在第二位，并带有不该被保存的手机号与邮箱字段；
// 付费列表有一条 5 天后到期的资源包和一条已过期的资源包，免费列表有一条 30 天后到期的资源包。
func newProfileUpstream(t *testing.T, uid string) (*httptest.Server, *profileUpstream) {
	t.Helper()
	u := &profileUpstream{fail: map[string]bool{}}
	inFiveDays := time.Now().Add(5 * 24 * time.Hour).Unix()
	inThirtyDays := time.Now().Add(30 * 24 * time.Hour).Unix()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.requests = append(u.requests, recordedRequest{
			Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Header: r.Header.Clone(),
		})
		u.bodies = append(u.bodies, string(raw))
		failed, failFullList := u.fail[r.URL.Path], u.failFullList
		u.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if failed || (failFullList && strings.Contains(string(raw), `"PageSize":200`)) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"code":500,"msg":"fake upstream failure","data":null}`)
			return
		}
		switch r.URL.Path {
		case profileTestAccountsPath:
			if r.Header.Get("X-User-Id") != uid || r.Header.Get("Authorization") != "Bearer "+fakeAccessToken {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"code":401,"msg":"unauthorized","data":null}`)
				return
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"accounts":[
				{"uid":"u-other","nickname":"other","phone":"PII-SHOULD-NOT-LEAK"},
				{"uid":"`+uid+`","nickname":"tester","type":"personal","editionType":"pro-edition","accountType":"standard",
				 "isPro":true,"expireAt":1800000000,"renewFlag":true,"PackageCode":"code-pro",
				 "enterpriseName":"Fake Enterprise","email":"PII-SHOULD-NOT-LEAK"}
			]}}`)
		case profileTestSummaryPath:
			if r.Header.Get("X-User-Id") != uid || r.Header.Get("Authorization") == "" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"code":401,"msg":"unauthorized","data":null}`)
				return
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"Packages":[{"PackageCode":"free","CycleTotalCapacity":1000,"CycleRemainCapacity":800}]}}`)
		case profileTestEnterprisePath:
			_, _ = io.WriteString(w, `{"code":0,"data":{"limit_num":1000,"used_num":100}}`)
		case profileTestPaidPath:
			_, _ = io.WriteString(w, `{"code":0,"data":{"TotalCount":2,"Accounts":[
				{"ResourceId":"r-1","PackageName":"Pro Monthly","PackageCode":"code-pro","CapacityType":1,
				 "DeductionEndTime":`+jsonInt(inFiveDays)+`,"AutoRenewFlag":true,
				 "CapacitySizePrecise":1000,"CapacityUsedPrecise":250,"CapacityRemainPrecise":750,
				 "CycleCapacitySizePrecise":1000,"CycleCapacityUsedPrecise":250,"CycleCapacityRemainPrecise":750},
				{"ResourceId":"r-2","PackageName":"Old Pack","PackageCode":"code-old","CapacityType":1,
				 "DeductionEndTime":`+jsonInt(inFiveDays-30*86400)+`,"CapacityRemainPrecise":70}
			]}}`)
		case profileTestFreePath:
			_, _ = io.WriteString(w, `{"code":0,"data":{"TotalCount":1,"Accounts":[
				{"ResourceId":"r-3","PackageName":"Free Pack","PackageCode":"code-free","CapacityType":1,
				 "CycleEndTime":`+jsonInt(inThirtyDays)+`,"AutoRenewFlag":0,"CapacitySizePrecise":500,"CapacityRemainPrecise":500}
			]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"code":404,"msg":"not found"}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, u
}

func jsonInt(value int64) string {
	return strconv.FormatInt(value, 10)
}

// calls 返回命中某个路径的请求数。
func (u *profileUpstream) calls(path string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for _, req := range u.requests {
		if req.Path == path {
			n++
		}
	}
	return n
}

// last 返回最近一次命中某个路径的请求及其请求体。
func (u *profileUpstream) last(path string) (recordedRequest, string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for i := len(u.requests) - 1; i >= 0; i-- {
		if u.requests[i].Path == path {
			return u.requests[i], u.bodies[i]
		}
	}
	return recordedRequest{}, ""
}

func (u *profileUpstream) setFail(path string, failed bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if failed {
		u.fail[path] = true
		return
	}
	delete(u.fail, path)
}

func (u *profileUpstream) setFailFullList(failed bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.failFullList = failed
}

// seedProfileAccount 落一个带访问令牌的账号；enterpriseID 非空时是企业账号。
func seedProfileAccount(t *testing.T, p *Provider, id, enterpriseID, endpoint string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().Unix()
	accountType := "personal"
	if enterpriseID != "" {
		accountType = "enterprise"
	}
	if err := p.accounts.Upsert(ctx, account.Record{
		ID: id, UID: id, Label: "tester", Nickname: "tester",
		Domain: "www.workbuddy.cn", EnterpriseID: enterpriseID, AccountType: accountType, Endpoint: endpoint,
		Status: account.StatusActive, ModelRequestsEnabled: true,
		TokenExpiresAt: now + 3600, RefreshExpiresAt: now + 86400,
		IssuedAt: now, LastLoginAt: now,
	}); err != nil {
		t.Fatalf("upsert account: %v", err)
	}
	if err := p.accounts.SaveTokens(ctx, id, account.Tokens{
		AccessToken: fakeAccessToken, RefreshToken: fakeRefreshToken,
		AccessExpiresAt: now + 3600, RefreshExpiresAt: now + 86400,
	}); err != nil {
		t.Fatalf("save tokens: %v", err)
	}
}

func assertNoProfileLeak(t *testing.T, body string) {
	t.Helper()
	for _, secret := range []string{"PII-SHOULD-NOT-LEAK", fakeAccessToken, fakeRefreshToken} {
		if strings.Contains(body, secret) {
			t.Fatalf("response leaks %q: %s", secret, body)
		}
	}
}
