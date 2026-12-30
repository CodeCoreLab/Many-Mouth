package gateway

import (
	"context"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/features"
	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/provider"
	reasoningmap "github.com/many-mouth/many-mouth/internal/core/reasoning"
)

var reasoningRanks = map[string]int{
	"minimal": 0, "low": 0, "light": 0, "lite": 0,
	"medium": 1, "high": 2, "xhigh": 3, "extra_high": 3,
	"max": 4, "ultra": 4,
}

var openAIEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// nearestReasoningLevel 把客户端档位映射到模型支持的最近档位。
func nearestReasoningLevel(requested string, levels []string, def string) string {
	requested = strings.TrimSpace(requested)
	filtered := make([]string, 0, len(levels))
	for _, lv := range levels {
		if strings.TrimSpace(lv) != "" {
			filtered = append(filtered, lv)
		}
	}
	if len(filtered) == 0 {
		return requested
	}
	for _, lv := range filtered {
		if lv == requested {
			return requested
		}
	}
	if requested == "" {
		for _, lv := range filtered {
			if lv == def {
				return lv
			}
		}
		return filtered[0]
	}
	target, ok := reasoningRanks[strings.ToLower(requested)]
	if !ok {
		target = 1
	}
	type ranked struct {
		rank  int
		index int
		level string
	}
	items := make([]ranked, 0, len(filtered))
	for idx, lv := range filtered {
		r, ok := reasoningRanks[strings.ToLower(lv)]
		if !ok {
			r = 1
		}
		items = append(items, ranked{r, idx, lv})
	}
	var bestLower *ranked
	for i := range items {
		if items[i].rank <= target {
			if bestLower == nil || items[i].rank > bestLower.rank || (items[i].rank == bestLower.rank && items[i].index > bestLower.index) {
				bestLower = &items[i]
			}
		}
	}
	if bestLower != nil {
		return bestLower.level
	}
	best := items[0]
	for _, it := range items[1:] {
		if it.rank < best.rank || (it.rank == best.rank && it.index < best.index) {
			best = it
		}
	}
	return best.level
}

func openAIEffort(level string) string {
	text := strings.ToLower(strings.TrimSpace(level))
	if text == "" {
		return ""
	}
	for _, name := range openAIEfforts {
		if text == name {
			return text
		}
	}
	rank, ok := reasoningRanks[text]
	if !ok {
		return text
	}
	for i := len(openAIEfforts) - 1; i >= 0; i-- {
		name := openAIEfforts[i]
		if r, ok := reasoningRanks[name]; ok && r == rank {
			return name
		}
	}
	return text
}

func anyString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func anyInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case bool:
		if n {
			return 1
		}
	}
	return 0
}

func anyBool(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	if n, ok := v.(float64); ok {
		return n != 0
	}
	return false
}

func anyStrings(v any) []string {
	switch list := v.(type) {
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return append([]string(nil), list...)
	}
	return nil
}

// resolveCatalogModel 使用目录快照解析模型，真实模型名优先，全局别名兜底。
func resolveCatalogModel(cp provider.CatalogProvider, catalog map[string]any, name string, preferMax bool) *model.ResolvedModel {
	if cp == nil || catalog == nil {
		return nil
	}
	resolved := cp.ResolveModel(catalog, name, preferMax)
	if resolved == nil {
		if alias := features.Resolve(name); alias != "" {
			resolved = cp.ResolveModel(catalog, alias, preferMax)
		}
	}
	return resolved
}

