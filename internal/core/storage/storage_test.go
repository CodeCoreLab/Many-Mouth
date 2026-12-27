package storage

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/store"
)

type fakeCipher struct{}

func (fakeCipher) Encrypt(plaintext string) (string, error) { return "enc:" + plaintext, nil }
func (fakeCipher) Decrypt(blob string) (string, error) {
	if !strings.HasPrefix(blob, "enc:") {
		return "", errBadCipher
	}
	return strings.TrimPrefix(blob, "enc:"), nil
}

var errBadCipher = &cipherError{}

type cipherError struct{}

func (*cipherError) Error() string { return "bad cipher" }

func testDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestCredentialStoreEncryptsAndManagesKinds(t *testing.T) {
	db := testDB(t)
	cs := NewCredentialStore(db, fakeCipher{})
	ctx := context.Background()
	if err := cs.Save(ctx, "xhx", "u1", CredentialAccessToken, "tok-1", 123); err != nil {
		t.Fatal(err)
	}
	if err := cs.Save(ctx, "xhx", "u1", CredentialRefreshToken, "ref-1", 0); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := db.Read().QueryRow("SELECT secret_enc FROM account_credentials WHERE provider='xhx' AND account_id='u1' AND kind='access_token'").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == "tok-1" || !strings.HasPrefix(stored, "enc:") {
		t.Fatalf("credential should be encrypted at rest, got %q", stored)
	}
	secret, exp, ok, err := cs.Load(ctx, "xhx", "u1", CredentialAccessToken)
	if err != nil || !ok || secret != "tok-1" || exp != 123 {
		t.Fatalf("Load = %q %d %v %v", secret, exp, ok, err)
	}
	all, err := cs.LoadAll(ctx, "xhx", "u1")
	if err != nil || len(all) != 2 || all[CredentialRefreshToken].Secret != "ref-1" {
		t.Fatalf("LoadAll = %+v %v", all, err)
	}
	// 空值等同删除
	if err := cs.Save(ctx, "xhx", "u1", CredentialAccessToken, "", 0); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := cs.Load(ctx, "xhx", "u1", CredentialAccessToken); ok {
		t.Fatal("empty save should delete credential")
	}
	if err := cs.DeleteAccount(ctx, "xhx", "u1"); err != nil {
		t.Fatal(err)
	}
	if all, _ := cs.LoadAll(ctx, "xhx", "u1"); len(all) != 0 {
		t.Fatalf("DeleteAccount left %+v", all)
	}
	// 不同 provider 互相隔离
	if err := cs.Save(ctx, "trae", "u1", CredentialAccessToken, "trae-tok", 0); err != nil {
		t.Fatal(err)
	}
	if secret, _, ok, _ := cs.Load(ctx, "trae", "u1", CredentialAccessToken); !ok || secret != "trae-tok" {
		t.Fatal("provider isolation broken")
	}
}

func TestAffinityStoreProviderIsolationAndPurge(t *testing.T) {
	db := testDB(t)
	af := NewAffinityStore(db)
	ctx := context.Background()
	if err := af.Bind(ctx, "trae", "conv-1", "acc-1", 0); err != nil {
		t.Fatal(err)
	}
	if err := af.Bind(ctx, "xhx", "conv-1", "acc-x", 0); err != nil {
		t.Fatal(err)
	}
	if id, _, ok := af.Get(ctx, "trae", "conv-1"); !ok || id != "acc-1" {
		t.Fatalf("trae affinity = %q %v", id, ok)
	}
	if id, _, ok := af.Get(ctx, "xhx", "conv-1"); !ok || id != "acc-x" {
		t.Fatalf("xhx affinity = %q %v", id, ok)
	}
	if n := af.Count(ctx, "trae", time.Now().Unix()-60); n != 1 {
		t.Fatalf("trae count = %d", n)
	}
	if n := af.Count(ctx, "", 0); n != 2 {
		t.Fatalf("all count = %d", n)
	}
	// 过期清理只影响对应 provider
	if _, err := db.Write().Exec("UPDATE conversation_affinity SET updated_at = ? WHERE provider='trae' AND conversation_key='conv-1'", time.Now().Unix()-100); err != nil {
		t.Fatal(err)
	}
	if err := af.Bind(ctx, "trae", "conv-2", "acc-2", time.Now().Unix()-50); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := af.Get(ctx, "trae", "conv-1"); ok {
		t.Fatal("stale affinity should be purged")
	}
	if id, _, ok := af.Get(ctx, "xhx", "conv-1"); !ok || id != "acc-x" {
		t.Fatal("xhx affinity should not be purged")
	}
	if err := af.Unbind(ctx, "trae", "conv-2"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := af.Get(ctx, "trae", "conv-2"); ok {
		t.Fatal("unbind failed")
	}
}

func TestCatalogStoreRoundTrip(t *testing.T) {
	db := testDB(t)
	cs := NewCatalogStore(db)
	ctx := context.Background()
	if _, _, ok, err := cs.Load(ctx, "xhx"); err != nil || ok {
		t.Fatalf("missing catalog = ok:%v err:%v", ok, err)
	}
	if err := cs.Save(ctx, "xhx", `[{"name":"m"}]`, 100); err != nil {
		t.Fatal(err)
	}
	if err := cs.Save(ctx, "xhx", `[{"name":"m2"}]`, 200); err != nil {
		t.Fatal(err)
	}
	payload, fetched, ok, err := cs.Load(ctx, "xhx")
	if err != nil || !ok || payload != `[{"name":"m2"}]` || fetched != 200 {
		t.Fatalf("Load = %q %d %v %v", payload, fetched, ok, err)
	}
}
