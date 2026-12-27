package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/provider"
	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

// --- 4031 摘除模型记录 ---

var detachedState = struct {
	sync.Mutex
	items map[string]map[string]int64
	db    *store.DB
}{items: map[string]map[string]int64{}}

// loadDetachedState 从 model_detached 表恢复账号×模型限流状态，并绑定持久化数据库。
func loadDetachedState(db *store.DB) {
	items := map[string]map[string]int64{}
	now := time.Now().Unix()
	if db != nil && db.Read() != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		rows, err := db.Read().QueryContext(ctx, "SELECT account_id, model, until FROM model_detached WHERE until > ?", now)
		if err == nil {
			for rows.Next() {
				var accountID, modelName string
				var until int64
				if rows.Scan(&accountID, &modelName, &until) == nil && accountID != "" && modelName != "" && until > now {
					if items[accountID] == nil {
						items[accountID] = map[string]int64{}
					}
					items[accountID][modelName] = until
				}
			}
			rows.Close()
		}
		cancel()
	}
	detachedState.Lock()
	detachedState.items = items
	detachedState.db = db
	detachedState.Unlock()
}

func nextMidnight() int64 {
	now := time.Now()
	tomorrow := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
	return tomorrow.Unix()
}

func noteModelDetached(accountID, modelName string) {
	noteModelDetachedUntil(accountID, modelName, nextMidnight())
}

// noteModelDetachedUntil 把账号×模型标记为不可用到指定时间；Trae 4031 用次日 0 点，
// Buddy 6000-6004 用错误文案里的恢复时间。
func noteModelDetachedUntil(accountID, modelName string, until int64) {
	if accountID == "" || modelName == "" {
		return
	}
	if until <= time.Now().Unix() {
		until = time.Now().Add(time.Minute).Unix()
	}
	detachedState.Lock()
	if detachedState.items == nil {
		detachedState.items = map[string]map[string]int64{}
	}
	if detachedState.items[accountID] == nil {
		detachedState.items[accountID] = map[string]int64{}
	}
	detachedState.items[accountID][modelName] = until
	db := detachedState.db
	detachedState.Unlock()
	if db != nil && db.Write() != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = db.Write().ExecContext(ctx,
			"INSERT INTO model_detached(account_id, model, until) VALUES(?,?,?) "+
				"ON CONFLICT(account_id, model) DO UPDATE SET until = excluded.until",
			accountID, modelName, until)
		_, _ = db.Write().ExecContext(ctx, "DELETE FROM model_detached WHERE until <= ?", time.Now().Unix())
	}
}

func isModelDetached(accountID, modelName string) bool {
	if accountID == "" || modelName == "" {
		return false
	}
	detachedState.Lock()
	defer detachedState.Unlock()
	byModel := detachedState.items[accountID]
	if byModel == nil {
		return false
	}
	until, ok := byModel[modelName]
	if !ok {
		return false
	}
	if until <= time.Now().Unix() {
		delete(byModel, modelName)
		return false
	}
	return true
}

// DetachedModelsFor 返回指定账号当前被 4031 摘除的模型列表。
func DetachedModelsFor(accountID string) []string {
	detachedState.Lock()
	defer detachedState.Unlock()
	now := time.Now().Unix()
	byModel := detachedState.items[accountID]
	out := make([]string, 0)
	for modelName, until := range byModel {
		if until <= now {
			delete(byModel, modelName)
			continue
		}
		out = append(out, modelName)
	}
	sort.Strings(out)
	return out
}

func detachedModelsFor(accountID string) []string {
	return DetachedModelsFor(accountID)
}

// detachedUntilForAccounts 返回给定账号在指定模型名上的恢复时间映射。
func detachedUntilForAccounts(accounts []string, names ...string) map[string]int64 {
	detachedState.Lock()
	defer detachedState.Unlock()
	now := time.Now().Unix()
	out := map[string]int64{}
	for _, accountID := range accounts {
		byModel := detachedState.items[accountID]
		for _, name := range names {
			if name == "" {
				continue
			}
			if until, ok := byModel[name]; ok && until > now {
				out[accountID] = until
				break
			}
		}
	}
	return out
}

// DetachedUntilFor 返回指定账号当前被限流/摘除的模型及恢复时间（Unix 秒）。
func DetachedUntilFor(accountID string) map[string]int64 {
	detachedState.Lock()
	defer detachedState.Unlock()
	now := time.Now().Unix()
	out := map[string]int64{}
	for modelName, until := range detachedState.items[accountID] {
		if until <= now {
			delete(detachedState.items[accountID], modelName)
			continue
		}
		out[modelName] = until
	}
	return out
}

// rateLimitResetRe 匹配 Buddy 错误文案里的恢复时间，例如「2026-12-26 14:24:15 UTC+8」。
var rateLimitResetRe = regexp.MustCompile(`(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2})\s*(?:UTC|GMT)([+-]\d{1,2})(?::(\d{2}))?`)

