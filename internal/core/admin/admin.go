package admin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae"
	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/egress"
	"github.com/many-mouth/many-mouth/internal/core/features"
	"github.com/many-mouth/many-mouth/internal/core/fingerprint"
	"github.com/many-mouth/many-mouth/internal/core/provider"
	"github.com/many-mouth/many-mouth/internal/core/runtime"
	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

const (
	sessionCookie = "tm_session"
	csrfCookie    = "tm_csrf"
	loginLimit    = 5
	loginWindow   = 300 * time.Second
)

// Admin 提供管理台鉴权与全部管理接口。
type Admin struct {
	cfg      *config.Config
	db       *store.DB
	reg      *provider.Registry
	info     *runtime.Info
	box      *security.SecretBox
	trae     *trae.Provider
	backends map[string]http.Handler

	settingsMu       sync.Mutex
	settingsRevision string
}

// New 创建管理台服务。
func New(cfg *config.Config, db *store.DB, reg *provider.Registry, info *runtime.Info) *Admin {
	if info == nil {
		info = runtime.NewInfo()
	}
	a := &Admin{cfg: cfg, db: db, reg: reg, info: info}
	if cfg != nil && len(cfg.MasterKey) == 32 {
		if box, err := security.NewSecretBox(cfg.MasterKey); err == nil {
			a.box = box
		}
	}
	if reg != nil {
		if p, ok := reg.Get("trae"); ok {
			if tp, ok := p.(*trae.Provider); ok {
				a.trae = tp
			}
		}
		a.backends = map[string]http.Handler{}
		deps := adminapi.Deps{DB: db, Cfg: cfg, Box: a.box, Registry: reg, Version: a.version()}
		for _, prov := range reg.List() {
			if prov == nil || prov.ID() == "trae" {
				continue
			}
			if module, ok := prov.(adminapi.Backend); ok {
				a.backends[prov.ID()] = module.AdminHandler(deps)
			}
		}
	}
	ctx := context.Background()
	features.Load(ctx, db)
	egress.Load(ctx, db, a.box)
	fingerprint.Load(ctx, db)
	a.applyPersistedSettings(ctx)
	a.loadGitHubToken()
	a.notifyProvidersConfig()
	if db != nil && db.Read() != nil {
		if rev, _, err := db.GetSetting(ctx, "config:__revision"); err == nil {
			a.settingsRevision = rev
		}
	}
	return a
}

// SyncPersistedSettings 检测持久化配置版本变化并重新应用（多 worker 共享数据库时同步）。
func (a *Admin) SyncPersistedSettings(ctx context.Context) {
	if a == nil || a.db == nil || a.db.Read() == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	rev, _, err := a.db.GetSetting(ctx, "config:__revision")
	if err != nil || rev == a.settingsRevision {
		return
	}
	a.settingsRevision = rev
	a.applyPersistedSettings(ctx)
	a.notifyProvidersConfig()
}

// Routes 注册管理台、公共助手与兼容接口。
func (a *Admin) Routes(mux *http.ServeMux) {
	mux.HandleFunc("/admin/api/", a.serveAPI)
	mux.HandleFunc("/public/accounts/import/check", a.handlePublicImportCheck)
	mux.HandleFunc("/public/accounts/import/oauth", a.handlePublicImportOAuth)
	mux.HandleFunc("/public/accounts/import/storage", a.handlePublicImportStorage)
	mux.HandleFunc("/public/helper/register-device", a.handlePublicRegisterDevice)
	mux.HandleFunc("/public/helper/oneclick.bat", a.handlePublicOneclick)
	mux.HandleFunc("/public/helper/bundle", a.handlePublicBundle)
	mux.HandleFunc("/api/keys", a.handleCompatKeys)
	mux.HandleFunc("/api/keys/", a.handleCompatKeyItem)
}

func (a *Admin) isProviderNamespace(segment string) bool {
	if segment == "trae" {
		return true
	}
	if a == nil {
		return false
	}
	_, ok := a.backends[segment]
	return ok
}

// adminScopedPath 去掉 /admin/api/<provider> 前缀，便于复用通用鉴权规则。
func (a *Admin) adminScopedPath(path string) string {
	rest := strings.TrimPrefix(path, "/admin/api")
	trimmed := strings.TrimPrefix(rest, "/")
	parts := strings.SplitN(trimmed, "/", 2)
	if len(parts) == 2 && a.isProviderNamespace(parts[0]) {
		return "/admin/api/" + parts[1]
	}
	return path
}

