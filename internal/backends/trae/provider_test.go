package trae

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/provider"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

func TestProviderBasics(t *testing.T) {
	var _ provider.Provider = New(&config.Config{}, nil)
	p := New(&config.Config{}, nil)
	if p.ID() != "trae" {
		t.Fatalf("ID = %q, want trae", p.ID())
	}
	if p.DisplayName() == "" {
		t.Fatal("DisplayName is empty")
	}
	caps := p.Capabilities()
	if !caps.AccountPool || !caps.Catalog {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
}

func TestProviderModelsEmptyWithoutDB(t *testing.T) {
	p := New(&config.Config{}, nil)
	models, err := p.Models(context.Background())
	if err != nil {
		t.Fatalf("Models error: %v", err)
	}
	if len(models) != 0 {
		t.Fatalf("expected no models without snapshot, got %d", len(models))
	}
}

func TestCheckinAccountSkipsUnusableAccounts(t *testing.T) {
	db := newTestDB(t)
	cfg := &config.Config{MasterKey: make([]byte, 32)}
	p := NewProvider(cfg, db)
	now := time.Now().Unix()
	for _, item := range []struct{ id, status string }{
		{"acc-off", account.StatusDisabled},
		{"acc-relogin", account.StatusRelogin},
		{"acc-invalid", account.StatusInvalid},
	} {
		if _, err := db.Write().Exec(
			"INSERT INTO accounts(id,user_id,label,status,concurrency_limit,model_requests_enabled,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)",
			item.id, "u-"+item.id, item.id, item.status, 1, 1, now, now); err != nil {
			t.Fatal(err)
		}
		res, err := p.CheckinAccount(context.Background(), item.id)
		if err != nil {
			t.Fatalf("%s: %v", item.id, err)
		}
		if !res.Skipped || res.OK || res.Claimed || res.Message == "" || res.AccountLabel != item.id {
			t.Fatalf("%s result = %+v, want skipped", item.id, res)
		}
	}
}

func TestProviderPickAccountWithoutDB(t *testing.T) {
	p := New(&config.Config{}, nil)
	_, err := p.PickAccount(context.Background(), &model.ChatRequest{Model: "ide-test"}, model.PickPolicy{})
	if err == nil {
		t.Fatal("expected error when database unavailable")
	}
	var apiErr *model.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error should be *model.APIError, got %T", err)
	}
	if apiErr.Status != 500 {
		t.Fatalf("status = %d, want 500", apiErr.Status)
	}
	// 释放与上报失败在没有占用/账号时也不应 panic。
	p.ReleaseAccount("missing")
	p.ReportFailure("missing", model.NewAPIError(429, "rate_limit", "too many"))
}

func newTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newTestProvider(t *testing.T, cfg *config.Config, db *store.DB) *Provider {
	t.Helper()
	if cfg == nil {
		cfg = &config.Config{}
	}
	if len(cfg.MasterKey) == 0 {
		cfg.MasterKey = bytes.Repeat([]byte{1}, 32)
	}
	p := NewProvider(cfg, db)
	t.Cleanup(p.Close)
	return p
}

func addTestAccount(t *testing.T, p *Provider, userID string, tokenExpiresAt int64) *account.AccountRecord {
	t.Helper()
	rec, _, err := p.accounts.AddManual(context.Background(), account.ManualAccount{
		UserID: userID, Token: "tok-" + userID, RefreshToken: "ref-" + userID,
		TokenExpiresAt: tokenExpiresAt, RefreshExpiresAt: tokenExpiresAt + 86400,
	})
	if err != nil {
		t.Fatalf("add account: %v", err)
	}
	return rec
}

func TestClassifyNativeErrorAuthCodes(t *testing.T) {
	for _, code := range []string{"1001", "1002", "20403"} {
		if got := classifyNativeError(code, ""); got != 401 {
			t.Fatalf("classifyNativeError(%q) = %d, want 401", code, got)
		}
	}
}