func (g *Gateway) handleModels(w http.ResponseWriter, r *http.Request) {
	g.metrics.RequestsTotal.Add(1)
	if r.Method != http.MethodGet {
		g.writeError(w, r, model.NewAPIError(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed"))
		return
	}
	auth, apiErr := g.authorize(r)
	if apiErr != nil {
		g.metrics.ErrorsTotal.Add(1)
		g.writeError(w, r, apiErr)
		return
	}
	defer auth.ReleaseQuota()
	if !auth.allows("models") {
		g.metrics.ErrorsTotal.Add(1)
		g.writeError(w, r, model.NewAPIError(http.StatusForbidden, "scope_denied", "api key scope denied"))
		return
	}
	providerFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("provider")))
	wantAllProviders := providerFilter == "" || providerFilter == "all"
	accountID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	if accountID != "" {
		targetProv, targetID := g.accountBindingProvider(providerFilter)
		allowed := g.allowedAccountSet(r.Context(), auth, targetID)
		if allowed != nil && !allowed[accountID] {
			g.writeError(w, r, model.NewAPIError(http.StatusForbidden, "account_not_allowed", "account not allowed for this api key"))
			return
		}
		if targetProv != nil {
			if ab, ok := targetProv.(provider.AccountBinding); ok && ab != nil {
				if !ab.AccountExists(r.Context(), accountID) {
					g.writeError(w, r, model.NewAPIError(http.StatusNotFound, "account_not_found", "account not found"))
					return
				}
			}
		}
	}

	mappingEnabled := g.cfg != nil && g.cfg.ReasoningMapping
	minCredits := 0.0
	if g.cfg != nil {
		minCredits = g.cfg.MinAccountCredits
	}
	createdNow := time.Now().Unix()
	data := make([]map[string]any, 0)
	if g.reg != nil {
		// 先聚合未实现 CatalogProvider 的 provider 模型（ID 用 provider- 前缀路由）。
		for _, p := range g.reg.List() {
			pid := p.ID()
			if !wantAllProviders && strings.ToLower(pid) != providerFilter {
				continue
			}
			if !auth.backendAllowed(pid) {
				continue
			}
			if _, ok := p.(provider.CatalogProvider); ok {
				continue
			}
			ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			list, err := p.Models(ctx)
			cancel()
			if err != nil {
				continue
			}
			for _, m := range list {
				entry := openAIModelFromModel(pid, m, createdNow, mappingEnabled)
				detached := detachedAccountsFor(m.ID, anyString(entry["id"]))
				if len(detached) > 0 {
					sort.Strings(detached)
					entry["detached"] = true
					entry["detached_accounts"] = detached
					if untils := detachedUntilForAccounts(detached, m.ID, anyString(entry["id"])); len(untils) > 0 {
						entry["detached_until"] = untils
					}
				}
				data = append(data, entry)
			}
		}
		// 再按能力聚合实现 CatalogProvider 的 provider 目录。
		for _, p := range g.reg.List() {
			pid := p.ID()
			if !wantAllProviders && strings.ToLower(pid) != providerFilter {
				continue
			}
			if !auth.backendAllowed(pid) {
				continue
			}
			cp, ok := p.(provider.CatalogProvider)
			if !ok {
				continue
			}
			allowed := g.allowedAccountSet(r.Context(), auth, pid)
			if accountID == "" && !cp.ActiveAccountAvailable(r.Context(), allowed, minCredits) {
				if (providerFilter != "" && providerFilter != "all" && strings.ToLower(pid) == providerFilter) || len(data) == 0 {
					detail := "no active account"
					if allowed != nil {
						detail = "no allowed account for this api key"
					}
					g.writeError(w, r, model.NewAPIError(http.StatusServiceUnavailable, "no_account", detail))
					return
				}
				// 其他 provider 有模型时，跳过不可用的目录。
				continue
			}
			catalog := catalogOf(r.Context(), p)
			if catalog == nil {
				// 一份快照都没有（通常是刚部署有账号时）：同步拉一次，保证列表不为空。
				ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
				if refreshed, err := cp.RefreshCatalog(ctx, true); err == nil && refreshed != nil {
					if groups, _ := refreshed["groups"].(map[string]any); len(groups) > 0 {
						catalog = refreshed
					}
				}
				cancel()
				if catalog == nil {
					catalog = catalogOf(r.Context(), p)
				}
			}
			groupOrder := make([]string, 0, 3)
			if g.cfg == nil || g.cfg.ModelsListIDE {
				groupOrder = append(groupOrder, "ide")
			}
			if g.cfg == nil || g.cfg.ModelsListSolo {
				groupOrder = append(groupOrder, "solo")
			}
			if g.cfg == nil || g.cfg.ModelsListAgent {
				groupOrder = append(groupOrder, "agent")
			}
			mergeModels := g.cfg != nil && g.cfg.ModelsMergeChannels
			type modelItem struct {
				model     map[string]any
				tools     bool
				endpoints []string
			}
			items := map[string]*modelItem{}
			fetchedAt := int64(0)
			absorb := func(catalog map[string]any) {
				if catalog == nil {
					return
				}
				if fetchedAt == 0 {
					fetchedAt = int64(anyInt(catalog["fetched_at"]))
				}
				groups, _ := catalog["groups"].(map[string]any)
				if mergeModels && len(groupOrder) > 0 {
					groupModels := func(key string) []any {
						group, _ := groups[key].(map[string]any)
						if group == nil {
							return nil
						}
						models, _ := group["models"].([]any)
						return models
					}
					nameSet := func(list []any) map[string]bool {
						out := map[string]bool{}
						for _, raw := range list {
							if entry, ok := raw.(map[string]any); ok {
								if cn := anyString(entry["config_name"]); cn != "" {
									out[cn] = true
								}
							}
						}
						return out
					}
					ideModels, soloModels := groupModels("ide"), groupModels("solo")
					inIDE, inSolo := nameSet(ideModels), nameSet(soloModels)
					mergeList := func(list []any, selfKey string, selfEnabled bool, other map[string]bool) {
						for _, raw := range list {
							entry, ok := raw.(map[string]any)
							if !ok {
								continue
							}
							configName := anyString(entry["config_name"])
							if configName == "" {
								continue
							}
							modelID, eps := "", []string{selfKey}
							if other[configName] {
								modelID, eps = "trae-"+configName, []string{"ide", "solo"}
							} else {
								if !selfEnabled {
									continue
								}
								modelID = selfKey + "-" + configName
							}
							item := items[modelID]
							if item == nil {
								item = &modelItem{model: entry, tools: true}
								items[modelID] = item
							}
							for _, ep := range eps {
								found := false
								for _, have := range item.endpoints {
									if have == ep {
										found = true
										break
									}
								}
								if !found {
									item.endpoints = append(item.endpoints, ep)
								}
							}
						}
					}
					mergeList(ideModels, "ide", g.cfg == nil || g.cfg.ModelsListIDE, inSolo)
					mergeList(soloModels, "solo", g.cfg == nil || g.cfg.ModelsListSolo, inIDE)
					return
				}
				for _, groupKey := range groupOrder {
					group, ok := groups[groupKey].(map[string]any)
					if !ok && groupKey == "agent" {
						group, ok = groups["solo"].(map[string]any)
					}
					if !ok {
						continue
					}
					models, _ := group["models"].([]any)
					for _, raw := range models {
						entry, ok := raw.(map[string]any)
						if !ok {
							continue
						}
						configName := anyString(entry["config_name"])
						if configName == "" {
							continue
						}
						modelID := groupKey + "-" + configName
						item := items[modelID]
						if item == nil {
							item = &modelItem{model: entry, tools: true}
							items[modelID] = item
						}
						found := false
						for _, ep := range item.endpoints {
							if ep == groupKey {
								found = true
								break
							}
						}
						if !found {
							item.endpoints = append(item.endpoints, groupKey)
						}
					}
				}
			}
			if catalog != nil {
				absorb(catalog)
			}
			if len(items) == 0 {
				// 无快照时退回 Provider.Models 的最小目录。
				ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
				list, err := p.Models(ctx)
				cancel()
				if err == nil {
					for _, m := range list {
						entry := map[string]any{
							"config_name": m.ID, "display_name": m.Name,
							"max_context": m.MaxContext, "context_window": m.ContextWindow,
							"max_output": m.MaxOutput, "multimodal": m.Multimodal,
						}
						items[m.ID] = &modelItem{model: entry, tools: true, endpoints: []string{"ide"}}
					}
				}
			}
			created := fetchedAt
			if created == 0 {
				created = time.Now().Unix()
			}
			for modelID, item := range items {
				entry := g.toOpenAIModel(r.Context(), pid, item.model, modelID, item.tools, created, item.endpoints)
				data = append(data, entry)
			}
		}
	}
	sort.SliceStable(data, func(i, j int) bool { return anyString(data[i]["id"]) < anyString(data[j]["id"]) })
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// accountBindingProvider 选出用于校验 account_id 查询参数的后端（优先过滤指定后端，其次 trae / 任意支持账号绑定的后端）。
func (g *Gateway) accountBindingProvider(providerFilter string) (provider.Provider, string) {
	if g == nil || g.reg == nil {
		return nil, ""
	}
	if providerFilter != "" && providerFilter != "all" {
		for _, p := range g.reg.List() {
			if strings.EqualFold(p.ID(), providerFilter) {
				return p, p.ID()
			}
		}
	}
	if p, ok := g.reg.Get("trae"); ok {
		return p, p.ID()
	}
	for _, p := range g.reg.List() {
		if _, ok := p.(provider.AccountBinding); ok {
			return p, p.ID()
		}
	}
	return nil, ""
}

// openAIModelFromModel 将非 trae provider 的模型目录条目转为 OpenAI /v1/models 结构。
// 非 trae 模型 ID 统一带 provider- 前缀，供 resolveProvider 按前缀路由。
func openAIModelFromModel(providerID string, m model.Model, created int64, mappingEnabled bool) map[string]any {
	modelID := m.ID
	if providerID != "" && providerID != "trae" &&
		!strings.HasPrefix(modelID, providerID+"-") && !strings.HasPrefix(modelID, providerID+"/") {
		modelID = providerID + "-" + modelID
	}
	name := m.Name
	if name == "" {
		name = m.ID
	}
	efforts := make([]string, 0, len(m.ReasoningLevels))
	for _, level := range m.ReasoningLevels {
		effort := openAIEffort(level)
		if mappingEnabled {
			effort = reasoningmap.ToOpenAI(providerID, level)
		}
		if effort == "" {
			continue
		}
		dup := false
		for _, existing := range efforts {
			if existing == effort {
				dup = true
				break
			}
		}
		if !dup {
			efforts = append(efforts, effort)
		}
	}
	contextLen := m.ContextWindow
	if contextLen == 0 {
		contextLen = m.MaxContext
	}
	var contextAny any
	if contextLen > 0 {
		contextAny = contextLen
	}
	var maxOutputAny any
	if m.MaxOutput > 0 {
		maxOutputAny = m.MaxOutput
	}
	parameters := make([]string, 0)
	if len(efforts) > 0 {
		parameters = append(parameters, "reasoning_effort")
	}
	if m.ToolsSupported {
		parameters = append(parameters, "tools", "tool_choice", "parallel_tool_calls")
	}
	sort.Strings(parameters)
	modalities := []string{"text"}
	if m.Multimodal {
		modalities = []string{"text", "image"}
	}
	out := map[string]any{
		"id":                   modelID,
		"object":               "model",
		"created":              created,
		"owned_by":             providerID,
		"provider":             providerID,
		"name":                 name,
		"context_length":       contextAny,
		"context_window":       contextAny,
		"max_output_tokens":    maxOutputAny,
		"architecture":         map[string]any{"input_modalities": modalities, "output_modalities": []string{"text"}},
		"top_provider":         map[string]any{"context_length": contextAny, "max_completion_tokens": maxOutputAny},
		"supported_parameters": parameters,
	}
	if len(efforts) > 0 {
		defaultEffort := openAIEffort(m.DefaultReasoningLevel)
		if mappingEnabled {
			defaultEffort = reasoningmap.ToOpenAI(providerID, m.DefaultReasoningLevel)
		}
		var def any
		if defaultEffort != "" {
			def = defaultEffort
		}
		out["reasoning"] = map[string]any{"supported": true, "supported_efforts": efforts, "default_effort": def}
	}
	return out
}

// poolAccountsForProvider 按后端账号表查询指定账号池内的账号 ID 集合。
func (g *Gateway) poolAccountsForProvider(ctx context.Context, providerID, poolID string) map[string]bool {
	out := map[string]bool{}
	if g == nil || g.db == nil || g.db.Read() == nil {
		return out
	}
	var query string
	switch providerID {
	case "trae":
		query = "SELECT id FROM accounts WHERE pool_id = ?"
	case "xhx":
		query = "SELECT uid FROM xhx_accounts WHERE pool_id = ?"
	case "buddy":
		query = "SELECT id FROM buddy_accounts WHERE pool_id = ?"
	default:
		return out
	}
	rows, err := g.db.Read().QueryContext(ctx, query, poolID)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil && strings.TrimSpace(id) != "" {
			out[id] = true
		}
	}
	return out
}

