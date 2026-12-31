package xhx

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/credit"
	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/storage"
)

func TestProviderIdentityAndCapabilities(t *testing.T) {
	p := New(nil, nil)
	if p.ID() != "xhx" || p.DisplayName() != "Xhx" {
		t.Fatalf("unexpected identity: %s %s", p.ID(), p.DisplayName())
	}
	caps := p.Capabilities()
	if !caps.Tools || !caps.Multimodal || !caps.AccountPool || !caps.Catalog {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
	models, err := p.Models(context.Background())
	if err == nil && len(models) != 0 {
		t.Fatalf("expected empty catalog without accounts: %+v", models)
	}
}

func TestModelsDerivePromptMaxMaxModeAndUsageCost(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	p.catalogMu.Lock()
	p.catalog = []catalogModel{{
		Name: "m1m", Visible: true, ContextWindow: 1_000_000, MaxTokens: 100_000, Multiplier: 1.5, Vision: true,
	}}
	p.catalogFetched = time.Now().Unix()
	p.catalogMu.Unlock()
	models, err := p.Models(context.Background())
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if len(models) != 1 {
		t.Fatalf("models = %+v", models)
	}
	m := models[0]
	if m.PromptMaxTokens != 900_000 || !m.MaxMode {
		t.Fatalf("prompt_max=%d max_mode=%v, want 900000/true", m.PromptMaxTokens, m.MaxMode)
	}
	if m.UsageCost == nil || *m.UsageCost != 1.5 {
		t.Fatalf("usage_cost = %v, want 1.5", m.UsageCost)
	}
}

func TestPickAccountNoAccount(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	_, err := p.PickAccount(context.Background(), &model.ChatRequest{Model: "m"}, model.PickPolicy{})
	apiErr, ok := err.(*model.APIError)
	if !ok || apiErr.Status != http.StatusServiceUnavailable || apiErr.Code != "no_account" {
		t.Fatalf("want 503 no_account, got %T %v", err, err)
	}
}

func TestPickAccountPoolOverridesAllowedAccounts(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	ctx := context.Background()
	for _, acc := range []*Account{
		{AccountID: "u-pool", AccessToken: "token-pool", LoginMethod: "import", PoolID: "pool-1"},
		{AccountID: "u-other", AccessToken: "token-other", LoginMethod: "import"},
	} {
		if err := p.store.saveAccount(ctx, acc); err != nil {
			t.Fatal(err)
		}
	}
	// 绑定了账号池时以池为准：key 里的 trae 账号白名单不会把池内账号过滤掉。
	ref, err := p.PickAccount(ctx, &model.ChatRequest{Model: "m"}, model.PickPolicy{
		PoolID: "pool-1", AllowedAccounts: []string{"trae-acc-1"},
	})
	if err != nil || ref == nil || ref.ID != "u-pool" {
		t.Fatalf("pool binding should win over allowed accounts, got %+v (%v)", ref, err)
	}
	p.ReleaseAccount(ref.ID)
	// 未绑定账号池时按白名单/显式指定账号选号。
	ref, err = p.PickAccount(ctx, &model.ChatRequest{Model: "m"}, model.PickPolicy{AllowedAccounts: []string{"u-other"}})
	if err != nil || ref == nil || ref.ID != "u-other" {
		t.Fatalf("explicit account should be honored without pool, got %+v (%v)", ref, err)
	}
	p.ReleaseAccount(ref.ID)
}

func fakeIAMToken(exp int64) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"iss":"https://xiaohuanxiong.com/iam","sub":"u1","exp":%d}`, exp)))
	return "a." + payload + ".c"
}

func TestExpiredUnrenewableAccountDisabledNotDeleted(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	ctx := context.Background()
	exp := time.Now().Unix() - 60
	acc := &Account{
		AccountID: "u-iam-exp", AccessToken: fakeIAMToken(exp), ExpiresAt: exp * 1000,
		LoginMethod: "password", Phone: "13800000000", Password: "pw",
	}
	if err := p.store.saveAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	if _, err := p.renewAccount(ctx, acc.AccountID, false); err == nil {
		t.Fatal("expected error for expired unrenewable IAM account")
	}
	got, err := p.store.getAccount(ctx, acc.AccountID)
	if err != nil || got == nil {
		t.Fatalf("account should be kept, got=%v err=%v", got, err)
	}
	if !got.Disabled {
		t.Fatal("expired unrenewable account should be disabled")
	}
}

func TestImportSavesPasswordAndManualRenewReloginsIAM(t *testing.T) {
	oldExp := time.Now().Add(48 * time.Hour).Unix()
	newExp := time.Now().Add(72 * time.Hour).Unix()
	oldToken := fakeIAMToken(oldExp)
	newToken := fakeIAMToken(newExp)
	loginCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/web/auth/v1/login_with_password":
			loginCalls++
			_, _ = fmt.Fprintf(w, `{"code":0,"data":{"access_token":%q}}`, newToken)
		case "/api/web/auth/v1/user_info":
			_, _ = w.Write([]byte(`{"code":0,"data":{"id":"8818199","name":"导入续期","phone":"192****4357","trusted_device":{"trusted":true}}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		}
	}))
	defer srv.Close()
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	if _, _, err := p.updateConfig(context.Background(), map[string]any{"origin": srv.URL}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	payload := fmt.Sprintf(`{"uid":"pu-test","access_token":%q,"phone":"19239424357","password":"Yy.123456","nickname":"Raccoon"}`, oldToken)
	acc, err := p.importAccount(ctx, payload)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if acc.Phone != "19239424357" || acc.Password != "Yy.123456" || acc.LoginMethod != "import" || !acc.CanRelogin() {
		t.Fatalf("imported account should keep password and be renewable: %+v", acc)
	}
	fresh, err := p.renewAccount(ctx, acc.AccountID, true)
	if err != nil {
		t.Fatalf("manual renew: %v", err)
	}
	if loginCalls != 1 || fresh.AccessToken != newToken || fresh.ExpiresAt != newExp*1000 {
		t.Fatalf("manual renew should relogin with password: calls=%d fresh=%+v", loginCalls, fresh)
	}
	if fresh.Password != "Yy.123456" || fresh.LoginMethod != "import" {
		t.Fatalf("renewed account should keep password and import method: %+v", fresh)
	}
}

