package xhx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/many-mouth/many-mouth/internal/core/egress"
)

const (
	activityCode       = "2026-winter"
	activityClientPage = "local-agent"
)

// activityPollBackoffs 是 local_turns/status 轮询的退避间隔（官方 2s/10s/20s/30s/60s）。
var activityPollBackoffs = []time.Duration{2 * time.Second, 10 * time.Second, 20 * time.Second, 30 * time.Second, 60 * time.Second}

// activityTurnID 按官方公式生成首轮 turn_id：UUIDv5(NAMESPACE_URL, '["desktop-activity-first-turn","<session>","2026-winter"]')。
func activityTurnID(sessionID string) string {
	payload, _ := json.Marshal([]string{"desktop-activity-first-turn", sessionID, activityCode})
	return uuid.NewSHA1(uuid.NameSpaceURL, payload).String()
}

// activityCheckinStatus 取 local_turns 响应里的 checkin.status。
func activityCheckinStatus(data map[string]any) string {
	if data == nil {
		return ""
	}
	checkin, _ := data["checkin"].(map[string]any)
	return strings.TrimSpace(strValue(checkin["status"]))
}

// communityOriginFor 按官方桌面端映射把主站 origin 换成社区服务 origin。
// 非官方自定义 origin（含测试网关）回退到同一 origin，便于本地验证。
func communityOriginFor(origin string) string {
	origin = strings.TrimRight(strings.TrimSpace(origin), "/")
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return "https://community.xiaohuanxiong.com"
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	switch host {
	case "xiaohuanxiong.com", "www.xiaohuanxiong.com":
		return "https://community.xiaohuanxiong.com"
	case "code-test.xiaohuanxiong.com":
		return "https://community-test.xiaohuanxiong.com"
	case "pre.xiaohuanxiong.com":
		return "https://community-pre.xiaohuanxiong.com"
	}
	if isOfficialHost(origin) {
		// 官方未在映射表中的子域（如 code-stage）与客户端一致：活动不可用。
		return ""
	}
	return origin
}

func (c *apiClient) communityOrigin() string {
	if c == nil {
		return ""
	}
	return communityOriginFor(c.origin)
}

// doRawJSON 发送一个不附加 Node 默认头的 JSON 请求，用于严格对齐官方请求形态的接口。
func (c *apiClient) doRawJSON(ctx context.Context, method, fullURL string, body any, headers map[string]string, timeout time.Duration) (map[string]any, int, error) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(rctx, method, fullURL, reader)
	if err != nil {
		return nil, 0, err
	}
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	payload := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if jerr := json.Unmarshal(raw, &payload); jerr != nil {
			return nil, resp.StatusCode, &apiError{
				Status: resp.StatusCode, Code: fmt.Sprintf("http_%d", resp.StatusCode),
				Message:  fmt.Sprintf("%s: HTTP %d non-JSON response: %s", fullURL, resp.StatusCode, truncateString(string(raw), 200)),
				Endpoint: fullURL,
			}
		}
	}
	return payload, resp.StatusCode, nil
}

func (c *apiClient) communityRequest(ctx context.Context, method, path string, body map[string]any, token string, timeout time.Duration) (map[string]any, error) {
	origin := c.communityOrigin()
	if origin == "" {
		return nil, errors.New("当前环境未配置社区活动服务")
	}
	headers := map[string]string{"Authorization": "Bearer " + strings.TrimSpace(token)}
	if body != nil {
		headers["Content-Type"] = "application/json"
	}
	payload, status, err := c.doRawJSON(ctx, method, origin+"/api/web/community/v1/"+strings.TrimLeft(path, "/"), body, headers, timeout)
	if err != nil {
		return nil, err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return nil, &apiError{Status: status, Code: fmt.Sprintf("http_%d", status), Message: firstNonEmptyString(strValue(payload["message"]), fmt.Sprintf("HTTP %d", status)), Endpoint: path}
	}
	if strings.TrimSpace(strValue(payload["biz_code"])) != "success" {
		return nil, &apiError{Status: status, Code: strValue(payload["biz_code"]), Message: firstNonEmptyString(strValue(payload["message"]), fmt.Sprintf("HTTP %d code=%s", status, strValue(payload["biz_code"]))), Endpoint: path}
	}
	data, _ := payload["data"].(map[string]any)
	if data == nil {
		data = map[string]any{}
	}
	return data, nil
}

