package buddy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// TestPageEventCheckinCategory 签到事件归入签到分类，备注事件归入账号分类，供账号日志弹窗按分类筛选。
func TestPageEventCheckinCategory(t *testing.T) {
	for _, name := range []string{"checkin_ok", "checkin_already", "checkin_rate_limited", "checkin_failed"} {
		if page, category := account.PageEvent(name); page != name || category != "checkin" {
			t.Fatalf("PageEvent(%q) = %q, %q; want %q, checkin", name, page, category, name)
		}
	}
	if page, category := account.PageEvent("note_updated"); page != "note_updated" || category != "account" {
		t.Fatalf("PageEvent(note_updated) = %q, %q; want note_updated, account", page, category)
	}
}

// TestAccountsPayloadIncludesStoredProfile 账号列表与详情带上最近一次同步的套餐信息；没有同步过时退回账号类型。
func TestAccountsPayloadIncludesStoredProfile(t *testing.T) {
	srv, _ := newProfileUpstream(t, "u-prof")
	p, _, deps := newAuthTestProvider(t, srv.URL)
	seedAccount(t, p, "u-prof", srv.URL)
	ctx := context.Background()
	h := p.AdminHandler(deps)

	read := func() map[string]any {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/accounts/u-prof", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET account status=%d body=%s", rec.Code, rec.Body.String())
		}
		var body struct {
			Account map[string]any `json:"account"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode account: %v", err)
		}
		return body.Account
	}

	before := read()
	if before["plan"] != "personal" || before["is_pro"] != false || before["plan_expire_at"] != nil {
		t.Fatalf("account without a stored profile must fall back to the account type: %v", before)
	}
	prof := account.Profile{UID: "u-prof", IsPro: true, Edition: "pro", ExpireAt: 1900000000, AutoRenew: true, EnterpriseName: "示例企业"}
	if err := p.accounts.SaveProfile(ctx, "u-prof", prof); err != nil {
		t.Fatalf("save profile: %v", err)
	}
	after := read()
	if after["plan"] != "pro" || after["edition"] != "pro" || after["is_pro"] != true ||
		after["auto_renew"] != true || after["enterprise_name"] != "示例企业" {
		t.Fatalf("account must carry the stored profile: %v", after)
	}
	if expire, ok := after["plan_expire_at"].(float64); !ok || int64(expire) != prof.ExpireAt {
		t.Fatalf("plan_expire_at = %v, want %d", after["plan_expire_at"], prof.ExpireAt)
	}
}

// TestNativeChatMarksAccountUsed 对话成功后写入账号的最近使用时间。
func TestNativeChatMarksAccountUsed(t *testing.T) {
	srv, _ := newNativeUpstream(t, nil)
	p, _, _ := newAuthTestProvider(t, srv.URL)
	seedAccount(t, p, "u-used", srv.URL)
	ctx := context.Background()

	stream, err := p.openNativeChat(ctx, &model.ChatRequest{
		Model:    "deepseek-v4.1-flash",
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
	}, &model.AccountRef{ID: "u-used", Provider: providerID})
	if err != nil {
		t.Fatalf("open native chat: %v", err)
	}
	readNativeStream(t, stream)

	rec, err := p.accounts.Get(ctx, "u-used")
	if err != nil || rec == nil {
		t.Fatalf("load account: %v", err)
	}
	if rec.LastUsedAt <= 0 {
		t.Fatalf("last_used_at must be set after a chat, got %d", rec.LastUsedAt)
	}
}

// TestDeleteAccountRemovesProfile 删除账号时一并删除它的资料与资源包快照。
func TestDeleteAccountRemovesProfile(t *testing.T) {
	p, _, _ := newAuthTestProvider(t, "http://example.invalid")
	ctx := context.Background()
	seedAccount(t, p, "u-del", "http://example.invalid")
	if err := p.accounts.SaveProfile(ctx, "u-del", account.Profile{UID: "u-del"}); err != nil {
		t.Fatalf("save profile: %v", err)
	}
	if err := p.accounts.Delete(ctx, "u-del"); err != nil {
		t.Fatalf("delete account: %v", err)
	}
	if prof, _ := p.accounts.LoadProfile(ctx, "u-del"); prof != nil {
		t.Fatalf("profile must be deleted with the account: %+v", prof)
	}
}
