package account

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/migrations"
	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

const (
	accountsPath = "/v2/plugin/accounts"
	refreshPath  = "/v2/plugin/auth/token/refresh"
	tokenPath    = "/v2/plugin/auth/token"
)

type fakeResponse struct {
	status int
	body   string
}

// fakeUpstream 是账号包测试用的假上游：按路径返回默认响应或预排的响应，并记录命中次数。
type fakeUpstream struct {
	mu        sync.Mutex
	hits      map[string]int
	defaults  map[string]fakeResponse
	sequences map[string][]fakeResponse
}

func newFakeUpstream(t *testing.T) (*httptest.Server, *fakeUpstream) {
	t.Helper()
	f := &fakeUpstream{
		hits: map[string]int{},
		defaults: map[string]fakeResponse{
			"/v2/plugin/auth/state":    {http.StatusOK, `{"data":{"state":"st-1","authUrl":"https://example.invalid/login?state=st-1"}}`},
			tokenPath:                  {http.StatusOK, `{"data":{"accessToken":"AT-login","refreshToken":"RT-login","expiresIn":3600,"refreshExpiresIn":86400,"domain":"www.workbuddy.cn"}}`},
			"/v2/plugin/account":       {http.StatusOK, `{"data":{"uid":"u-1","nickname":"tester","type":"personal"}}`},
			"/v2/plugin/login/account": {http.StatusOK, `{"data":{"uid":"u-1","nickname":"tester","type":"personal"}}`},
			refreshPath:                {http.StatusOK, `{"data":{"accessToken":"AT-new","refreshToken":"RT-new","expiresIn":3600,"refreshExpiresIn":86400}}`},
			accountsPath:               {http.StatusOK, `{"code":0,"msg":"OK","data":{"accounts":[{"uid":"u-1","nickname":"tester","type":"personal","lastLogin":true}]}}`},
		},
		sequences: map[string][]fakeResponse{},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hits[r.URL.Path]++
		resp := f.defaults[r.URL.Path]
		if queue := f.sequences[r.URL.Path]; len(queue) > 0 {
			resp, f.sequences[r.URL.Path] = queue[0], queue[1:]
		}
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		status := resp.status
		if status == 0 {
			status = http.StatusNotFound
		}
		w.WriteHeader(status)
		fmt.Fprint(w, resp.body)
	}))
	t.Cleanup(srv.Close)
	return srv, f
}

func (f *fakeUpstream) set(path string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.defaults[path] = fakeResponse{status: status, body: body}
}

func (f *fakeUpstream) enqueue(path string, responses ...fakeResponse) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sequences[path] = append(f.sequences[path], responses...)
}

func (f *fakeUpstream) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[path]
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatalf("buddy migrate: %v", err)
	}
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	box, err := security.NewSecretBox(key)
	if err != nil {
		t.Fatalf("secret box: %v", err)
	}
	return NewStore(db, box)
}

func newTestService(t *testing.T, srv *httptest.Server, st *Store) *Service {
	t.Helper()
	return NewService(st, NewClient(Config{Endpoint: srv.URL}, srv.Client()), 5*time.Millisecond, 5*time.Second)
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}

func seed(t *testing.T, st *Store, id string, tokenExpiresAt int64) Record {
	t.Helper()
	ctx := context.Background()
	now := time.Now().Unix()
	rec := Record{
		ID: id, UID: id, Label: "tester", Domain: "www.workbuddy.cn", AccountType: "personal",
		Status: StatusActive, ModelRequestsEnabled: true,
		TokenExpiresAt: tokenExpiresAt, RefreshExpiresAt: now + 86400,
		IssuedAt: now, LastLoginAt: now,
	}
	if err := st.Upsert(ctx, rec); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := st.SaveTokens(ctx, id, Tokens{
		AccessToken: "AT-" + id, RefreshToken: "RT-" + id,
		AccessExpiresAt: tokenExpiresAt, RefreshExpiresAt: now + 86400,
	}); err != nil {
		t.Fatalf("save tokens: %v", err)
	}
	return rec
}

