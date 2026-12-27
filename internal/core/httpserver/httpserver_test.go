package httpserver

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

func metricsTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func TestMetricsUsesUsageDaily(t *testing.T) {
	db := metricsTestDB(t)
	now := time.Now().Unix()
	today := time.Unix(now, 0).Format("2006-01-02")
	yesterday := time.Unix(now-86400, 0).Format("2006-01-02")
	old := time.Unix(now-3*86400, 0).Format("2006-01-02")
	for _, row := range []struct {
		day      string
		requests int
		errors   int
		tokens   int
	}{
		{today, 10, 1, 500},
		{yesterday, 5, 2, 300},
		{old, 100, 100, 99999},
	} {
		if _, err := db.Write().Exec(
			"INSERT INTO usage_daily(day, requests, errors, total_tokens, updated_at) VALUES(?,?,?,?,?)",
			row.day, row.requests, row.errors, row.tokens, now); err != nil {
			t.Fatal(err)
		}
	}
	// usage_events 的数据不应再被 /metrics 采用。
	if _, err := db.Write().Exec(
		"INSERT INTO usage_events(request_id, status, total_tokens, created_at) VALUES(?,?,?,?)",
		"req_old_metric", 500, 9999, now); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &config.Config{}, db: db}
	req := httptest.NewRequest("GET", "/metrics", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	s.handleMetrics(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"trae_mouth_requests_24h 15",
		"trae_mouth_errors_24h 3",
		"trae_mouth_tokens_24h 800",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q:\n%s", want, body)
		}
	}
}

func TestBodyLimitRejectsInvalidContentLength(t *testing.T) {
	s := &Server{cfg: &config.Config{MaxRequestBytes: 100}}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := s.bodyLimitMiddleware(next)
	cases := []struct {
		name   string
		length string
		want   int
	}{
		{"invalid", "12abc", http.StatusBadRequest},
		{"too large", "101", http.StatusRequestEntityTooLarge},
		{"valid", "10", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{"))
			req.Header.Set("Content-Length", tc.length)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status=%d want=%d body=%s", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want == http.StatusBadRequest && !strings.Contains(rec.Body.String(), "invalid content-length") {
				t.Fatalf("unexpected body: %s", rec.Body.String())
			}
		})
	}
}

func TestShutdownForceClosesWhenGracefulFails(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	defer close(release)
	srv := &Server{}
	srv.server = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		<-release
	})}
	go func() { _ = srv.server.Serve(ln) }()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := srv.Shutdown(ctx); err == nil {
		t.Fatal("expected graceful shutdown timeout error")
	}
	_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	buf := make([]byte, 1)
	if _, err := conn.Read(buf); err != nil {
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			t.Fatal("connection was not force closed after Shutdown error")
		}
	}
}
