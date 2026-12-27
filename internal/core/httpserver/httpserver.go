package httpserver

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/admin"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/features"
	"github.com/many-mouth/many-mouth/internal/core/fingerprint"
	"github.com/many-mouth/many-mouth/internal/core/gateway"
	"github.com/many-mouth/many-mouth/internal/core/provider"
	"github.com/many-mouth/many-mouth/internal/core/runtime"
	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/store"
	adminweb "github.com/many-mouth/many-mouth/web/admin"
)

// Options 是构造 HTTP 服务所需的依赖。
type Options struct {
	Config   *config.Config
	DB       *store.DB
	Registry *provider.Registry
	Runtime  *runtime.Info
}

// Server 封装 HTTP 监听、路由与优雅关闭。
type Server struct {
	cfg     *config.Config
	db      *store.DB
	info    *runtime.Info
	gateway *gateway.Gateway
	admin   *admin.Admin
	handler http.Handler
	server  *http.Server
	assets  fs.FS

	activeRequests atomic.Int64
	// 管理后台静态资源是不可变的嵌入文件，gzip 结果按文件名缓存一次复用。
	gzipCache sync.Map // map[string][]byte
}

// New 构造 HTTP 服务。
func New(opts Options) (*Server, error) {
	if opts.Config == nil {
		return nil, fmt.Errorf("config is required")
	}
	info := opts.Runtime
	if info == nil {
		info = runtime.NewInfo()
	}
	gw := gateway.New(opts.Config, opts.DB, opts.Registry, info)
	adm := admin.New(opts.Config, opts.DB, opts.Registry, info)
	adm.BootstrapAdmin()

	var assets fs.FS = adminweb.FS
	if sub, err := fs.Sub(adminweb.FS, "dist"); err == nil {
		assets = sub
	}
	s := &Server{
		cfg:     opts.Config,
		db:      opts.DB,
		info:    info,
		gateway: gw,
		admin:   adm,
		assets:  assets,
	}

	mux := http.NewServeMux()
	gw.Routes(mux)
	adm.Routes(mux)
	mux.HandleFunc("/metrics", s.handleMetrics)
	mux.HandleFunc("/admin", s.serveAdmin)
	mux.HandleFunc("/admin/", s.serveAdmin)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "/admin", http.StatusFound)
	})

	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			s.handleHealthz(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
	s.handler = s.trackInflight(s.recoverMiddleware(s.requestIDMiddleware(s.securityHeadersMiddleware(s.bodyLimitMiddleware(root)))))
	addr := fmt.Sprintf("%s:%d", opts.Config.Host, opts.Config.Port)
	s.server = &http.Server{
		Addr:              addr,
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       120 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	return s, nil
}

// Handler 返回完整中间件包装后的处理器。
func (s *Server) Handler() http.Handler { return s.handler }

// Listen 同步绑定端口，便于启动流程确认监听成功后再提交更新标记。
func (s *Server) Listen() (net.Listener, error) {
	return net.Listen("tcp", s.server.Addr)
}

// Serve 在已绑定的监听器上提供 HTTP 服务。
func (s *Server) Serve(listener net.Listener) error {
	log.Printf("many-mouth listening on %s", s.server.Addr)
	err := s.server.Serve(listener)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

// ListenAndServe 启动 HTTP 监听。
func (s *Server) ListenAndServe() error {
	listener, err := s.Listen()
	if err != nil {
		return err
	}
	return s.Serve(listener)
}

const residualHandlerGrace = 500 * time.Millisecond

// Shutdown 优雅关闭 HTTP 服务，并刷新网关待落库的用量记录。
func (s *Server) Shutdown(ctx context.Context) error {
	err := s.server.Shutdown(ctx)
	if err != nil {
		// 优雅关闭超时/失败时强制断开残留连接，避免进程卡死。
		if closeErr := s.server.Close(); closeErr != nil {
			log.Printf("http server force close failed: %v", closeErr)
		}
		// 给已被强制断开的残留 handler 一个很短的收尾窗口，
		// 减少其在 Gateway.Close 之后继续写库的窗口。
		s.waitResidualHandlers(residualHandlerGrace)
	}
	if s.gateway != nil {
		s.gateway.Close()
	}
	return err
}

func (s *Server) trackInflight(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.activeRequests.Add(1)
		defer s.activeRequests.Add(-1)
		next.ServeHTTP(w, r)
	})
}