func (c *apiClient) communityCheckinCalendar(ctx context.Context, token string) (map[string]any, error) {
	return c.communityRequest(ctx, http.MethodGet, "activities/"+activityCode+"/checkin/calendar", nil, token, 8*time.Second)
}

func (c *apiClient) communityConsent(ctx context.Context, token string) (bool, error) {
	data, err := c.communityRequest(ctx, http.MethodGet, "winter/consent", nil, token, 8*time.Second)
	if err != nil {
		return false, err
	}
	accepted, ok := data["accepted"].(bool)
	if !ok {
		return false, errors.New("社区活动同意状态响应缺少 accepted")
	}
	return accepted, nil
}

func (c *apiClient) acceptCommunityConsent(ctx context.Context, token string) (bool, error) {
	data, err := c.communityRequest(ctx, http.MethodPost, "winter/consent", map[string]any{"accepted": true}, token, 8*time.Second)
	if err != nil {
		return false, err
	}
	accepted, ok := data["accepted"].(bool)
	if !ok || !accepted {
		return false, errors.New("社区活动同意状态未确认")
	}
	return accepted, nil
}

func (c *apiClient) activityCases(ctx context.Context, date string) (map[string]any, error) {
	if strings.TrimSpace(date) == "" {
		date = activityDate(time.Now())
	}
	query := url.Values{}
	query.Set("activity_code", activityCode)
	query.Set("date", date)
	fullURL := c.origin + "/api/web/office/v3/activity_cases?" + query.Encode()
	payload, status, err := c.doRawJSON(ctx, http.MethodGet, fullURL, nil, nil, 8*time.Second)
	if err != nil {
		return nil, err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return nil, &apiError{Status: status, Code: fmt.Sprintf("http_%d", status), Message: firstNonEmptyString(strValue(payload["message"]), fmt.Sprintf("HTTP %d", status)), Endpoint: "/api/web/office/v3/activity_cases"}
	}
	if codeString(payload["code"]) != "0" {
		return nil, &apiError{Status: status, Code: codeString(payload["code"]), Message: firstNonEmptyString(strValue(payload["message"]), fmt.Sprintf("HTTP %d code=%s", status, codeString(payload["code"]))), Endpoint: "/api/web/office/v3/activity_cases"}
	}
	data, _ := payload["data"].(map[string]any)
	if data == nil || strValue(data["activity_code"]) != activityCode {
		return nil, errors.New("活动案例响应不匹配")
	}
	return data, nil
}

func codeString(v any) string {
	if v == nil {
		return ""
	}
	switch n := v.(type) {
	case float64:
		if n == 0 {
			return "0"
		}
		return fmt.Sprintf("%.0f", n)
	case int:
		return strconv.Itoa(n)
	case int64:
		return strconv.FormatInt(n, 10)
	case string:
		return strings.TrimSpace(n)
	}
	return fmt.Sprint(v)
}

func validPrintableHeaderValue(v string) bool {
	if len(v) < 1 || len(v) > 100 {
		return false
	}
	for _, ch := range v {
		if ch < 0x21 || ch > 0x7e {
			return false
		}
	}
	return true
}

func (c *apiClient) activityHeaders(token string) map[string]string {
	h := map[string]string{
		"Authorization":   "Bearer " + strings.TrimSpace(token),
		"Content-Type":    "application/json",
		"Accept":          "*/*",
		"Accept-Language": "zh-CN",
		"Origin":          "raccoon-desktop://shell",
		"User-Agent":      desktopBrowserUA,
	}
	platform, version := "", ""
	if c != nil {
		platform = c.rendererPlatform
		version = c.rendererVersion
	}
	for k, v := range map[string]string{
		"X-Client-Name":     runtimeClientName,
		"X-Client-Platform": platform,
		"X-Client-Version":  version,
		"X-Client-Page":     activityClientPage,
	} {
		if validPrintableHeaderValue(v) {
			h[k] = v
		}
	}
	return h
}