func TestAttachBillingSyncsUsageAndSpent(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Now().Unix()
	day := time.Now().Format("2006-01-02")
	if _, err := db.Write().ExecContext(ctx,
		"INSERT INTO usage_events(request_id, account_id, prompt_tokens, cached_tokens, credits, billing_ok, billing_type, created_at) VALUES(?,?,?,?,?,?,?,?)",
		"req-1", "acct-1", 100, 0, 0, 0, "unknown", now); err != nil {
		t.Fatalf("insert usage: %v", err)
	}
	if _, err := db.Write().ExecContext(ctx,
		"INSERT INTO credit_balance(account_id, balance, spent, updated_at) VALUES(?,?,?,?)",
		"acct-1", 100.0, 0.0, now); err != nil {
		t.Fatalf("insert balance: %v", err)
	}

	attachBilling(db, "req-1", 30, 1.5, false)
	var cached int
	var credits float64
	var billingOK int
	var billingType string
	if err := db.Read().QueryRowContext(ctx,
		"SELECT cached_tokens, credits, billing_ok, billing_type FROM usage_events WHERE request_id = ?", "req-1").Scan(&cached, &credits, &billingOK, &billingType); err != nil {
		t.Fatalf("read usage: %v", err)
	}
	if cached != 30 || math.Abs(credits-1.5) > 1e-9 || billingOK != 1 || billingType != "bill" {
		t.Fatalf("usage = %d/%v/%d/%s", cached, credits, billingOK, billingType)
	}
	var dailyCached, dailyCredits, billedCached float64
	var billedPrompt, billedCount int
	if err := db.Read().QueryRowContext(ctx,
		"SELECT cached_tokens, credits, billed_cached, billed_prompt, billed_count FROM usage_daily WHERE day = ?", day).Scan(&dailyCached, &dailyCredits, &billedCached, &billedPrompt, &billedCount); err != nil {
		t.Fatalf("read daily: %v", err)
	}
	if dailyCached != 30 || math.Abs(dailyCredits-1.5) > 1e-9 || billedCached != 30 || billedPrompt != 100 || billedCount != 1 {
		t.Fatalf("daily = %v/%v/%v/%d/%d", dailyCached, dailyCredits, billedCached, billedPrompt, billedCount)
	}
	var spent float64
	if err := db.Read().QueryRowContext(ctx, "SELECT spent FROM credit_balance WHERE account_id = ?", "acct-1").Scan(&spent); err != nil {
		t.Fatalf("read spent: %v", err)
	}
	if math.Abs(spent-1.5) > 1e-9 {
		t.Fatalf("spent = %v, want 1.5", spent)
	}

	// 重复回灌只补差额，不重复累计 billed_* 与 spent。
	attachBilling(db, "req-1", 40, 2.0, false)
	if err := db.Read().QueryRowContext(ctx,
		"SELECT cached_tokens, credits, billed_cached, billed_prompt, billed_count FROM usage_daily WHERE day = ?", day).Scan(&dailyCached, &dailyCredits, &billedCached, &billedPrompt, &billedCount); err != nil {
		t.Fatalf("read daily 2: %v", err)
	}
	if dailyCached != 40 || math.Abs(dailyCredits-2.0) > 1e-9 || billedCached != 40 || billedPrompt != 100 || billedCount != 1 {
		t.Fatalf("daily2 = %v/%v/%v/%d/%d", dailyCached, dailyCredits, billedCached, billedPrompt, billedCount)
	}
	if err := db.Read().QueryRowContext(ctx, "SELECT spent FROM credit_balance WHERE account_id = ?", "acct-1").Scan(&spent); err != nil {
		t.Fatalf("read spent 2: %v", err)
	}
	if math.Abs(spent-2.0) > 1e-9 {
		t.Fatalf("spent2 = %v, want 2.0", spent)
	}
}

func TestEstimateCreditsForUsesCatalogCost(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	if err := db.SetSetting(ctx, "billing:estimate_coef", `{"a":1000,"b":10,"c":2000}`); err != nil {
		t.Fatalf("set coef: %v", err)
	}
	payload := `{"groups":{"ide":{"models":[{"config_name":"m1","usage_cost":2.0}]}}}`
	if _, err := db.Write().ExecContext(ctx,
		"INSERT INTO model_catalog_snapshot(scope, payload, fetched_at, account_id) VALUES('ide',?,?,?)",
		payload, time.Now().Unix(), "acct-1"); err != nil {
		t.Fatalf("insert catalog: %v", err)
	}
	cached, credits := estimateCreditsFor(db, "acct-1", 1000, "m1", 500, 0)
	if cached != 0 || math.Abs(credits-4.0) > 1e-9 {
		t.Fatalf("estimate = %d/%v, want 0/4.0", cached, credits)
	}
	cached, credits = estimateCreditsFor(db, "acct-1", 1000, "m1", 500, 200)
	if cached != 200 || math.Abs(credits-3.604) > 1e-9 {
		t.Fatalf("estimate cached = %d/%v, want 200/3.604", cached, credits)
	}
}