func TestRecordEffectiveStatus(t *testing.T) {
	now := time.Now().Unix()
	cases := []struct {
		name   string
		rec    Record
		status string
	}{
		{"cooldown_running", Record{Status: StatusCooldown, CooldownUntil: now + 600}, StatusCooldown},
		{"cooldown_expired", Record{Status: StatusCooldown, CooldownUntil: now - 1}, StatusActive},
		{"cooldown_without_deadline", Record{Status: StatusCooldown}, StatusCooldown},
		{"risk", Record{Status: StatusRisk, CooldownUntil: now - 1}, StatusRisk},
		{"disabled", Record{Status: StatusDisabled}, StatusDisabled},
		{"quota_disabled_running", Record{Status: StatusDisabled, CooldownUntil: now + 600}, StatusDisabled},
		{"quota_disabled_expired", Record{Status: StatusDisabled, CooldownUntil: now - 1}, StatusActive},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.rec.EffectiveStatus(); got != tc.status {
				t.Fatalf("status=%q want %q", got, tc.status)
			}
		})
	}
}

func TestPendingAccountID(t *testing.T) {
	a := PendingAccountID("RT-1")
	b := PendingAccountID("RT-1")
	if a != b {
		t.Fatalf("pending id must be stable for the same credential: %q vs %q", a, b)
	}
	if a == PendingAccountID("RT-2") || !PendingAccount(a) || strings.Contains(a, "RT-1") {
		t.Fatalf("unexpected pending id %q", a)
	}
	if PendingAccount("u-1") {
		t.Fatal("regular account id must not be treated as pending")
	}
}

func TestStoreEnableAndModelRequests(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	seed(t, st, "u-1", time.Now().Unix()+3600)

	if err := st.SetEnabled(ctx, "u-1", true); err != nil {
		t.Fatalf("disable: %v", err)
	}
	rec, _ := st.Get(ctx, "u-1")
	if rec.Status != StatusDisabled {
		t.Fatalf("status=%q want disabled", rec.Status)
	}
	if err := st.SetModelRequests(ctx, "u-1", false); err != nil {
		t.Fatalf("disable model requests: %v", err)
	}
	rec, _ = st.Get(ctx, "u-1")
	if rec.ModelRequestsEnabled {
		t.Fatal("model requests must be disabled")
	}
	if err := st.SetEnabled(ctx, "u-1", false); err != nil {
		t.Fatalf("enable: %v", err)
	}
	rec, _ = st.Get(ctx, "u-1")
	if rec.Status != StatusActive || rec.ModelRequestsEnabled {
		t.Fatalf("enabling must not turn model requests back on: %+v", rec)
	}

	if err := st.SetEnabled(ctx, "missing", true); err == nil {
		t.Fatal("unknown account must return an error")
	}
	page, err := st.EventPage(ctx, "u-1", "", 50, 0)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	var names []string
	for _, ev := range page.Events {
		names = append(names, ev.Event)
	}
	if got := strings.Join(names, ","); got != "status_active,status_model_disabled,status_disabled" {
		t.Fatalf("unexpected events (newest first): %q", got)
	}
}

func TestStoreAdoptMovesCredentials(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	now := time.Now().Unix()
	pending := PendingAccountID("RT-new")
	if err := st.Upsert(ctx, Record{ID: pending, Label: pendingLabel, Status: StatusActive}); err != nil {
		t.Fatalf("upsert pending: %v", err)
	}
	tokens := Tokens{AccessToken: "AT-new", RefreshToken: "RT-new", AccessExpiresAt: now + 3600, RefreshExpiresAt: now + 86400}
	if err := st.SaveTokens(ctx, pending, tokens); err != nil {
		t.Fatalf("save pending tokens: %v", err)
	}
	_ = st.LogEvent(ctx, pending, "import_pending", "")

	if err := st.Adopt(ctx, pending, "u-1", Record{ID: "u-1", UID: "u-1", Label: "tester", Status: StatusActive, ModelRequestsEnabled: true}, tokens); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if rec, _ := st.Get(ctx, pending); rec != nil {
		t.Fatalf("pending row must be removed, got %+v", rec)
	}
	rec, _ := st.Get(ctx, "u-1")
	if rec == nil || !rec.HasRefreshToken {
		t.Fatalf("adopted account missing refresh token: %+v", rec)
	}
	got, err := st.LoadTokens(ctx, "u-1")
	if err != nil || got.RefreshToken != "RT-new" {
		t.Fatalf("credentials must move to the real account: %+v %v", got, err)
	}
	var leftover int
	if err := st.db.Read().QueryRow("SELECT COUNT(*) FROM account_credentials WHERE account_id = ?", pending).Scan(&leftover); err != nil || leftover != 0 {
		t.Fatalf("pending credentials must be deleted: n=%d err=%v", leftover, err)
	}
}