func (c *apiClient) activityLocalTurn(ctx context.Context, token string, body map[string]any, action string) (map[string]any, error) {
	path := "/api/web/office/v3/activity_cases/local_turns"
	if suffix := strings.TrimSpace(action); suffix != "" {
		path += "/" + strings.TrimLeft(suffix, "/")
	}
	headers := c.activityHeaders(token)
	fullURL := c.origin + path
	noAction := strings.TrimSpace(action) == ""
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		payload, status, err := c.doRawJSON(ctx, http.MethodPost, fullURL, body, headers, 8*time.Second)
		if err != nil {
			// 官方仅无 action 时对网络错误/502/503/504 重试一次；带 action 不重试。
			if attempt == 0 && noAction {
				lastErr = err
				continue
			}
			return nil, err
		}
		if attempt == 0 && noAction && (status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout) {
			lastErr = &apiError{Status: status, Code: fmt.Sprintf("http_%d", status), Message: fmt.Sprintf("local_turns HTTP %d", status), Endpoint: path}
			continue
		}
		if status < http.StatusOK || status >= http.StatusMultipleChoices {
			return nil, &apiError{Status: status, Code: fmt.Sprintf("http_%d", status), Message: firstNonEmptyString(strValue(payload["message"]), fmt.Sprintf("HTTP %d", status)), Endpoint: path}
		}
		if codeString(payload["code"]) != "0" {
			return nil, &apiError{Status: status, Code: codeString(payload["code"]), Message: firstNonEmptyString(strValue(payload["message"]), fmt.Sprintf("HTTP %d code=%s", status, codeString(payload["code"]))), Endpoint: path}
		}
		data, _ := payload["data"].(map[string]any)
		if data == nil {
			return nil, errors.New("活动轮次响应缺少 data")
		}
		for _, key := range []string{"activity_code", "session_id", "turn_id"} {
			if strValue(data[key]) != strValue(body[key]) {
				return nil, fmt.Errorf("活动轮次响应 %s 不匹配", key)
			}
		}
		// 官方 local_turns 不校验 checkin.status 枚举；未知状态交由调用方按 pending 处理。
		return data, nil
	}
	return nil, lastErr
}

func (c *apiClient) onlineActivities(ctx context.Context, token, org string) (map[string]any, error) {
	headers := c.rendererHeaders(org)
	return c.requestJSONWithTimeout(ctx, http.MethodGet, "/api/web/office/v3/online_activities", nil, token, headers, nil, 15*time.Second)
}

func (c *apiClient) currentOnlineActivity(ctx context.Context, token, org string) (map[string]any, error) {
	headers := c.rendererHeaders(org)
	data, err := c.requestJSONWithTimeout(ctx, http.MethodGet, "/api/web/office/v3/online_activities/current", nil, token, headers, nil, 15*time.Second)
	if err != nil {
		return nil, err
	}
	switch status := strings.TrimSpace(strValue(data["status"])); status {
	case "not_configured", "not_started", "active", "ended":
	default:
		return nil, fmt.Errorf("未知线上活动状态: %s", status)
	}
	startAt := strings.TrimSpace(strValue(data["start_at"]))
	endAt := strings.TrimSpace(strValue(data["end_at"]))
	if (startAt == "") != (endAt == "") {
		return nil, fmt.Errorf("线上活动开始/结束时间必须同时为空或同时存在")
	}
	if startAt != "" {
		if _, err := time.Parse(time.RFC3339, startAt); err != nil {
			return nil, fmt.Errorf("线上活动 start_at 无法解析: %w", err)
		}
		if _, err := time.Parse(time.RFC3339, endAt); err != nil {
			return nil, fmt.Errorf("线上活动 end_at 无法解析: %w", err)
		}
	}
	return data, nil
}