func adminSessionOnly(path, method string) bool {
	for _, prefix := range []string{
		"/admin/api/access-tokens",
		"/admin/api/config",
		"/admin/api/keys",
		"/admin/api/update",
		"/admin/api/restart",
		"/admin/api/accounts/import",
		"/admin/api/accounts/export",
		"/admin/api/accounts/manual",
		"/admin/api/accounts/register-devices",
		"/admin/api/pools",
	} {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	if path == "/admin/api/logs" && method == http.MethodDelete {
		return true
	}
	if path == "/admin/api/password" {
		return true
	}
	if path == "/admin/api/settings" && method != http.MethodGet && method != http.MethodHead {
		return true
	}
	if strings.HasPrefix(path, "/admin/api/admin") {
		return true
	}
	if strings.HasPrefix(path, "/admin/api/accounts/") && method == http.MethodDelete {
		return true
	}
	return false
}

func (a *Admin) serveAPI(w http.ResponseWriter, r *http.Request) {
	a.SyncPersistedSettings(r.Context())
	path := strings.TrimSuffix(r.URL.Path, "/")
	if path == "" {
		path = "/"
	}
	public := path == "/admin/api/login" || path == "/admin/api/setup" || path == "/admin/api/status"
	userID := ""
	tokenAuth := false
	if sessionToken := cookieValue(r, sessionCookie); sessionToken != "" {
		userID = a.getSession(sessionToken)
	}
	if userID == "" {
		header := r.Header.Get("Authorization")
		if strings.HasPrefix(strings.ToLower(header), "bearer ") {
			bearer := strings.TrimSpace(header[7:])
			if strings.HasPrefix(bearer, tokenPrefix) {
				record, ok := a.resolveAdminToken(r.Context(), bearer)
				if !ok || !a.adminTokenUsable(record) {
					writeAdminError(w, http.StatusUnauthorized, "login required")
					return
				}
				if record.ServiceBackend != "" {
					rel := strings.TrimPrefix(path, "/admin/api")
					if _, pid, ok := a.providerPath(rel); ok && !strings.EqualFold(pid, record.ServiceBackend) {
						writeAdminError(w, http.StatusForbidden, "token is restricted to "+record.ServiceBackend+" backend")
						return
					}
				}
				a.touchAdminToken(r.Context(), record.ID, a.clientIP(r))
				if record.Scope != "admin" && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
					writeAdminError(w, http.StatusForbidden, "readonly token cannot write")
					return
				}
				if adminSessionOnly(a.adminScopedPath(path), r.Method) {
					writeAdminError(w, http.StatusForbidden, "this endpoint requires an admin session")
					return
				}
				userID = "token:" + record.Name
				tokenAuth = true
			}
		}
	}
	if userID == "" && !public {
		writeAdminError(w, http.StatusUnauthorized, "login required")
		return
	}
	if strings.HasPrefix(path, "/admin/api/") &&
		(r.Method == http.MethodPost || r.Method == http.MethodPatch || r.Method == http.MethodDelete) &&
		path != "/admin/api/login" && path != "/admin/api/setup" && !tokenAuth {
		cookie := cookieValue(r, csrfCookie)
		header := r.Header.Get("X-CSRF-Token")
		if cookie == "" || cookie != header {
			writeAdminError(w, http.StatusForbidden, "CSRF token mismatch")
			return
		}
	}
	r = r.WithContext(adminapi.WithUserID(r.Context(), userID))
	a.dispatchRequest(w, r, path, userID)
}

type adminProviderContextKey struct{}

// providerFromContext 返回上下文中的后端命名空间（未带前缀时为空）。
func providerFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(adminProviderContextKey{}).(string); ok {
		return v
	}
	return ""
}

// providerFromRequest 返回当前请求所属的后端命名空间（未带前缀时为空）。
func providerFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	return providerFromContext(r.Context())
}

// providerScope 返回当前请求后端，缺省按 trae 处理（兼容直接调用 handler 的场景）。
func providerScope(r *http.Request) string {
	if p := providerFromRequest(r); p != "" {
		return p
	}
	return "trae"
}

func isSystemOnlyPath(rest string) bool {
	switch rest {
	case "/status", "/setup", "/login", "/logout", "/me", "/password",
		"/update", "/update/apply", "/update/import", "/update/status", "/update/token",
		"/restart", "/audit", "/instance":
		return true
	}
	return rest == "/access-tokens" || strings.HasPrefix(rest, "/access-tokens/")
}

func (a *Admin) providerPath(rel string) (rest, id string, ok bool) {
	trimmed := strings.TrimPrefix(rel, "/")
	if trimmed == "" {
		return "", "", false
	}
	parts := strings.SplitN(trimmed, "/", 2)
	pid := parts[0]
	if !a.isProviderNamespace(pid) {
		return "", "", false
	}
	rest = "/"
	if len(parts) == 2 && parts[1] != "" {
		rest = "/" + parts[1]
	}
	return rest, pid, true
}