func (s *Server) waitResidualHandlers(grace time.Duration) {
	if s == nil || grace <= 0 {
		return
	}
	deadline := time.Now().Add(grace)
	for s.activeRequests.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := s.activeRequests.Load(); n > 0 {
		log.Printf("http server: %d handler(s) still running after force close", n)
	}
}

// Addr 返回监听地址。
func (s *Server) Addr() string { return s.server.Addr }

// SyncSettings 重新应用数据库里变更过的持久化设置，并每秒刷新别名/指纹缓存。
func (s *Server) SyncSettings(ctx context.Context) {
	if s == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if s.admin != nil {
		s.admin.SyncPersistedSettings(ctx)
	}
	features.Refresh(ctx)
	fingerprint.Refresh(ctx)
}

func (s *Server) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("panic recovered: %v\n%s", rec, debug.Stack())
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"detail": "internal server error"})
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 内部请求 ID 每次生成新值，不采用客户端传入的 X-Request-Id。
		buf := make([]byte, 16)
		_, _ = rand.Read(buf)
		requestID := "req_" + hex.EncodeToString(buf)
		w.Header().Set("X-Request-Id", requestID)
		next.ServeHTTP(w, r)
	})
}

func (s *Server) securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		path := r.URL.Path
		if strings.HasPrefix(path, "/admin/assets/") {
			h.Set("Cache-Control", "public, max-age=31536000, immutable")
		} else if strings.HasPrefix(path, "/admin") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) bodyLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := int64(0)
		if s.cfg != nil {
			limit = s.cfg.MaxRequestBytes
		}
		if limit > 0 && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch) {
			if raw := r.Header.Get("Content-Length"); raw != "" {
				size, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
				if err != nil {
					w.Header().Set("Content-Type", "application/json; charset=utf-8")
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{"detail": "invalid content-length"})
					return
				}
				if size > limit {
					w.Header().Set("Content-Type", "application/json; charset=utf-8")
					w.WriteHeader(http.StatusRequestEntityTooLarge)
					_ = json.NewEncoder(w).Encode(map[string]any{"detail": "request body too large"})
					return
				}
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	trust := false
	if s.cfg != nil {
		trust = s.cfg.TrustProxy
	}
	if !isLocalIP(security.ClientIP(r, trust)) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"detail": "not found"})
		return
	}
	var total, active int64
	if s.db != nil && s.db.Read() != nil {
		_ = s.db.Read().QueryRow("SELECT COUNT(*) FROM accounts").Scan(&total)
		_ = s.db.Read().QueryRow("SELECT COUNT(*) FROM accounts WHERE status = 'active'").Scan(&active)
	}
	mode := "自适应"
	if s.cfg != nil && s.cfg.GlobalIDE {
		mode = "IDE / SOLO"
	}
	version := "1.8.1"
	if s.info != nil && s.info.Version != "" {
		version = s.info.Version
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok": true, "version": version, "accounts": total, "active": active,
		"mode": mode, "time": time.Now().Unix(),
	})
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	trust := false
	if s.cfg != nil {
		trust = s.cfg.TrustProxy
	}
	ip := security.ClientIP(r, trust)
	if !isLocalIP(ip) {
		http.NotFound(w, r)
		return
	}
	accounts, active := int64(0), int64(0)
	var requests, errorsCount, totalTokens int64
	if s.db != nil && s.db.Read() != nil {
		_ = s.db.Read().QueryRow("SELECT COUNT(*) FROM accounts").Scan(&accounts)
		_ = s.db.Read().QueryRow("SELECT COUNT(*) FROM accounts WHERE status = 'active'").Scan(&active)
		since := time.Now().Unix() - config.SecondsPerDay
		// 读每日汇总而不是调用日志，避免 usage_events 只保留最近 200000 条导致少计。
		_ = s.db.Read().QueryRow(
			"SELECT COALESCE(SUM(requests), 0), COALESCE(SUM(errors), 0), COALESCE(SUM(total_tokens), 0) "+
				"FROM usage_daily WHERE day >= date(?, 'unixepoch', 'localtime')", since).Scan(&requests, &errorsCount, &totalTokens)
	}
	lines := []string{
		"# HELP trae_mouth_accounts Total account count",
		"# TYPE trae_mouth_accounts gauge",
		fmt.Sprintf("trae_mouth_accounts %d", accounts),
		"# HELP trae_mouth_active_accounts Active account count",
		"# TYPE trae_mouth_active_accounts gauge",
		fmt.Sprintf("trae_mouth_active_accounts %d", active),
		"# HELP trae_mouth_requests_24h Requests in the last 24 hours",
		"# TYPE trae_mouth_requests_24h gauge",
		fmt.Sprintf("trae_mouth_requests_24h %d", requests),
		"# HELP trae_mouth_errors_24h Error requests in the last 24 hours",
		"# TYPE trae_mouth_errors_24h gauge",
		fmt.Sprintf("trae_mouth_errors_24h %d", errorsCount),
		"# HELP trae_mouth_tokens_24h Total tokens in the last 24 hours",
		"# TYPE trae_mouth_tokens_24h gauge",
		fmt.Sprintf("trae_mouth_tokens_24h %d", totalTokens),
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(strings.Join(lines, "\n") + "\n"))
}