func TestStickyConversationAccountSelection(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	ctx := context.Background()
	for _, id := range []string{"a-low", "a-high"} {
		if err := p.store.saveAccount(ctx, &Account{AccountID: id, AccessToken: "tok-" + id}); err != nil {
			t.Fatal(err)
		}
	}
	p.updateBalance("a-low", 100, nil, nil)
	p.updateBalance("a-high", 1000, nil, nil)

	pick := func(key string) string {
		ref, err := p.PickAccount(ctx, &model.ChatRequest{Model: "m"}, model.PickPolicy{ConversationKey: key})
		if err != nil {
			t.Fatalf("PickAccount: %v", err)
		}
		p.ReleaseAccount(ref.ID)
		return ref.ID
	}
	if got := pick("conv-sticky"); got != "a-high" {
		t.Fatalf("initial pick = %s, want a-high", got)
	}
	p.bindConversationAccount(ctx, "conv-sticky", "a-low")
	if _, _, ok := p.store.conversationAffinity(ctx, "xhx:conv-sticky"); !ok {
		t.Fatal("binding should be stored with xhx prefix")
	}
	var newUID, legacyUID string
	if err := db.Read().QueryRowContext(ctx, "SELECT account_id FROM conversation_affinity WHERE provider = 'xhx' AND conversation_key = ?", "conv-sticky").Scan(&newUID); err != nil || newUID != "a-low" {
		t.Fatalf("conversation_affinity binding = %q err=%v, want a-low", newUID, err)
	}
	if err := db.Read().QueryRowContext(ctx, "SELECT uid FROM xhx_conversation_accounts WHERE conversation_key = ?", "xhx:conv-sticky").Scan(&legacyUID); err != nil || legacyUID != "a-low" {
		t.Fatalf("legacy binding = %q err=%v, want a-low", legacyUID, err)
	}
	if got := pick("conv-sticky"); got != "a-low" {
		t.Fatalf("sticky pick = %s, want a-low", got)
	}
	p.markFailure("a-low", "受限", 60, true, "test cooldown")
	if got := pick("conv-sticky"); got != "a-high" {
		t.Fatalf("cooling bound account fallback = %s, want a-high", got)
	}
	p.clearPenalty("a-low")
	p.bindConversationAccount(ctx, "conv-sticky", "a-low")
	expiredAt := time.Now().Unix() - 2*86400
	if _, err := db.Write().ExecContext(ctx, "UPDATE xhx_conversation_accounts SET updated_at = ? WHERE conversation_key = ?", expiredAt, "xhx:conv-sticky"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Write().ExecContext(ctx, "UPDATE conversation_affinity SET updated_at = ? WHERE provider = 'xhx' AND conversation_key = ?", expiredAt, "conv-sticky"); err != nil {
		t.Fatal(err)
	}
	if got := pick("conv-sticky"); got != "a-high" {
		t.Fatalf("expired sticky fallback = %s, want a-high", got)
	}
	if _, _, ok := p.store.conversationAffinity(ctx, "xhx:conv-sticky"); ok {
		t.Fatal("expired binding should be removed")
	}
}

// TestCreditGateAndSessionShare 验证 xhx 的最低积分闸值与单会话消耗占比轮换。
func TestCreditGateAndSessionShare(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	ctx := context.Background()
	for _, id := range []string{"u-low", "u-rich"} {
		if err := p.store.saveAccount(ctx, &Account{AccountID: id, AccessToken: "tok-" + id}); err != nil {
			t.Fatal(err)
		}
	}
	// 内存积分故意把 u-low 设得更高，确认闸值按统一积分快照而不是内存积分。
	p.updateBalance("u-low", 5000, nil, nil)
	p.updateBalance("u-rich", 1000, nil, nil)
	if _, err := credit.Sync(ctx, db, credit.ProviderXhx, "u-low", 50, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := credit.Sync(ctx, db, credit.ProviderXhx, "u-rich", 1000, ""); err != nil {
		t.Fatal(err)
	}
	pick := func(key string) (string, error) {
		ref, err := p.PickAccount(ctx, &model.ChatRequest{Model: "m"}, model.PickPolicy{ConversationKey: key})
		if err != nil {
			return "", err
		}
		p.ReleaseAccount(ref.ID)
		return ref.ID, nil
	}
	if _, _, err := p.updateConfig(ctx, map[string]any{"min_account_credits": 100.0, "session_credit_share": 20.0}); err != nil {
		t.Fatalf("updateConfig: %v", err)
	}
	if got, err := pick(""); err != nil || got != "u-rich" {
		t.Fatalf("min credits gate pick = %s (%v), want u-rich", got, err)
	}
	// 闸值调低后会话粘性优先保持绑定的 u-rich；本对话消耗未达到 20% 前不换号。
	if _, _, err := p.updateConfig(ctx, map[string]any{"min_account_credits": 10.0}); err != nil {
		t.Fatal(err)
	}
	p.bindConversationAccount(ctx, "conv-share", "u-rich")
	if got, err := pick("conv-share"); err != nil || got != "u-rich" {
		t.Fatalf("sticky pick = %s (%v), want u-rich", got, err)
	}
	// 写入该对话在 u-rich 上已消耗 250（余额 1000 的 25% 超过 20%），下次选号应轮换到 u-low。
	if _, err := db.Write().ExecContext(ctx,
		"INSERT INTO usage_events(request_id, account_id, provider, model, status, credits, conversation_key, created_at) VALUES(?,?,?,?,?,?,?,?)",
		"req-share", "u-rich", "xhx", "m", 200, 250.0, "conv-share", time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if got, err := pick("conv-share"); err != nil || got != "u-low" {
		t.Fatalf("share rotation pick = %s (%v), want u-low", got, err)
	}
}

// TestConversationAffinitySwitchAndRotateEvents 验证会话亲和换号/轮换均记事件，且 PickAccount 会回退请求会话键。
func TestConversationAffinitySwitchAndRotateEvents(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	ctx := context.Background()
	for _, id := range []string{"a-1", "a-2"} {
		if err := p.store.saveAccount(ctx, &Account{AccountID: id, AccessToken: "tok-" + id}); err != nil {
			t.Fatal(err)
		}
	}
	// 积分快照（选号闸值/轮换判断）与内存积分（排序）同步设置：a-1 余额更高。
	for id, points := range map[string]int64{"a-1": 2000, "a-2": 1000} {
		if _, err := credit.Sync(ctx, db, credit.ProviderXhx, id, float64(points), ""); err != nil {
			t.Fatal(err)
		}
		p.updateBalance(id, points, nil, nil)
	}
	countEvents := func(accountID, kind, code string) int {
		var n int
		if err := db.Read().QueryRowContext(ctx,
			"SELECT COUNT(*) FROM xhx_events WHERE uid = ? AND kind = ? AND code = ?", accountID, kind, code).Scan(&n); err != nil {
			t.Fatalf("count events: %v", err)
		}
		return n
	}
	// 1) 首次绑定与同号重复绑定不记切换事件。
	p.bindConversationAccount(ctx, "conv-aff", "a-1")
	p.bindConversationAccount(ctx, "conv-aff", "a-1")
	if n := countEvents("a-1", "affinity", "switch"); n != 0 {
		t.Fatalf("same-account rebind switch events = %d, want 0", n)
	}
	// 2) 换号绑定在新账号上记 switch 事件，文案含旧号与新号。
	p.bindConversationAccount(ctx, "conv-aff", "a-2")
	var msg string
	if err := db.Read().QueryRowContext(ctx,
		"SELECT message FROM xhx_events WHERE uid = ? AND kind = 'affinity' AND code = 'switch'", "a-2").Scan(&msg); err != nil {
		t.Fatalf("switch event not recorded: %v", err)
	}
	if !strings.Contains(msg, "a-1") || !strings.Contains(msg, "a-2") {
		t.Fatalf("switch event message = %q, want old and new account", msg)
	}
	// 3) PickAccount 未传 ConversationKey 时回退 req.ConversationID 并命中绑定账号。
	ref, err := p.PickAccount(ctx, &model.ChatRequest{Model: "m", ConversationID: "conv-aff"}, model.PickPolicy{})
	if err != nil {
		t.Fatalf("PickAccount: %v", err)
	}
	p.ReleaseAccount(ref.ID)
	if ref.ID != "a-2" {
		t.Fatalf("fallback sticky pick = %s, want a-2", ref.ID)
	}
	// 4) 会话消耗达余额占比触发轮换：解绑并记 rotate 事件，本次改选 a-1。
	if _, _, err := p.updateConfig(ctx, map[string]any{"session_credit_share": 10.0}); err != nil {
		t.Fatalf("updateConfig: %v", err)
	}
	if _, err := db.Write().ExecContext(ctx,
		"INSERT INTO usage_events(request_id, account_id, provider, model, status, credits, conversation_key, created_at) VALUES(?,?,?,?,?,?,?,?)",
		"req-aff", "a-2", "xhx", "m", 200, 200.0, "conv-aff", time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	ref2, err := p.PickAccount(ctx, &model.ChatRequest{Model: "m", ConversationID: "conv-aff"}, model.PickPolicy{})
	if err != nil {
		t.Fatalf("PickAccount after rotate: %v", err)
	}
	p.ReleaseAccount(ref2.ID)
	if ref2.ID != "a-1" {
		t.Fatalf("rotate pick = %s, want a-1", ref2.ID)
	}
	if _, _, ok := p.store.conversationAffinity(ctx, "xhx:conv-aff"); ok {
		t.Fatal("binding should be removed after rotate")
	}
	if n := countEvents("a-2", "affinity", "rotate"); n != 1 {
		t.Fatalf("rotate events = %d, want 1", n)
	}
	// 5) 事件映射：affinity 归 other 分类，不丢日志。
	if event, cat := xhxEventKey("affinity", "switch"); event != "affinity_switch" || cat != "other" {
		t.Fatalf("event key = %s/%s, want affinity_switch/other", event, cat)
	}
}

func TestModelDisabledAccountSkippedForModelRequests(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	ctx := context.Background()
	for _, id := range []string{"a-ok", "a-checkin"} {
		if err := p.store.saveAccount(ctx, &Account{AccountID: id, AccessToken: "tok-" + id}); err != nil {
			t.Fatal(err)
		}
	}
	p.updateBalance("a-ok", 100, nil, nil)
	p.updateBalance("a-checkin", 100000, nil, nil)
	ref, err := p.PickAccount(ctx, &model.ChatRequest{Model: "m"}, model.PickPolicy{})
	if err != nil || ref.ID != "a-checkin" {
		t.Fatalf("initial pick = %v err=%v, want a-checkin", ref, err)
	}
	p.ReleaseAccount(ref.ID)
	if err := p.store.setModelDisabled(ctx, "a-checkin", true); err != nil {
		t.Fatal(err)
	}
	ref, err = p.PickAccount(ctx, &model.ChatRequest{Model: "m"}, model.PickPolicy{})
	if err != nil || ref.ID != "a-ok" {
		t.Fatalf("pick after model disable = %v err=%v, want a-ok", ref, err)
	}
	p.ReleaseAccount(ref.ID)
	acc, _ := p.store.getAccount(ctx, "a-checkin")
	if acc == nil || acc.Disabled || !acc.ModelDisabled {
		t.Fatalf("model-disabled account should stay enabled for checkin: %+v", acc)
	}
	if err := p.store.setModelDisabled(ctx, "a-checkin", false); err != nil {
		t.Fatal(err)
	}
	ref, err = p.PickAccount(ctx, &model.ChatRequest{Model: "m"}, model.PickPolicy{})
	if err != nil || ref.ID != "a-checkin" {
		t.Fatalf("pick after model enable = %v err=%v, want a-checkin", ref, err)
	}
	p.ReleaseAccount(ref.ID)
}

func TestExpiringPacksFIFO(t *testing.T) {
	// 账单时间相对当前时间构造，避免固定日期过期后用例随日期失效。
	now := time.Now()
	bills := []map[string]any{
		{"biz_type": "daily_grant", "event_name": "每日积分发放", "points": 300, "created_at": now.Add(-5 * 24 * time.Hour).Format(time.RFC3339), "expire_at": now.Add(48 * time.Hour).Format(time.RFC3339)},
		{"biz_type": "daily_grant", "event_name": "每日积分发放", "points": 300, "created_at": now.Add(-time.Hour).Format(time.RFC3339), "expire_at": now.Add(6 * 24 * time.Hour).Format(time.RFC3339)},
		{"biz_type": "desktop", "points": -1, "created_at": now.Add(-30 * time.Minute).Format(time.RFC3339)},
	}
	packs := expiringPacks(bills, now, 7)
	if len(packs) != 2 {
		t.Fatalf("packs = %#v, want 2", packs)
	}
	if asInt64Value(packs[0]["remaining"]) != 299 || asInt64Value(packs[1]["remaining"]) != 300 {
		t.Fatalf("remaining = %#v / %#v, want 299 / 300", packs[0], packs[1])
	}
	sum, _ := expiringSummary(bills)
	if sum != 599 {
		t.Fatalf("expiringSummary = %d, want 599", sum)
	}
}

func TestIsAuthErrorNarrow(t *testing.T) {
	if isAuthError(&apiError{Status: 403, Code: "403"}) {
		t.Fatal("403 should not be treated as auth error")
	}
	for _, ae := range []*apiError{{Status: 401}, {Status: 400, Code: "200003"}, {Status: 400, Code: "200009"}} {
		if !isAuthError(ae) {
			t.Fatalf("%+v should be auth error", ae)
		}
	}
}

func TestOpenChatNonStreamWithMockUpstream(t *testing.T) {
	var gotMaxTokens any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.Method == http.MethodPost {
			gotMaxTokens = body["max_tokens"]
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","reasoning_content":"想一想","content":"你好"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10,"prompt_tokens_details":{"cached_tokens":2}}}`))
	}))
	defer srv.Close()
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	p.api = newAPIClient(srv.URL, 10*time.Second)
	ctx := context.Background()
	if err := p.store.saveAccount(ctx, &Account{AccountID: "u1", AccessToken: "tok-1"}); err != nil {
		t.Fatal(err)
	}
	ref, err := p.PickAccount(ctx, &model.ChatRequest{Model: "m"}, model.PickPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := p.OpenChat(ctx, &model.ChatRequest{
		Model: "m", MaxTokens: 32, Stream: false,
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
	}, ref)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var reasoning, text string
	var usage *model.Usage
	for {
		ev, nerr := stream.Next(ctx)
		if nerr != nil {
			break
		}
		switch ev.Type {
		case model.EventReasoningDelta:
			reasoning += ev.Reasoning
		case model.EventTextDelta:
			text += ev.Text
		case model.EventUsage:
			usage = ev.Usage
		}
	}
	if gotMaxTokens == nil || reasoning != "想一想" || text != "你好" || usage == nil || usage.TotalTokens != 10 || usage.CachedTokens != 2 {
		t.Fatalf("non-stream mismatch: maxTokens=%v reasoning=%q text=%q usage=%+v", gotMaxTokens, reasoning, text, usage)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCatalogRefreshRotatesAccounts(t *testing.T) {
	db, cfg := adminTestStore(t)
	var tokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/web/llm/v2/model_catalog" {
			http.NotFound(w, r)
			return
		}
		tokens = append(tokens, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"data":{"categories":[{"type":"chat","default_model":"m-a","models":[{"name":"m-a","visible":true}]}]}}`)
	}))
	defer srv.Close()
	// 手动构造 Provider，避免启动时的后台刷新干扰轮转计数。
	box, err := security.NewSecretBox(cfg.MasterKey)
	if err != nil {
		t.Fatal(err)
	}
	p := New(nil, nil).(*Provider)
	p.db = db
	p.store = newAccountStore(db, box)
	p.conf = loadConfig(context.Background(), db)
	p.api = newAPIClient(srv.URL, 5*time.Second)
	ctx := context.Background()
	for _, accountID := range []string{"u-a", "u-b", "u-c"} {
		if err := p.store.saveAccount(ctx, &Account{AccountID: accountID, AccessToken: "token-" + accountID, LoginMethod: "import"}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 4; i++ {
		items, err := p.ensureCatalog(ctx, true)
		if err != nil || len(items) != 1 {
			t.Fatalf("refresh %d: items=%+v err=%v", i, items, err)
		}
	}
	if len(tokens) != 4 {
		t.Fatalf("catalog requests = %d, want 4", len(tokens))
	}
	order, _ := p.catalogOrder(ctx)
	if len(order) != 3 {
		t.Fatalf("rotation order = %v, want 3 accounts", order)
	}
	// 一轮内三个账号各用一次，第四轮回到第一个账号。
	if tokens[0] == tokens[1] || tokens[1] == tokens[2] || tokens[0] == tokens[2] {
		t.Fatalf("first three refreshes should use distinct accounts: %v", tokens)
	}
	if tokens[3] != tokens[0] {
		t.Fatalf("fourth refresh should reuse the first account: %v", tokens)
	}
}

func TestCatalogRefreshTimeConfig(t *testing.T) {
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	ctx := context.Background()
	if got := p.configSnapshot().CatalogRefreshTime; got != "10:00" {
		t.Fatalf("default catalog_refresh_time = %q, want 10:00", got)
	}
	if _, _, err := p.updateConfig(ctx, map[string]any{"catalog_refresh_time": "25:00"}); err == nil {
		t.Fatal("invalid catalog_refresh_time should be rejected")
	}
	if _, _, err := p.updateConfig(ctx, map[string]any{"catalog_refresh_time": "08:30"}); err != nil {
		t.Fatalf("update catalog_refresh_time: %v", err)
	}
	if got := p.configSnapshot().CatalogRefreshTime; got != "08:30" {
		t.Fatalf("catalog_refresh_time = %q, want 08:30", got)
	}
	// 清空表示关闭，重新加载配置后仍保持关闭。
	if _, _, err := p.updateConfig(ctx, map[string]any{"catalog_refresh_time": ""}); err != nil {
		t.Fatalf("clear catalog_refresh_time: %v", err)
	}
	if got := loadConfig(ctx, db).CatalogRefreshTime; got != "" {
		t.Fatalf("reloaded catalog_refresh_time = %q, want empty (disabled)", got)
	}
}

func jsonHTTPResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     strconv.Itoa(status),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestVersionConstants(t *testing.T) {
	if clientVersion != "1.3.7" || clientVersionV != "v1.3.7" || chatClientVersionV != "v1.3.0" || agentPythonVersion != "3.12.13" || sdkReadTimeoutValue != "1200.0" {
		t.Fatalf("version = %q / %q, want 1.3.7", clientVersion, clientVersionV)
	}
}

func TestModelCatalogNormalizeAndOrgHeader(t *testing.T) {
	var gotOrg string
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/web/llm/v2/model_catalog" {
			http.NotFound(w, r)
			return
		}
		gotOrg = r.Header.Get("X-Org-Code")
		gotQuery = r.URL.Query().Get("include_upgrade_model_previews")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"data":{"categories":[
			{"type":"chat","default_model":"real-a","models":[
				{"name":"real-a","model_name":"legacy-should-not-win","visible":true,"description":"display-a","params":{"context_window":1000,"max_tokens":100,"raccoon_thinking":{"managed":true,"supported":true,"display_levels":[{"value":"level_1","label":"Low"}]}},"tags":["Image","image-understanding"," Code "]},
				{"name":"fallback-b","visible":false,"context_window":2000,"max_tokens":200,"tags":["vision"]}
			]},
			{"type":"embedding","default_model":"embed-1","models":[{"name":"embed-1"}]}
		]}}`)
	}))
	defer srv.Close()
	ctx := context.Background()
	c := newAPIClient(srv.URL, 5*time.Second)
	items, err := c.modelCatalog(ctx, "tok", "org-cn-1")
	if err != nil {
		t.Fatal(err)
	}
	if gotOrg != "org-cn-1" {
		t.Fatalf("X-Org-Code = %q, want org-cn-1", gotOrg)
	}
	if gotQuery != "true" {
		t.Fatalf("include_upgrade_model_previews = %q, want true", gotQuery)
	}
	if len(items) != 2 {
		t.Fatalf("chat models = %d, want 2: %+v", len(items), items)
	}
	first := items[0]
	if first.Name != "real-a" || first.DisplayName != "display-a" || !first.Default || first.ContextWindow != 1000 || first.MaxTokens != 100 || !first.Vision {
		t.Fatalf("unexpected first model: %+v", first)
	}
	if len(first.Tags) != 2 || first.Tags[0] != "vision" || first.Tags[1] != "code" {
		t.Fatalf("normalized tags = %v", first.Tags)
	}
	second := items[1]
	if second.Name != "fallback-b" || second.Default || second.ContextWindow != 2000 || second.MaxTokens != 200 {
		t.Fatalf("unexpected second model: %+v", second)
	}
	if _, err := c.modelCatalog(ctx, "tok", "personal"); err != nil {
		t.Fatal(err)
	}
	if gotOrg != "" {
		t.Fatalf("personal should not send X-Org-Code, got %q", gotOrg)
	}
	if _, err := c.modelCatalog(ctx, "tok", "bad\u0001org"); err != nil {
		t.Fatal(err)
	}
	if gotOrg != "" {
		t.Fatalf("invalid org code should not be sent, got %q", gotOrg)
	}
}