func (a *Admin) dispatchRequest(w http.ResponseWriter, r *http.Request, path, userID string) {
	rel := strings.TrimPrefix(path, "/admin/api")
	if rel == "" {
		rel = "/"
	}
	if rest, id, ok := a.providerPath(rel); ok {
		scoped := r.WithContext(context.WithValue(r.Context(), adminProviderContextKey{}, id))
		// 请求指纹清洗配置按后端命名空间提供，三端共用同一套接口。
		if rest == "/features/fingerprint-rules" {
			a.handleFingerprintRules(w, scoped, userID)
			return
		}
		if id == "trae" {
			if isSystemOnlyPath(rest) {
				writeAdminError(w, http.StatusNotFound, "not found")
				return
			}
			a.dispatch(w, scoped, "/admin/api"+rest, userID)
			return
		}
		if rest == "/keys" || strings.HasPrefix(rest, "/keys/") {
			a.dispatchProviderKeys(w, scoped, rest, userID)
			return
		}
		handler := a.backends[id]
		if handler == nil {
			writeAdminError(w, http.StatusNotFound, "backend admin api unavailable")
			return
		}
		r2 := r.Clone(scoped.Context())
		r2.URL.Path = rest
		handler.ServeHTTP(w, r2)
		return
	}
	a.dispatchSystem(w, r, "/admin/api"+rel, userID)
}