func (g *Gateway) allowedAccountSet(ctx context.Context, auth *Auth, providerID string) map[string]bool {
	if auth == nil {
		return nil
	}
	var ab provider.AccountBinding
	if g != nil && g.reg != nil && providerID != "" {
		if p, ok := g.reg.Get(providerID); ok {
			ab, _ = p.(provider.AccountBinding)
		}
	}
	if poolID := auth.poolForProvider(providerID); poolID != "" {
		out := map[string]bool{}
		if ab != nil {
			if ids, err := ab.PoolAccountIDs(ctx, poolID); err == nil {
				for id := range ids {
					out[id] = true
				}
			}
			return out
		}
		// 未实现 AccountBinding 的后端（Buddy/Xhx）直接按本地账号表解析池内账号，避免误拒 account_id。
		return g.poolAccountsForProvider(ctx, providerID, poolID)
	}
	if len(auth.AllowedAccounts) > 0 {
		ids := auth.AllowedAccounts
		if ab != nil {
			ids = ab.FilterBoundAccounts(ctx, ids)
		} else {
			ids = g.allowedAccountsForProvider(ctx, providerID, ids)
		}
		if len(ids) == 0 {
			return nil
		}
		out := map[string]bool{}
		for _, id := range ids {
			out[id] = true
		}
		return out
	}
	return nil
}