func TestChatOrgHeaderAndMaxCompletionTokens(t *testing.T) {
	ctx := context.Background()
	c := newAPIClient("https://xiaohuanxiong.com", 5*time.Second)
	var headers []http.Header
	var bodies []map[string]any
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		headers = append(headers, r.Header.Clone())
		raw, _ := io.ReadAll(r.Body)
		body := map[string]any{}
		_ = json.Unmarshal(raw, &body)
		bodies = append(bodies, body)
		if len(bodies) == 1 {
			return jsonHTTPResponse(400, `{"error":{"code":"unsupported_parameter","param":"max_tokens","message":"Unsupported parameter: 'max_tokens' is not supported with this model. Use 'max_completion_tokens' instead."}}`), nil
		}
		return jsonHTTPResponse(200, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`), nil
	})}
	if _, err := c.chat(ctx, "tok", map[string]any{
		"model": "deepseek-v4.1-flash", "messages": []any{}, "max_tokens": 32,
	}, "s1", "t1", "标题", "org-abc", "10.0.22631"); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 2 {
		t.Fatalf("exact 400 should retry once, got %d attempts", len(bodies))
	}
	if bodies[0]["max_tokens"] != float64(32) || bodies[0]["max_completion_tokens"] != nil {
		t.Fatalf("first attempt must always use max_tokens: %+v", bodies[0])
	}
	if bodies[1]["max_completion_tokens"] != float64(32) || bodies[1]["max_tokens"] != nil {
		t.Fatalf("fallback retry should use max_completion_tokens: %+v", bodies[1])
	}
	gotHeaders := headers[0]
	if gotHeaders.Get("X-Org-Code") != "" || gotHeaders.Get("x-client-version") != "v1.3.0" || gotHeaders.Get("X-RACCOON-Call-Kind") != "session_turn" || gotHeaders.Get("X-RACCOON-Title") != "" {
		t.Fatalf("unexpected chat headers: %v", gotHeaders)
	}
	if gotHeaders.Get("User-Agent") != "AsyncOpenAI/Python 2.8.0" || gotHeaders.Get("x-stainless-read-timeout") != "1200.0" || gotHeaders.Get("X-Stainless-Runtime-Version") != "3.12.13" {
		t.Fatalf("unexpected SDK headers: UA=%q timeout=%q", gotHeaders.Get("User-Agent"), gotHeaders.Get("x-stainless-read-timeout"))
	}
	if gotHeaders.Get("x-client-device-id") != "" {
		t.Fatalf("official model request should not send x-client-device-id: %v", gotHeaders)
	}
	if gotHeaders.Get("x-stainless-retry-count") != "0" {
		t.Fatalf("missing x-stainless-retry-count: %v", gotHeaders)
	}
	if gotHeaders.Get("x-client-platform") != "desktop-windows-x64" || gotHeaders.Get("x-client-os-version") != "10.0.22631" || gotHeaders.Get("X-Stainless-OS") != "Windows" || gotHeaders.Get("X-Stainless-Arch") != "x64" {
		t.Fatalf("chat identity should follow Windows desktop device: %v", gotHeaders)
	}
	// 同一 (origin, model) 记忆后，后续请求直接发 max_completion_tokens。
	if _, err := c.chat(ctx, "tok", map[string]any{
		"model": "deepseek-v4.1-flash", "messages": []any{}, "max_tokens": 24,
	}, "s2", "t2", "title", "personal", ""); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 3 || bodies[2]["max_completion_tokens"] != float64(24) || bodies[2]["max_tokens"] != nil {
		t.Fatalf("remembered binding should use max_completion_tokens: %+v", bodies)
	}
	if headers[2].Get("X-Org-Code") != "" || headers[2].Get("x-client-device-id") != "" {
		t.Fatalf("personal chat should not send org/device headers: %v", headers[2])
	}
	if _, err := c.chat(ctx, "tok", map[string]any{
		"model": "other-model", "messages": []any{}, "max_tokens": 16,
	}, "s3", "t3", "title", "personal", ""); err != nil {
		t.Fatal(err)
	}
	if bodies[3]["max_tokens"] != float64(16) || bodies[3]["max_completion_tokens"] != nil {
		t.Fatalf("other model should keep max_tokens: %+v", bodies[3])
	}
}

func TestHeartbeatBodyAndVersion(t *testing.T) {
	var gotPath string
	var gotBody string
	var gotHeaders http.Header
	c := newAPIClient("https://xiaohuanxiong.com", 5*time.Second)
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotPath = r.URL.Path
		gotHeaders = r.Header.Clone()
		var raw []byte
		if r.Body != nil {
			raw, _ = io.ReadAll(r.Body)
		}
		gotBody = strings.TrimSpace(string(raw))
		return jsonHTTPResponse(200, `{"code":0,"data":{}}`), nil
	})}
	if err := c.heartbeat(context.Background(), "tok", &DeviceProfile{ClientDeviceID: "dev-1"}); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/web/auth/v1/devices_current_heartbeat" || gotBody != "" {
		t.Fatalf("heartbeat path=%q body=%q, want 0-byte body", gotPath, gotBody)
	}
	if gotHeaders.Get("X-Client-Version") != "1.3.7" || gotHeaders.Get("X-Client-Device-ID") != "dev-1" {
		t.Fatalf("heartbeat headers = %v", gotHeaders)
	}
}

func TestLegacyQRFallback(t *testing.T) {
	ctx := context.Background()
	var polled string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/iam/v1/auth/mp/qrcode":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"code":404,"message":"not found"}`)
		case "/api/web/auth/v1/login_with_qrcode_code":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			polled = strValue(body["qrcode_code"])
			_, _ = io.WriteString(w, `{"code":0,"data":{"status":"success","access_token":"legacy-tok","refresh_token":"legacy-ref"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := newAPIClient(srv.URL, 5*time.Second)
	data, err := c.createLoginQR(ctx)
	if err != nil {
		t.Fatal(err)
	}
	code := strValue(data["code"])
	link := strValue(data["url"])
	if !isLegacyQRCode(code) || data["flow"] != "legacy" {
		t.Fatalf("expected legacy qr, got %+v", data)
	}
	if !strings.Contains(link, "/login/mp?code="+code+"&appname="+url.QueryEscape("小浣熊官网")) {
		t.Fatalf("unexpected legacy qr url: %s", link)
	}
	poll, err := c.pollLoginQR(ctx, code)
	if err != nil {
		t.Fatal(err)
	}
	if polled != code || strValue(poll["access_token"]) != "legacy-tok" {
		t.Fatalf("unexpected legacy poll: polled=%q payload=%+v", polled, poll)
	}
	if err := c.cancelLoginQR(ctx, code); err != nil {
		t.Fatal(err)
	}
}

func TestIAMQRSuccess(t *testing.T) {
	ctx := context.Background()
	var polledPath, polledCode, polledDevice string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/iam/v1/auth/mp/qrcode":
			_, _ = io.WriteString(w, `{"code":0,"data":{"qrcode_code":"qr-abc","scan_path":"/login/mp","expires_in":300,"poll_interval":2}}`)
		case "/api/iam/v1/auth/mp/qrcode/login":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			polledPath = r.URL.Path
			polledCode = strValue(body["qrcode_code"])
			polledDevice = r.Header.Get("X-Client-Device-ID")
			_, _ = io.WriteString(w, `{"code":0,"data":{"status":"pending"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := newAPIClient(srv.URL, 5*time.Second)
	data, err := c.createLoginQR(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if strValue(data["qrcode_code"]) != "qr-abc" || !strings.Contains(strValue(data["url"]), "/login/mp?") || !strings.Contains(strValue(data["url"]), "code=qr-abc") || !strings.Contains(strValue(data["url"]), "source=platform") {
		t.Fatalf("unexpected IAM qr: %+v", data)
	}
	if _, err := c.pollLoginQR(ctx, "qr-abc"); err != nil {
		t.Fatal(err)
	}
	if polledPath != "/api/iam/v1/auth/mp/qrcode/login" || polledCode != "qr-abc" {
		t.Fatalf("unexpected IAM poll: %q %q", polledPath, polledCode)
	}
	if polledDevice != "" {
		t.Fatalf("QR login should not send device header: %q", polledDevice)
	}
}

func TestExtractCodeFromCallbackValidation(t *testing.T) {
	code, err := extractCodeFromCallback("office-raccoon://auth/callback?code=abc%20123")
	if err != nil || code != "abc 123" {
		t.Fatalf("valid callback got code=%q err=%v", code, err)
	}
	bad := []string{
		"https://example.com/callback",
		"https://example.com/callback?state=1",
		"https://example.com/callback?code=",
		"https://example.com/callback?code=a&code=b",
		"https://example.com/callback?code=" + strings.Repeat("a", 8193),
	}
	for _, raw := range bad {
		if got, err := extractCodeFromCallback(raw); err == nil {
			t.Fatalf("expected error for %q, got %q", raw, got)
		}
	}
}

func TestIAMLogoutRequiresRevoked(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{"iss": "https://xiaohuanxiong.com/iam"})
	token := "hdr." + base64.RawURLEncoding.EncodeToString(raw) + ".sig"
	if !tokenIsIAM(token) {
		t.Fatal("fake token should be recognized as IAM")
	}
	revoked := false
	var gotPath string
	c := newAPIClient("https://xiaohuanxiong.com", 5*time.Second)
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotPath = r.URL.Path
		return jsonHTTPResponse(200, fmt.Sprintf(`{"code":"OK","data":{"revoked":%v}}`, revoked)), nil
	})}
	if err := c.Logout(context.Background(), token); err == nil {
		t.Fatal("logout should fail when revoked=false")
	}
	if gotPath != "/api/iam/v1/auth/logout" {
		t.Fatalf("logout path = %q", gotPath)
	}
	revoked = true
	if err := c.Logout(context.Background(), token); err != nil {
		t.Fatalf("logout should succeed when revoked=true: %v", err)
	}
}