// dispatchSystem 只处理不归属任何后端的系统级接口。
func (a *Admin) dispatchSystem(w http.ResponseWriter, r *http.Request, path, userID string) {
	rel := strings.TrimPrefix(path, "/admin/api")
	if rel == "" {
		rel = "/"
	}
	switch rel {
	case "/status":
		a.handleStatus(w, r)
		return
	case "/setup":
		a.handleSetup(w, r)
		return
	case "/login":
		a.handleLogin(w, r)
		return
	case "/logout":
		a.handleLogout(w, r, userID)
		return
	case "/me":
		a.handleMe(w, r, userID)
		return
	case "/password":
		a.handlePassword(w, r, userID)
		return
	case "/update":
		a.handleUpdate(w, r)
		return
	case "/update/apply":
		a.handleUpdateApply(w, r)
		return
	case "/update/import":
		a.handleUpdateImport(w, r)
		return
	case "/update/status":
		a.handleUpdateStatus(w, r)
		return
	case "/update/token":
		a.handleUpdateToken(w, r, userID)
		return
	case "/restart":
		a.handleRestart(w, r, userID)
		return
	case "/audit":
		a.handleAudit(w, r)
		return
	case "/common/settings":
		a.handleSettings(w, r, userID)
		return
	case "/instance":
		a.handleInstance(w, r)
		return
	case "/keys":
		a.handleKeys(w, r, userID)
		return
	case "/features/model-aliases":
		a.handleModelAliases(w, r, userID)
		return
	case "/features/network-egress":
		a.handleEgress(w, r)
		return
	case "/features/network-egress/profiles":
		a.handleEgressProfile(w, r, userID, "")
		return
	case "/features/network-egress/bindings":
		a.handleEgressBindings(w, r, userID)
		return
	case "/features/network-egress/test":
		a.handleEgressTest(w, r, userID)
		return
	case "/usage", "/usage/overview":
		a.handleUsageOverview(w, r)
		return
	case "/usage/live":
		a.handleUsageLive(w, r)
		return
	case "/usage/trend":
		a.handleUsageTrend(w, r)
		return
	case "/access-tokens":
		a.handleAccessTokens(w, r, userID)
		return
	}
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	if len(parts) == 2 && parts[0] == "keys" {
		switch r.Method {
		case http.MethodPatch:
			a.handleKeyPatch(w, r, userID, parts[1])
		case http.MethodDelete:
			a.handleKeyDelete(w, r, userID, parts[1])
		default:
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}
	if len(parts) == 3 && parts[0] == "keys" && parts[2] == "reset" && r.Method == http.MethodPost {
		a.handleKeyReset(w, r, userID, parts[1])
		return
	}
	if len(parts) == 2 && parts[0] == "access-tokens" {
		switch r.Method {
		case http.MethodPatch:
			a.handleAccessTokenPatch(w, r, userID, parts[1])
		case http.MethodDelete:
			a.handleAccessTokenDelete(w, r, userID, parts[1])
		default:
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}
	if len(parts) == 4 && parts[0] == "features" && parts[1] == "network-egress" && parts[2] == "profiles" {
		a.handleEgressProfile(w, r, userID, parts[3])
		return
	}
	writeAdminError(w, http.StatusNotFound, "not found")
}

// dispatchProviderKeys 让每个后端在自己的命名空间下提供独立的密钥接口。
func (a *Admin) dispatchProviderKeys(w http.ResponseWriter, r *http.Request, rest, userID string) {
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 1 {
		a.handleKeys(w, r, userID)
		return
	}
	if len(parts) == 2 {
		switch r.Method {
		case http.MethodPatch:
			a.handleKeyPatch(w, r, userID, parts[1])
		case http.MethodDelete:
			a.handleKeyDelete(w, r, userID, parts[1])
		default:
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}
	if len(parts) == 3 && parts[2] == "reset" && r.Method == http.MethodPost {
		a.handleKeyReset(w, r, userID, parts[1])
		return
	}
	writeAdminError(w, http.StatusNotFound, "not found")
}

func (a *Admin) dispatch(w http.ResponseWriter, r *http.Request, path, userID string) {
	rel := strings.TrimPrefix(path, "/admin/api")
	if rel == "" {
		rel = "/"
	}
	method := r.Method

	// 静态路径
	switch rel {
	case "/status":
		a.handleStatus(w, r)
		return
	case "/setup":
		a.handleSetup(w, r)
		return
	case "/login":
		a.handleLogin(w, r)
		return
	case "/logout":
		a.handleLogout(w, r, userID)
		return
	case "/me":
		a.handleMe(w, r, userID)
		return
	case "/password":
		a.handlePassword(w, r, userID)
		return
	case "/accounts":
		a.handleAccounts(w, r)
		return
	case "/accounts/order":
		a.handleAccountOrder(w, r, userID)
		return
	case "/accounts/device-status":
		a.handleDeviceStatus(w, r)
		return
	case "/accounts/register-devices":
		a.handleRegisterDevices(w, r, userID)
		return
	case "/accounts/export":
		a.handleExportAccounts(w, r, userID)
		return
	case "/accounts/import/local":
		a.handleImportLocal(w, r)
		return
	case "/accounts/import/json":
		a.handleImportJSON(w, r)
		return
	case "/accounts/import/manual":
		a.handleImportManual(w, r)
		return
	case "/accounts/import/code":
		a.handleImportCode(w, r)
		return
	case "/accounts/import/code/close":
		a.handleCloseImportCode(w, r)
		return
	case "/accounts/refresh-all":
		a.handleRefreshAll(w, r)
		return
	case "/pools":
		a.handlePools(w, r, userID)
		return
	case "/settings":
		a.handleSettings(w, r, userID)
		return
	case "/update":
		a.handleUpdate(w, r)
		return
	case "/update/apply":
		a.handleUpdateApply(w, r)
		return
	case "/update/import":
		a.handleUpdateImport(w, r)
		return
	case "/update/status":
		a.handleUpdateStatus(w, r)
		return
	case "/update/token":
		a.handleUpdateToken(w, r, userID)
		return
	case "/restart":
		a.handleRestart(w, r, userID)
		return
	case "/audit":
		a.handleAudit(w, r)
		return
	case "/keys":
		a.handleKeys(w, r, userID)
		return
	case "/access-tokens":
		a.handleAccessTokens(w, r, userID)
		return
	case "/usage":
		a.handleUsageSummary(w, r)
		return
	case "/usage/overview":
		a.handleUsageOverview(w, r)
		return
	case "/usage/live":
		a.handleUsageLive(w, r)
		return
	case "/usage/trend":
		a.handleUsageTrend(w, r)
		return
	case "/metrics":
		a.handleMetrics(w, r)
		return
	case "/models":
		a.handleModels(w, r)
		return
	case "/logs":
		a.handleLogs(w, r)
		return
	case "/instance":
		a.handleInstance(w, r)
		return
	case "/credits":
		a.handleCredits(w, r)
		return
	case "/credits/refresh":
		a.handleCreditsRefresh(w, r)
		return
	case "/credits/history":
		a.handleCreditHistory(w, r)
		return
	case "/usage/history":
		a.handleUsageHistory(w, r)
		return
	case "/activity/checkin/account":
		a.handleCheckinAccount(w, r)
		return
	case "/checkin/auto":
		a.handleCheckinAuto(w, r)
		return
	case "/checkin/today":
		a.handleCheckinToday(w, r)
		return
	case "/maintenance":
		a.handleMaintenance(w, r)
		return
	case "/features/model-aliases":
		a.handleModelAliases(w, r, userID)
		return
	case "/features/network-egress":
		a.handleEgress(w, r)
		return
	case "/features/network-egress/profiles":
		a.handleEgressProfile(w, r, userID, "")
		return
	case "/features/network-egress/bindings":
		a.handleEgressBindings(w, r, userID)
		return
	case "/features/network-egress/test":
		a.handleEgressTest(w, r, userID)
		return
	case "/features/fingerprint-rules":
		a.handleFingerprintRules(w, r, userID)
		return
	case "/features/media/upload":
		a.handleMediaUpload(w, r, userID)
		return
	case "/features/media/stats":
		a.handleMediaStats(w, r)
		return
	case "/features/image-generation":
		a.handleMediaGeneration(w, r, userID, "image")
		return
	case "/features/video-generation":
		a.handleMediaGeneration(w, r, userID, "video")
		return
	case "/playground/chat":
		a.handlePlayground(w, r)
		return
	}

	// 动态路径
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeAdminError(w, http.StatusNotFound, "not found")
		return
	}
	switch parts[0] {
	case "accounts":
		if len(parts) == 2 {
			switch method {
			case http.MethodGet:
				a.handleAccountDetail(w, r, parts[1])
			case http.MethodPatch:
				a.handleAccountPatch(w, r, userID, parts[1])
			case http.MethodDelete:
				a.handleAccountDelete(w, r, userID, parts[1])
			default:
				writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			}
			return
		}
		if len(parts) == 3 {
			switch parts[2] {
			case "models":
				if method == http.MethodGet {
					a.handleAccountModels(w, r, parts[1])
				} else {
					writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
				}
				return
			case "events":
				if method == http.MethodGet {
					a.handleAccountEvents(w, r, parts[1])
				} else {
					writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
				}
				return
			case "refresh":
				if method == http.MethodPost {
					a.handleAccountRefresh(w, r, userID, parts[1])
				} else {
					writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
				}
				return
			case "test":
				if method == http.MethodPost {
					a.handleAccountTest(w, r, parts[1])
				} else {
					writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
				}
				return
			case "disable":
				if method == http.MethodPost {
					a.handleAccountDisable(w, r, userID, parts[1], true)
				} else {
					writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
				}
				return
			case "enable":
				if method == http.MethodPost {
					a.handleAccountDisable(w, r, userID, parts[1], false)
				} else {
					writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
				}
				return
			}
		}
		if len(parts) == 4 && parts[2] == "models" && parts[3] == "refresh" {
			if method == http.MethodPost {
				a.handleAccountModelsRefresh(w, r, parts[1])
			} else {
				writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			}
			return
		}
	case "pools":
		if len(parts) == 2 {
			if parts[1] == "order" {
				if method == http.MethodPost {
					a.handlePoolOrder(w, r, userID)
				} else {
					writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
				}
				return
			}
			switch method {
			case http.MethodPatch:
				a.handlePoolPatch(w, r, userID, parts[1])
			case http.MethodDelete:
				a.handlePoolDelete(w, r, userID, parts[1])
			default:
				writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			}
			return
		}
	case "keys":
		if len(parts) == 2 {
			switch method {
			case http.MethodPatch:
				a.handleKeyPatch(w, r, userID, parts[1])
			case http.MethodDelete:
				a.handleKeyDelete(w, r, userID, parts[1])
			default:
				writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			}
			return
		}
		if len(parts) == 3 && parts[2] == "reset" && method == http.MethodPost {
			a.handleKeyReset(w, r, userID, parts[1])
			return
		}
	case "access-tokens":
		if len(parts) == 2 {
			switch method {
			case http.MethodPatch:
				a.handleAccessTokenPatch(w, r, userID, parts[1])
			case http.MethodDelete:
				a.handleAccessTokenDelete(w, r, userID, parts[1])
			default:
				writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
			}
			return
		}
	case "features":
		if len(parts) >= 3 && parts[1] == "media" {
			switch parts[2] {
			case "upload", "stats":
				// 已在静态路径处理
			default:
				if len(parts) == 3 && method == http.MethodGet {
					a.handleMediaFile(w, r, parts[2], false)
					return
				}
				if len(parts) == 4 && parts[3] == "poster" && method == http.MethodGet {
					a.handleMediaFile(w, r, parts[2], true)
					return
				}
			}
		}
		if len(parts) >= 3 && (parts[1] == "image-generation" || parts[1] == "video-generation") {
			kind := "image"
			if parts[1] == "video-generation" {
				kind = "video"
			}
			jobID := parts[2]
			if len(parts) == 3 && method == http.MethodDelete {
				a.handleMediaDelete(w, r, userID, kind, jobID)
				return
			}
			if len(parts) == 4 && method == http.MethodPost {
				switch parts[3] {
				case "cancel":
					a.handleMediaCancel(w, r, userID, kind, jobID)
					return
				case "retry":
					a.handleMediaRetry(w, r, userID, kind, jobID)
					return
				}
			}
		}
	}
	writeAdminError(w, http.StatusNotFound, "not found")
}

// --- 鉴权实现 ---

func (a *Admin) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"initialized": a.hasAdmin()})
}