// TestStoreSetNote 断言备注去掉首尾空白、超长按字符截断；保存相同的备注不写日志，
// note_updated 事件归在「账号」分类，详情为新备注。
func TestStoreSetNote(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	seed(t, st, "u-1", time.Now().Unix()+3600)

	if err := st.SetNote(ctx, "u-1", "  这是张三的账号  "); err != nil {
		t.Fatalf("set note: %v", err)
	}
	rec, _ := st.Get(ctx, "u-1")
	if rec == nil || rec.Note != "这是张三的账号" {
		t.Fatalf("note must be trimmed and persisted, got %+v", rec)
	}
	list, err := st.List(ctx)
	if err != nil || len(list) != 1 || list[0].Note != "这是张三的账号" {
		t.Fatalf("list must return the note: %+v %v", list, err)
	}

	// 超长备注截断到上限。
	long := strings.Repeat("备", MaxNoteLength+20)
	if err := st.SetNote(ctx, "u-1", long); err != nil {
		t.Fatalf("set long note: %v", err)
	}
	capped := strings.Repeat("备", MaxNoteLength)
	if rec, _ = st.Get(ctx, "u-1"); rec == nil || rec.Note != capped {
		t.Fatalf("note must be capped at %d characters, got %d", MaxNoteLength, len([]rune(rec.Note)))
	}

	// 保存相同的备注（即使首尾空白不同）不记日志；清空备注记一条日志。
	for i := 0; i < 3; i++ {
		if err := st.SetNote(ctx, "u-1", " "+capped+" "); err != nil {
			t.Fatalf("save unchanged note: %v", err)
		}
	}
	if err := st.SetNote(ctx, "u-1", ""); err != nil {
		t.Fatalf("clear note: %v", err)
	}
	if rec, _ = st.Get(ctx, "u-1"); rec == nil || rec.Note != "" {
		t.Fatalf("note must be cleared, got %+v", rec)
	}
	page, err := st.EventPage(ctx, "u-1", "account", 50, 0)
	if err != nil {
		t.Fatalf("event page: %v", err)
	}
	if len(page.Events) != 3 || page.Events[0].Event != "note_updated" || page.Events[0].Detail != "" ||
		page.Events[1].Detail != capped || page.Events[2].Detail != "这是张三的账号" {
		t.Fatalf("only changed notes must be logged, newest first: %+v", page.Events)
	}
	if page.Counts["account"] != 3 || page.Counts["other"] != 0 {
		t.Fatalf("note_updated must be filed under the account category: %+v", page.Counts)
	}

	if err := st.SetNote(ctx, "missing", "备注"); err == nil {
		t.Fatal("unknown account must return an error")
	}
}

// TestStoreUpsertKeepsNote 断言重新登录、重新导入不会冲掉已有的备注；
// 导入的临时账号归位时，管理员填在临时账号上的备注带到还没有备注的真实账号。
func TestStoreUpsertKeepsNote(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	now := time.Now().Unix()
	seed(t, st, "u-1", now+3600)
	seed(t, st, "u-3", now+3600)
	if err := st.SetNote(ctx, "u-1", "老备注"); err != nil {
		t.Fatalf("set note: %v", err)
	}
	tokens := Tokens{AccessToken: "AT-note", RefreshToken: "RT-note", AccessExpiresAt: now + 3600, RefreshExpiresAt: now + 86400}
	adopt := func(token, target, note string) {
		t.Helper()
		pending := PendingAccountID(token)
		// 与 ConfirmIdentity 一致：临时账号的记录连同备注一起带到真实账号。
		if err := st.Upsert(ctx, Record{ID: pending, Label: pendingLabel, Status: StatusActive, Note: note}); err != nil {
			t.Fatalf("upsert pending: %v", err)
		}
		if err := st.Adopt(ctx, pending, target, Record{
			ID: target, UID: target, Label: "tester", Status: StatusActive, ModelRequestsEnabled: true, Note: note,
		}, tokens); err != nil {
			t.Fatalf("adopt to %s: %v", target, err)
		}
	}

	// 重新登录 / 重新导入写入的记录不带备注，已有备注保持不变。
	if err := st.Upsert(ctx, Record{ID: "u-1", UID: "u-1", Label: "tester", Status: StatusActive, ModelRequestsEnabled: true}); err != nil {
		t.Fatalf("re-login upsert: %v", err)
	}
	if rec, _ := st.Get(ctx, "u-1"); rec == nil || rec.Note != "老备注" {
		t.Fatalf("upsert must keep the existing note, got %+v", rec)
	}
	adopt("RT-a", "u-2", "新账号的备注")
	if rec, _ := st.Get(ctx, "u-2"); rec == nil || rec.Note != "新账号的备注" {
		t.Fatalf("the note on a pending account must follow it to the new account, got %+v", rec)
	}
	// 真实账号还没有备注时沿用临时账号上的备注；已有备注时不被覆盖。
	adopt("RT-b", "u-3", "带到老账号的备注")
	if rec, _ := st.Get(ctx, "u-3"); rec == nil || rec.Note != "带到老账号的备注" {
		t.Fatalf("a note must carry over to an account without one, got %+v", rec)
	}
	adopt("RT-c", "u-1", "不应覆盖的备注")
	if rec, _ := st.Get(ctx, "u-1"); rec == nil || rec.Note != "老备注" {
		t.Fatalf("an existing note must not be overwritten, got %+v", rec)
	}
}