func (g *Gateway) toOpenAIModel(ctx context.Context, providerID string, entry map[string]any, modelID string, tools bool, created int64, endpoints []string) map[string]any {
	reasoning, _ := entry["reasoning"].(map[string]any)
	levels := anyStrings(reasoning["levels"])
	mappingEnabled := g.cfg != nil && g.cfg.ReasoningMapping
	efforts := make([]string, 0, len(levels))
	for _, level := range levels {
		effort := openAIEffort(level)
		if mappingEnabled {
			effort = reasoningmap.ToOpenAI(providerID, level)
		}
		if effort == "" {
			continue
		}
		dup := false
		for _, existing := range efforts {
			if existing == effort {
				dup = true
				break
			}
		}
		if !dup {
			efforts = append(efforts, effort)
		}
	}
	contextLen := anyInt(entry["max_context"])
	if contextLen == 0 {
		contextLen = anyInt(entry["context_window"])
	}
	var contextAny any
	if contextLen > 0 {
		contextAny = contextLen
	}
	maxOutput := anyInt(entry["max_output"])
	var maxOutputAny any
	if maxOutput > 0 {
		maxOutputAny = maxOutput
	}
	parameters := make([]string, 0)
	if len(efforts) > 0 {
		parameters = append(parameters, "reasoning_effort")
	}
	if tools {
		parameters = append(parameters, "tools", "tool_choice", "parallel_tool_calls")
	}
	sort.Strings(parameters)
	displayName := anyString(entry["display_name"])
	if displayName == "" {
		displayName = modelID
	}
	modalities := []string{"text"}
	if anyBool(entry["multimodal"]) {
		modalities = []string{"text", "image"}
	}
	out := map[string]any{
		"id":                   modelID,
		"object":               "model",
		"created":              created,
		"owned_by":             providerID,
		"provider":             providerID,
		"name":                 displayName,
		"context_length":       contextAny,
		"context_window":       contextAny,
		"max_output_tokens":    maxOutputAny,
		"architecture":         map[string]any{"input_modalities": modalities, "output_modalities": []string{"text"}},
		"top_provider":         map[string]any{"context_length": contextAny, "max_completion_tokens": maxOutputAny},
		"supported_parameters": parameters,
	}
	if len(efforts) > 0 {
		defaultEffort := openAIEffort(anyString(reasoning["default"]))
		if mappingEnabled {
			defaultEffort = reasoningmap.ToOpenAI(providerID, anyString(reasoning["default"]))
		}
		var def any
		if defaultEffort != "" {
			def = defaultEffort
		}
		out["reasoning"] = map[string]any{"supported": true, "supported_efforts": efforts, "default_effort": def}
	}
	if len(endpoints) > 0 {
		out["endpoints"] = endpoints
	}
	configName := anyString(entry["config_name"])
	detachedAccounts := detachedAccountsFor(modelID, configName, strings.TrimPrefix(modelID, providerID+"-"))
	out["detached"] = len(detachedAccounts) > 0
	if len(detachedAccounts) > 0 {
		sort.Strings(detachedAccounts)
		out["detached_accounts"] = detachedAccounts
		if untils := detachedUntilForAccounts(detachedAccounts, modelID, configName, strings.TrimPrefix(modelID, providerID+"-")); len(untils) > 0 {
			out["detached_until"] = untils
		}
	}
	return out
}