type setupBody struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (a *Admin) handleSetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if a.hasAdmin() {
		writeAdminError(w, http.StatusConflict, "admin already initialized")
		return
	}
	host := ""
	if a.cfg != nil {
		host = strings.ToLower(strings.TrimSpace(a.cfg.Host))
	}
	loopback := host == "127.0.0.1" || host == "::1" || host == "localhost" || strings.HasPrefix(host, "127.")
	if !loopback && (a.cfg == nil || a.cfg.AdminPassword == "") {
		writeAdminError(w, http.StatusForbidden, "set TRAE_MOUTH_ADMIN_PASSWORD before remote setup")
		return
	}
	var body setupBody
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	username := strings.TrimSpace(body.Username)
	if username == "" {
		username = "admin"
	}
	if a.hasAdmin() {
		writeAdminError(w, http.StatusConflict, "admin already initialized")
		return
	}
	hash, err := security.HashPassword(body.Password)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	userID := security.NewToken(16)
	if userID == "" {
		userID = randomID()
	}
	now := time.Now().Unix()
	db := a.db.Write()
	if db == nil {
		writeAdminError(w, http.StatusInternalServerError, "database unavailable")
		return
	}
	if _, err := db.ExecContext(r.Context(),
		"INSERT INTO admin_users(id, username, password_hash, created_at) VALUES(?,?,?,?)",
		userID, username, hash, now,
	); err != nil {
		writeAdminError(w, http.StatusInternalServerError, "failed to create admin")
		return
	}
	session, csrf, err := a.createSession(userID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	a.setSessionCookies(w, r, session, csrf)
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "username": username, "csrf": csrf})
}