func (c *apiClient) onlineActivityQualification(ctx context.Context, token, org string) (map[string]any, error) {
	headers := c.rendererHeaders(org)
	return c.requestJSONWithTimeout(ctx, http.MethodGet, "/api/web/office/v3/online_activities/qualification", nil, token, headers, nil, 15*time.Second)
}

func (c *apiClient) participateOnlineActivity(ctx context.Context, token, org string, body map[string]any) (map[string]any, error) {
	headers := c.rendererHeaders(org)
	return c.requestJSONWithTimeout(ctx, http.MethodPost, "/api/web/office/v3/online_activities/participation", body, token, headers, nil, 15*time.Second)
}

func (c *apiClient) dismissOnlineActivity(ctx context.Context, token, org string) (map[string]any, error) {
	headers := c.rendererHeaders(org)
	return c.requestJSONWithTimeout(ctx, http.MethodPost, "/api/web/office/v3/online_activities/dismiss", nil, token, headers, nil, 15*time.Second)
}

func activityDate(now time.Time) string {
	return now.In(checkinZone).Format("2006-01-02")
}

// activityCase 是活动每日案例任务。
type activityCase struct {
	ActivityCode string `json:"activity_code"`
	Date         string `json:"date"`
	ExampleID    string `json:"example_id"`
	Name         string `json:"name,omitempty"`
	Desc         string `json:"desc,omitempty"`
	Prompt       string `json:"prompt"`
	HasFiles     bool   `json:"has_files"`
	Files        []any  `json:"files,omitempty"`
}

func parseActivityCase(data map[string]any, date string) *activityCase {
	if data == nil || strValue(data["activity_code"]) != activityCode {
		return nil
	}
	cases, _ := data["cases"].([]any)
	for _, raw := range cases {
		item, _ := raw.(map[string]any)
		if item == nil || strValue(item["activity_code"]) != activityCode || strValue(item["date"]) != date {
			continue
		}
		available, _ := item["available"].(bool)
		exampleID := strings.TrimSpace(strValue(item["example_id"]))
		prompt := strings.TrimSpace(strValue(item["prompt"]))
		if !available || exampleID == "" || prompt == "" {
			return nil
		}
		out := &activityCase{
			ActivityCode: activityCode,
			Date:         date,
			ExampleID:    exampleID,
			Name:         strings.TrimSpace(strValue(item["name"])),
			Desc:         strings.TrimSpace(strValue(item["desc"])),
			Prompt:       prompt,
			HasFiles:     true,
		}
		if files, ok := item["files"].([]any); ok {
			out.HasFiles = len(files) > 0
			if len(files) > 0 {
				out.Files = files
			}
		}
		return out
	}
	return nil
}

func parseActivityCheckinStatus(data map[string]any, date string) string {
	if data == nil || strValue(data["activity_status"]) != "active" {
		return ""
	}
	cycles, _ := data["cycles"].([]any)
	for _, rawCycle := range cycles {
		cycle, _ := rawCycle.(map[string]any)
		if cycle == nil {
			continue
		}
		days, _ := cycle["days"].([]any)
		for _, rawDay := range days {
			day, _ := rawDay.(map[string]any)
			if day == nil || strValue(day["date"]) != date {
				continue
			}
			switch strings.TrimSpace(strValue(day["status"])) {
			case "checked_auto", "checked_makeup":
				return "checked"
			case "today":
				return "today"
			}
			return ""
		}
	}
	return ""
}

func (p *Provider) activityCheckinState(ctx context.Context, acc *Account) (string, error) {
	if acc != nil {
		ctx = egress.WithAccount(ctx, providerID, acc.AccountID)
	}
	if acc == nil {
		return "", errors.New("account is nil")
	}
	data, err := p.api.communityCheckinCalendar(ctx, acc.AccessToken)
	if err != nil {
		return "", err
	}
	return parseActivityCheckinStatus(data, activityDate(time.Now())), nil
}