// TestStoreMarkUsed 断言最近使用时间落库，间隔内的重复调用不写库，
// 因此可以放在每次对话请求的路径上调用。
func TestStoreMarkUsed(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	seed(t, st, "u-1", time.Now().Unix()+3600)
	base := time.Now().Add(-time.Hour).Truncate(time.Second)

	if err := st.MarkUsed(ctx, "u-1", base); err != nil {
		t.Fatalf("mark used: %v", err)
	}
	rec, _ := st.Get(ctx, "u-1")
	if rec == nil || rec.LastUsedAt != base.Unix() {
		t.Fatalf("last_used_at must be persisted, got %+v", rec)
	}
	updatedAt := rec.UpdatedAt

	// 间隔内的调用直接返回：不写库，也不改动 updated_at。
	for _, offset := range []time.Duration{0, 30 * time.Second, 59 * time.Second} {
		if err := st.MarkUsed(ctx, "u-1", base.Add(offset)); err != nil {
			t.Fatalf("mark used at +%v: %v", offset, err)
		}
	}
	if rec, _ = st.Get(ctx, "u-1"); rec.LastUsedAt != base.Unix() || rec.UpdatedAt != updatedAt {
		t.Fatalf("calls within the interval must not write, got %+v", rec)
	}
	// 满一分钟才写入新的时间，且只更新 last_used_at。
	next := base.Add(time.Minute)
	if err := st.MarkUsed(ctx, "u-1", next); err != nil {
		t.Fatalf("mark used after the interval: %v", err)
	}
	if rec, _ = st.Get(ctx, "u-1"); rec.LastUsedAt != next.Unix() || rec.UpdatedAt != updatedAt {
		t.Fatalf("a call after the interval must only update last_used_at, got %+v", rec)
	}
	// 更早的时间不会把最近使用时间改回去。
	if err := st.MarkUsed(ctx, "u-1", base); err != nil {
		t.Fatalf("mark used with an older time: %v", err)
	}
	if rec, _ = st.Get(ctx, "u-1"); rec.LastUsedAt != next.Unix() {
		t.Fatalf("an older timestamp must not move last_used_at back, got %d", rec.LastUsedAt)
	}
	// 新进程没有内存记录：库里的值仍然较新时同样不写。
	if err := NewStore(st.db, st.cipher).MarkUsed(ctx, "u-1", next.Add(30*time.Second)); err != nil {
		t.Fatalf("mark used from a fresh store: %v", err)
	}
	if rec, _ = st.Get(ctx, "u-1"); rec.LastUsedAt != next.Unix() {
		t.Fatalf("a fresh store must respect the stored timestamp, got %d", rec.LastUsedAt)
	}
	// 不存在的账号不算错误；空主键返回错误；at 为零值时取当前时间。
	if err := st.MarkUsed(ctx, "missing", next); err != nil {
		t.Fatalf("marking a missing account must not fail: %v", err)
	}
	if err := st.MarkUsed(ctx, " ", next); err == nil {
		t.Fatal("an empty account id must return an error")
	}
	if err := st.MarkUsed(ctx, "u-1", time.Time{}); err != nil {
		t.Fatalf("mark used with a zero time: %v", err)
	}
	if rec, _ = st.Get(ctx, "u-1"); rec.LastUsedAt < next.Unix() {
		t.Fatalf("a zero time must record now, got %d", rec.LastUsedAt)
	}
}