type loginBody struct {
	Username *string `json:"username"`
	Password string  `json:"password"`
}

func (a *Admin) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body loginBody
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	rawUsername := "admin"
	if body.Username != nil {
		rawUsername = *body.Username
	}
	username := strings.TrimSpace(rawUsername)
	key := a.clientIP(r) + ":" + strings.ToLower(username)
	if !a.limiterAllow(key) {
		writeAdminError(w, http.StatusTooManyRequests, "too many login attempts")
		return
	}
	userID, ok := a.verifyUser(username, body.Password)
	if !ok {
		a.limiterFail(key)
		writeAdminError(w, http.StatusUnauthorized, "用户名或密码错误")
		return
	}
	a.limiterReset(key)
	a.audit(userID, "login", key)
	session, csrf, err := a.createSession(userID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	a.setSessionCookies(w, r, session, csrf)
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "username": rawUsername, "csrf": csrf})
}

func (a *Admin) handleLogout(w http.ResponseWriter, r *http.Request, userID string) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	token := cookieValue(r, sessionCookie)
	if token != "" && a.db != nil && a.db.Write() != nil {
		_, _ = a.db.Write().ExecContext(r.Context(), "DELETE FROM admin_sessions WHERE token_hash = ?", security.HashToken(token))
	}
	a.clearSessionCookies(w)
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *Admin) handleMe(w http.ResponseWriter, r *http.Request, userID string) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "username": a.username(userID)})
}

type passwordBody struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

func (a *Admin) handlePassword(w http.ResponseWriter, r *http.Request, userID string) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body passwordBody
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if a.db == nil || a.db.Read() == nil || a.db.Write() == nil {
		writeAdminError(w, http.StatusInternalServerError, "database unavailable")
		return
	}
	row, err := queryRowMap(a.db.Read(), "SELECT password_hash FROM admin_users WHERE id = ?", userID)
	if err != nil {
		writeAdminError(w, http.StatusUnauthorized, "login required")
		return
	}
	if !security.VerifyPassword(body.CurrentPassword, asString(row["password_hash"])) {
		writeAdminError(w, http.StatusBadRequest, "当前密码不正确")
		return
	}
	newHash, err := security.HashPassword(body.NewPassword)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	db := a.db.Write()
	if _, err := db.ExecContext(r.Context(), "UPDATE admin_users SET password_hash = ? WHERE id = ?", newHash, userID); err != nil {
		writeAdminError(w, http.StatusInternalServerError, "failed to update password")
		return
	}
	_, _ = db.ExecContext(r.Context(), "DELETE FROM admin_sessions WHERE user_id = ?", userID)
	a.audit(userID, "password_change", "")
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *Admin) hasAdmin() bool {
	if a.db == nil || a.db.Read() == nil {
		return false
	}
	var n int64
	if err := a.db.Read().QueryRow("SELECT COUNT(*) FROM admin_users").Scan(&n); err != nil {
		return false
	}
	return n > 0
}