func TestEstimateCreditsForNormalizesNativeModelKey(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	if err := db.SetSetting(ctx, "billing:estimate_coef", `{"a":1000,"b":10,"c":2000}`); err != nil {
		t.Fatalf("set coef: %v", err)
	}
	payload := `{"groups":{"ide":{"models":[{"config_name":"deepseek-v4.1-flash-1214","usage_cost":2.0}]}}}`
	if _, err := db.Write().ExecContext(ctx,
		"INSERT INTO model_catalog_snapshot(scope, payload, fetched_at, account_id) VALUES('ide',?,?,?)",
		payload, time.Now().Unix(), "acct-1"); err != nil {
		t.Fatalf("insert catalog: %v", err)
	}
	for _, modelName := range []string{
		"ide-deepseek-v4.1-flash-1214__max",
		"solo-deepseek-v4.1-flash-1214:1m",
		"  IDE-DEEPSEEK-V4.1-FLASH-1214__MAX  ",
	} {
		cached, credits := estimateCreditsFor(db, "acct-1", 1000, modelName, 500, 0)
		if cached != 0 || math.Abs(credits-4.0) > 1e-9 {
			t.Fatalf("estimate(%q) = %d/%v, want 0/4.0 from catalog cost", modelName, cached, credits)
		}
	}
}

func TestApplyConfigHotUpdates(t *testing.T) {
	db := newTestDB(t)
	cfg := &config.Config{ModelCatalogTTL: 86400, DefaultConcurrency: 3, TokenRefreshEnabled: true}
	p := newTestProvider(t, cfg, db)
	ctx := context.Background()
	p.catalogCache.Put(ctx, upstream.IDEScope, map[string]any{
		"groups": map[string]any{}, "fetched_at": time.Now().Unix() - 1000,
	}, "acct")
	if !p.catalogCache.Fresh(upstream.IDEScope) {
		t.Fatal("initial catalog ttl should be fresh")
	}
	next := &config.Config{
		DefaultConcurrency: 7, AccountCooldown: 300, MinAccountCredits: 12,
		TokenRefreshEnabled: false, RefreshWindow: 120, RefreshInterval: 60,
		ModelCatalogTTL: 500, IDEVersion: "3.5.0", IDEVersionCode: "20270101",
		GlobalIDE: false, BillingScanSeconds: 2, BillingWindowSeconds: 10,
	}
	p.ApplyConfig(next)
	if p.cfg.DefaultConcurrency != 7 || p.cfg.IDEVersionCode != "20270101" {
		t.Fatalf("cfg not updated: %+v", p.cfg)
	}
	if p.endpoints.IDEVersion != "3.5.0" || p.endpoints.IDEVersionCode != "20270101" {
		t.Fatalf("endpoints not updated: %+v", p.endpoints)
	}
	if p.accounts.DefaultConcurrency() != 7 {
		t.Fatalf("store default concurrency = %d", p.accounts.DefaultConcurrency())
	}
	if p.refresher.Enabled() {
		t.Fatal("refresher should be disabled after ApplyConfig")
	}
	if p.catalogCache.Fresh(upstream.IDEScope) {
		t.Fatal("catalog ttl should be updated to 500s")
	}
	if p.maintenance.Config != p.cfg || p.checkin.Config != p.cfg || p.media.Config != p.cfg {
		t.Fatal("component configs should share updated config")
	}
}

func TestNativeBillingIdleTTLWiredFromHistoryTTL(t *testing.T) {
	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{NativeHistoryTTL: 3600}, db)
	if got := p.billing.IdleTTL(); got != time.Hour {
		t.Fatalf("NewProvider idleTTL = %v, want 1h from NativeHistoryTTL", got)
	}
	p.ApplyConfig(&config.Config{NativeHistoryTTL: 7200})
	if got := p.billing.IdleTTL(); got != 2*time.Hour {
		t.Fatalf("ApplyConfig idleTTL = %v, want 2h from NativeHistoryTTL", got)
	}
	p.ApplyConfig(&config.Config{})
	if got := p.billing.IdleTTL(); got < 24*time.Hour {
		t.Fatalf("default idleTTL = %v, want safe default not shorter than session TTL", got)
	}
}

func TestProviderInflightAndDisabledReason(t *testing.T) {
	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{}, db)
	ctx := context.Background()
	rec := addTestAccount(t, p, "user-1", time.Now().Unix()+3600)
	picked, err := p.PickAccount(ctx, &model.ChatRequest{Model: "ide-m"}, model.PickPolicy{})
	if err != nil {
		t.Fatalf("pick: %v", err)
	}
	if got := p.Inflight(picked.ID); got != 1 {
		t.Fatalf("inflight = %d, want 1", got)
	}
	p.ReleaseAccount(picked.ID)
	if got := p.Inflight(picked.ID); got != 0 {
		t.Fatalf("inflight after release = %d, want 0", got)
	}
	if err := p.SetAccountDisabled(ctx, rec.ID, true); err != nil {
		t.Fatalf("disable: %v", err)
	}
	latest, err := p.GetAccount(ctx, rec.ID)
	if err != nil || latest == nil {
		t.Fatalf("get account: %v", err)
	}
	if latest.Status != account.StatusDisabled || latest.StatusReason != "disabled by admin" {
		t.Fatalf("disabled status = %q/%q", latest.Status, latest.StatusReason)
	}
}