// TestStoreMarkUsedConcurrent 断言并发对话请求同时记录使用时间时不出错，且只落一次库。
func TestStoreMarkUsedConcurrent(t *testing.T) {
	st := newTestStore(t)
	seed(t, st, "u-1", time.Now().Unix()+3600)
	ctx := context.Background()
	at := time.Now().Add(-time.Hour).Truncate(time.Second)

	const callers = 16
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- st.MarkUsed(ctx, "u-1", at)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent mark used: %v", err)
		}
	}
	rec, _ := st.Get(ctx, "u-1")
	if rec == nil || rec.LastUsedAt != at.Unix() {
		t.Fatalf("last_used_at must be recorded, got %+v", rec)
	}
}

func TestStoreEventPage(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	for _, event := range []string{"login_ok", "import_ok", "token_refresh_ok", "status_disabled", "token_refresh_failed"} {
		if err := st.LogEvent(ctx, "u-1", event, "detail of "+event); err != nil {
			t.Fatalf("log %s: %v", event, err)
		}
	}
	page, err := st.EventPage(ctx, "u-1", "", 2, 0)
	if err != nil {
		t.Fatalf("event page: %v", err)
	}
	if !page.HasMore || len(page.Events) != 2 {
		t.Fatalf("want a full page with more to load, got %+v", page)
	}
	if page.Events[0].Event != "token_refresh_failed" || page.Events[1].Event != "status_disabled" {
		t.Fatalf("events must be newest first: %+v", page.Events)
	}
	if page.Counts["token"] != 2 || page.Counts["status"] != 1 || page.Counts["account"] != 2 || page.Counts["other"] != 0 {
		t.Fatalf("counts must cover all events regardless of paging: %+v", page.Counts)
	}

	older, err := st.EventPage(ctx, "u-1", "", 2, page.Events[1].ID)
	if err != nil || !older.HasMore || len(older.Events) != 2 || older.Events[0].Event != "token_refresh_ok" {
		t.Fatalf("paging by before must return the next page: %+v %v", older.Events, err)
	}
	if older.Events[1].Event != "account_imported" {
		t.Fatalf("import_ok must be exposed with the page event name, got %q", older.Events[1].Event)
	}
	last, err := st.EventPage(ctx, "u-1", "", 2, older.Events[1].ID)
	if err != nil || last.HasMore || len(last.Events) != 1 || last.Events[0].Event != "login_ok" {
		t.Fatalf("last page must hold the remaining event only: %+v %v", last.Events, err)
	}
	filtered, err := st.EventPage(ctx, "u-1", "token", 50, 0)
	if err != nil || len(filtered.Events) != 2 {
		t.Fatalf("category filter must keep only matching events: %+v %v", filtered.Events, err)
	}
}

