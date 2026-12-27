package store

import (
	"context"
	"testing"
)

func TestMigrateProviderStorageCopiesLegacyRows(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	// 插入旧表数据
	stmts := []string{
		`INSERT INTO accounts(id,user_id,created_at,updated_at) VALUES('a1','u1',1,1)`,
		`INSERT INTO account_secrets(account_id,token_enc,refresh_token_enc,token_expires_at,refresh_expires_at,updated_at) VALUES('a1','v1.tok','v1.ref',111,222,100)`,
		`INSERT INTO account_device_keys(account_id,private_key_enc,created_at) VALUES('a1','v1.key',100)`,
		`INSERT INTO conversation_accounts(conversation_key,account_id,updated_at) VALUES('conv-t','a1',100)`,
		`INSERT INTO xhx_accounts(uid,access_token_enc,refresh_token_enc,password_enc,expires_at,updated_at) VALUES('x1','v1.xa','v1.xr','v1.xp',333,100)`,
		`INSERT INTO xhx_conversation_accounts(conversation_key,uid,updated_at) VALUES('xhx:conv-x','x1',100)`,
		`INSERT INTO xhx_catalog(id,payload,fetched_at) VALUES(1,'[{"name":"m"}]',100)`,
	}
	for _, stmt := range stmts {
		if _, err := db.Write().ExecContext(ctx, stmt); err != nil {
			t.Fatalf("insert legacy: %v (%s)", err, stmt)
		}
	}
	// 再次迁移，触发同步
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	// 再迁移一次验证幂等
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	creds := map[string]string{}
	rows, err := db.Read().QueryContext(ctx, "SELECT provider, account_id, kind, secret_enc, expires_at FROM account_credentials")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var provider, accountID, kind, secret string
		var exp int64
		if err := rows.Scan(&provider, &accountID, &kind, &secret, &exp); err != nil {
			t.Fatal(err)
		}
		creds[provider+"/"+accountID+"/"+kind] = secret
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"trae/a1/access_token":       "v1.tok",
		"trae/a1/refresh_token":      "v1.ref",
		"trae/a1/device_private_key": "v1.key",
		"xhx/x1/access_token":        "v1.xa",
		"xhx/x1/refresh_token":       "v1.xr",
		"xhx/x1/password":            "v1.xp",
	}
	if len(creds) != len(want) {
		t.Fatalf("credentials count=%d %v", len(creds), creds)
	}
	for k, v := range want {
		if creds[k] != v {
			t.Errorf("credential %s = %q, want %q", k, creds[k], v)
		}
	}

	var traeAcc, xhxAcc string
	if err := db.Read().QueryRowContext(ctx, "SELECT account_id FROM conversation_affinity WHERE provider='trae' AND conversation_key='conv-t'").Scan(&traeAcc); err != nil || traeAcc != "a1" {
		t.Fatalf("trae affinity = %q %v", traeAcc, err)
	}
	if err := db.Read().QueryRowContext(ctx, "SELECT account_id FROM conversation_affinity WHERE provider='xhx' AND conversation_key='conv-x'").Scan(&xhxAcc); err != nil || xhxAcc != "x1" {
		t.Fatalf("xhx affinity = %q %v", xhxAcc, err)
	}
	var payload string
	var fetched int64
	if err := db.Read().QueryRowContext(ctx, "SELECT payload, fetched_at FROM provider_catalog WHERE provider='xhx'").Scan(&payload, &fetched); err != nil || payload != `[{"name":"m"}]` || fetched != 100 {
		t.Fatalf("provider catalog = %q %d %v", payload, fetched, err)
	}
}