// BootstrapAdmin 按环境变量创建初始管理员（启动时调用）。
func (a *Admin) BootstrapAdmin() {
	if a == nil || a.cfg == nil || a.cfg.AdminPassword == "" || a.hasAdmin() {
		return
	}
	username := strings.TrimSpace(a.cfg.AdminUsername)
	if username == "" {
		username = "admin"
	}
	hash, err := security.HashPassword(a.cfg.AdminPassword)
	if err != nil {
		return
	}
	userID := security.NewToken(16)
	if userID == "" {
		userID = randomID()
	}
	if a.db == nil || a.db.Write() == nil {
		return
	}
	_, _ = a.db.Write().ExecContext(context.Background(),
		"INSERT INTO admin_users(id, username, password_hash, created_at) VALUES(?,?,?,?)",
		userID, username, hash, time.Now().Unix(),
	)
}

func (a *Admin) verifyUser(username, password string) (string, bool) {
	if a.db == nil || a.db.Read() == nil {
		return "", false
	}
	row, err := queryRowMap(a.db.Read(), "SELECT id, password_hash FROM admin_users WHERE username = ?", strings.TrimSpace(username))
	if err != nil {
		return "", false
	}
	if !security.VerifyPassword(password, asString(row["password_hash"])) {
		return "", false
	}
	return asString(row["id"]), true
}

func (a *Admin) username(userID string) string {
	if a.db == nil || a.db.Read() == nil || userID == "" {
		return ""
	}
	row, err := queryRowMap(a.db.Read(), "SELECT username FROM admin_users WHERE id = ?", userID)
	if err != nil {
		return ""
	}
	return asString(row["username"])
}

func (a *Admin) sessionTTL() int {
	if a.cfg != nil && a.cfg.SessionTTL > 0 {
		return a.cfg.SessionTTL
	}
	return 7 * config.SecondsPerDay
}

func (a *Admin) createSession(userID string) (string, string, error) {
	if a.db == nil || a.db.Write() == nil {
		return "", "", errors.New("database unavailable")
	}
	token := security.NewToken(32)
	if token == "" {
		token = randomID() + randomID()
	}
	csrf := security.NewToken(24)
	if csrf == "" {
		csrf = randomID()
	}
	now := time.Now().Unix()
	db := a.db.Write()
	if _, err := db.ExecContext(context.Background(),
		"INSERT INTO admin_sessions(token_hash, user_id, created_at, expires_at, last_seen_at) VALUES(?,?,?,?,?)",
		security.HashToken(token), userID, now, now+int64(a.sessionTTL()), now,
	); err != nil {
		return "", "", err
	}
	_, _ = db.ExecContext(context.Background(), "DELETE FROM admin_sessions WHERE expires_at < ?", now)
	return token, csrf, nil
}

func (a *Admin) getSession(token string) string {
	if token == "" || a.db == nil || a.db.Read() == nil {
		return ""
	}
	now := time.Now().Unix()
	row, err := queryRowMap(a.db.Read(),
		"SELECT user_id, last_seen_at FROM admin_sessions WHERE token_hash = ? AND expires_at > ?",
		security.HashToken(token), now,
	)
	if err != nil {
		return ""
	}
	if now-asInt64(row["last_seen_at"]) > 300 && a.db.Write() != nil {
		_, _ = a.db.Write().ExecContext(context.Background(),
			"UPDATE admin_sessions SET last_seen_at = ? WHERE token_hash = ?",
			now, security.HashToken(token),
		)
	}
	return asString(row["user_id"])
}

func (a *Admin) audit(userID, action, detail string) {
	if a.db == nil || a.db.Write() == nil {
		return
	}
	db := a.db.Write()
	_, _ = db.ExecContext(context.Background(),
		"INSERT INTO admin_audit(user_id, username, action, detail, created_at) VALUES(?,?,?,?,?)",
		userID, a.username(userID), truncateRunes(action, 80), truncateRunes(detail, 500), time.Now().Unix(),
	)
	_, _ = db.ExecContext(context.Background(),
		"DELETE FROM admin_audit WHERE id NOT IN (SELECT id FROM admin_audit ORDER BY id DESC LIMIT 5000)")
}

