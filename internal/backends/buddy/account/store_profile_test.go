package account

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestStoreProfileSaveAndLoad 断言套餐资料与资源包列表各自保存、互不覆盖，读取时按保存时的内容还原。
// 表由保存操作按需创建，不依赖迁移文件。
func TestStoreProfileSaveAndLoad(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	// 没有保存过：两部分都是 nil，不报错。
	if prof, err := st.LoadProfile(ctx, "u-1"); err != nil || prof != nil {
		t.Fatalf("want no profile before saving, got %+v (%v)", prof, err)
	}
	if snap, err := st.LoadPackages(ctx, "u-1"); err != nil || snap != nil {
		t.Fatalf("want no packages before saving, got %+v (%v)", snap, err)
	}
	if records, err := st.LoadProfileRecords(ctx); err != nil || len(records) != 0 {
		t.Fatalf("want no profile records before saving, got %+v (%v)", records, err)
	}

	// 先只保存资源包列表：资料部分仍然为空。
	snap := PackagesSnapshot{Packages: []Package{
		{ResourceID: "r-1", Name: "Pro Monthly", Code: "code-pro", Kind: packagesKindPaid, CapacityType: 1,
			Total: 1000, Used: 250.5, Remaining: 749.5, ExpireAt: 1800000000, CycleEndAt: 1801000000, AutoRenew: true},
	}, SyncedAt: 1700000000}
	if err := st.SavePackages(ctx, "u-1", snap); err != nil {
		t.Fatalf("save packages: %v", err)
	}
	if prof, err := st.LoadProfile(ctx, "u-1"); err != nil || prof != nil {
		t.Fatalf("saving packages must not create a profile, got %+v (%v)", prof, err)
	}
	if got, err := st.LoadPackages(ctx, "u-1"); err != nil || got == nil || len(got.Packages) != 1 ||
		got.Packages[0] != snap.Packages[0] || got.SyncedAt != snap.SyncedAt {
		t.Fatalf("packages not restored: %+v (%v)", got, err)
	}

	// 再保存套餐资料：资源包列表保持不变。
	prof := Profile{
		UID: "u-1", Nickname: "tester", IsPro: true, Edition: "pro-edition", AccountType: "standard",
		PackageCode: "code-pro", ExpireAt: 1800000000, AutoRenew: true, EnterpriseName: "Fake Enterprise",
		SyncedAt: 1700000100,
	}
	if err := st.SaveProfile(ctx, "u-1", prof); err != nil {
		t.Fatalf("save profile: %v", err)
	}
	if got, err := st.LoadProfile(ctx, "u-1"); err != nil || got == nil || *got != prof {
		t.Fatalf("profile not restored: %+v (%v)", got, err)
	}
	if got, err := st.LoadPackages(ctx, "u-1"); err != nil || got == nil || len(got.Packages) != 1 {
		t.Fatalf("saving the profile must keep packages, got %+v (%v)", got, err)
	}

	// 覆盖保存：资源包清空后是空列表而不是 nil，套餐资料仍在。
	if err := st.SavePackages(ctx, "u-1", PackagesSnapshot{SyncedAt: 1700000200}); err != nil {
		t.Fatalf("overwrite packages: %v", err)
	}
	if got, err := st.LoadPackages(ctx, "u-1"); err != nil || got == nil || got.Packages == nil || len(got.Packages) != 0 || got.SyncedAt != 1700000200 {
		t.Fatalf("overwritten packages = %+v (%v)", got, err)
	}
	if got, err := st.LoadProfile(ctx, "u-1"); err != nil || got == nil || got.SyncedAt != 1700000100 {
		t.Fatalf("overwriting packages must keep the profile, got %+v (%v)", got, err)
	}
	if got := prof.PlanName([]Package{{Code: "code-pro", Name: "Pro Monthly"}}); got != "Pro Monthly" {
		t.Fatalf("plan name = %q", got)
	}

	// 一次读出全部账号：只有保存过的账号出现在结果里。
	if err := st.SaveProfile(ctx, "u-2", Profile{UID: "u-2", SyncedAt: 1700000300}); err != nil {
		t.Fatalf("save second profile: %v", err)
	}
	records, err := st.LoadProfileRecords(ctx)
	if err != nil || len(records) != 2 {
		t.Fatalf("want 2 profile records, got %+v (%v)", records, err)
	}
	if first := records["u-1"]; first.Profile == nil || first.Profile.UID != "u-1" || first.Packages == nil || first.Packages.SyncedAt != 1700000200 {
		t.Fatalf("unexpected record for u-1: %+v", first)
	}
	if second := records["u-2"]; second.Profile == nil || second.Packages != nil {
		t.Fatalf("unexpected record for u-2: %+v", second)
	}

	// 未知账号返回 nil；空主键与未就绪的数据库返回错误。
	if prof, err := st.LoadProfile(ctx, "missing"); err != nil || prof != nil {
		t.Fatalf("unknown account = %+v (%v)", prof, err)
	}
	if err := st.SaveProfile(ctx, " ", prof); err == nil {
		t.Fatal("empty account id must be rejected")
	}
	if err := st.SavePackages(ctx, "", snap); err == nil {
		t.Fatal("empty account id must be rejected")
	}
	var offline Store
	if err := offline.SaveProfile(ctx, "u-1", prof); !errors.Is(err, ErrNoDB) {
		t.Fatalf("offline save = %v", err)
	}
	if _, err := offline.LoadProfileRecords(ctx); !errors.Is(err, ErrNoDB) {
		t.Fatalf("offline list = %v", err)
	}
}

