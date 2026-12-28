// Package buddy 实现 buddy 后端：WorkBuddy 原生账号池
// （官方登录、令牌续期、账号页与管理接口、积分快照，以及按账号池选号直接请求官方对话接口）。
package buddy

import (
	"context"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/backends/buddy/migrations"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/egress"
	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/provider"
	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/storage"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

const (
	providerID  = "buddy"
	displayName = "Buddy"
	envPrefix   = "BUDDY_"
)

// Provider 是 buddy 后端实现：按账号池选号，用账号令牌直接请求官方对话接口。
type Provider struct {
	mu          sync.RWMutex
	cfg         *config.Config
	db          *store.DB
	id          string
	displayName string
	caps        model.ProviderCapabilities
	client      *http.Client
	inflight    atomic.Int64

	// accounts、auth 与 refresher 是原生账号池；数据库不可用时保持为空。
	accounts  *account.Store
	auth      *account.Service
	refresher *account.Refresher
	// acctClient 是账号池共用的上游客户端，积分查询也走它。
	acctClient *account.Client

	// creditsRefreshing 标记是否有积分刷新在进行；creditsRefreshedDay 记录最近一次每日刷新的日期。
	creditsRefreshing   atomic.Bool
	creditsMu           sync.Mutex
	creditsRefreshedDay string
	creditsLoopOnce     sync.Once

	// refreshSchedMu / refreshSchedDone 记录定时刷新（积分快照、令牌）当天各时刻是否已触发。
	refreshSchedMu   sync.Mutex
	refreshSchedDone map[string]string

	// nativeStats 记录原生账号的在途请求数与最近使用时间；nativeConversations 记录会话上次使用的账号。
	nativeMu             sync.Mutex
	nativeStats          map[string]*nativeStat
	nativeConversations  map[string]string
	nativeConversationAt map[string]int64
	// nativeCursors 记录每个候选集合的轮转游标，负载相同时按游标顺序轮转。
	nativeCursors map[string]int
	// nativeAuthRefreshes 记录各账号最近一次由对话链路触发的强制换票，避免并发失败重复换票。
	nativeAuthRefreshes map[string]nativeAuthRefresh
	// nativeRetryAfter 记录各账号最近一次错误响应里的 Retry-After（秒），失败上报时据此确定冷却时长。
	nativeRetryAfter sync.Map
}

// InflightStats 返回当前在途流式请求数、涉及的账号数与并发上限（0 表示不限制）。
func (p *Provider) InflightStats() (active, accounts, limit int) {
	active = int(p.inflight.Load())
	p.nativeMu.Lock()
	for _, st := range p.nativeStats {
		if st.inflight > 0 {
			accounts++
		}
	}
	p.nativeMu.Unlock()
	if active > accounts {
		accounts = 1
	}
	if p.nativeReady() {
		if records, err := p.accounts.List(context.Background()); err == nil {
			if conc := p.effectiveConcurrency(context.Background()); conc > 0 {
				limit = len(records) * conc
			}
		}
	}
	return
}

// New 读取 BUDDY_* 环境变量并构造 buddy Provider。
func New(cfg *config.Config, db *store.DB) provider.Provider {
	nativeDefault := false
	if cfg != nil {
		nativeDefault = cfg.NativeTools
	}
	caps := model.ProviderCapabilities{
		Tools:       config.EnvBool(envPrefix+"TOOLS", true),
		Multimodal:  config.EnvBool(envPrefix+"MULTIMODAL", true),
		NativeTools: config.EnvBool(envPrefix+"NATIVE_TOOLS", nativeDefault),
		Media:       config.EnvBool(envPrefix+"MEDIA", false),
		AccountPool: config.EnvBool(envPrefix+"ACCOUNT_POOL", true),
		Catalog:     config.EnvBool(envPrefix+"CATALOG", true),
		Maintenance: config.EnvBool(envPrefix+"MAINTENANCE", false),
	}

	p := &Provider{
		cfg:         cfg,
		db:          db,
		id:          providerID,
		displayName: displayName,
		caps:        caps,
		client:      egress.WrapClient(newHTTPClient(), providerID, egress.CachedPoolResolver(buddyPoolResolver(db))),
	}
	p.initAccountPool(cfg, db)
	return p
}

// initAccountPool 初始化原生账号池：建表、凭据加解密与登录服务。
// 迁移失败时只记录日志，管理端其余接口继续可用。
func (p *Provider) initAccountPool(cfg *config.Config, db *store.DB) {
	if db == nil {
		return
	}
	if err := migrations.Apply(context.Background(), db); err != nil {
		log.Printf("[%s] account pool migration failed: %v", providerID, err)
		return
	}
	var cipher storage.Cipher
	if cfg != nil && len(cfg.MasterKey) == 32 {
		if box, err := security.NewSecretBox(cfg.MasterKey); err == nil && box != nil {
			cipher = box
		}
	}
	st := account.NewStore(db, cipher)
	clientCfg := p.effectiveNativeConfig(context.Background())
	if cfg != nil && clientCfg.DeviceID == "" && clientCfg.DeviceIDFile == "" && strings.TrimSpace(cfg.DataDir) != "" {
		// 安装标识读不到机器码时会生成并持久化，默认放在数据目录下。
		clientCfg.DeviceIDFile = filepath.Join(cfg.DataDir, "buddy-device-id")
	}
	if resolver := buddyDeviceBucketResolver(db, buddyDeviceBucketShards()); resolver != nil {
		clientCfg.DeviceBucketOf = resolver
	}
	client := account.NewClient(clientCfg, egress.WrapClient(newHTTPClient(), providerID, egress.CachedPoolResolver(buddyPoolResolver(db))))
	p.accounts = st
	p.auth = account.NewService(st, client,
		envDuration(envPrefix+"LOGIN_POLL_INTERVAL", account.DefaultPollInterval),
		envDuration(envPrefix+"LOGIN_TIMEOUT", account.DefaultLoginTimeout))
	p.auth.SetOnReady(p.scheduleNewAccountCredits)
	p.refresher = account.NewRefresher(st, client,
		envDuration(envPrefix+"REFRESH_WINDOW", account.DefaultRefreshWindow))
	if cfg != nil {
		p.refresher.SetCreditCooldown(int64(cfg.CreditExhaustedCooldownFor(providerID)))
	}
	p.acctClient = client
	p.applyRefreshSpacing(context.Background())
	if config.EnvBool(envPrefix+"CREDITS_REFRESH", true) {
		p.startCreditsLoop()
		p.startUsageBillingLoop()
	}
	// 自动签到默认随账号池启动，实际是否执行由设置决定；可用 BUDDY_CHECKIN=0 整体关闭。
	if config.EnvBool(envPrefix+"CHECKIN", true) {
		p.startCheckinLoop()
	}
}

// accountConfigFromEnv 读取原生账号鉴权的上游参数；留空时使用官方默认值。
// 平台选择：BUDDY_PLATFORM 缺省为 WorkBuddy；设为 codebuddy/ide 等切换到 CodeBuddy CN。
func accountConfigFromEnv() account.Config {
	return account.Config{
		Endpoint:                  os.Getenv(envPrefix + "ENDPOINT"),
		Endpoints:                 endpointsFromEnv(),
		PrefixPath:                os.Getenv(envPrefix + "PREFIX_PATH"),
		Platform:                  os.Getenv(envPrefix + "PLATFORM"),
		UserAgent:                 os.Getenv(envPrefix + "UA"),
		IDEVersion:                os.Getenv(envPrefix + "IDE_VERSION"),
		ClientPlatform:            os.Getenv(envPrefix + "CLIENT_PLATFORM"),
		DeviceToken:               os.Getenv(envPrefix + "DEVICE_TOKEN"),
		DeviceTokenFile:           os.Getenv(envPrefix + "DEVICE_TOKEN_FILE"),
		DeviceTokenUnavailable:    os.Getenv(envPrefix + "DEVICE_TOKEN_UNAVAILABLE"),
		DeviceID:                  os.Getenv(envPrefix + "DEVICE_ID"),
		DeviceIDFile:              os.Getenv(envPrefix + "DEVICE_ID_FILE"),
		TuringSDKDir:              os.Getenv(envPrefix + "TURING_SDK_DIR"),
		TuringNode:                os.Getenv(envPrefix + "TURING_NODE"),
		TuringProductVersion:      os.Getenv(envPrefix + "TURING_PRODUCT_VERSION"),
		TuringEngine:              os.Getenv(envPrefix + "TURING_ENGINE"),
		TuringDeviceToken:         config.EnvBool(envPrefix+"TURING_TOKEN", true),
		EnterpriseSkipDeviceToken: config.EnvBool(envPrefix+"ENTERPRISE_SKIP_DEVICE_TOKEN", false),
		AccountMinInterval:        envAccountInterval(),
	}
}

// endpointsFromEnv 读取故障转移的候选来源：显式配置了 BUDDY_ENDPOINTS 时用它；
// 只配置了自定义接口地址（BUDDY_ENDPOINT）时只用它，不混入官方来源；
// 都没有时按平台使用官方来源（WorkBuddy 三个来源，CodeBuddy 仅 copilot.tencent.com）。
func endpointsFromEnv() []string {
	if endpoints := parseList(os.Getenv(envPrefix + "ENDPOINTS")); len(endpoints) > 0 {
		return endpoints
	}
	if strings.TrimSpace(os.Getenv(envPrefix+"ENDPOINT")) != "" {
		return nil
	}
	if account.PlatformKindOf(os.Getenv(envPrefix+"PLATFORM")) == account.PlatformCodeBuddy {
		return account.DefaultCodeBuddyEndpoints
	}
	return account.DefaultEndpoints
}

// platformKind 返回当前 Provider 选择的平台类型（默认 WorkBuddy）。
func (p *Provider) platformKind() account.PlatformKind {
	if p != nil && p.acctClient != nil {
		return p.acctClient.PlatformKind()
	}
	return account.PlatformKindOf(os.Getenv(envPrefix + "PLATFORM"))
}

// envAccountInterval 读取同一账号两次上游调用的最小间隔：时长字符串或秒数，默认 1 秒；
// 调得很小（如 1ms）即可视为关闭节奏。
func envAccountInterval() time.Duration {
	return envDuration(envPrefix+"ACCOUNT_MIN_INTERVAL", account.DefaultAccountInterval)
}

// envDuration 读取时长：支持秒数（可为小数）或 Go 时长字符串。
func envDuration(key string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	if secs, err := strconv.ParseFloat(raw, 64); err == nil {
		if secs <= 0 {
			return def
		}
		return time.Duration(secs * float64(time.Second))
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	return def
}

func (p *Provider) ID() string          { return p.id }
func (p *Provider) DisplayName() string { return p.displayName }

// ModelIDSeparator 声明管理接口里的模型 ID 使用 buddy- 前缀（与 /v1/models 一致），不使用 buddy/。
func (p *Provider) ModelIDSeparator() string { return "-" }

func (p *Provider) Capabilities() model.ProviderCapabilities { return p.caps }

// Models 返回内置的 WorkBuddy 对话模型目录。
// 内置目录来自官方客户端的产品配置，只在原生账号池里有账号时展示；
// 没有账号时不凭空列出无法调用的模型。
func (p *Provider) Models(ctx context.Context) ([]model.Model, error) {
	if p.platformKind() == account.PlatformCodeBuddy {
		// CodeBuddy CN 目录为 36 个模型，官方静态表未随项目提供：不编造列表；
		// 平台能力配置（36 模型/47 工具/24 agent）由 PlatformCapabilities 提供。
		return []model.Model{}, nil
	}
	if !p.hasNativeAccounts(ctx) {
		return []model.Model{}, nil
	}
	return mergeCatalog(nil), nil
}

// hasNativeAccounts 判断原生账号池里是否已有账号；账号池未就绪时视为没有。
func (p *Provider) hasNativeAccounts(ctx context.Context) bool {
	if p.accounts == nil || !p.accounts.Ready() {
		return false
	}
	records, err := p.accounts.List(ctx)
	if err != nil {
		return false
	}
	return len(records) > 0
}

// PickAccount 选号：密钥绑定了账号池时在池内的原生账号里选，未绑定时在整个原生账号池里选。
func (p *Provider) PickAccount(ctx context.Context, req *model.ChatRequest, policy model.PickPolicy) (*model.AccountRef, error) {
	if !p.nativeReady() {
		return nil, model.NewAPIError(http.StatusServiceUnavailable, providerID+"_pool_unavailable", "buddy account pool unavailable")
	}
	return p.pickNativeAccount(ctx, policy)
}

func (p *Provider) ReleaseAccount(accountID string) {
	p.releaseNativeAccount(accountID)
}

// ReportFailure 按上游错误更新原生账号状态：限流进入冷却，鉴权失败或会话被吊销标记为需要重新登录。
func (p *Provider) ReportFailure(accountID string, err error) {
	if err != nil {
		log.Printf("[%s] account %s failure: %v", p.id, accountID, err)
	}
	p.reportNativeFailure(context.Background(), accountID, err)
}

// buddyDeviceBucketResolver 把账号映射到设备桶（虚拟机器）：
// 账号在号池里时以号池为作用域，否则用默认作用域；再按账号哈希在作用域内分片，
// 让同一出口/号池下的账号不必共用同一台机器。号池绑定的网络出口同时用于签发设备令牌。
func buddyDeviceBucketResolver(db *store.DB, shards int) func(string) account.DeviceBucket {
	poolOf := buddyPoolResolver(db)
	if poolOf == nil {
		return nil
	}
	return func(accountID string) account.DeviceBucket {
		poolID := strings.TrimSpace(poolOf(accountID))
		return account.DeviceBucket{
			Key:    account.DeviceBucketKey(poolID, accountID, shards),
			PoolID: poolID,
		}
	}
}

// buddyDeviceBucketShards 读取设备桶在作用域内的分片数：默认 32，约每 6 个账号一台虚拟机器。
func buddyDeviceBucketShards() int {
	raw := strings.TrimSpace(os.Getenv(envPrefix + "DEVICE_BUCKET_SHARDS"))
	if raw == "" {
		return 32
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 32
	}
	if n > 1024 {
		n = 1024
	}
	return n
}

// buddyPoolResolver 查询账号所属账号池，供网络出口路由使用。
func buddyPoolResolver(db *store.DB) func(string) string {
	if db == nil || db.Read() == nil {
		return nil
	}
	return func(accountID string) string {
		var pool string
		if err := db.Read().QueryRowContext(context.Background(), "SELECT COALESCE(pool_id, '') FROM buddy_accounts WHERE id = ?", accountID).Scan(&pool); err != nil {
			return ""
		}
		return pool
	}
}

// newHTTPClient 创建带连接池的 HTTP 客户端；流式请求不设整体超时，由 ctx 控制。
func newHTTPClient() *http.Client {
	return egress.NewHTTPClient(0)
}

// parseList 解析逗号分隔列表并去重。
func parseList(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, part := range parts {
		item := strings.TrimSpace(part)
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	return out
}