func TestMaintenanceEmptyOnlyMeansZeroAccounts(t *testing.T) {
	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{TokenRefreshEnabled: false}, db)
	ctx := context.Background()
	addTestAccount(t, p, "user-1", time.Now().Unix()+3600)
	all := p.RunMaintenance(ctx, "token", nil)
	if all["total"] != 1 {
		t.Fatalf("nil only total = %v, want 1", all["total"])
	}
	none := p.RunMaintenance(ctx, "token", []string{})
	if none["total"] != 0 {
		t.Fatalf("empty only total = %v, want 0", none["total"])
	}
}

func TestCatalogVersionMatchesChangesWithConfig(t *testing.T) {
	db := newTestDB(t)
	cfg := &config.Config{IDEVersionCode: "20261216", SoloVersionCode: "20261216", RemoteVersionCode: "0", WorkVersionCode: "0"}
	p := newTestProvider(t, cfg, db)
	ctx := context.Background()
	p.catalogCache.Put(ctx, upstream.IDEScope, map[string]any{
		"groups":     map[string]any{"ide": map[string]any{"models": []any{}}},
		"fetched_at": time.Now().Unix(), "version_codes": p.catalogVersionCodes(),
	}, "acct")
	if !p.catalogVersionMatches(upstream.IDEScope) {
		t.Fatal("fresh snapshot should match current version codes")
	}
	next := *cfg
	next.IDEVersionCode = "20270101"
	p.ApplyConfig(&next)
	if p.catalogVersionMatches(upstream.IDEScope) {
		t.Fatal("version code change should invalidate snapshot match")
	}
}

func TestComputeNativeHistoryLimitMeasuredRatioNoExtraShare(t *testing.T) {
	upstream.RememberTextHistoryRatio("conv-ratio", 4, 1)
	resolved := &upstream.ResolvedModel{Entry: map[string]any{"prompt_max_tokens": 5000}}
	prompt := strings.Repeat("x", 12000)
	limit := computeNativeHistoryLimit(prompt, resolved, 0.5, 0, "conv-ratio")
	// input_limit 5000 * 0.5 = 2500 tokens, measured 4 chars/token => 10000 chars.
	if limit != 10000 {
		t.Fatalf("limit = %d, want 10000", limit)
	}
	resolved.Entry = map[string]any{"max_context": 2000, "max_output": 500}
	if got := promptTokenLimit(resolved.Entry); got != 1500 {
		t.Fatalf("promptTokenLimit = %d, want 1500", got)
	}
}

func encryptTestEventPayload(t *testing.T, plain []byte) string {
	t.Helper()
	key, err := base64.StdEncoding.DecodeString(upstream.EventEncryptionProtocolKeyB64)
	if err != nil {
		t.Fatalf("decode key: %v", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("new gcm: %v", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		t.Fatalf("nonce: %v", err)
	}
	sealed := gcm.Seal(nil, nonce, plain, nil)
	return base64.StdEncoding.EncodeToString(append(nonce, sealed...))
}

func TestPlainHistoryViewDecryptsWithoutMutation(t *testing.T) {
	payload := []byte(`{"messages":{"raw_messages":[{"role":"user","content":"hi there"},{"role":"assistant","content":"hello"}]}}`)
	history := map[string]any{
		"history_id": "h-enc", "source": "user_input",
		"encrypted_content": encryptTestEventPayload(t, payload), "encryption_version": float64(1),
	}
	session := &upstream.NativeSession{Histories: []map[string]any{history}}
	sig, ok := v5LastAssistantSignature(session)
	if !ok || sig.text != "hello" {
		t.Fatalf("signature = %+v ok=%v, want hello", sig, ok)
	}
	if got := v5FirstUserText(history); got != "hi there" {
		t.Fatalf("first user text = %q, want hi there", got)
	}
	if len(historyMessages(history)) != 2 {
		t.Fatalf("historyMessages = %#v", historyMessages(history))
	}
	if _, leaked := history["messages"]; leaked {
		t.Fatalf("encrypted history was mutated: %#v", history)
	}
	if history["encrypted_content"] == "" || history["encryption_version"] != float64(1) {
		t.Fatalf("encrypted fields changed: %#v", history)
	}
}

func TestV5CarryPlanRejectsOtherAccount(t *testing.T) {
	rawMsgs := `{"raw_messages":[{"role":"user","content":"hello world"},{"role":"assistant","content":"answer"}]}`
	source := &upstream.NativeSession{
		ConversationKey: "conv-carry", ConversationID: "conv-old", AccountID: "acct-A",
		Protocol: "v5", ContextID: "ctx-old", HistoryIDs: []string{"h1"},
		Histories: []map[string]any{{"history_id": "h1", "source": "user_input", "messages": rawMsgs}},
	}
	messages := []model.Message{
		{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hello world"}}},
		{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "answer"}}},
		{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "next"}}},
	}
	src, tail := v5CarryPlan("acct-B", []*upstream.NativeSession{source}, messages, nil)
	if src != nil || len(tail) != 0 {
		t.Fatalf("cross-account carry = %+v tail=%d, want nil", src, len(tail))
	}
	src, tail = v5CarryPlan("acct-A", []*upstream.NativeSession{source}, messages, nil)
	if src == nil || src.AccountID != "acct-A" || len(tail) != 1 {
		t.Fatalf("same-account carry = %+v tail=%d, want acct-A with 1 tail", src, len(tail))
	}
}

