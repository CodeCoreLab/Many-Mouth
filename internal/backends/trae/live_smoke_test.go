package trae

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

// TestTraeLiveSmoke 是单账号真实接口冒烟测试，默认跳过；显式开启：
// TRAE_LIVE_SMOKE=1 go test ./internal/backends/trae -run TestTraeLiveSmoke -v
// 可选：TRAE_LIVE_SMOKE_ROOT 指定根目录，TRAE_LIVE_SMOKE_ACCOUNT_ID 指定账号。
func TestTraeLiveSmoke(t *testing.T) {
	if os.Getenv("TRAE_LIVE_SMOKE") != "1" {
		t.Skip("set TRAE_LIVE_SMOKE=1 to run single-account live smoke")
	}
	root := os.Getenv("TRAE_LIVE_SMOKE_ROOT")
	if root == "" {
		root = filepath.Join("..", "..", "..")
	}
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	db, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()
	box, err := security.NewSecretBox(cfg.MasterKey)
	if err != nil {
		t.Fatalf("secret box: %v", err)
	}
	st := account.NewStore(db, box, cfg.DefaultConcurrency)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	records, err := st.List(ctx)
	if err != nil {
		t.Fatalf("list accounts: %v", err)
	}
	wantID := os.Getenv("TRAE_LIVE_SMOKE_ACCOUNT_ID")
	var rec *account.AccountRecord
	var secrets account.TokenBundle
	for i := range records {
		item := &records[i]
		if wantID != "" && item.ID != wantID {
			continue
		}
		if wantID == "" && item.Status != account.StatusActive {
			continue
		}
		bundle, err := st.Secrets(ctx, item.ID)
		if err != nil || bundle.Token == "" {
			continue
		}
		rec, secrets = item, bundle
		break
	}
	if rec == nil {
		t.Fatalf("no usable account found (set TRAE_LIVE_SMOKE_ACCOUNT_ID to pick one)")
	}

	profile := cfg.TraeProfile()
	ep := upstream.EndpointsFromConfig(cfg)
	client := upstream.NewHTTPClient()
	host := rec.Host
	if host == "" {
		host = profile.AuthHost
	}
	login, err := account.CheckLogin(ctx, secrets.Token, account.LoginCheckOptions{
		Host: host, IDEVersion: profile.IDEVersion, HTTPClient: client,
	})
	if err != nil {
		t.Fatalf("CheckLogin: %v", err)
	}
	if !login.Valid {
		t.Fatalf("CheckLogin invalid: code=%s message=%s", login.ErrorCode, login.Message)
	}
	t.Logf("account=%s CheckLogin=ok", rec.ID)

	opts := upstream.ActivityOptions{
		AuthHost: profile.AuthHost, UsageAPIHost: profile.UsageAPIHost, IDEVersion: profile.IDEVersion,
	}
	info := upstream.UserInfo(ctx, client, opts, secrets.Token)
	if !info.OK {
		t.Fatalf("GetUserInfo failed: status=%d message=%s", info.Status, info.Message)
	}
	t.Logf("GetUserInfo=ok")

	names, err := upstream.WebModelNames(ctx, client, cfg, ep, secrets.Token, rec.UserID)
	if err != nil {
		t.Fatalf("models: %v", err)
	}
	if len(names) == 0 {
		t.Fatalf("models: empty list")
	}
	t.Logf("models=%d", len(names))

	device, _ := st.Device(ctx, rec.ID)
	if device == nil {
		dev := account.NormalizeDevice(nil, profile.LoginAppVersion, profile.IDEVersion, profile.IDEVersionCode)
		device = &dev
	}
	identity := rec.UserID
	if identity == "" {
		identity = rec.ID
	}
	checkin := upstream.CheckinStatus(ctx, client, opts, secrets.Token, identity, 0, device)
	if !checkin.OK {
		t.Fatalf("CheckinStatus failed: status=%d code=%v message=%s", checkin.Status, checkin.Code, checkin.Message)
	}
	t.Logf("CheckinStatus=ok rate_limited=%v", checkin.RateLimited)
}
