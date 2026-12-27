package buddy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
)

// importFake 只服务导入/导出链路用到的两个上游路径，绝不连真实上游。
type importFake struct {
	mu            sync.Mutex
	requests      []recordedRequest
	accounts      string
	refreshStatus int
	refreshBody   string
}

func newImportFake(t *testing.T, accounts string) (*httptest.Server, *importFake) {
	t.Helper()
	f := &importFake{
		accounts:      accounts,
		refreshStatus: http.StatusOK,
		refreshBody:   `{"data":{"accessToken":"AT-refreshed","refreshToken":"RT-refreshed","expiresIn":3600,"refreshExpiresIn":86400,"domain":"www.workbuddy.cn"}}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, recordedRequest{
			Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Header: r.Header.Clone(),
		})
		accounts, refreshStatus, refreshBody := f.accounts, f.refreshStatus, f.refreshBody
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v2/plugin/accounts":
			fmt.Fprintf(w, `{"code":0,"msg":"OK","data":{"accounts":%s}}`, accounts)
		case refreshPath:
			w.WriteHeader(refreshStatus)
			fmt.Fprint(w, refreshBody)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"code":404,"msg":"not found"}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, f
}

func (f *importFake) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, req := range f.requests {
		if req.Path == path {
			n++
		}
	}
	return n
}

func (f *importFake) last(path string) recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.requests) - 1; i >= 0; i-- {
		if f.requests[i].Path == path {
			return f.requests[i]
		}
	}
	return recordedRequest{}
}

func doAdminBody(
	t *testing.T,
	h http.Handler,
	method, target, body string,
	mutate func(*http.Request),
) (int, string, http.Header) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if mutate != nil {
		mutate(req)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String(), rec.Header()
}

// TestAuthImportUsesUpstreamAccount 断言导入以上游返回的账号为准落库，
// 且响应不回显任何令牌；文件里的昵称/标签不会被当成账号身份。
func TestAuthImportUsesUpstreamAccount(t *testing.T) {
	srv, fake := newImportFake(t, `[{"uid":"u-9","uin":"900","nickname":"real","type":"personal","lastLogin":true,"pluginEnabled":true}]`)
	p, _, deps := newAuthTestProvider(t, srv.URL)
	h := p.AdminHandler(deps)

	body := `{"accounts":[{"nickname":"fake-label","access_token":"AT-import","refresh_token":"RT-import","expires_in":3600,"refresh_expires_in":86400}]}`
	status, payload, _ := doAdminBody(t, h, http.MethodPost, "/auth/import", body, nil)
	if status != http.StatusOK {
		t.Fatalf("import status=%d body=%s", status, payload)
	}
	if !strings.Contains(payload, `"imported":1`) || !strings.Contains(payload, `"failed":0`) {
		t.Fatalf("unexpected import payload: %s", payload)
	}
	for _, secret := range []string{"AT-import", "RT-import"} {
		if strings.Contains(payload, secret) {
			t.Fatalf("import response leaks credential %q: %s", secret, payload)
		}
	}

	// 上游只被调用一次，带 Bearer、不带身份头；不需要换票
	if n := fake.count("/v2/plugin/accounts"); n != 1 {
		t.Fatalf("accounts must be fetched exactly once, got %d", n)
	}
	if n := fake.count(refreshPath); n != 0 {
		t.Fatalf("import with access_token must not refresh, got %d", n)
	}
	req := fake.last("/v2/plugin/accounts")
	if got := req.Header.Get("Authorization"); got != "Bearer AT-import" {
		t.Fatalf("accounts Authorization=%q", got)
	}
	if got := req.Header.Get("X-User-Id"); got != "" {
		t.Fatalf("accounts must not carry X-User-Id, got %q", got)
	}

	rec, err := p.accounts.Get(context.Background(), "u-9")
	if err != nil || rec == nil {
		t.Fatalf("account must be stored under the upstream uid: %v", err)
	}
	if rec.Nickname != "real" || rec.Status != "active" || !rec.HasRefreshToken {
		t.Fatalf("unexpected stored account: %+v", rec)
	}
	tokens, err := p.accounts.LoadTokens(context.Background(), "u-9")
	if err != nil {
		t.Fatalf("load tokens: %v", err)
	}
	if tokens.AccessToken != "AT-import" || tokens.RefreshToken != "RT-import" {
		t.Fatalf("imported tokens were not stored: %+v", tokens)
	}
	if other, _ := p.accounts.Get(context.Background(), "fake-label"); other != nil {
		t.Fatal("import must not create an account from the payload label")
	}
}

// TestAuthImportRejectsMismatchedUID 断言凭据与指定 uid 不匹配时拒绝导入且不落库。
func TestAuthImportRejectsMismatchedUID(t *testing.T) {
	srv, fake := newImportFake(t, `[{"uid":"u-9","nickname":"real","type":"personal","lastLogin":true}]`)
	p, _, deps := newAuthTestProvider(t, srv.URL)
	h := p.AdminHandler(deps)

	body := `[{"uid":"u-other","access_token":"AT-import"}]`
	status, payload, _ := doAdminBody(t, h, http.MethodPost, "/auth/import", body, nil)
	if status != http.StatusOK {
		t.Fatalf("import status=%d body=%s", status, payload)
	}
	if !strings.Contains(payload, `"imported":0`) || !strings.Contains(payload, `"failed":1`) {
		t.Fatalf("mismatched uid must fail: %s", payload)
	}
	if !strings.Contains(payload, "does not belong to uid") {
		t.Fatalf("unexpected failure reason: %s", payload)
	}
	records, err := p.accounts.List(context.Background())
	if err != nil {
		t.Fatalf("list accounts: %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("rejected import must not store anything, got %d", len(records))
	}
	if n := fake.count("/v2/plugin/accounts"); n != 1 {
		t.Fatalf("accounts must be fetched exactly once, got %d", n)
	}
}

// TestAuthImportWithRefreshTokenOnly 断言只有 refresh_token 时先单次换票再校验，
// 换票请求不带 Authorization。
func TestAuthImportWithRefreshTokenOnly(t *testing.T) {
	srv, fake := newImportFake(t, `[{"uid":"u-9","nickname":"real","type":"personal","lastLogin":true}]`)
	p, _, deps := newAuthTestProvider(t, srv.URL)
	h := p.AdminHandler(deps)

	body := `{"access_token":"","refresh_token":"RT-only"}`
	status, payload, _ := doAdminBody(t, h, http.MethodPost, "/auth/import", body, nil)
	if status != http.StatusOK || !strings.Contains(payload, `"imported":1`) {
		t.Fatalf("import status=%d body=%s", status, payload)
	}
	if !strings.Contains(payload, `"refreshed":true`) {
		t.Fatalf("import should report a refresh: %s", payload)
	}
	if n := fake.count(refreshPath); n != 1 {
		t.Fatalf("refresh must be sent exactly once, got %d", n)
	}
	req := fake.last(refreshPath)
	assertAnonymous(t, req)
	if got := req.Header.Get("X-Refresh-Token"); got != "RT-only" {
		t.Fatalf("refresh X-Refresh-Token=%q", got)
	}
	if got := req.Header.Get("X-Auth-Refresh-Source"); got != "plugin" {
		t.Fatalf("refresh X-Auth-Refresh-Source=%q", got)
	}
	tokens, err := p.accounts.LoadTokens(context.Background(), "u-9")
	if err != nil {
		t.Fatalf("load tokens: %v", err)
	}
	if tokens.AccessToken != "AT-refreshed" || tokens.RefreshToken != "RT-refreshed" {
		t.Fatalf("refreshed tokens were not stored: %+v", tokens)
	}
	for _, secret := range []string{"AT-refreshed", "RT-refreshed", "RT-only"} {
		if strings.Contains(payload, secret) {
			t.Fatalf("import response leaks credential %q: %s", secret, payload)
		}
	}
}

// TestAuthImportPartialFailure 断言单条失败不影响其它条目，空凭据与非法 JSON 被拒绝。
func TestAuthImportPartialFailure(t *testing.T) {
	srv, fake := newImportFake(t, `[{"uid":"u-9","nickname":"real","type":"personal","lastLogin":true}]`)
	p, _, deps := newAuthTestProvider(t, srv.URL)
	h := p.AdminHandler(deps)

	body := `[{"access_token":"AT-ok"},{"nickname":"empty"}]`
	status, payload, _ := doAdminBody(t, h, http.MethodPost, "/auth/import", body, nil)
	if status != http.StatusOK {
		t.Fatalf("import status=%d body=%s", status, payload)
	}
	if !strings.Contains(payload, `"ok":false`) ||
		!strings.Contains(payload, `"imported":1`) ||
		!strings.Contains(payload, `"failed":1`) {
		t.Fatalf("unexpected partial result: %s", payload)
	}
	if !strings.Contains(payload, "no access_token or refresh_token") {
		t.Fatalf("unexpected failure reason: %s", payload)
	}
	if n := fake.count("/v2/plugin/accounts"); n != 1 {
		t.Fatalf("only the valid item may reach upstream, got %d", n)
	}

	before := fake.count("/v2/plugin/accounts")
	status, payload, _ = doAdminBody(t, h, http.MethodPost, "/auth/import", "not-json", nil)
	if status != http.StatusBadRequest {
		t.Fatalf("invalid payload status=%d body=%s", status, payload)
	}
	if fake.count("/v2/plugin/accounts") != before {
		t.Fatal("invalid payload must not reach upstream")
	}
}

// TestAccountsExportSelected 断言 /accounts/export 按勾选导出、可选导出后停用，与 Trae/Xhx 契约一致。
func TestAccountsExportSelected(t *testing.T) {
	srv, _ := newImportFake(t, `[]`)
	p, _, deps := newAuthTestProvider(t, srv.URL)
	seedAccount(t, p, "u-1", srv.URL)
	seedAccount(t, p, "u-2", srv.URL)
	h := p.AdminHandler(deps)

	status, payload, _ := doAdminBody(t, h, http.MethodPost, "/accounts/export",
		`{"account_ids":["u-1"],"disable":true}`, nil)
	if status != http.StatusOK {
		t.Fatalf("export status=%d body=%s", status, payload)
	}
	var out struct {
		OK       bool             `json:"ok"`
		Exported int              `json:"exported"`
		Disabled int              `json:"disabled"`
		Filename string           `json:"filename"`
		Accounts []map[string]any `json:"accounts"`
	}
	if err := json.Unmarshal([]byte(payload), &out); err != nil {
		t.Fatal(err)
	}
	if !out.OK || out.Exported != 1 || out.Disabled != 1 || len(out.Accounts) != 1 || out.Filename == "" {
		t.Fatalf("unexpected export payload: %+v", out)
	}
	if !strings.Contains(payload, fakeAccessToken) {
		t.Fatalf("export must contain credentials: %s", payload)
	}
	rec, err := p.accounts.Get(context.Background(), "u-1")
	if err != nil || rec == nil || rec.Status != account.StatusDisabled {
		t.Fatalf("exported account must be disabled: %+v err=%v", rec, err)
	}
	other, _ := p.accounts.Get(context.Background(), "u-2")
	if other == nil || other.Status == account.StatusDisabled {
		t.Fatalf("unselected account must stay enabled: %+v", other)
	}
	// 未选账号、未知账号返回 400 / 404。
	if status, _, _ := doAdminBody(t, h, http.MethodPost, "/accounts/export", `{"account_ids":[]}`, nil); status != http.StatusBadRequest {
		t.Fatalf("empty selection status=%d", status)
	}
	if status, _, _ := doAdminBody(t, h, http.MethodPost, "/accounts/export", `{"account_ids":["missing"]}`, nil); status != http.StatusNotFound {
		t.Fatalf("missing account status=%d", status)
	}
}
