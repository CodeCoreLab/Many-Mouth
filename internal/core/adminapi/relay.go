package adminapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/provider"
	reasoningmap "github.com/many-mouth/many-mouth/internal/core/reasoning"
	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

// RelayConfig 是 OpenAI 兼容中转后端可持久化的配置。
type RelayConfig struct {
	BaseURL     string
	APIKey      string
	ModelPrefix string
	Models      []string
}

// RelayProvider 是中转后端（xhx/buddy）需要实现的配置能力。
// Provider 本身通过 AdminHandler(Deps) http.Handler 暴露接口，满足 Backend。
type RelayProvider interface {
	ID() string
	DisplayName() string
	Capabilities() model.ProviderCapabilities
	Models(ctx context.Context) ([]model.Model, error)
	ConfigSnapshot() RelayConfig
	ApplyRelayConfig(cfg RelayConfig)
}

type relayStoredConfig struct {
	BaseURL     string   `json:"base_url"`
	APIKey      string   `json:"api_key,omitempty"`
	APIKeyEnc   string   `json:"api_key_enc,omitempty"`
	ModelPrefix string   `json:"model_prefix"`
	Models      []string `json:"models"`
}

// RelayConfigKey 返回后端配置在 settings 表中的 key。
func RelayConfigKey(providerID string) string {
	return "backend:" + providerID + ":config"
}

// RelayBoxFromConfig 根据配置中的 MasterKey 构造密钥加解密器；未配置返回 nil。
func RelayBoxFromConfig(cfg *config.Config) *security.SecretBox {
	if cfg == nil || len(cfg.MasterKey) != 32 {
		return nil
	}
	box, err := security.NewSecretBox(cfg.MasterKey)
	if err != nil {
		return nil
	}
	return box
}

// LoadRelayConfig 读取后端持久化配置；未配置返回 ok=false。
// box 非空时 API Key 会被解密；兼容早期明文存储。
func LoadRelayConfig(ctx context.Context, db *store.DB, providerID string, box *security.SecretBox) (RelayConfig, bool) {
	if db == nil || db.Read() == nil {
		return RelayConfig{}, false
	}
	raw, ok, err := db.GetSetting(ctx, RelayConfigKey(providerID))
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return RelayConfig{}, false
	}
	var stored relayStoredConfig
	if json.Unmarshal([]byte(raw), &stored) != nil {
		return RelayConfig{}, false
	}
	apiKey := stored.APIKey
	if stored.APIKeyEnc != "" {
		apiKey = ""
		if box != nil {
			if plain, err := box.Decrypt(stored.APIKeyEnc); err == nil {
				apiKey = plain
			}
		}
	}
	return RelayConfig{
		BaseURL:     stored.BaseURL,
		APIKey:      apiKey,
		ModelPrefix: stored.ModelPrefix,
		Models:      normalizeModels(stored.Models),
	}, true
}

func saveRelayConfig(ctx context.Context, db *store.DB, providerID string, cfg RelayConfig, box *security.SecretBox) error {
	stored := relayStoredConfig{
		BaseURL: cfg.BaseURL, APIKey: cfg.APIKey, ModelPrefix: cfg.ModelPrefix,
		Models: normalizeModels(cfg.Models),
	}
	if stored.APIKey != "" && box != nil {
		if encrypted, err := box.Encrypt(stored.APIKey); err == nil {
			stored.APIKeyEnc = encrypted
			stored.APIKey = ""
		}
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	return db.SetSetting(ctx, RelayConfigKey(providerID), string(raw))
}

func normalizeModels(models []string) []string {
	out := make([]string, 0, len(models))
	seen := map[string]bool{}
	for _, item := range models {
		item = strings.TrimSpace(item)
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	return out
}

func maskRelaySecret(secret string) string {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return ""
	}
	if len(secret) <= 8 {
		return "********"
	}
	return secret[:4] + "..." + secret[len(secret)-4:]
}

// NewRelayHandler 构造 OpenAI 兼容中转后端的标准管理接口（/config、/overview、/models）。
func NewRelayHandler(p RelayProvider, deps Deps) http.Handler {
	if p == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			WriteError(w, http.StatusServiceUnavailable, "provider unavailable")
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimSuffix(r.URL.Path, "/")
		if path == "" {
			path = "/"
		}
		switch path {
		case "/", "/overview":
			handleRelayOverview(w, r, p)
		case "/config":
			handleRelayConfig(w, r, p, deps)
		case "/models":
			handleRelayModels(w, r, p, deps)
		case "/usage", "/usage/overview":
			handleRelayUsageOverview(w, r, p, deps)
		case "/logs":
			handleRelayLogs(w, r, p, deps)
		default:
			if handleRelayCompat(w, r, p, deps) {
				return
			}
			WriteError(w, http.StatusNotFound, "not found")
		}
	})
}