func (g *Gateway) handleStatus(w http.ResponseWriter, r *http.Request) {
	g.metrics.RequestsTotal.Add(1)
	if r.Method != http.MethodGet {
		g.writeError(w, r, model.NewAPIError(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed"))
		return
	}
	type providerInfo struct {
		ID           string                     `json:"id"`
		DisplayName  string                     `json:"display_name"`
		Capabilities model.ProviderCapabilities `json:"capabilities"`
	}
	providers := []providerInfo{}
	caps := map[string]model.ProviderCapabilities{}
	if g.reg != nil {
		for _, p := range g.reg.List() {
			c := p.Capabilities()
			providers = append(providers, providerInfo{ID: p.ID(), DisplayName: p.DisplayName(), Capabilities: c})
			caps[p.ID()] = c
		}
	}
	mode := "IDE / SOLO"
	native := true
	upstreamInfo := map[string]any{"channels": []string{"ide", "solo", "agent"}}
	nativeV5 := false
	if g.cfg != nil {
		upstreamInfo = map[string]any{
			"auth_host": g.cfg.TraeAuthHost,
			"gateway":   g.cfg.ModelGateway,
			"usage_api": g.cfg.UsageAPIHost,
			"channels":  []string{"ide", "solo", "agent"},
		}
		nativeV5 = g.cfg.NativeV5
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"version":        g.info.Version,
		"uptime_seconds": g.info.Uptime(),
		"mode":           mode,
		"native_tools":   native,
		"tool_execution": "client",
		"upstream":       upstreamInfo,
		"tools": map[string]any{
			"execution":      "client",
			"native":         native,
			"native_v5":      nativeV5,
			"prompt_bridge":  false,
			"parallel_calls": true,
			"protocols":      []string{"openai_chat", "openai_responses", "anthropic_messages"},
		},
		"providers":    providers,
		"capabilities": caps,
		"time":         time.Now().Unix(),
	})
}

func (g *Gateway) handleUsage(w http.ResponseWriter, r *http.Request) {
	g.metrics.RequestsTotal.Add(1)
	if r.Method != http.MethodGet {
		g.writeError(w, r, model.NewAPIError(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed"))
		return
	}
	auth, apiErr := g.authorize(r)
	if apiErr != nil {
		g.metrics.ErrorsTotal.Add(1)
		g.writeError(w, r, apiErr)
		return
	}
	defer auth.ReleaseQuota()
	if !auth.allows("chat") {
		g.metrics.ErrorsTotal.Add(1)
		g.writeError(w, r, model.NewAPIError(http.StatusForbidden, "scope_denied", "api key scope denied"))
		return
	}
	requestID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/usage/"), "/")
	if requestID == "" {
		g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_request", "request_id is required"))
		return
	}
	if g.db == nil || g.db.Read() == nil {
		g.writeError(w, r, model.NewAPIError(http.StatusNotFound, "not_found", "usage not found"))
		return
	}
	row, err := queryRowMap(g.db.Read(),
		"SELECT * FROM usage_events WHERE request_id = ? AND api_key_id = ? ORDER BY id DESC LIMIT 1",
		requestID, auth.KeyID)
	if err != nil {
		g.writeError(w, r, model.NewAPIError(http.StatusNotFound, "not_found", "usage not found"))
		return
	}
	billingOK := asBool(row["billing_ok"])
	status := "pending"
	if billingOK {
		status = "settled"
	}
	credits := math.Round(asFloat(row["credits"])*10000) / 10000
	writeJSON(w, http.StatusOK, map[string]any{
		"object":            "usage.event",
		"request_id":        asString(row["request_id"]),
		"model":             asString(row["model"]),
		"status":            asInt64(row["status"]),
		"created_at":        asInt64(row["created_at"]),
		"prompt_tokens":     asInt64(row["prompt_tokens"]),
		"completion_tokens": asInt64(row["completion_tokens"]),
		"total_tokens":      asInt64(row["total_tokens"]),
		"cached_tokens":     asInt64(row["cached_tokens"]),
		"credits":           credits,
		"billing_ok":        billingOK,
		"truncated":         asBool(row["truncated"]),
		"billing_status":    status,
	})
}
