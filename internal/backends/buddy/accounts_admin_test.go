package buddy

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/adminapi"
)

func pageAccounts(t *testing.T, body string) ([]map[string]any, map[string]int) {
	t.Helper()
	var list struct {
		Accounts []map[string]any `json:"accounts"`
		Counts   map[string]int   `json:"counts"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("decode accounts: %v (%s)", err, body)
	}
	return list.Accounts, list.Counts
}

// TestAccountsPageListAndDetail 断言账号页约定的列表与详情：账号放在 accounts 字段，
// 带 provider 标识和页面所需字段，冷却结束的账号按可用展示，且响应不含任何令牌。
func TestAccountsPageListAndDetail(t *testing.T) {
	srv, _ := newRefreshFake(t)
	p := newRefreshProvider(t, srv.URL)
	seedAccount(t, p, "u-1", srv.URL)
	h := p.AdminHandler(adminapi.Deps{DB: p.db})

	status, body := doAdmin(t, h, http.MethodGet, "/accounts")
	if status != http.StatusOK {
		t.Fatalf("list status=%d body=%s", status, body)
	}
	items, counts := pageAccounts(t, body)
	if len(items) != 1 || counts["total"] != 1 || counts["ready"] != 1 {
		t.Fatalf("unexpected list: %+v %+v", items, counts)
	}
	item := items[0]
	for key, want := range map[string]any{
		"id": "u-1", "provider": "buddy", "status": "active", "user_id": "u-1", "username": "tester",
		"has_refresh_token": true, "model_requests_enabled": true, "pool_id": "",
	} {
		if item[key] != want {
			t.Fatalf("%s=%v want %v", key, item[key], want)
		}
	}
	if exp, ok := item["token_expires_at"].(float64); !ok || exp <= float64(time.Now().Unix()) {
		t.Fatalf("token_expires_at must be a unix timestamp, got %v", item["token_expires_at"])
	}
	for _, secret := range []string{fakeAccessToken, fakeRefreshToken} {
		if strings.Contains(body, secret) {
			t.Fatalf("list leaks credential %q: %s", secret, body)
		}
	}

	status, body = doAdmin(t, h, http.MethodGet, "/accounts/u-1")
	if status != http.StatusOK || !strings.Contains(body, `"account":{`) || !strings.Contains(body, `"device":{`) {
		t.Fatalf("detail status=%d body=%s", status, body)
	}
	for _, field := range []string{`"device_id":"`, `"device_name":"`, `"device_model":"`, `"machine_id":"`, `"os_name":"Windows"`, `"platform":"desktop-windows"`} {
		if !strings.Contains(body, field) {
			t.Fatalf("detail device missing %s: %s", field, body)
		}
	}
	if status, body = doAdmin(t, h, http.MethodGet, "/accounts/missing"); status != http.StatusNotFound {
		t.Fatalf("unknown account status=%d body=%s", status, body)
	}

	// 仍在冷却的账号带截止时间；冷却已结束的账号按可用展示。
	ctx := context.Background()
	if err := p.accounts.SetStatus(ctx, "u-1", account.StatusCooldown, "rate limited", time.Now().Unix()+600); err != nil {
		t.Fatalf("set cooldown: %v", err)
	}
	_, body = doAdmin(t, h, http.MethodGet, "/accounts")
	items, counts = pageAccounts(t, body)
	if items[0]["status"] != "cooldown" || items[0]["cooldown_until"] == nil || counts["cooling"] != 1 {
		t.Fatalf("cooling account must be reported as cooling: %+v %+v", items[0], counts)
	}
	if err := p.accounts.SetStatus(ctx, "u-1", account.StatusCooldown, "rate limited", time.Now().Unix()-1); err != nil {
		t.Fatalf("set expired cooldown: %v", err)
	}
	_, body = doAdmin(t, h, http.MethodGet, "/accounts")
	items, _ = pageAccounts(t, body)
	if items[0]["status"] != "active" || items[0]["cooldown_until"] != nil {
		t.Fatalf("expired cooldown must be reported as active: %+v", items[0])
	}
}

// TestAccountsPagePatchAndDelete 断言停用、启用与模型请求开关落到账号状态；
// 重新启用时会用一次换票校验登录态，被吊销的账号不会显示为正常。
func TestAccountsPagePatchAndDelete(t *testing.T) {
	srv, fake := newRefreshFake(t)
	p := newRefreshProvider(t, srv.URL)
	seedAccount(t, p, "u-1", srv.URL)
	h := p.AdminHandler(adminapi.Deps{DB: p.db})
	ctx := context.Background()

	if status, body, _ := doAdminBody(t, h, http.MethodPatch, "/accounts/u-1", `{}`, nil); status != http.StatusBadRequest {
		t.Fatalf("empty patch status=%d body=%s", status, body)
	}

	status, body, _ := doAdminBody(t, h, http.MethodPatch, "/accounts/u-1", `{"disabled":true}`, nil)
	if status != http.StatusOK || !strings.Contains(body, `"disabled":true`) {
		t.Fatalf("disable status=%d body=%s", status, body)
	}
	rec, _ := p.accounts.Get(ctx, "u-1")
	if rec == nil || rec.Status != account.StatusDisabled {
		t.Fatalf("account must be disabled, got %+v", rec)
	}

	status, body, _ = doAdminBody(t, h, http.MethodPatch, "/accounts/u-1", `{"model_requests_enabled":false}`, nil)
	if status != http.StatusOK || !strings.Contains(body, `"model_requests_enabled":false`) {
		t.Fatalf("model toggle status=%d body=%s", status, body)
	}
	rec, _ = p.accounts.Get(ctx, "u-1")
	if rec == nil || rec.ModelRequestsEnabled {
		t.Fatalf("model requests must be disabled, got %+v", rec)
	}

	// 启用：校验登录态的换票只发一次，成功后账号回到可用，模型请求开关保持不变。
	status, body, _ = doAdminBody(t, h, http.MethodPatch, "/accounts/u-1", `{"disabled":false}`, nil)
	if status != http.StatusOK || !strings.Contains(body, `"status":"active"`) || !strings.Contains(body, `"model_requests_enabled":false`) {
		t.Fatalf("enable status=%d body=%s", status, body)
	}
	if n := len(fake.refreshRequests()); n != 1 {
		t.Fatalf("enabling must verify the session with exactly one refresh, got %d", n)
	}
	tokens, _ := p.accounts.LoadTokens(ctx, "u-1")
	if tokens.AccessToken != "AT-new" {
		t.Fatalf("verify refresh result must be persisted: %+v", tokens)
	}

	if status, body, _ := doAdminBody(t, h, http.MethodPatch, "/accounts/missing", `{"disabled":true}`, nil); status != http.StatusNotFound {
		t.Fatalf("patch unknown account status=%d body=%s", status, body)
	}
	if status, body := doAdmin(t, h, http.MethodDelete, "/accounts/u-1"); status != http.StatusOK || !strings.Contains(body, `"deleted":true`) {
		t.Fatalf("delete status=%d body=%s", status, body)
	}
	if rec, _ = p.accounts.Get(ctx, "u-1"); rec != nil {
		t.Fatalf("account must be deleted, got %+v", rec)
	}
}

func TestAccountsPageEnableDetectsRevokedSession(t *testing.T) {
	srv, fake := newRefreshFake(t)
	p := newRefreshProvider(t, srv.URL)
	seedAccount(t, p, "u-1", srv.URL)
	ctx := context.Background()
	if err := p.accounts.SetEnabled(ctx, "u-1", true); err != nil {
		t.Fatalf("disable: %v", err)
	}
	fake.respond(http.StatusUnauthorized, `{"code":12153,"msg":"invalid_grant: refresh token revoked"}`, "")

	h := p.AdminHandler(adminapi.Deps{DB: p.db})
	status, body, _ := doAdminBody(t, h, http.MethodPatch, "/accounts/u-1", `{"disabled":false}`, nil)
	if status != http.StatusOK || !strings.Contains(body, `"status":"relogin_required"`) {
		t.Fatalf("revoked account must not look healthy after enabling: status=%d body=%s", status, body)
	}
}

// TestAccountsPageNote 断言账号页的备注：请求体只带 note 也能保存（去掉首尾空白），
// 列表、详情与 PATCH 响应都返回备注，备注变化记入账号日志的「账号」分类。
func TestAccountsPageNote(t *testing.T) {
	srv, _ := newRefreshFake(t)
	p := newRefreshProvider(t, srv.URL)
	seedAccount(t, p, "u-1", srv.URL)
	h := p.AdminHandler(adminapi.Deps{DB: p.db})

	// 还没有备注时返回空串。
	_, body := doAdmin(t, h, http.MethodGet, "/accounts")
	if items, _ := pageAccounts(t, body); len(items) != 1 || items[0]["note"] != "" {
		t.Fatalf("an account without a note must return an empty note: %+v", items)
	}

	status, body, _ := doAdminBody(t, h, http.MethodPatch, "/accounts/u-1", `{"note":"  张三的账号  "}`, nil)
	if status != http.StatusOK || !strings.Contains(body, `"note":"张三的账号"`) {
		t.Fatalf("note-only patch status=%d body=%s", status, body)
	}
	_, body = doAdmin(t, h, http.MethodGet, "/accounts")
	items, _ := pageAccounts(t, body)
	if len(items) != 1 || items[0]["note"] != "张三的账号" || items[0]["provider"] != "buddy" {
		t.Fatalf("list must return the note and keep the provider tag: %+v", items)
	}
	if status, body = doAdmin(t, h, http.MethodGet, "/accounts/u-1"); status != http.StatusOK || !strings.Contains(body, `"note":"张三的账号"`) {
		t.Fatalf("detail status=%d body=%s", status, body)
	}

	// 备注可以和其他字段一起修改；空备注用于清空。
	status, body, _ = doAdminBody(t, h, http.MethodPatch, "/accounts/u-1", `{"note":"","model_requests_enabled":false}`, nil)
	if status != http.StatusOK || !strings.Contains(body, `"note":""`) || !strings.Contains(body, `"model_requests_enabled":false`) {
		t.Fatalf("clear note status=%d body=%s", status, body)
	}
	// 重复保存相同的备注不重复记日志。
	for i := 0; i < 2; i++ {
		if status, body, _ = doAdminBody(t, h, http.MethodPatch, "/accounts/u-1", `{"note":""}`, nil); status != http.StatusOK {
			t.Fatalf("saving an unchanged note status=%d body=%s", status, body)
		}
	}
	if _, body = doAdmin(t, h, http.MethodGet, "/accounts/u-1/events"); strings.Count(body, "note_updated") != 2 {
		t.Fatalf("only changed notes must be logged: %s", body)
	}
	if _, body = doAdmin(t, h, http.MethodGet, "/accounts/u-1/events?category=account"); strings.Count(body, "note_updated") != 2 {
		t.Fatalf("note events must be filed under the account category: %s", body)
	}
	if _, body = doAdmin(t, h, http.MethodGet, "/accounts/u-1/events?category=other"); strings.Contains(body, "note_updated") {
		t.Fatalf("note events must not be filed under other: %s", body)
	}
	// 备注只保存在本地：响应里不含任何令牌。
	for _, secret := range []string{fakeAccessToken, fakeRefreshToken} {
		if strings.Contains(body, secret) {
			t.Fatalf("events response leaks credential %q: %s", secret, body)
		}
	}
	if status, body, _ = doAdminBody(t, h, http.MethodPatch, "/accounts/missing", `{"note":"备注"}`, nil); status != http.StatusNotFound {
		t.Fatalf("note on an unknown account status=%d body=%s", status, body)
	}
}

// TestAccountsPageRefresh 断言账号页的刷新令牌接口：默认只刷临期账号，强制刷新只发一次请求，
// 上游失败时原样返回上游原文并落地账号状态。
func TestAccountsPageRefresh(t *testing.T) {
	srv, fake := newRefreshFake(t)
	p := newRefreshProvider(t, srv.URL)
	seedAccount(t, p, "u-1", srv.URL)
	h := p.AdminHandler(adminapi.Deps{DB: p.db})
	ctx := context.Background()
	// seedAccount 落的是一小时后过期的令牌；先把它移出 24 小时续期窗口。
	now := time.Now().Unix()
	if err := p.accounts.SaveRefreshed(ctx, "u-1", account.Tokens{
		AccessToken: fakeAccessToken, RefreshToken: fakeRefreshToken,
		AccessExpiresAt: now + 90000, RefreshExpiresAt: now + 86400,
	}, now); err != nil {
		t.Fatalf("move account out of the refresh window: %v", err)
	}

	status, body := doAdmin(t, h, http.MethodPost, "/accounts/u-1/refresh")
	if status != http.StatusOK || !strings.Contains(body, `"skipped":true`) || !strings.Contains(body, "not due") {
		t.Fatalf("not-due refresh status=%d body=%s", status, body)
	}
	if n := len(fake.refreshRequests()); n != 0 {
		t.Fatalf("not-due refresh must not reach upstream, got %d", n)
	}

	status, body = doAdmin(t, h, http.MethodPost, "/accounts/u-1/refresh?force=1")
	if status != http.StatusOK || !strings.Contains(body, `"skipped":false`) || !strings.Contains(body, "refreshed") {
		t.Fatalf("forced refresh status=%d body=%s", status, body)
	}
	if n := len(fake.refreshRequests()); n != 1 {
		t.Fatalf("forced refresh must be sent exactly once, got %d", n)
	}

	fake.respond(http.StatusForbidden, `{"code":11140,"msg":"request illegal"}`, "")
	status, body = doAdmin(t, h, http.MethodPost, "/accounts/u-1/refresh?force=1")
	if status != http.StatusBadGateway || !strings.Contains(body, "request illegal") || !strings.Contains(body, "11140") {
		t.Fatalf("risk failure status=%d body=%s", status, body)
	}
	rec, _ := p.accounts.Get(ctx, "u-1")
	if rec == nil || rec.Status != account.StatusRisk {
		t.Fatalf("risk failure must mark the account, got %+v", rec)
	}
	for _, secret := range []string{"AT-new", "RT-new", fakeAccessToken, fakeRefreshToken} {
		if strings.Contains(body, secret) {
			t.Fatalf("refresh response leaks credential %q: %s", secret, body)
		}
	}
}

// TestAccountsPageRefreshResolvesPending 断言导入后待确认的临时账号在刷新令牌时归位到真实账号。
func TestAccountsPageRefreshResolvesPending(t *testing.T) {
	srv, _ := newRefreshFake(t)
	p := newRefreshProvider(t, srv.URL)
	ctx := context.Background()
	pending := account.PendingAccountID("RT-pending")
	now := time.Now().Unix()
	if err := p.accounts.Upsert(ctx, account.Record{
		ID: pending, Label: "待确认账号", Domain: "www.workbuddy.cn", Status: account.StatusActive, ModelRequestsEnabled: true,
		TokenExpiresAt: now + 3600, RefreshExpiresAt: now + 86400, IssuedAt: now, LastLoginAt: now,
	}); err != nil {
		t.Fatalf("upsert pending: %v", err)
	}
	if err := p.accounts.SaveTokens(ctx, pending, account.Tokens{
		AccessToken: fakeAccessToken, RefreshToken: fakeRefreshToken, AccessExpiresAt: now + 3600, RefreshExpiresAt: now + 86400,
	}); err != nil {
		t.Fatalf("save pending tokens: %v", err)
	}
	h := p.AdminHandler(adminapi.Deps{DB: p.db})

	status, body := doAdmin(t, h, http.MethodPost, "/accounts/"+pending+"/refresh?force=1")
	if status != http.StatusOK || !strings.Contains(body, `"id":"u-1"`) {
		t.Fatalf("pending account must be resolved before refresh: status=%d body=%s", status, body)
	}
	if rec, _ := p.accounts.Get(ctx, pending); rec != nil {
		t.Fatalf("pending row must be removed, got %+v", rec)
	}
	if rec, _ := p.accounts.Get(ctx, "u-1"); rec == nil || rec.Status != account.StatusActive {
		t.Fatalf("account must exist under the upstream uid: %+v", rec)
	}
}

// TestAccountsPageEvents 断言账号日志接口按账号页约定返回分页、分类计数与事件名。
func TestAccountsPageEvents(t *testing.T) {
	srv, _ := newRefreshFake(t)
	p := newRefreshProvider(t, srv.URL)
	seedAccount(t, p, "u-1", srv.URL)
	ctx := context.Background()
	for _, event := range []string{"login_ok", "token_refresh_ok", "import_ok"} {
		if err := p.accounts.LogEvent(ctx, "u-1", event, ""); err != nil {
			t.Fatalf("log %s: %v", event, err)
		}
	}
	h := p.AdminHandler(adminapi.Deps{DB: p.db})

	status, body := doAdmin(t, h, http.MethodGet, "/accounts/u-1/events?limit=2")
	if status != http.StatusOK {
		t.Fatalf("events status=%d body=%s", status, body)
	}
	var page struct {
		Events []struct {
			ID    int64  `json:"id"`
			Event string `json:"event"`
		} `json:"events"`
		Counts  map[string]int `json:"counts"`
		HasMore bool           `json:"has_more"`
	}
	if err := json.Unmarshal([]byte(body), &page); err != nil {
		t.Fatalf("decode events: %v (%s)", err, body)
	}
	if len(page.Events) != 2 || !page.HasMore {
		t.Fatalf("want a full page with more to load: %+v", page)
	}
	if page.Events[0].Event != "account_imported" {
		t.Fatalf("events must be newest first with page event names: %+v", page.Events)
	}
	if page.Counts["account"] != 2 || page.Counts["token"] != 1 {
		t.Fatalf("unexpected counts: %+v", page.Counts)
	}

	status, body = doAdmin(t, h, http.MethodGet, "/accounts/u-1/events?category=token&before=3")
	if status != http.StatusOK || !strings.Contains(body, `"has_more":false`) || strings.Contains(body, `"account_imported"`) {
		t.Fatalf("category filter and cursor must apply: status=%d body=%s", status, body)
	}
}

// TestAccountsRefreshAll 断言「刷新令牌」批量操作只刷新临期账号。
func TestAccountsRefreshAll(t *testing.T) {
	srv, fake := newRefreshFake(t)
	p := newRefreshProvider(t, srv.URL)
	p.refresher.SetRefreshSpacing(time.Millisecond, time.Millisecond)
	ctx := context.Background()
	// seedAccount 落的是一小时后过期的令牌，已在 24 小时续期窗口内。
	seedAccount(t, p, "due-1", srv.URL)
	seedAccount(t, p, "due-2", srv.URL)
	seedAccount(t, p, "fresh", srv.URL)
	now := time.Now().Unix()
	if err := p.accounts.SaveRefreshed(ctx, "fresh", account.Tokens{
		AccessToken: fakeAccessToken, RefreshToken: fakeRefreshToken,
		AccessExpiresAt: now + 90000, RefreshExpiresAt: now + 86400,
	}, now); err != nil {
		t.Fatalf("move fresh account out of the refresh window: %v", err)
	}

	h := p.AdminHandler(adminapi.Deps{DB: p.db})
	status, body := doAdmin(t, h, http.MethodPost, "/accounts/refresh-all")
	if status != http.StatusOK || !strings.Contains(body, `"started":true`) {
		t.Fatalf("refresh-all status=%d body=%s", status, body)
	}
	waitFor(t, func() bool {
		for _, id := range []string{"due-1", "due-2"} {
			if rec, _ := p.accounts.Get(ctx, id); rec == nil || rec.LastRefreshedAt == 0 {
				return false
			}
		}
		return true
	})
	if tokens, _ := p.accounts.LoadTokens(ctx, "fresh"); tokens.RefreshToken != fakeRefreshToken {
		t.Fatalf("account outside the refresh window must not be refreshed: %+v", tokens)
	}
	if n := len(fake.refreshRequests()); n != 2 {
		t.Fatalf("only the due accounts must be refreshed, got %d upstream calls", n)
	}
}