func TestParseImportPayload(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		items   int
		wantErr bool
	}{
		{"array", `[{"access_token":"a","refresh_token":"r"},{"accessToken":"a2"}]`, 2, false},
		{"wrapper", `{"accounts":[{"access_token":"a","expires_in":3600}]}`, 1, false},
		{"single", `{"access_token":"a","expires_at":"1700000000"}`, 1, false},
		{"empty", `{"accounts":[]}`, 0, true},
		{"not_json", `plain-token`, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			items, err := ParseImportPayload([]byte(tc.payload))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %+v", items)
				}
				return
			}
			if err != nil || len(items) != tc.items {
				t.Fatalf("items=%+v err=%v", items, err)
			}
		})
	}
	items, err := ParseImportPayload([]byte(`{"access_token":" a ","refresh_token":" r ","expires_at":1700000000,"refresh_expires_in":86400}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if items[0].AccessToken != "a" || items[0].RefreshToken != "r" || items[0].ExpiresAt != 1700000000 || items[0].RefreshExpiresIn != 86400 {
		t.Fatalf("unexpected parsed item: %+v", items[0])
	}
}

func TestLeaseExclusiveAndExpiry(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	const name = "buddy:refresh:u-1"
	if !st.AcquireLease(ctx, name, "owner-a", time.Minute, time.Second) {
		t.Fatal("first owner must acquire the lease")
	}
	if st.AcquireLease(ctx, name, "owner-b", time.Minute, 100*time.Millisecond) {
		t.Fatal("second owner must not acquire a held lease")
	}
	// 持有者进程崩溃后租约不会主动释放：到期后必须能被其他进程接管。
	if _, err := st.db.Write().ExecContext(ctx, "UPDATE runtime_locks SET expires_at = ? WHERE name = ?", time.Now().Unix()-1, name); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	if !st.AcquireLease(ctx, name, "owner-c", time.Minute, 0) {
		t.Fatal("expired lease must be reclaimable")
	}
	// 旧持有者迟到释放时不能误删别人的租约。
	st.ReleaseLease(ctx, name, "owner-a")
	if st.AcquireLease(ctx, name, "owner-d", time.Minute, 0) {
		t.Fatal("releasing with a stale owner must not free the current lease")
	}
	st.ReleaseLease(ctx, name, "owner-c")
	if !st.AcquireLease(ctx, name, "owner-d", time.Minute, 0) {
		t.Fatal("released lease must be acquireable")
	}
}

func TestLoginPollerToleratesTransientErrors(t *testing.T) {
	srv, fake := newFakeUpstream(t)
	// 第一次轮询令牌遇到上游 5xx：只是一时故障，不应判定登录失败。
	fake.enqueue(tokenPath, fakeResponse{http.StatusBadGateway, `{"code":502,"msg":"bad gateway"}`})
	st := newTestStore(t)
	svc := newTestService(t, srv, st)

	sess, err := svc.Start(context.Background(), "")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	waitFor(t, func() bool {
		got, _ := st.Session(context.Background(), sess.State)
		return got != nil && got.Status == SessionDone
	})
	got, _ := st.Session(context.Background(), sess.State)
	if got.AccountID != "u-1" {
		t.Fatalf("login must complete after a transient error, got %+v", got)
	}
	if fake.count(tokenPath) != 2 {
		t.Fatalf("token must be polled again after the transient error, got %d calls", fake.count(tokenPath))
	}
}

func TestLoginPollerFailsOnUpstreamRejection(t *testing.T) {
	srv, fake := newFakeUpstream(t)
	// 上游明确拒绝（4xx）：继续轮询没有意义，会话立即失败。
	fake.set(tokenPath, http.StatusBadRequest, `{"code":400,"msg":"invalid state"}`)
	st := newTestStore(t)
	svc := newTestService(t, srv, st)

	sess, err := svc.Start(context.Background(), "")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	waitFor(t, func() bool {
		got, _ := st.Session(context.Background(), sess.State)
		return got != nil && got.Status == SessionFailed
	})
}

func TestImportRefreshOnlyKeepsRotatedTokens(t *testing.T) {
	srv, fake := newFakeUpstream(t)
	fake.set(accountsPath, http.StatusBadGateway, `{"code":502,"msg":"unavailable"}`)
	importLookupDelay = 0
	t.Cleanup(func() { importLookupDelay = 400 * time.Millisecond })
	st := newTestStore(t)
	svc := newTestService(t, srv, st)
	ctx := context.Background()

	results, err := svc.Import(ctx, []ImportItem{{RefreshToken: "RT-only"}})
	if err != nil || len(results) != 1 {
		t.Fatalf("import: %v %+v", err, results)
	}
	res := results[0]
	// 换票成功但没能确认身份：一次性 refresh_token 已被消耗，新令牌必须已经落盘。
	if !res.OK || !res.Refreshed || !PendingAccount(res.ID) {
		t.Fatalf("unexpected result: %+v", res)
	}
	tokens, err := st.LoadTokens(ctx, res.ID)
	if err != nil || tokens.AccessToken != "AT-new" || tokens.RefreshToken != "RT-new" {
		t.Fatalf("rotated tokens must be persisted before identity lookup: %+v %v", tokens, err)
	}
	if fake.count(refreshPath) != 1 {
		t.Fatalf("refresh must be sent exactly once, got %d", fake.count(refreshPath))
	}

	// 上游恢复后确认身份：归位到真实账号，临时行与临时凭据消失。
	fake.set(accountsPath, http.StatusOK, `{"code":0,"msg":"OK","data":{"accounts":[{"uid":"u-1","nickname":"tester","lastLogin":true}]}}`)
	id, err := svc.ConfirmIdentity(ctx, res.ID)
	if err != nil || id != "u-1" {
		t.Fatalf("confirm identity: id=%q err=%v", id, err)
	}
	if rec, _ := st.Get(ctx, res.ID); rec != nil {
		t.Fatalf("pending row must be removed, got %+v", rec)
	}
	rec, _ := st.Get(ctx, "u-1")
	if rec == nil || rec.Nickname != "tester" || rec.Label != "tester" || rec.LastError != "" {
		t.Fatalf("unexpected adopted account: %+v", rec)
	}
	if tokens, _ = st.LoadTokens(ctx, "u-1"); tokens.RefreshToken != "RT-new" {
		t.Fatalf("credentials must move to the real account: %+v", tokens)
	}
}

func TestImportRefreshesExpiredOrRejectedAccessToken(t *testing.T) {
	cases := []struct {
		name string
		item ImportItem
	}{
		{"expired", ImportItem{AccessToken: "AT-old", RefreshToken: "RT-old", ExpiresAt: time.Now().Unix() - 10}},
		{"rejected", ImportItem{AccessToken: "AT-rejected", RefreshToken: "RT-old", ExpiresIn: 3600}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, fake := newFakeUpstream(t)
			if tc.name == "rejected" {
				// 导入的 access_token 已失效：先用它查一次被拒，换票后再查成功。
				fake.enqueue(accountsPath, fakeResponse{http.StatusUnauthorized, `{"code":401,"msg":"invalid token"}`})
			}
			importLookupDelay = 0
			t.Cleanup(func() { importLookupDelay = 400 * time.Millisecond })
			st := newTestStore(t)
			svc := newTestService(t, srv, st)
			ctx := context.Background()

			results, err := svc.Import(ctx, []ImportItem{tc.item})
			if err != nil || len(results) != 1 || !results[0].OK || !results[0].Refreshed {
				t.Fatalf("import: %v %+v", err, results)
			}
			if results[0].ID != "u-1" {
				t.Fatalf("account must be filed under the upstream uid, got %q", results[0].ID)
			}
			if fake.count(refreshPath) != 1 || fake.count(accountsPath) > 2 {
				t.Fatalf("unexpected upstream calls: refresh=%d accounts=%d", fake.count(refreshPath), fake.count(accountsPath))
			}
			tokens, _ := st.LoadTokens(ctx, "u-1")
			if tokens.AccessToken != "AT-new" || tokens.RefreshToken != "RT-new" {
				t.Fatalf("rotated tokens must be stored: %+v", tokens)
			}
		})
	}
}

func TestImportKeepsNewerCredentials(t *testing.T) {
	srv, fake := newFakeUpstream(t)
	st := newTestStore(t)
	svc := newTestService(t, srv, st)
	ctx := context.Background()
	seed(t, st, "u-1", time.Now().Unix()+7200)

	results, err := svc.Import(ctx, []ImportItem{{AccessToken: "AT-stale", RefreshToken: "RT-stale", ExpiresIn: 3600}})
	if err != nil || len(results) != 1 || !results[0].OK {
		t.Fatalf("import: %v %+v", err, results)
	}
	if results[0].Error == "" {
		t.Fatal("result must explain that the newer credentials were kept")
	}
	tokens, _ := st.LoadTokens(ctx, "u-1")
	// 用旧导出覆盖会让账号池里已经轮换过的 refresh_token 作废。
	if tokens.RefreshToken != "RT-u-1" {
		t.Fatalf("newer credentials must not be overwritten, got %+v", tokens)
	}
	if fake.count(refreshPath) != 0 {
		t.Fatal("import with a valid access_token must not refresh")
	}
}

func TestRefresherDisabledSkipsAutomaticButAllowsManual(t *testing.T) {
	srv, fake := newFakeUpstream(t)
	st := newTestStore(t)
	seed(t, st, "u-1", time.Now().Unix()+60)
	refresher := NewRefresher(st, NewClient(Config{Endpoint: srv.URL}, srv.Client()), DefaultRefreshWindow)
	refresher.SetEnabled(false)

	skipped, err := refresher.Refresh(context.Background(), "u-1", true)
	if err != nil || !skipped.OK || !skipped.Skipped || skipped.Message != "token refresh disabled" {
		t.Fatalf("disabled auto refresh = %+v, err=%v", skipped, err)
	}
	if n := fake.count(refreshPath); n != 0 {
		t.Fatalf("disabled auto refresh must not call upstream, got %d calls", n)
	}

	manual, err := refresher.RefreshIgnoringEnabled(context.Background(), "u-1", true)
	if err != nil || !manual.OK || manual.Skipped || manual.Message != "refreshed" {
		t.Fatalf("manual refresh = %+v, err=%v", manual, err)
	}
	if n := fake.count(refreshPath); n != 1 {
		t.Fatalf("manual refresh should call upstream once, got %d calls", n)
	}
}

func TestRefreshDueOnlyTouchesDueAccounts(t *testing.T) {
	srv, fake := newFakeUpstream(t)
	st := newTestStore(t)
	now := time.Now().Unix()
	seed(t, st, "due-1", now+60)
	seed(t, st, "due-2", now+60)
	seed(t, st, "fresh", now+90000)

	refresher := NewRefresher(st, NewClient(Config{Endpoint: srv.URL}, srv.Client()), DefaultRefreshWindow)
	refresher.SetRefreshSpacing(150*time.Millisecond, time.Millisecond)
	if !refresher.RefreshDue() {
		t.Fatal("first call must start a round")
	}
	// 一轮还没跑完时不重复启动。
	if refresher.RefreshDue() {
		t.Fatal("a running round must not be started twice")
	}
	waitFor(t, func() bool { return fake.count(refreshPath) == 2 })
	waitFor(t, func() bool { return !refresher.refreshAllRunning.Load() })

	ctx := context.Background()
	for _, id := range []string{"due-1", "due-2"} {
		if tokens, _ := st.LoadTokens(ctx, id); tokens.RefreshToken != "RT-new" {
			t.Fatalf("%s must be refreshed, got %+v", id, tokens)
		}
	}
	if tokens, _ := st.LoadTokens(ctx, "fresh"); tokens.RefreshToken != "RT-fresh" {
		t.Fatalf("account outside the refresh window must not be refreshed: %+v", tokens)
	}
	if n := fake.count(refreshPath); n != 2 {
		t.Fatalf("exactly the due accounts must be refreshed, got %d calls", n)
	}
}

func TestRefreshDueMatchingOnlyTouchesMatchingAccounts(t *testing.T) {
	srv, fake := newFakeUpstream(t)
	st := newTestStore(t)
	ctx := context.Background()
	now := time.Now().Unix()
	seed(t, st, "due-a", now+60)
	seed(t, st, "due-b", now+60)
	seed(t, st, "fresh-a", now+90000)
	for id, poolID := range map[string]string{"due-a": "pool-a", "fresh-a": "pool-a", "due-b": "pool-b"} {
		if err := st.SetPool(ctx, id, poolID); err != nil {
			t.Fatalf("set pool: %v", err)
		}
	}
	inPool := func(poolID string) func(Record) bool {
		return func(rec Record) bool { return rec.PoolID == poolID }
	}

	refresher := NewRefresher(st, NewClient(Config{Endpoint: srv.URL}, srv.Client()), DefaultRefreshWindow)
	refresher.SetRefreshSpacing(150*time.Millisecond, time.Millisecond)
	if started, pending := refresher.RefreshDueMatching(inPool("pool-a")); !started || pending != 1 {
		t.Fatalf("the pool has one due account, got started=%v pending=%d", started, pending)
	}
	waitFor(t, func() bool { return !refresher.refreshAllRunning.Load() })
	if tokens, _ := st.LoadTokens(ctx, "due-a"); tokens.RefreshToken != "RT-new" {
		t.Fatalf("due account in the pool must be refreshed: %+v", tokens)
	}
	if tokens, _ := st.LoadTokens(ctx, "due-b"); tokens.RefreshToken != "RT-due-b" {
		t.Fatalf("due account outside the pool must not be refreshed: %+v", tokens)
	}
	if n := fake.count(refreshPath); n != 1 {
		t.Fatalf("only the matching due account must be refreshed, got %d calls", n)
	}

	// 范围内没有临期账号时不启动，也不请求上游。
	if started, pending := refresher.RefreshDueMatching(inPool("pool-empty")); started || pending != 0 {
		t.Fatalf("an empty scope must not start a round: started=%v pending=%d", started, pending)
	}
	if fake.count(refreshPath) != 1 {
		t.Fatalf("no upstream call is allowed for an empty scope, got %d", fake.count(refreshPath))
	}
}