func TestAccountCredentialsDualWriteAndFallback(t *testing.T) {
	db, cfg := adminTestStore(t)
	box, err := security.NewSecretBox(cfg.MasterKey)
	if err != nil {
		t.Fatal(err)
	}
	st := newAccountStore(db, box)
	ctx := context.Background()
	const accountID = "u-cred"
	want := &Account{
		AccountID: accountID, Nickname: "cred",
		AccessToken: "access-plain", RefreshToken: "refresh-plain", Password: "password-plain",
		ExpiresAt: 1234567890000,
	}
	if err := st.saveAccount(ctx, want); err != nil {
		t.Fatal(err)
	}

	// 新凭据表存密文，不存明文
	for _, tc := range []struct {
		kind  string
		plain string
	}{
		{storage.CredentialAccessToken, want.AccessToken},
		{storage.CredentialRefreshToken, want.RefreshToken},
		{storage.CredentialPassword, want.Password},
	} {
		var enc string
		if err := db.Read().QueryRowContext(ctx,
			"SELECT secret_enc FROM account_credentials WHERE provider = ? AND account_id = ? AND kind = ?",
			"xhx", accountID, tc.kind).Scan(&enc); err != nil {
			t.Fatalf("credential %s not stored: %v", tc.kind, err)
		}
		if enc == "" || strings.Contains(enc, tc.plain) {
			t.Fatalf("credential %s should be ciphertext, got %q", tc.kind, enc)
		}
	}
	creds, err := st.cred.LoadAll(ctx, "xhx", accountID)
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if creds[storage.CredentialAccessToken].Secret != want.AccessToken ||
		creds[storage.CredentialAccessToken].ExpiresAt != want.ExpiresAt ||
		creds[storage.CredentialRefreshToken].Secret != want.RefreshToken ||
		creds[storage.CredentialPassword].Secret != want.Password {
		t.Fatalf("LoadAll = %+v", creds)
	}

	// 旧列仍保留密文
	for _, tc := range []struct {
		column string
		plain  string
	}{
		{"access_token_enc", want.AccessToken},
		{"refresh_token_enc", want.RefreshToken},
		{"password_enc", want.Password},
	} {
		var enc string
		if err := db.Read().QueryRowContext(ctx,
			"SELECT "+tc.column+" FROM xhx_accounts WHERE uid = ?", accountID).Scan(&enc); err != nil {
			t.Fatalf("legacy %s missing: %v", tc.column, err)
		}
		if enc == "" || strings.Contains(enc, tc.plain) {
			t.Fatalf("legacy %s should be ciphertext, got %q", tc.column, enc)
		}
	}

	// 删除新表凭据后，list/get 回退到旧列
	if _, err := db.Write().ExecContext(ctx, "DELETE FROM account_credentials WHERE provider = ? AND account_id = ?", "xhx", accountID); err != nil {
		t.Fatal(err)
	}
	got, err := st.getAccount(ctx, accountID)
	if err != nil || got == nil {
		t.Fatalf("getAccount fallback: got=%v err=%v", got, err)
	}
	if got.AccessToken != want.AccessToken || got.RefreshToken != want.RefreshToken ||
		got.Password != want.Password || got.ExpiresAt != want.ExpiresAt {
		t.Fatalf("getAccount fallback = %+v", got)
	}
	list, err := st.listAccounts(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("listAccounts fallback: list=%v err=%v", list, err)
	}
	if list[0].AccessToken != want.AccessToken || list[0].RefreshToken != want.RefreshToken ||
		list[0].Password != want.Password || list[0].ExpiresAt != want.ExpiresAt {
		t.Fatalf("listAccounts fallback = %+v", list[0])
	}

	// 新表有值时覆盖旧列
	if err := st.cred.Save(ctx, "xhx", accountID, storage.CredentialAccessToken, "access-new", 999); err != nil {
		t.Fatal(err)
	}
	if err := st.cred.Save(ctx, "xhx", accountID, storage.CredentialRefreshToken, "refresh-new", 0); err != nil {
		t.Fatal(err)
	}
	if err := st.cred.Save(ctx, "xhx", accountID, storage.CredentialPassword, "password-new", 0); err != nil {
		t.Fatal(err)
	}
	overridden, err := st.getAccount(ctx, accountID)
	if err != nil || overridden == nil {
		t.Fatalf("getAccount override: got=%v err=%v", overridden, err)
	}
	if overridden.AccessToken != "access-new" || overridden.RefreshToken != "refresh-new" ||
		overridden.Password != "password-new" || overridden.ExpiresAt != 999 {
		t.Fatalf("credential override = %+v", overridden)
	}

	// 删除账号时同步清理凭据表
	if err := st.deleteAccount(ctx, accountID); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := db.Read().QueryRowContext(ctx,
		"SELECT COUNT(*) FROM account_credentials WHERE provider = ? AND account_id = ?", "xhx", accountID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("account_credentials remaining = %d, want 0", remaining)
	}
}