func (a *Admin) auditEvents(limit int) []map[string]any {
	if limit < 1 {
		limit = 1
	}
	if limit > 500 {
		limit = 500
	}
	if a.db == nil || a.db.Read() == nil {
		return []map[string]any{}
	}
	rows, err := queryRowsMap(a.db.Read(), "SELECT * FROM admin_audit ORDER BY id DESC LIMIT ?", limit)
	if err != nil {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		item := map[string]any{}
		for k, v := range row {
			if b, ok := v.([]byte); ok {
				item[k] = string(b)
			} else {
				item[k] = v
			}
		}
		out = append(out, item)
	}
	return out
}

func (a *Admin) clientIP(r *http.Request) string {
	trust := false
	if a.cfg != nil {
		trust = a.cfg.TrustProxy
	}
	return security.ClientIP(r, trust)
}

func (a *Admin) cookieSecure(r *http.Request) bool {
	setting := "auto"
	if a.cfg != nil && strings.TrimSpace(a.cfg.CookieSecure) != "" {
		setting = strings.ToLower(strings.TrimSpace(a.cfg.CookieSecure))
	}
	if setting == "1" || setting == "true" {
		return true
	}
	if setting == "0" || setting == "false" {
		return false
	}
	if r.TLS != nil {
		return true
	}
	if a.cfg != nil && a.cfg.TrustProxy && isLoopbackHost(security.ClientIP(r, false)) {
		if proto := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])); proto != "" {
			return proto == "https"
		}
	}
	return false
}

func (a *Admin) setSessionCookies(w http.ResponseWriter, r *http.Request, session, csrf string) {
	maxAge := a.sessionTTL()
	secure := a.cookieSecure(r)
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: session, Path: "/", MaxAge: maxAge,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: secure,
	})
	http.SetCookie(w, &http.Cookie{
		Name: csrfCookie, Value: csrf, Path: "/", MaxAge: maxAge,
		HttpOnly: false, SameSite: http.SameSiteLaxMode, Secure: secure,
	})
}

func (a *Admin) clearSessionCookies(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	http.SetCookie(w, &http.Cookie{Name: csrfCookie, Value: "", Path: "/", MaxAge: -1, SameSite: http.SameSiteLaxMode})
}

func (a *Admin) limiterAllow(key string) bool {
	if a.db == nil || a.db.Read() == nil {
		return true
	}
	now := time.Now()
	row, err := queryRowMap(a.db.Read(),
		"SELECT COUNT(*) AS n FROM login_failures WHERE key = ? AND at > ?",
		key, float64(now.Add(-loginWindow).UnixNano())/1e9,
	)
	if err != nil {
		return true
	}
	return asInt64(row["n"]) < loginLimit
}

func (a *Admin) limiterFail(key string) {
	if a.db == nil || a.db.Write() == nil {
		return
	}
	now := time.Now()
	db := a.db.Write()
	_, _ = db.ExecContext(context.Background(), "INSERT INTO login_failures(key, at) VALUES(?,?)", key, float64(now.UnixNano())/1e9)
	_, _ = db.ExecContext(context.Background(), "DELETE FROM login_failures WHERE at <= ?", float64(now.Add(-loginWindow).UnixNano())/1e9)
}

func (a *Admin) limiterReset(key string) {
	if a.db == nil || a.db.Write() == nil {
		return
	}
	_, _ = a.db.Write().ExecContext(context.Background(), "DELETE FROM login_failures WHERE key = ?", key)
}

func cookieValue(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}

func decodeJSON(r *http.Request, dst any) error {
	return adminapi.DecodeJSON(r, dst)
}

func writeAdminError(w http.ResponseWriter, status int, detail string) {
	adminapi.WriteJSON(w, status, map[string]any{"detail": detail})
}

func randomID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	return hex.EncodeToString(buf)
}

func isLoopbackHost(host string) bool {
	host = strings.TrimSpace(host)
	if host == "localhost" || host == "::1" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func (a *Admin) isLocalRequest(r *http.Request) bool {
	return isLoopbackHost(a.clientIP(r))
}

// validateIPRules 校验逗号/换行分隔的 IP 或网段规则。
func validateIPRules(raw string) error {
	raw = strings.ReplaceAll(raw, "\r", ",")
	raw = strings.ReplaceAll(raw, "\n", ",")
	for _, item := range strings.Split(raw, ",") {
		rule := strings.TrimSpace(item)
		if rule == "" {
			continue
		}
		if strings.Contains(rule, "/") {
			if _, _, err := net.ParseCIDR(rule); err != nil {
				return fmt.Errorf("无效的 IP 或网段: %s", rule)
			}
			continue
		}
		if net.ParseIP(rule) == nil {
			return fmt.Errorf("无效的 IP 或网段: %s", rule)
		}
	}
	return nil
}