func relayConfigPayload(cfg RelayConfig) map[string]any {
	models := cfg.Models
	if models == nil {
		models = []string{}
	}
	return map[string]any{
		"base_url":     cfg.BaseURL,
		"api_key":      maskRelaySecret(cfg.APIKey),
		"api_key_set":  strings.TrimSpace(cfg.APIKey) != "",
		"model_prefix": cfg.ModelPrefix,
		"models":       append([]string(nil), models...),
	}
}

func relayPayload(p RelayProvider, cfg RelayConfig) map[string]any {
	return map[string]any{
		"ok": true, "provider": p.ID(), "display_name": p.DisplayName(),
		"configured":  strings.TrimSpace(cfg.BaseURL) != "",
		"model_count": len(cfg.Models), "capabilities": p.Capabilities(),
		"config": relayConfigPayload(cfg),
	}
}

func handleRelayOverview(w http.ResponseWriter, r *http.Request, p RelayProvider) {
	if r.Method != http.MethodGet {
		WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	WriteJSON(w, http.StatusOK, relayPayload(p, p.ConfigSnapshot()))
}

func handleRelayConfig(w http.ResponseWriter, r *http.Request, p RelayProvider, deps Deps) {
	switch r.Method {
	case http.MethodGet:
		WriteJSON(w, http.StatusOK, relayPayload(p, p.ConfigSnapshot()))
		return
	case http.MethodPatch, http.MethodPut, http.MethodPost:
	default:
		WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if deps.DB == nil {
		WriteError(w, http.StatusInternalServerError, "database unavailable")
		return
	}
	var in struct {
		BaseURL     *string   `json:"base_url"`
		APIKey      *string   `json:"api_key"`
		ModelPrefix *string   `json:"model_prefix"`
		Models      *[]string `json:"models"`
	}
	if err := DecodeJSON(r, &in); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	cfg := p.ConfigSnapshot()
	if in.BaseURL != nil {
		base := strings.TrimRight(strings.TrimSpace(*in.BaseURL), "/")
		if base != "" && !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
			WriteError(w, http.StatusBadRequest, "base_url must start with http:// or https://")
			return
		}
		cfg.BaseURL = base
	}
	if in.APIKey != nil {
		if key := strings.TrimSpace(*in.APIKey); key != "" && key != maskRelaySecret(cfg.APIKey) {
			cfg.APIKey = key
		}
	}
	if in.ModelPrefix != nil {
		cfg.ModelPrefix = strings.TrimSpace(*in.ModelPrefix)
	}
	if in.Models != nil {
		cfg.Models = normalizeModels(*in.Models)
	}
	cfg.Models = normalizeModels(cfg.Models)
	if err := saveRelayConfig(r.Context(), deps.DB, p.ID(), cfg, deps.Box); err != nil {
		WriteError(w, http.StatusInternalServerError, "failed to save config")
		return
	}
	p.ApplyRelayConfig(cfg)
	WriteJSON(w, http.StatusOK, relayPayload(p, cfg))
}

func relayQueryRows(db *sql.DB, query string, args ...any) ([]map[string]any, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0)
	for rows.Next() {
		values := make([]any, len(cols))
		pointers := make([]any, len(cols))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		item := make(map[string]any, len(cols))
		for i, col := range cols {
			switch v := values[i].(type) {
			case []byte:
				item[col] = string(v)
			case nil:
				item[col] = nil
			default:
				item[col] = v
			}
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func relayInt(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	case string:
		var out int64
		for _, ch := range n {
			if ch < '0' || ch > '9' {
				break
			}
			out = out*10 + int64(ch-'0')
		}
		return out
	}
	return 0
}

func relayFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int64:
		return float64(n)
	case int:
		return float64(n)
	case string:
		var out float64
		var frac, div float64
		seenDot := false
		for _, ch := range n {
			if ch == '.' && !seenDot {
				seenDot = true
				continue
			}
			if ch < '0' || ch > '9' {
				break
			}
			d := float64(ch - '0')
			if seenDot {
				div *= 10
				frac += d / div
			} else {
				out = out*10 + d
			}
		}
		return out + frac
	}
	return 0
}

func relayStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func relayRangeStart(raw string, now time.Time) (time.Time, int64) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "week":
		offset := (int(now.Weekday()) + 6) % 7
		start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).AddDate(0, 0, -offset)
		return start, start.Unix()
	case "month":
		start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
		return start, start.Unix()
	case "all":
		return time.Unix(0, 0), 0
	default:
		start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		return start, start.Unix()
	}
}

type relayLevel struct {
	ID       string
	Requests int64
	Tokens   int64
	Credits  float64
}

func buildRelayRanking(rows []map[string]any, keyNames map[string]string, kind string) []map[string]any {
	items := make([]*relayLevel, 0, len(rows))
	var totalTokens int64
	var totalCredits float64
	for _, row := range rows {
		item := &relayLevel{
			ID: relayStr(row["id"]), Requests: relayInt(row["requests"]),
			Tokens: relayInt(row["tokens"]), Credits: relayFloat(row["credits"]),
		}
		totalTokens += item.Tokens
		totalCredits += item.Credits
		items = append(items, item)
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		name := item.ID
		if name == "" {
			if kind == "key" {
				name = "未绑定 Key"
			} else {
				name = "未知模型"
			}
		} else if kind == "key" {
			if v := keyNames[item.ID]; v != "" {
				name = v
			}
		}
		tokenShare, creditShare := 0.0, 0.0
		if totalTokens > 0 {
			tokenShare = float64(int64(float64(item.Tokens)/float64(totalTokens)*10000+0.5)) / 100
		}
		if totalCredits > 0 {
			creditShare = float64(int64(item.Credits/totalCredits*10000+0.5)) / 100
		}
		out = append(out, map[string]any{
			"id": item.ID, "name": name, "requests": item.Requests,
			"tokens": item.Tokens, "credits": item.Credits,
			"token_share": tokenShare, "credit_share": creditShare,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a := relayInt(out[i]["tokens"]) + int64(relayFloat(out[i]["credits"])*1000)
		b := relayInt(out[j]["tokens"]) + int64(relayFloat(out[j]["credits"])*1000)
		return a > b
	})
	return out
}

func handleRelayUsageOverview(w http.ResponseWriter, r *http.Request, p RelayProvider, deps Deps) {
	if r.Method != http.MethodGet {
		WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if deps.DB == nil || deps.DB.Read() == nil {
		WriteError(w, http.StatusInternalServerError, "database unavailable")
		return
	}
	rangeKey := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("range")))
	if rangeKey != "week" && rangeKey != "month" && rangeKey != "all" {
		rangeKey = "day"
	}
	now := time.Now()
	start, since := relayRangeStart(rangeKey, now)
	pid := p.ID()
	db := deps.DB.Read()
	summary := map[string]any{
		"requests": int64(0), "errors": int64(0), "prompt_tokens": int64(0),
		"completion_tokens": int64(0), "tokens": int64(0), "credits": 0.0, "models": int64(0),
	}
	if rows, err := relayQueryRows(db,
		"SELECT COUNT(*) AS requests, COALESCE(SUM(CASE WHEN status >= 400 THEN 1 ELSE 0 END),0) AS errors, "+
			"COALESCE(SUM(prompt_tokens),0) AS prompt_tokens, COALESCE(SUM(completion_tokens),0) AS completion_tokens, "+
			"COALESCE(SUM(total_tokens),0) AS tokens, COALESCE(SUM(credits),0) AS credits, "+
			"COUNT(DISTINCT CASE WHEN model <> '' THEN model END) AS models "+
			"FROM usage_events WHERE COALESCE(NULLIF(provider,''),'trae') = ? AND created_at >= ?", pid, since); err == nil && len(rows) > 0 {
		row := rows[0]
		summary["requests"] = relayInt(row["requests"])
		summary["errors"] = relayInt(row["errors"])
		summary["prompt_tokens"] = relayInt(row["prompt_tokens"])
		summary["completion_tokens"] = relayInt(row["completion_tokens"])
		summary["tokens"] = relayInt(row["tokens"])
		summary["credits"] = float64(int64(relayFloat(row["credits"])*10000+0.5)) / 10000
		summary["models"] = relayInt(row["models"])
	}
	keyNames := map[string]string{}
	if rows, err := relayQueryRows(db, "SELECT id, name FROM api_keys"); err == nil {
		for _, row := range rows {
			if id := relayStr(row["id"]); id != "" {
				keyNames[id] = relayStr(row["name"])
			}
		}
	}
	modelRows, _ := relayQueryRows(db,
		"SELECT model AS id, COUNT(*) AS requests, COALESCE(SUM(total_tokens),0) AS tokens, "+
			"COALESCE(SUM(credits),0) AS credits FROM usage_events "+
			"WHERE COALESCE(NULLIF(provider,''),'trae') = ? AND created_at >= ? GROUP BY model", pid, since)
	keyRows, _ := relayQueryRows(db,
		"SELECT api_key_id AS id, COUNT(*) AS requests, COALESCE(SUM(total_tokens),0) AS tokens, "+
			"COALESCE(SUM(credits),0) AS credits FROM usage_events "+
			"WHERE COALESCE(NULLIF(provider,''),'trae') = ? AND created_at >= ? GROUP BY api_key_id", pid, since)
	WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "provider": pid, "range": rangeKey,
		"range_info":   map[string]any{"start": since, "end": now.Unix(), "start_day": start.Format("2006-01-02")},
		"generated_at": now.Unix(),
		"summary":      summary,
		"by_model":     buildRelayRanking(modelRows, keyNames, "model"),
		"by_key":       buildRelayRanking(keyRows, keyNames, "key"),
		"live": map[string]any{
			"concurrency":           map[string]any{"active": 0, "limit": 0, "accounts": 0, "models": 0},
			"avg_tokens_per_second": 0.0,
			"request_rate":          map[string]any{"per_minute": make([]int, 24), "today_avg": 0.0, "today_peak": 0, "max_peak": 0, "min_peak": 0},
		},
		"breakdown_range": rangeKey,
		"breakdown_totals": map[string]any{
			"tokens": summary["tokens"], "credits": summary["credits"], "requests": summary["requests"],
		},
		"month": map[string]any{"tokens": summary["tokens"], "credits": summary["credits"], "models": summary["models"]},
	})
}