func TestCatalogDualWriteAndFallback(t *testing.T) {
	db, cfg := adminTestStore(t)
	box, err := security.NewSecretBox(cfg.MasterKey)
	if err != nil {
		t.Fatal(err)
	}
	st := newAccountStore(db, box)
	ctx := context.Background()
	payload := []byte(`[{"name":"m-old"}]`)
	fetched := int64(1766500000)
	if err := st.saveCatalog(ctx, payload, fetched); err != nil {
		t.Fatal(err)
	}
	var newPayload, legacyPayload string
	var newFetched, legacyFetched int64
	if err := db.Read().QueryRowContext(ctx, "SELECT payload, fetched_at FROM provider_catalog WHERE provider = ?", "xhx").Scan(&newPayload, &newFetched); err != nil {
		t.Fatalf("provider_catalog missing: %v", err)
	}
	if err := db.Read().QueryRowContext(ctx, "SELECT payload, fetched_at FROM xhx_catalog WHERE id = 1").Scan(&legacyPayload, &legacyFetched); err != nil {
		t.Fatalf("xhx_catalog missing: %v", err)
	}
	if newPayload != string(payload) || newFetched != fetched || legacyPayload != string(payload) || legacyFetched != fetched {
		t.Fatalf("catalog dual write mismatch: new=(%q,%d) legacy=(%q,%d)", newPayload, newFetched, legacyPayload, legacyFetched)
	}
	if got, gotFetched := st.loadCatalog(ctx); string(got) != string(payload) || gotFetched != fetched {
		t.Fatalf("loadCatalog = %q,%d", got, gotFetched)
	}

	// 新表优先
	newest := []byte(`[{"name":"m-new"}]`)
	if _, err := db.Write().ExecContext(ctx, "UPDATE provider_catalog SET payload = ?, fetched_at = ? WHERE provider = ?", string(newest), fetched+1, "xhx"); err != nil {
		t.Fatal(err)
	}
	if got, gotFetched := st.loadCatalog(ctx); string(got) != string(newest) || gotFetched != fetched+1 {
		t.Fatalf("loadCatalog priority = %q,%d", got, gotFetched)
	}

	// 新表无数据时回退旧表
	if _, err := db.Write().ExecContext(ctx, "DELETE FROM provider_catalog WHERE provider = ?", "xhx"); err != nil {
		t.Fatal(err)
	}
	if got, gotFetched := st.loadCatalog(ctx); string(got) != string(payload) || gotFetched != fetched {
		t.Fatalf("loadCatalog fallback = %q,%d", got, gotFetched)
	}
}

