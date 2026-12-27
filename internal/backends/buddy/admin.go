package buddy

import (
	"net/http"
	"strings"

	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// ApplyConfig 热更新全局配置（选号用的积分闸值、临期优先、并发上限与会话粘性参数等）。
// 满足 admin 包的可选配置热更新接口；中转配置走 ApplyRelayConfig。
func (p *Provider) ApplyConfig(cfg *config.Config) {
	if p == nil {
		return
	}
	if cfg == nil {
		cfg = &config.Config{}
	}
	next := *cfg
	p.mu.Lock()
	p.cfg = &next
	p.mu.Unlock()
	if p.acctClient != nil {
		p.acctClient.SetDialogEgressSanitize(next.DialogEgressSanitize)
	}
}

// ConfigSnapshot 返回当前生效的后端配置（线程安全）。
func (p *Provider) ConfigSnapshot() adminapi.RelayConfig {
	p.mu.RLock()
	defer p.mu.RUnlock()
	models := make([]string, 0, len(p.models))
	for _, m := range p.models {
		models = append(models, m.ID)
	}
	return adminapi.RelayConfig{
		BaseURL: p.baseURL, APIKey: p.apiKey, ModelPrefix: p.modelPrefix, Models: models,
	}
}

// ApplyRelayConfig 热更新中转后端配置（满足 adminapi.RelayProvider）。
func (p *Provider) ApplyRelayConfig(cfg adminapi.RelayConfig) {
	models := make([]model.Model, 0, len(cfg.Models))
	capabilities := p.Capabilities()
	for _, id := range cfg.Models {
		models = append(models, model.Model{
			ID: id, Name: id, Provider: providerID,
			ToolsSupported: capabilities.Tools, Multimodal: capabilities.Multimodal,
		})
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.baseURL = cfg.BaseURL
	p.apiKey = cfg.APIKey
	p.modelPrefix = cfg.ModelPrefix
	p.models = models
}

// AdminHandler 返回 /admin/api/buddy/ 下的后端自有管理接口：
// /auth/* 走原生账号鉴权，/accounts* 走账号页约定的账号池接口，/credits* 走积分接口，
// /pools* 走账号池管理接口，/playground/chat 走测试台，/settings 与签到接口走各自的处理器
// （/activity/checkin/account 走签到处理器），其余路径走中转配置接口。
func (p *Provider) AdminHandler(deps adminapi.Deps) http.Handler {
	relay := adminapi.NewRelayHandler(p, deps)
	auth := p.authHandler()
	accounts := p.accountsHandler()
	credits := p.creditsHandler()
	pools := p.poolsHandler()
	playground := p.playgroundHandler()
	checkin := p.checkinHandler()
	settings := p.settingsHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimSuffix(r.URL.Path, "/")
		switch {
		case path == "/auth" || strings.HasPrefix(path, "/auth/"):
			auth.ServeHTTP(w, r)
		case path == "/accounts" || strings.HasPrefix(path, "/accounts/"):
			accounts.ServeHTTP(w, r)
		case path == "/credits" || strings.HasPrefix(path, "/credits/"):
			credits.ServeHTTP(w, r)
		case path == "/pools" || strings.HasPrefix(path, "/pools/"):
			pools.ServeHTTP(w, r)
		case path == "/playground/chat":
			playground.ServeHTTP(w, r)
		case path == "/activity/checkin/account":
			checkin.ServeHTTP(w, r)
		case path == "/checkin/auto" || path == "/checkin/today":
			checkin.ServeHTTP(w, r)
		case path == "/settings":
			settings.ServeHTTP(w, r)
		case path == "/maintenance":
			p.handleMaintenance(w, r)
		default:
			relay.ServeHTTP(w, r)
		}
	})
}