func handleRelayLogs(w http.ResponseWriter, r *http.Request, p RelayProvider, deps Deps) {
	if r.Method == http.MethodDelete {
		if deps.DB == nil || deps.DB.Write() == nil {
			WriteError(w, http.StatusInternalServerError, "database unavailable")
			return
		}
		res, err := deps.DB.Write().ExecContext(r.Context(), "DELETE FROM usage_events WHERE COALESCE(NULLIF(provider,''),'trae') = ?", p.ID())
		if err != nil {
			WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
		removed, _ := res.RowsAffected()
		WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": removed})
		return
	}
	if r.Method != http.MethodGet {
		WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if deps.DB == nil || deps.DB.Read() == nil {
		WriteError(w, http.StatusInternalServerError, "database unavailable")
		return
	}
	q := r.URL.Query()
	days := 1
	switch strings.ToLower(strings.TrimSpace(q.Get("range"))) {
	case "7d":
		days = 7
	case "14d":
		days = 14
	case "30d":
		days = 30
	case "90d":
		days = 90
	}
	since := time.Now().Unix() - int64(days)*config.SecondsPerDay
	clauses := []string{"COALESCE(NULLIF(provider,''),'trae') = ?", "created_at >= ?"}
	args := []any{p.ID(), since}
	if v := strings.TrimSpace(q.Get("key")); v != "" {
		clauses = append(clauses, "api_key_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(q.Get("model")); v != "" {
		clauses = append(clauses, "model LIKE ?")
		args = append(args, "%"+v+"%")
	}
	if v := strings.TrimSpace(q.Get("request_id")); v != "" {
		clauses = append(clauses, "request_id = ?")
		args = append(args, v)
	}
	// 来源 IP 模糊匹配，与 trae 日志保持一致。
	if v := strings.TrimSpace(q.Get("ip")); v != "" {
		clauses = append(clauses, "source_ip LIKE ?")
		args = append(args, "%"+v+"%")
	}
	// 扣费类型：筛选规则与每行 charge_type 的判定（relayChargeType）保持一致。
	if clause := relayChargeTypeClause(strings.TrimSpace(q.Get("charge_type"))); clause != "" {
		clauses = append(clauses, clause)
	}
	if q.Get("errors") == "true" || q.Get("errors") == "1" {
		clauses = append(clauses, "(status >= 400 OR error <> '')")
	}
	if q.Get("success") == "true" || q.Get("success") == "1" {
		clauses = append(clauses, "(status >= 200 AND status < 400 AND error = '')")
	}
	limit := 50
	if n := int(relayInt(q.Get("limit"))); n > 0 {
		limit = n
	}
	if limit > 200 {
		limit = 200
	}
	offset := int(relayInt(q.Get("offset")))
	if offset < 0 {
		offset = 0
	}
	where := " WHERE " + strings.Join(clauses, " AND ")
	db := deps.DB.Read()
	accountLabels := map[string]string{}
	if labeler, ok := p.(interface {
		AccountLabelMap(context.Context) map[string]string
	}); ok {
		accountLabels = labeler.AccountLabelMap(r.Context())
	}
	items := []map[string]any{}
	total := int64(0)
	queryArgs := append(append([]any{}, args...), limit, offset)
	if rows, err := relayQueryRows(db, "SELECT * FROM usage_events"+where+" ORDER BY id DESC LIMIT ? OFFSET ?", queryArgs...); err == nil {
		for _, row := range rows {
			var credits any
			if v := relayFloat(row["credits"]); v != 0 {
				credits = float64(int64(v*10000+0.5)) / 10000
			}
			accountID := relayStr(row["account_id"])
			accountLabel := accountLabels[accountID]
			if accountLabel == "" {
				accountLabel = accountID
			}
			endpoint := relayStr(row["endpoint"])
			promptTokens := relayInt(row["prompt_tokens"])
			cachedTokens := relayInt(row["cached_tokens"])
			cacheHitRate := 0.0
			if promptTokens > 0 && cachedTokens > 0 {
				cacheHitRate = float64(int64(float64(cachedTokens)/float64(promptTokens)*10000+0.5)) / 100
			}
			items = append(items, map[string]any{
				"id": relayInt(row["id"]), "request_id": relayStr(row["request_id"]),
				"time": relayInt(row["created_at"]), "key_id": relayStr(row["api_key_id"]),
				"ip": relayStr(row["source_ip"]), "account_id": accountID, "account_label": accountLabel,
				"model": relayStr(row["model"]), "endpoint": endpoint,
				"status": relayInt(row["status"]), "prompt_tokens": promptTokens,
				"completion_tokens": relayInt(row["completion_tokens"]),
				"total_tokens":      relayInt(row["total_tokens"]), "cached_tokens": cachedTokens,
				"cache_hit_rate": cacheHitRate,
				"first_token_ms": relayInt(row["first_token_ms"]), "total_ms": relayInt(row["latency_ms"]),
				"credits": credits, "error_code": relayStr(row["error"]),
				"reasoning_effort": relayStr(row["reasoning_effort"]), "provider": p.ID(),
				"context_window": relayInt(row["context_window"]), "billing_type": relayStr(row["billing_type"]),
				"charge_type": relayChargeType(endpoint), "tools_used": false, "tool_calls": relayInt(row["tool_calls"]),
				"transport": relayStr(row["transport"]), "truncated": false, "context_compacted": false,
			})
		}
	}
	if rows, err := relayQueryRows(db, "SELECT COUNT(*) AS n FROM usage_events"+where, args...); err == nil && len(rows) > 0 {
		total = relayInt(rows[0]["n"])
	}
	WriteJSON(w, http.StatusOK, map[string]any{"items": items, "total": total, "limit": limit, "offset": offset})
}

// relayChargeType 按端点路径判断扣费类型：路径含 images 为图片，含 videos 为视频，其余为文本。
func relayChargeType(endpoint string) string {
	if strings.Contains(endpoint, "images") {
		return "image"
	}
	if strings.Contains(endpoint, "videos") {
		return "video"
	}
	return "text"
}

// relayChargeTypeClause 返回扣费类型的筛选条件，判定规则与 relayChargeType 一致；
// instr 区分大小写且不解析通配符，等价于 strings.Contains。无法识别的类型不筛选。
func relayChargeTypeClause(chargeType string) string {
	switch strings.ToLower(chargeType) {
	case "image":
		return "instr(COALESCE(endpoint,''), 'images') > 0"
	case "video":
		return "instr(COALESCE(endpoint,''), 'images') = 0 AND instr(COALESCE(endpoint,''), 'videos') > 0"
	case "text":
		return "instr(COALESCE(endpoint,''), 'images') = 0 AND instr(COALESCE(endpoint,''), 'videos') = 0"
	}
	return ""
}

func handleRelayModels(w http.ResponseWriter, r *http.Request, p RelayProvider, deps Deps) {
	if r.Method != http.MethodGet {
		WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	items, err := p.Models(r.Context())
	if err != nil {
		WriteError(w, http.StatusBadGateway, err.Error())
		return
	}
	pid := p.ID()
	sep := provider.ModelIDPrefixSep(p)
	mappingEnabled := deps.Cfg != nil && deps.Cfg.ReasoningMapping
	out := make([]map[string]any, 0, len(items))
	for _, m := range items {
		id := m.ID
		if pid != "" && !strings.HasPrefix(id, pid+sep) {
			id = pid + sep + id
		}
		name := m.Name
		if name == "" {
			name = m.ID
		}
		levels := reasoningmap.MapLevels(pid, m.ReasoningLevels, mappingEnabled)
		defaultLevel := reasoningmap.MapDefault(pid, m.DefaultReasoningLevel, mappingEnabled)
		var contextWindow, maxContext, maxOutput, promptMax, usageCost any
		if m.ContextWindow > 0 {
			contextWindow = m.ContextWindow
		}
		if m.MaxContext > 0 {
			maxContext = m.MaxContext
		}
		if m.MaxOutput > 0 {
			maxOutput = m.MaxOutput
		}
		if m.PromptMaxTokens > 0 {
			promptMax = m.PromptMaxTokens
		}
		if m.UsageCost != nil {
			usageCost = *m.UsageCost
		}
		providerID := m.Provider
		if providerID == "" {
			providerID = pid
		}
		series := m.Series
		if series == "" {
			series = providerID
		}
		out = append(out, map[string]any{
			"id": id, "name": name, "provider": providerID, "series": series, "channels": []string{},
			"context_window": contextWindow, "max_context": maxContext, "max_output": maxOutput,
			"prompt_max_tokens": promptMax, "reasoning_levels": levels,
			"default_reasoning_level": defaultLevel, "multimodal": m.Multimodal,
			"tools_supported": m.ToolsSupported, "max_mode": m.MaxMode, "account_count": 0,
			"provider_models": []string{}, "usage_cost": usageCost,
		})
	}
	WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "models": out})
}