func isLocalIP(ip string) bool {
	ip = strings.TrimSpace(ip)
	if ip == "localhost" {
		return true
	}
	parsed := net.ParseIP(ip)
	return parsed != nil && parsed.IsLoopback()
}

const fallbackLogoSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><rect width="64" height="64" rx="14" fill="#111827"/><text x="32" y="41" font-family="Arial,sans-serif" font-size="28" font-weight="700" text-anchor="middle" fill="#fff">MM</text></svg>`

func (s *Server) serveStaticAsset(w http.ResponseWriter, r *http.Request, name string, data []byte, ctype string) {
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Vary", "Accept-Encoding")
	if len(data) >= 512 && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		h.Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
		if cached, ok := s.gzipCache.Load(name); ok {
			_, _ = w.Write(cached.([]byte))
			return
		}
		var buf bytes.Buffer
		zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		if err == nil {
			_, err = zw.Write(data)
			if closeErr := zw.Close(); err == nil {
				err = closeErr
			}
			if err == nil {
				compressed := buf.Bytes()
				s.gzipCache.Store(name, compressed)
				_, _ = w.Write(compressed)
				return
			}
		}
		// 压缩失败时退回原始内容（已写头，仍保持可用性）
		_, _ = w.Write(data)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) serveAdmin(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == "/admin" || path == "/admin/" {
		s.serveAdminIndex(w)
		return
	}
	if strings.HasPrefix(path, "/admin/api/") {
		http.NotFound(w, r)
		return
	}
	if path == "/admin/logo.svg" || path == "/admin/logo-xhx.svg" || path == "/admin/logo-buddy.svg" {
		name := strings.TrimPrefix(path, "/admin/")
		data, err := fs.ReadFile(s.assets, name)
		if err != nil {
			if name != "logo.svg" {
				http.NotFound(w, r)
				return
			}
			data = []byte(fallbackLogoSVG)
		}
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}
	if strings.HasPrefix(path, "/admin/assets/") {
		name := strings.TrimPrefix(path, "/admin/")
		data, err := fs.ReadFile(s.assets, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		ctype := mime.TypeByExtension(filepath.Ext(name))
		if ctype == "" {
			ctype = http.DetectContentType(data)
		}
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		s.serveStaticAsset(w, r, name, data, ctype)
		return
	}
	if strings.HasPrefix(path, "/admin/vendor/") {
		name := strings.TrimPrefix(path, "/admin/")
		data, err := fs.ReadFile(s.assets, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		ctype := mime.TypeByExtension(filepath.Ext(name))
		if ctype == "" {
			ctype = http.DetectContentType(data)
		}
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}
	// SPA fallback
	s.serveAdminIndex(w)
}

func (s *Server) serveAdminIndex(w http.ResponseWriter) {
	data, err := fs.ReadFile(s.assets, "index.html")
	if err != nil {
		http.Error(w, "admin web not built", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
