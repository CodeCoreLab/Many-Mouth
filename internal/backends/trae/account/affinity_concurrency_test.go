package account

import (
	"context"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestCredentialAndAffinityStorageDualWrite(t *testing.T) {
	st := round4Store(t)
	ctx := context.Background()
	rec, _, err := st.AddManual(ctx, ManualAccount{
		UserID: "user-storage", Token: "tok-new", RefreshToken: "ref-new",
		TokenExpiresAt: 1111, RefreshExpiresAt: 2222,
	})
	if err != nil {
		t.Fatalf("add account: %v", err)
	}
	db := st.DB()
	var secretEnc string
	var expiresAt int64
	if err := db.Read().QueryRowContext(ctx,
		"SELECT secret_enc, expires_at FROM account_credentials WHERE provider = 'trae' AND account_id = ? AND kind = 'access_token'",
		rec.ID).Scan(&secretEnc, &expiresAt); err != nil {
		t.Fatalf("load access credential: %v", err)
	}
	if secretEnc != "enc:tok-new" || expiresAt != 1111 {
		t.Fatalf("access credential = %q/%d, want ciphertext enc:tok-new/1111", secretEnc, expiresAt)
	}

	if err := st.SetDevice(ctx, rec.ID, DeviceProfile{MachineID: "m1", DeviceID: "d1", PrivateKeyPEM: "priv-key"}); err != nil {
		t.Fatalf("set device: %v", err)
	}
	if err := db.Read().QueryRowContext(ctx,
		"SELECT secret_enc FROM account_credentials WHERE provider = 'trae' AND account_id = ? AND kind = 'device_private_key'",
		rec.ID).Scan(&secretEnc); err != nil || secretEnc != "enc:priv-key" {
		t.Fatalf("device credential = %q err=%v", secretEnc, err)
	}

	if err := st.UpdateTokens(ctx, rec.ID, TokenBundle{Token: "tok-upd", RefreshToken: "ref-upd", TokenExpiresAt: 3333, RefreshExpiresAt: 4444}); err != nil {
		t.Fatalf("update tokens: %v", err)
	}
	var oldTokenEnc, oldRefreshEnc string
	if err := db.Read().QueryRowContext(ctx,
		"SELECT token_enc, refresh_token_enc FROM account_secrets WHERE account_id = ?", rec.ID).
		Scan(&oldTokenEnc, &oldRefreshEnc); err != nil {
		t.Fatalf("load old secrets: %v", err)
	}
	if oldTokenEnc != "enc:tok-upd" || oldRefreshEnc != "enc:ref-upd" {
		t.Fatalf("old secrets = %q/%q", oldTokenEnc, oldRefreshEnc)
	}
	if err := db.Read().QueryRowContext(ctx,
		"SELECT secret_enc, expires_at FROM account_credentials WHERE provider = 'trae' AND account_id = ? AND kind = 'refresh_token'",
		rec.ID).Scan(&secretEnc, &expiresAt); err != nil || secretEnc != "enc:ref-upd" || expiresAt != 4444 {
		t.Fatalf("refresh credential = %q/%d err=%v", secretEnc, expiresAt, err)
	}

	// 旧表数据不同步时 Secrets 仍优先新表。
	if _, err := db.Write().ExecContext(ctx,
		"UPDATE account_secrets SET token_enc = 'enc:legacy', refresh_token_enc = 'enc:legacy-ref', token_expires_at = 999, refresh_expires_at = 888 WHERE account_id = ?", rec.ID); err != nil {
		t.Fatalf("write legacy secrets: %v", err)
	}
	bundle, err := st.Secrets(ctx, rec.ID)
	if err != nil || bundle.Token != "tok-upd" || bundle.RefreshToken != "ref-upd" || bundle.TokenExpiresAt != 3333 || bundle.RefreshExpiresAt != 4444 {
		t.Fatalf("secrets new priority = %+v err=%v", bundle, err)
	}
	// 新表缺失时回退旧表。
	if _, err := db.Write().ExecContext(ctx,
		"DELETE FROM account_credentials WHERE provider = 'trae' AND account_id = ? AND kind IN ('access_token', 'refresh_token')", rec.ID); err != nil {
		t.Fatalf("delete new credentials: %v", err)
	}
	bundle, err = st.Secrets(ctx, rec.ID)
	if err != nil || bundle.Token != "legacy" || bundle.RefreshToken != "legacy-ref" || bundle.TokenExpiresAt != 999 || bundle.RefreshExpiresAt != 888 {
		t.Fatalf("secrets fallback = %+v err=%v", bundle, err)
	}

	if err := st.BindConversationAccount(ctx, "conv-storage", rec.ID, 0); err != nil {
		t.Fatalf("bind conversation: %v", err)
	}
	var oldID, newID string
	if err := db.Read().QueryRowContext(ctx,
		"SELECT account_id FROM conversation_accounts WHERE conversation_key = ?", "conv-storage").Scan(&oldID); err != nil || oldID != rec.ID {
		t.Fatalf("old affinity = %q err=%v", oldID, err)
	}
	if err := db.Read().QueryRowContext(ctx,
		"SELECT account_id FROM conversation_affinity WHERE provider = 'trae' AND conversation_key = ?", "conv-storage").Scan(&newID); err != nil || newID != rec.ID {
		t.Fatalf("new affinity = %q err=%v", newID, err)
	}
	if got := st.ConversationAccount(ctx, "conv-storage", 0); got != rec.ID {
		t.Fatalf("ConversationAccount = %q", got)
	}
	if id, _, ok := st.ConversationAffinity(ctx, "conv-storage"); !ok || id != rec.ID {
		t.Fatalf("ConversationAffinity = %q ok=%v", id, ok)
	}
	if _, err := db.Write().ExecContext(ctx, "DELETE FROM conversation_accounts WHERE conversation_key = ?", "conv-storage"); err != nil {
		t.Fatalf("delete old affinity: %v", err)
	}
	if got := st.ConversationAccount(ctx, "conv-storage", 0); got != rec.ID {
		t.Fatalf("ConversationAccount new-only = %q", got)
	}
	if _, err := db.Write().ExecContext(ctx, "DELETE FROM conversation_affinity WHERE provider = 'trae' AND conversation_key = ?", "conv-storage"); err != nil {
		t.Fatalf("delete new affinity: %v", err)
	}
	if _, err := db.Write().ExecContext(ctx,
		"INSERT INTO conversation_accounts(conversation_key, account_id, updated_at) VALUES(?,?,?)", "conv-storage", rec.ID, 1); err != nil {
		t.Fatalf("insert old affinity: %v", err)
	}
	if got := st.ConversationAccount(ctx, "conv-storage", 0); got != rec.ID {
		t.Fatalf("ConversationAccount old fallback = %q", got)
	}
	if id, _, ok := st.ConversationAffinity(ctx, "conv-storage"); !ok || id != rec.ID {
		t.Fatalf("ConversationAffinity old fallback = %q ok=%v", id, ok)
	}

	if err := st.BindConversationAccount(ctx, "conv-storage", rec.ID, 0); err != nil {
		t.Fatalf("rebind conversation: %v", err)
	}
	if err := st.Delete(ctx, rec.ID, "tester"); err != nil {
		t.Fatalf("delete account: %v", err)
	}
	var n int
	if err := db.Read().QueryRowContext(ctx,
		"SELECT (SELECT COUNT(*) FROM account_credentials WHERE provider = 'trae' AND account_id = ?) + (SELECT COUNT(*) FROM conversation_affinity WHERE provider = 'trae' AND account_id = ?)",
		rec.ID, rec.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("new tables rows after delete = %d err=%v", n, err)
	}
}

func TestPickAffinityHonorsConcurrencyLimit(t *testing.T) {
	st := round4Store(t)
	st.SetDefaultConcurrency(3)
	router := NewRouter(st, RouterOptions{DefaultConcurrency: 3})
	defer router.Close()
	ctx := context.Background()
	a1, _, err := st.AddManual(ctx, ManualAccount{UserID: "user-aff-1", Token: "tok-aff-1"})
	if err != nil {
		t.Fatalf("add a1: %v", err)
	}
	a2, _, err := st.AddManual(ctx, ManualAccount{UserID: "user-aff-2", Token: "tok-aff-2"})
	if err != nil {
		t.Fatalf("add a2: %v", err)
	}
	router.BindConversation(ctx, "conv-aff", a1.ID)
	policy := model.PickPolicy{ConversationKey: "conv-aff", Model: "ide-m"}

	router.Acquire(ctx, a1.ID)
	router.Acquire(ctx, a1.ID)
	rec, err := router.Pick(ctx, policy)
	if err != nil || rec.ID != a1.ID {
		t.Fatalf("sticky with capacity = %+v err=%v, want %s", rec, err, a1.ID)
	}

	router.Acquire(ctx, a1.ID)
	rec, err = router.Pick(ctx, policy)
	if err != nil || rec.ID != a2.ID {
		t.Fatalf("sticky at capacity = %+v err=%v, want overflow to %s", rec, err, a2.ID)
	}

	router.Release(ctx, a1.ID)
	rec, err = router.Pick(ctx, policy)
	if err != nil || rec.ID != a1.ID {
		t.Fatalf("sticky after capacity frees = %+v err=%v, want %s", rec, err, a1.ID)
	}

	router.Release(ctx, a1.ID)
	router.Release(ctx, a1.ID)
}