func TestConversationAffinityDualWriteAndFallback(t *testing.T) {
	db, cfg := adminTestStore(t)
	box, err := security.NewSecretBox(cfg.MasterKey)
	if err != nil {
		t.Fatal(err)
	}
	st := newAccountStore(db, box)
	ctx := context.Background()
	if err := st.bindConversation(ctx, "xhx:conv-1", "u1", 0); err != nil {
		t.Fatal(err)
	}
	var newUID, legacyUID string
	if err := db.Read().QueryRowContext(ctx, "SELECT account_id FROM conversation_affinity WHERE provider = ? AND conversation_key = ?", "xhx", "conv-1").Scan(&newUID); err != nil || newUID != "u1" {
		t.Fatalf("conversation_affinity = %q err=%v, want u1", newUID, err)
	}
	if err := db.Read().QueryRowContext(ctx, "SELECT uid FROM xhx_conversation_accounts WHERE conversation_key = ?", "xhx:conv-1").Scan(&legacyUID); err != nil || legacyUID != "u1" {
		t.Fatalf("xhx_conversation_accounts = %q err=%v, want u1", legacyUID, err)
	}
	if n := st.conversationAffinityCount(ctx, "xhx:", 0); n != 1 {
		t.Fatalf("affinity count = %d, want 1", n)
	}

	// 新表缺失时回退旧表
	if _, err := db.Write().ExecContext(ctx, "DELETE FROM conversation_affinity WHERE provider = ? AND conversation_key = ?", "xhx", "conv-1"); err != nil {
		t.Fatal(err)
	}
	if accountID, _, ok := st.conversationAffinity(ctx, "xhx:conv-1"); !ok || accountID != "u1" {
		t.Fatalf("legacy affinity fallback = %q ok=%v", accountID, ok)
	}
	if n := st.conversationAffinityCount(ctx, "xhx:", 0); n != 1 {
		t.Fatalf("legacy affinity count fallback = %d, want 1", n)
	}
	if err := st.unbindConversation(ctx, "xhx:conv-1"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := st.conversationAffinity(ctx, "xhx:conv-1"); ok {
		t.Fatal("unbind should remove legacy binding")
	}
}

func TestOpenChatRebindsOnDeviceBindRequired(t *testing.T) {
	chatCalls, bindCalls := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			chatCalls++
			if chatCalls == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":200811,"message":"device_bind_required (current session requires trusted device binding)"}`))
				return
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
		case r.URL.Path == authPrefix+"/devices_current_bind":
			bindCalls++
			_, _ = w.Write([]byte(`{"code":0,"data":{"device_id":"dev-up-1"}}`))
		case r.URL.Path == authPrefix+"/user_info":
			_, _ = w.Write([]byte(`{"code":0,"data":{"id":"u1","name":"mu","trusted_device":{"trusted":true}}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		}
	}))
	defer srv.Close()
	db, cfg := adminTestStore(t)
	p := New(cfg, db).(*Provider)
	p.api = newAPIClient(srv.URL, 10*time.Second)
	ctx := context.Background()
	if err := p.store.saveAccount(ctx, &Account{AccountID: "u1", Nickname: "号1", AccessToken: "tok-1"}); err != nil {
		t.Fatal(err)
	}
	ref, err := p.PickAccount(ctx, &model.ChatRequest{Model: "m1"}, model.PickPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := p.OpenChat(ctx, &model.ChatRequest{
		Model:    "m1",
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
	}, ref)
	if err != nil {
		t.Fatalf("OpenChat should recover after auto rebind: %v", err)
	}
	defer stream.Close()
	for {
		if _, err := stream.Next(ctx); err != nil {
			break
		}
	}
	if bindCalls != 1 || chatCalls != 2 {
		t.Fatalf("bindCalls=%d chatCalls=%d, want 1 and 2", bindCalls, chatCalls)
	}
}

func TestClassifyErrorHandlesModelAPIError(t *testing.T) {
	rules := []struct {
		name string
		err  error
		kind string
	}{
		{"20403 device mismatch", model.NewAPIError(200, "20403", "native token device not match"), "设备不匹配"},
		{"200109 restricted", model.NewAPIError(200, "200109", "异常调用"), "受限"},
		{"500 upstream", model.NewAPIError(500, "x", "internal"), "上游异常"},
	}
	for _, tc := range rules {
		got := classifyError(tc.err)
		if got.Kind != tc.kind {
			t.Fatalf("%s: kind=%q want %q", tc.name, got.Kind, tc.kind)
		}
	}
}

func TestMarkSuccessClearsLastError(t *testing.T) {
	p := New(nil, nil).(*Provider)
	p.markFailure("u1", "设备不匹配", 60, true, "设备不匹配：native token device not match (20403)")
	if st := p.statFor("u1"); st.lastError == "" || !st.cooling(float64(time.Now().UnixNano())/1e9) {
		t.Fatalf("failure state not recorded: %+v", st)
	}
	p.markSuccess("u1", nil)
	st := p.statFor("u1")
	if st.lastError != "" || st.lastErrorAt != "" || st.cooldownReason != "" || st.authFailed || st.cooling(float64(time.Now().UnixNano())/1e9) {
		t.Fatalf("success should clear stale error state: %+v", st)
	}
}