// parseRateLimitReset 解析错误文案里的恢复时间；解析失败返回 0。
func parseRateLimitReset(message string) int64 {
	m := rateLimitResetRe.FindStringSubmatch(message)
	if len(m) < 3 {
		return 0
	}
	sign := 1
	if strings.HasPrefix(m[2], "-") {
		sign = -1
	}
	hours, err := strconv.Atoi(strings.TrimLeft(m[2], "+-"))
	if err != nil {
		return 0
	}
	minutes := 0
	if len(m) > 3 && m[3] != "" {
		minutes, _ = strconv.Atoi(m[3])
	}
	loc := time.FixedZone("UTC"+m[2], sign*(hours*3600+minutes*60))
	t, err := time.ParseInLocation("2006-01-02 15:04:05", m[1], loc)
	if err != nil {
		return 0
	}
	return t.Unix()
}

// buddyModelRateLimitUntil 判断 Buddy 错误是否属于账号×模型用量频控（6000-6004），
// 返回恢复时间：优先解析错误文案里的恢复时间；解析不到时 6004 用次日 0 点，其余按 1 分钟。
func buddyModelRateLimitUntil(err error) (int64, bool) {
	var apiErr *model.APIError
	if !errors.As(err, &apiErr) || apiErr == nil {
		return 0, false
	}
	code := strings.TrimSpace(apiErr.Code)
	switch code {
	case "6000", "6001", "6002", "6003", "6004":
	default:
		if !strings.Contains(apiErr.Message, "切换其他模型") {
			return 0, false
		}
	}
	now := time.Now().Unix()
	if until := parseRateLimitReset(apiErr.Message); until > now {
		return until, true
	}
	if code == "6004" {
		return nextMidnight(), true
	}
	return time.Now().Add(time.Minute).Unix(), true
}

// isDetachedCode 判断错误是否属于上游 4031（账号没有该模型）。
// detachedAccountsFor 返回摘除指定模型的账号列表。
func detachedAccountsFor(names ...string) []string {
	detachedState.Lock()
	defer detachedState.Unlock()
	now := time.Now().Unix()
	seen := map[string]bool{}
	out := make([]string, 0)
	for accountID, byModel := range detachedState.items {
		for _, name := range names {
			if name == "" {
				continue
			}
			until, ok := byModel[name]
			if !ok {
				continue
			}
			if until <= now {
				delete(byModel, name)
				continue
			}
			if !seen[accountID] {
				seen[accountID] = true
				out = append(out, accountID)
			}
		}
	}
	return out
}

func isDetachedCode(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	if strings.Contains(msg, "(code 4031)") || strings.Contains(msg, "code=4031") || strings.Contains(msg, "4031") {
		return true
	}
	if apiErr, ok := err.(interface{ ErrorCode() string }); ok && apiErr.ErrorCode() == "4031" {
		return true
	}
	return false
}

// --- UUID 薄封装（委托 internal/core/security） ---

// namespaceURL 是 UUID v5 的 URL 命名空间，与 Python uuid.NAMESPACE_URL 一致。
var namespaceURL = []byte{0x6b, 0xa7, 0xb8, 0x11, 0x9d, 0xad, 0x11, 0xd1, 0x80, 0xb4, 0x00, 0xc0, 0x4f, 0xd4, 0x30, 0xc8}

func uuid5(namespace []byte, name string) string {
	return security.UUID5(namespace, name)
}

// uuid4 生成每请求独立的上游会话 UUID（对应 Python uuid.uuid4()）。
func uuid4() string {
	return security.UUID4()
}

// asUUID 规范化外部会话 ID；非法输入按 Python uuid5(NAMESPACE_URL, ...) 派生。
func asUUID(value string) string {
	return security.AsUUID(value)
}

func parseUUID(text string) (string, bool) {
	return security.ParseUUID(text)
}

func scopedSessionKey(value, namespace string) string {
	return security.ScopedSessionKey(value, namespace)
}

func explicitSessionKey(value, namespace string) (string, string) {
	external := asUUID(value)
	if external == "" {
		return "", ""
	}
	return scopedSessionKey(external, namespace), external
}

// modelKey 去掉上下档位后缀。
func modelKey(modelName string) string {
	key := strings.ToLower(strings.TrimSpace(modelName))
	for _, suffix := range []string{":1m", "-1m", "__max"} {
		if strings.HasSuffix(key, suffix) {
			return key[:len(key)-len(suffix)]
		}
	}
	return key
}

// randomHex 生成指定字节数的十六进制随机串。
func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// httpClient 返回复用连接的上游 HTTP 客户端。
func (g *Gateway) httpClient() *http.Client {
	if g != nil && g.client != nil {
		return g.client
	}
	return http.DefaultClient
}

const gatewayResponseHeaderTimeout = 60 * time.Second

// newGatewayHTTPClient 返回供上游请求使用的 HTTP 客户端（无总超时，流式读取靠 context 控制），
// 连接池与响应头超时口径与原 trae/upstream.NewHTTPClient 保持一致。
func newGatewayHTTPClient() *http.Client {
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          512,
		MaxIdleConnsPerHost:   128,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: gatewayResponseHeaderTimeout,
	}
	return &http.Client{Transport: transport}
}

// catalogOf 读取 provider 的模型目录快照；未实现 CatalogProvider 或无有效分组时返回 nil。
func catalogOf(ctx context.Context, prov provider.Provider) map[string]any {
	if prov == nil {
		return nil
	}
	cp, ok := prov.(provider.CatalogProvider)
	if !ok {
		return nil
	}
	catalog := cp.Catalog(ctx)
	if catalog == nil {
		return nil
	}
	if groups, _ := catalog["groups"].(map[string]any); len(groups) == 0 {
		return nil
	}
	return catalog
}