func (p *Provider) activityTodayCase(ctx context.Context, date string) (*activityCase, error) {
	data, err := p.api.activityCases(ctx, date)
	if err != nil {
		return nil, err
	}
	return parseActivityCase(data, date), nil
}

func (p *Provider) registerActivityLocalTurn(ctx context.Context, acc *Account, sessionID, turnID, action string) (map[string]any, error) {
	if acc == nil {
		return nil, errors.New("account is nil")
	}
	if strings.TrimSpace(sessionID) == "" {
		sessionID = newUUIDv7()
	}
	if strings.TrimSpace(turnID) == "" {
		turnID = newUUIDv7()
	}
	body := map[string]any{
		"activity_code": activityCode,
		"session_id":    sessionID,
		"turn_id":       turnID,
	}
	return p.api.activityLocalTurn(ctx, acc.AccessToken, body, action)
}

// ensureActivityConsent 检查社区活动规则同意状态，未同意时提交 accepted=true；失败时由调用方回落旧路径。
func (p *Provider) ensureActivityConsent(ctx context.Context, acc *Account) error {
	accepted, err := p.api.communityConsent(ctx, acc.AccessToken)
	if err != nil {
		return err
	}
	if accepted {
		return nil
	}
	ok, err := p.api.acceptCommunityConsent(ctx, acc.AccessToken)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("社区活动同意状态未确认")
	}
	return nil
}

// sleepContext 等待 d；上下文结束时返回 false。
func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// tryActivityCheckin 尝试走官方 2026-winter 活动签到链：
// 社区日历 -> consent -> 今日案例 -> local_turns（登记 + complete + status 退避轮询）；
// 不可用或失败时由调用方回退旧签到/领取路径。
func (p *Provider) tryActivityCheckin(ctx context.Context, acc *Account) (done bool, handled bool, detail string) {
	if acc != nil {
		ctx = egress.WithAccount(ctx, providerID, acc.AccountID)
	}
	if acc == nil {
		return false, false, ""
	}
	// 官方活动仅个人身份可用，企业账号直接回落旧路径。
	if orgCodeForAccount(acc) != "" {
		return false, false, ""
	}
	today := activityDate(time.Now())
	status, err := p.activityCheckinState(ctx, acc)
	if err != nil {
		return false, false, ""
	}
	switch status {
	case "checked":
		return true, true, "今日社区活动已签到"
	case "today":
		// 官方先检查活动规则同意状态，未同意则提交 accepted=true。
		if err := p.ensureActivityConsent(ctx, acc); err != nil {
			return false, false, ""
		}
		caseInfo, cerr := p.activityTodayCase(ctx, today)
		if cerr != nil || caseInfo == nil {
			return false, false, ""
		}
		sessionID := newUUIDv7()
		turnID := activityTurnID(sessionID)
		data, rerr := p.registerActivityLocalTurn(ctx, acc, sessionID, turnID, "")
		if rerr != nil {
			return false, false, ""
		}
		st := activityCheckinStatus(data)
		if st == "pending" {
			// 登记后以 action complete 确认本地轮次完成，随后用 action status 按官方退避轮询。
			if confirmed, cerr := p.registerActivityLocalTurn(ctx, acc, sessionID, turnID, "complete"); cerr == nil {
				st = activityCheckinStatus(confirmed)
			}
			for _, delay := range activityPollBackoffs {
				if st != "pending" || ctx.Err() != nil {
					break
				}
				if !sleepContext(ctx, delay) {
					break
				}
				polled, perr := p.registerActivityLocalTurn(ctx, acc, sessionID, turnID, "status")
				if perr != nil {
					continue
				}
				st = activityCheckinStatus(polled)
			}
		}
		switch st {
		case "first_success", "already_done":
			return true, true, "今日活动案例任务已完成"
		case "pending":
			return false, true, "今日活动任务签到处理中"
		case "ineligible":
			return false, true, "账号不符合活动签到资格"
		default:
			return false, true, "活动签到状态：" + firstNonEmptyString(st, "unknown")
		}
	}
	return false, false, ""
}
