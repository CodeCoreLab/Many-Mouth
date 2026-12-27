package maintenance

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
)

func TestRunCatalogsReportsRunningAndProgress(t *testing.T) {
	db := newMaintTestDB(t)
	accounts, _ := addMaintAccount(t, db, "user-cat")
	block := make(chan struct{})
	release := make(chan struct{})
	m := NewAccountMaintenance(nil, db, accounts, nil, nil)
	m.CatalogRefresh = func(ctx context.Context, record *account.AccountRecord, force bool) (map[string]any, error) {
		close(block)
		<-release
		return map[string]any{"model_count": 1}, nil
	}
	done := make(chan map[string]any, 1)
	go func() { done <- m.Run(context.Background(), "catalogs", "manual", nil) }()
	select {
	case <-block:
	case <-time.After(2 * time.Second):
		t.Fatal("catalog refresh did not start")
	}
	st := m.Status(context.Background())
	running, _ := st["running"].(map[string]bool)
	if !running["catalogs"] {
		t.Fatalf("status running = %#v, want catalogs running", running)
	}
	progress, _ := st["progress"].(map[string]int)
	if _, ok := progress["catalogs"]; !ok {
		t.Fatalf("status progress = %#v, want catalogs entry", progress)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("catalog refresh did not finish")
	}
	st = m.Status(context.Background())
	running, _ = st["running"].(map[string]bool)
	if running["catalogs"] {
		t.Fatalf("status running = %#v after finish, want catalogs idle", running)
	}
}

func TestStartManualExposesManualRunning(t *testing.T) {
	db := newMaintTestDB(t)
	accounts, _ := addMaintAccount(t, db, "user-manual")
	block := make(chan struct{})
	release := make(chan struct{})
	m := NewAccountMaintenance(nil, db, accounts, nil, nil)
	m.CatalogRefresh = func(ctx context.Context, record *account.AccountRecord, force bool) (map[string]any, error) {
		close(block)
		<-release
		return map[string]any{"model_count": 1}, nil
	}
	if !m.StartManual(context.Background(), "catalogs", false, nil) {
		t.Fatal("StartManual returned false")
	}
	select {
	case <-block:
	case <-time.After(2 * time.Second):
		t.Fatal("manual job did not start")
	}
	st := m.Status(context.Background())
	running, _ := st["running"].(map[string]bool)
	if !running["catalogs"] {
		t.Fatalf("status running = %#v, want catalogs running", running)
	}
	progress, _ := st["progress"].(map[string]int)
	if _, ok := progress["catalogs"]; !ok {
		t.Fatalf("status progress = %#v, want catalogs entry", progress)
	}
	if m.StartManual(context.Background(), "catalogs", false, nil) {
		t.Fatal("duplicate StartManual should be rejected while running")
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st = m.Status(context.Background())
		running, _ = st["running"].(map[string]bool)
		if !running["catalogs"] {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("manual job did not clear running state")
}

func TestAccountJobProgressIncrements(t *testing.T) {
	db := newMaintTestDB(t)
	accounts, _ := addMaintAccount(t, db, "user-p1")
	_, _ = addMaintAccount(t, db, "user-p2")
	var hits atomic.Int32
	secondStarted := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 2 {
			close(secondStarted)
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Result":{"ScreenName":"user"}}`))
	}))
	defer server.Close()
	cfg := &config.Config{TraeAuthHost: server.URL}
	m := NewAccountMaintenance(cfg, db, accounts, nil, server.Client())
	done := make(chan map[string]any, 1)
	go func() { done <- m.Run(context.Background(), "keepalive", "manual", nil) }()
	select {
	case <-secondStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("second account request did not start")
	}
	st := m.Status(context.Background())
	progress, _ := st["progress"].(map[string]int)
	if progress["keepalive"] != 1 {
		t.Fatalf("keepalive progress = %#v, want done=1", progress)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("keepalive job did not finish")
	}
}
