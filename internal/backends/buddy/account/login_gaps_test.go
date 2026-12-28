package account

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// TestFetchAccountPrimaryAndLegacyFallback 覆盖账号级登录优先走 /v2/plugin/account，失败时回退旧 /login/account。
func TestFetchAccountPrimaryAndLegacyFallback(t *testing.T) {
	t.Run("primary", func(t *testing.T) {
		var mu sync.Mutex
		var paths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.URL.RequestURI())
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v2/plugin/account" {
				fmt.Fprint(w, `{"data":{"uid":"u-1","uin":"100","nickname":"tester","type":"enterprise","enterpriseId":"ent-1","departmentFullName":"Platform","idSource":"sso","authMethod":"sso"}}`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"code":404,"msg":"not found"}`)
		}))
		t.Cleanup(srv.Close)
		c := NewClient(Config{Endpoint: srv.URL}, srv.Client())
		acct, pending, err := c.FetchAccount(context.Background(), "st-1", "AT-fake", "")
		if err != nil || pending || acct.UID != "u-1" || acct.DepartmentFullName != "Platform" ||
			acct.IDSource != "sso" || acct.AuthMethod != "sso" || acct.EnterpriseID != "ent-1" {
			t.Fatalf("FetchAccount primary: acct=%+v pending=%v err=%v", acct, pending, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(paths) != 1 || paths[0] != "/v2/plugin/account" {
			t.Fatalf("primary path must be used without legacy fallback, got %v", paths)
		}
	})

	t.Run("legacy_fallback", func(t *testing.T) {
		var mu sync.Mutex
		var paths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.URL.Path)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v2/plugin/login/account" {
				fmt.Fprint(w, `{"data":{"uid":"u-legacy","nickname":"legacy"}}`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"code":404,"msg":"not found"}`)
		}))
		t.Cleanup(srv.Close)
		c := NewClient(Config{Endpoint: srv.URL}, srv.Client())
		acct, pending, err := c.FetchAccount(context.Background(), "st-1", "AT-fake", "")
		if err != nil || pending || acct.UID != "u-legacy" {
			t.Fatalf("FetchAccount fallback: acct=%+v pending=%v err=%v", acct, pending, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(paths) != 2 || paths[0] != "/v2/plugin/account" || paths[1] != "/v2/plugin/login/account" {
			t.Fatalf("want primary then legacy fallback, got %v", paths)
		}
	})
}

// TestLoginPersistsIdentityProfileFields 覆盖登录落盘时保存部门 / 身份来源 / 认证方式，供官方身份头使用。
func TestLoginPersistsIdentityProfileFields(t *testing.T) {
	srv, fake := newFakeUpstream(t)
	fake.set("/v2/plugin/account", http.StatusOK,
		`{"data":{"uid":"u-1","uin":"10001","nickname":"tester","type":"enterprise","enterpriseId":"ent-1",`+
			`"departmentFullName":"Engineering","idSource":"sso","authMethod":"sso"}}`)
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
	rec, err := st.Get(context.Background(), "u-1")
	if err != nil || rec == nil {
		t.Fatalf("get account: %+v err=%v", rec, err)
	}
	if rec.EnterpriseID != "ent-1" || rec.DepartmentFullName != "Engineering" || rec.IDSource != "sso" || rec.AuthMethod != "sso" {
		t.Fatalf("identity profile fields were not persisted: %+v", rec)
	}
}

// TestLoginAssignsSelectedPool 覆盖登录时选定号池：会话记录号池，登录成功后账号进该池。
func TestLoginAssignsSelectedPool(t *testing.T) {
	srv, fake := newFakeUpstream(t)
	fake.set("/v2/plugin/account", http.StatusOK,
		`{"data":{"uid":"u-pool","uin":"10002","nickname":"pooled"}}`)
	st := newTestStore(t)
	svc := newTestService(t, srv, st)

	sess, err := svc.Start(context.Background(), "pool-login-1")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if sess.PoolID != "pool-login-1" {
		t.Fatalf("session pool = %q, want pool-login-1", sess.PoolID)
	}
	waitFor(t, func() bool {
		got, _ := st.Session(context.Background(), sess.State)
		return got != nil && got.Status == SessionDone
	})
	saved, _ := st.Session(context.Background(), sess.State)
	if saved == nil || saved.PoolID != "pool-login-1" {
		t.Fatalf("stored session pool = %+v", saved)
	}
	rec, err := st.Get(context.Background(), "u-pool")
	if err != nil || rec == nil {
		t.Fatalf("get account: %+v err=%v", rec, err)
	}
	if rec.PoolID != "pool-login-1" {
		t.Fatalf("account pool = %q, want pool-login-1", rec.PoolID)
	}
}