func TestPruneExpiredNativeSessions(t *testing.T) {
	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{NativeHistoryTTL: 3600}, db)
	ctx := context.Background()
	oldSess := &upstream.NativeSession{
		ConversationKey: "prune-conv", ConversationID: "conv-old", AccountID: "acct-1",
		Protocol: "v5", ContextID: "ctx-old", UserMessageID: "m-old",
		HistoryIDs: []string{"h1"}, Histories: []map[string]any{{"history_id": "h1"}},
	}
	freshSess := &upstream.NativeSession{
		ConversationKey: "prune-conv", ConversationID: "conv-fresh", AccountID: "acct-1",
		Protocol: "v5", ContextID: "ctx-fresh", UserMessageID: "m-fresh",
		HistoryIDs: []string{"h2"}, Histories: []map[string]any{{"history_id": "h2"}},
	}
	if err := p.nativeSessions.Save(ctx, oldSess); err != nil {
		t.Fatalf("save old: %v", err)
	}
	if err := p.nativeSessions.Save(ctx, freshSess); err != nil {
		t.Fatalf("save fresh: %v", err)
	}
	if _, err := db.Write().ExecContext(ctx, "UPDATE native_sessions SET updated_at = ? WHERE conversation_key = ? AND conversation_id = ?", time.Now().Unix()-7200, "prune-conv", "conv-old"); err != nil {
		t.Fatalf("age old session: %v", err)
	}
	if err := p.PruneExpiredNativeSessions(ctx); err != nil {
		t.Fatalf("prune: %v", err)
	}
	list, err := p.nativeSessions.List(ctx, "prune-conv")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 1 || list[0].ConversationID != "conv-fresh" {
		t.Fatalf("sessions after prune = %+v, want only conv-fresh", list)
	}
}

func TestNativeSessionListMetaSkipsHistories(t *testing.T) {
	db := newTestDB(t)
	st := upstream.NewNativeSessionStore(db)
	ctx := context.Background()
	if err := st.Save(ctx, &upstream.NativeSession{
		ConversationKey: "meta-conv", ConversationID: "conv-1", AccountID: "acct-1",
		Protocol: "v5", ContextID: "ctx-1", HistoryIDs: []string{"h1"},
		Histories: []map[string]any{{"history_id": "h1", "source": "user_input"}},
	}); err != nil {
		t.Fatalf("save: %v", err)
	}
	meta, err := st.ListMeta(ctx, "meta-conv")
	if err != nil || len(meta) != 1 {
		t.Fatalf("list meta = %v err=%v", meta, err)
	}
	if len(meta[0].Histories) != 0 {
		t.Fatalf("ListMeta decoded histories: %d", len(meta[0].Histories))
	}
	if err := st.EnsureHistories(ctx, meta[0]); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if len(meta[0].Histories) != 1 || meta[0].Histories[0]["history_id"] != "h1" {
		t.Fatalf("histories after ensure = %#v", meta[0].Histories)
	}
	if err := st.EnsureHistories(ctx, meta[0]); err != nil || len(meta[0].Histories) != 1 {
		t.Fatalf("second ensure = %v len=%d", err, len(meta[0].Histories))
	}
}