// TestStoreProfileTableIsIdempotent 断言建表语句可重复执行，表结构与迁移约定一致。
func TestStoreProfileTableIsIdempotent(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := st.profileEnsureTable(ctx); err != nil {
			t.Fatalf("ensure table (run %d): %v", i+1, err)
		}
	}
	var count int
	if err := st.db.Read().QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'buddy_account_profile'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("want exactly one buddy_account_profile table, got %d (%v)", count, err)
	}
	// 建表后 updated_at 列存在，保存时会写入同步时间。
	if err := st.SaveProfile(ctx, "u-1", Profile{UID: "u-1"}); err != nil {
		t.Fatalf("save profile: %v", err)
	}
	var updatedAt int64
	if err := st.db.Read().QueryRowContext(ctx,
		"SELECT updated_at FROM buddy_account_profile WHERE account_id = 'u-1'").Scan(&updatedAt); err != nil ||
		updatedAt < time.Now().Add(-time.Minute).Unix() {
		t.Fatalf("updated_at = %d (%v)", updatedAt, err)
	}
}

// TestStoreProfileIgnoresBrokenRows 断言行里的内容无法解析时按「没有同步过」处理，不报错。
func TestStoreProfileIgnoresBrokenRows(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	if err := st.profileEnsureTable(ctx); err != nil {
		t.Fatalf("ensure table: %v", err)
	}
	if _, err := st.db.Write().ExecContext(ctx,
		"INSERT INTO buddy_account_profile(account_id, profile_json, packages_json, updated_at) VALUES(?,?,?,?)",
		"u-broken", "{not json", "{not json", 0); err != nil {
		t.Fatalf("insert broken row: %v", err)
	}
	if _, err := st.db.Write().ExecContext(ctx,
		"INSERT INTO buddy_account_profile(account_id, profile_json, packages_json, updated_at) VALUES(?,?,?,?)",
		"u-blank", "", "", 0); err != nil {
		t.Fatalf("insert blank row: %v", err)
	}
	for _, id := range []string{"u-broken", "u-blank"} {
		if prof, err := st.LoadProfile(ctx, id); err != nil || prof != nil {
			t.Fatalf("%s profile = %+v (%v)", id, prof, err)
		}
		if snap, err := st.LoadPackages(ctx, id); err != nil || snap != nil {
			t.Fatalf("%s packages = %+v (%v)", id, snap, err)
		}
	}
	records, err := st.LoadProfileRecords(ctx)
	if err != nil || len(records) != 2 {
		t.Fatalf("want 2 records, got %+v (%v)", records, err)
	}
	if record := records["u-broken"]; record.Profile != nil || record.Packages != nil {
		t.Fatalf("broken row must decode to nil parts: %+v", record)
	}
}
