package xhx

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// 版本策略：官方桌面客户端启动时对 GET /api/web/client/v1/version_policy 取值，
// 按 latest_version / min_supported_version 决定升级动作（见客户端 buildPolicyUrl/parsePolicy）。
// 网关若把 X-Client-Version 写死成常量，上游抬高 latest_version / min_supported_version 后
// 仍自称旧版本，可能被当成非官方客户端或落进强制升级分支。
// 这里用同一接口把 latest_version 作为默认版本号；拉取失败一律回退编译期常量 clientVersion。
// 策略状态挂在 apiClient 实例上（versionLatest/versionLastTry），不放包级变量：
// 同进程内多个 origin 的客户端互不影响，也不会有后台真实拉取污染其他实例。
const (
	versionPolicyPath    = "/api/web/client/v1/version_policy"
	versionPolicyChannel = "stable"
	versionPolicyArch    = "x64"
	versionPolicyTTL     = 6 * time.Hour
	versionPolicyRetry   = 30 * time.Minute
	versionPolicyTimeout = 10 * time.Second
)

var versionSemverRe = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

// versionPolicy 是 version_policy 接口 data 的最小子集（校验项与官方客户端 parsePolicy 一致）。
type versionPolicy struct {
	Platform            string
	Arch                string
	Channel             string
	LatestVersion       string
	MinSupportedVersion string
	NeedUpgrade         bool
	ForceUpgrade        bool
}

// currentClientVersion 返回本客户端对外声明的版本号（不带 v 前缀）：策略命中用 latest_version，否则回退常量。
func (c *apiClient) currentClientVersion() string {
	if c == nil {
		return clientVersion
	}
	c.versionMu.RLock()
	v := c.versionLatest
	c.versionMu.RUnlock()
	if v != "" {
		return v
	}
	return clientVersion
}

// currentClientVersionV 返回带 v 前缀的版本号（渲染层头与 agent 头使用）。
func (c *apiClient) currentClientVersionV() string {
	return "v" + strings.TrimPrefix(c.currentClientVersion(), "v")
}

// fetchVersionPolicy 拉取一次版本策略并在成功时更新进程内缓存；失败不改缓存（保持旧值或常量回退）。
// 接口公开无鉴权，不需要 token。ponytail: 只消费 latest_version，force_upgrade/min_supported_version
// 不告警不落事件；升级路径 = 拿到 store 后在 refreshVersionPolicyIfDue 里补 addEvent。
func (c *apiClient) fetchVersionPolicy(ctx context.Context) (versionPolicy, error) {
	if c == nil {
		return versionPolicy{}, errors.New("nil api client")
	}
	data, err := c.requestJSONWithTimeout(ctx, http.MethodGet, versionPolicyPath, nil, "", nil, map[string]string{
		"platform":        clientOS, // 服务端只认 windows/macos/linux
		"arch":            versionPolicyArch,
		"current_version": c.currentClientVersion(),
		"channel":         versionPolicyChannel,
	}, versionPolicyTimeout)
	if err != nil {
		return versionPolicy{}, err
	}
	needUpgrade, okNeed := data["need_upgrade"].(bool)
	forceUpgrade, okForce := data["force_upgrade"].(bool)
	pol := versionPolicy{
		Platform:            strValue(data["platform"]),
		Arch:                strValue(data["arch"]),
		Channel:             strValue(data["channel"]),
		LatestVersion:       strValue(data["latest_version"]),
		MinSupportedVersion: strValue(data["min_supported_version"]),
		NeedUpgrade:         needUpgrade,
		ForceUpgrade:        forceUpgrade,
	}
	// 与官方 parsePolicy 同源的形状校验：字段缺失或类型不对视为无效响应，不更新缓存。
	if pol.Platform != clientOS || pol.Arch != versionPolicyArch || !okNeed || !okForce ||
		!versionSemverRe.MatchString(pol.LatestVersion) || !versionSemverRe.MatchString(pol.MinSupportedVersion) {
		return versionPolicy{}, &apiError{
			Status:   http.StatusOK,
			Code:     "invalid_version_policy",
			Message:  "版本策略响应字段不符合预期",
			Endpoint: versionPolicyPath,
		}
	}
	c.versionMu.Lock()
	c.versionLatest = pol.LatestVersion
	c.versionMu.Unlock()
	return pol, nil
}

// refreshVersionPolicyIfDue 按 TTL 节流刷新版本策略：仅官方域名执行，失败按短退避重试，不阻塞调用方。
func (c *apiClient) refreshVersionPolicyIfDue(ctx context.Context) {
	if c == nil || !isOfficialHost(c.origin) {
		return
	}
	c.versionMu.Lock()
	if !c.versionLastTry.IsZero() {
		wait := versionPolicyTTL
		if c.versionLatest == "" {
			wait = versionPolicyRetry // 上次未成功：短退避，尽快拿到可用版本号
		}
		if time.Since(c.versionLastTry) < wait {
			c.versionMu.Unlock()
			return
		}
	}
	c.versionLastTry = time.Now()
	c.versionMu.Unlock()
	_, _ = c.fetchVersionPolicy(ctx)
}

// refreshVersionPolicyIfDue 委托当前客户端实例；api 尚未构建时直接跳过。
func (p *Provider) refreshVersionPolicyIfDue(ctx context.Context) {
	if p == nil || p.api == nil {
		return
	}
	p.api.refreshVersionPolicyIfDue(ctx)
}
