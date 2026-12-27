package account

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// 本文件补齐本地可静态确认的成长中心 / 邀请 / 大使 / 支付 / 消息中心 / 活动横幅接口。
// 这些接口的响应字段未在本地客户端中完全确认时，统一返回原始 data JSON，不编造结构。

// GrowthBuddyInfo 查询 Buddy 信息：GET /v2/activity/growth/buddy/info。
func (c *Client) GrowthBuddyInfo(ctx context.Context, accessToken, uid, enterpriseID, domain string) (json.RawMessage, error) {
	return c.growthCall(ctx, EndpointGrowthBuddyInfo, nil, c.growthHeaders(accessToken, uid, enterpriseID, domain))
}

// GrowthBuddyVisible 设置 Buddy 可见性：POST /activity/growth/buddy/visible，请求体 {"visible": bool}。
func (c *Client) GrowthBuddyVisible(ctx context.Context, accessToken, uid, enterpriseID, domain string, visible bool) (json.RawMessage, error) {
	return c.growthCall(ctx, EndpointGrowthBuddyVisible, map[string]any{"visible": visible}, c.growthHeaders(accessToken, uid, enterpriseID, domain))
}

// InviteMyCode 查询我的邀请码：GET /activity/workbuddy/invitation/v2/my-code。
func (c *Client) InviteMyCode(ctx context.Context, accessToken, uid, enterpriseID, domain string) (json.RawMessage, error) {
	return c.growthCall(ctx, EndpointInviteMyCode, nil, c.growthHeaders(accessToken, uid, enterpriseID, domain))
}

// InviteRecords 查询邀请记录：GET /activity/workbuddy/invitation/v2/invite-records。
func (c *Client) InviteRecords(ctx context.Context, accessToken, uid, enterpriseID, domain string) (json.RawMessage, error) {
	return c.growthCall(ctx, EndpointInviteRecords, nil, c.growthHeaders(accessToken, uid, enterpriseID, domain))
}

// AmbassadorStatus 查询大使状态：GET /activity/ambassador/status。
func (c *Client) AmbassadorStatus(ctx context.Context, accessToken, uid, enterpriseID, domain string) (json.RawMessage, error) {
	return c.growthCall(ctx, EndpointAmbassadorStatus, nil, c.growthHeaders(accessToken, uid, enterpriseID, domain))
}

// BillingPayPrice 查询支付价格：POST /billing/pay/get-price。
func (c *Client) BillingPayPrice(ctx context.Context, accessToken, uid, enterpriseID, domain string, body map[string]any) (json.RawMessage, error) {
	return c.growthCall(ctx, EndpointBillingPayPrice, emptyBody(body), c.growthHeaders(accessToken, uid, enterpriseID, domain))
}

// BillingPayCreateOrder 创建支付订单：POST /billing/pay/create-order。
func (c *Client) BillingPayCreateOrder(ctx context.Context, accessToken, uid, enterpriseID, domain string, body map[string]any) (json.RawMessage, error) {
	return c.growthCall(ctx, EndpointBillingPayCreateOrder, emptyBody(body), c.growthHeaders(accessToken, uid, enterpriseID, domain))
}

// BillingPaySetRenewFlag 设置自动续费标记：POST /billing/pay/set-renew-flag。
func (c *Client) BillingPaySetRenewFlag(ctx context.Context, accessToken, uid, enterpriseID, domain string, body map[string]any) (json.RawMessage, error) {
	return c.growthCall(ctx, EndpointBillingPaySetRenew, emptyBody(body), c.growthHeaders(accessToken, uid, enterpriseID, domain))
}

// MsgCenterSummary 查询消息中心汇总：GET /v2/msg-center/message/summary（带 X-Product-Code）。
func (c *Client) MsgCenterSummary(ctx context.Context, accessToken, uid, enterpriseID, domain string) (json.RawMessage, error) {
	return c.msgCenterCall(ctx, EndpointMsgCenterSummary, nil, nil, accessToken, uid, enterpriseID, domain)
}

// MsgCenterList 查询消息列表：GET /v2/msg-center/message/list（带 X-Product-Code）。
func (c *Client) MsgCenterList(ctx context.Context, accessToken, uid, enterpriseID, domain string, query url.Values) (json.RawMessage, error) {
	return c.msgCenterCall(ctx, EndpointMsgCenterList, query, nil, accessToken, uid, enterpriseID, domain)
}

// MsgCenterPendingDisplays 刷新待展示消息：POST /v2/msg-center/message/pending-displays/refresh。
// CodeBuddy 用 query(display,limit) + 空对象体；WorkBuddy 用 JSON 体 {"display":[...],"limit":n}。
func (c *Client) MsgCenterPendingDisplays(ctx context.Context, accessToken, uid, enterpriseID, domain, display string, limit int) (json.RawMessage, error) {
	if strings.TrimSpace(display) == "" {
		display = "in_app,system"
	}
	if limit <= 0 {
		limit = 20
	}
	if c.PlatformKind() == PlatformCodeBuddy {
		query := url.Values{"display": []string{display}, "limit": []string{strconv.Itoa(limit)}}
		return c.msgCenterCall(ctx, EndpointMsgCenterPending, query, map[string]any{}, accessToken, uid, enterpriseID, domain)
	}
	items := strings.Split(display, ",")
	for i := range items {
		items[i] = strings.TrimSpace(items[i])
	}
	body := map[string]any{"display": items, "limit": limit}
	return c.msgCenterCall(ctx, EndpointMsgCenterPending, nil, body, accessToken, uid, enterpriseID, domain)
}

// MsgCenterNotifyShown 通知消息已展示：POST /v2/msg-center/message/notify-shown（带 X-Product-Code）。
func (c *Client) MsgCenterNotifyShown(ctx context.Context, accessToken, uid, enterpriseID, domain string, body map[string]any) (json.RawMessage, error) {
	return c.msgCenterCall(ctx, EndpointMsgCenterNotifyShown, nil, emptyBody(body), accessToken, uid, enterpriseID, domain)
}

// MsgCenterRead 标记消息已读：POST /v2/msg-center/message/read（带 X-Product-Code）。
func (c *Client) MsgCenterRead(ctx context.Context, accessToken, uid, enterpriseID, domain string, body map[string]any) (json.RawMessage, error) {
	return c.msgCenterCall(ctx, EndpointMsgCenterRead, nil, emptyBody(body), accessToken, uid, enterpriseID, domain)
}

// ActivityBanner 读取活动横幅：WorkBuddy GET /v2/activity/workbuddy/banner（失败时回退通用 /v2/activity/banner），
// CodeBuddy GET /v2/activity/banner。
func (c *Client) ActivityBanner(ctx context.Context, accessToken, uid, enterpriseID, domain string) (json.RawMessage, error) {
	return c.activityBannerData(ctx, c.growthHeaders(accessToken, uid, enterpriseID, domain))
}

// activityBannerData 按平台读取活动横幅；WorkBuddy 的官方路径失败时回退通用横幅路径。
func (c *Client) activityBannerData(ctx context.Context, headers map[string]string) (json.RawMessage, error) {
	data, err := c.growthCall(ctx, EndpointActivityBanner, nil, headers)
	if err == nil {
		return data, nil
	}
	if c.PlatformKind() != PlatformWorkBuddy {
		return nil, err
	}
	env, status, doErr := c.doURL(ctx, http.MethodGet, c.cfg.Endpoint+"/v2/activity/banner", nil, headers)
	if doErr == nil && status >= http.StatusOK && status < http.StatusMultipleChoices && (env.Code == nil || *env.Code == 0) && isJSONObject(env.Data) {
		return env.Data, nil
	}
	return nil, err
}

// ActivityBannerRead 标记活动横幅已读：CodeBuddy POST /v2/activity/banner，请求体 {activity_id}。
func (c *Client) ActivityBannerRead(ctx context.Context, accessToken, uid, enterpriseID, domain, activityID string) (json.RawMessage, error) {
	activityID = strings.TrimSpace(activityID)
	if activityID == "" {
		return nil, errors.New("buddy: activity id is required")
	}
	return c.growthCall(ctx, EndpointActivityBannerRead, map[string]any{"activity_id": activityID}, c.growthHeaders(accessToken, uid, enterpriseID, domain))
}

func (c *Client) msgCenterCall(ctx context.Context, id EndpointID, query url.Values, body any, accessToken, uid, enterpriseID, domain string) (json.RawMessage, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, errors.New("buddy: access token is empty")
	}
	env, status, err := c.Do(ctx, id, query, body, c.growthHeaders(accessToken, uid, enterpriseID, domain))
	if err != nil {
		return nil, err
	}
	spec, _ := EndpointByID(id)
	if status < http.StatusOK || status >= http.StatusMultipleChoices || (env.Code != nil && *env.Code != 0) {
		return nil, newUpstreamError(spec.Method, spec.Path(), status, env)
	}
	return env.Data, nil
}

func emptyBody(body map[string]any) map[string]any {
	if body == nil {
		return map[string]any{}
	}
	return body
}
