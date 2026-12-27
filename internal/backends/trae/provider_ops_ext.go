package trae

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/config"
)

// --- 原生会话辅助管理 ---

// ListNativeSessions 返回某个会话键下的原生会话分支。
func (p *Provider) ListNativeSessions(ctx context.Context, conversationKey string) ([]*upstream.NativeSession, error) {
	if p == nil || p.nativeSessions == nil {
		return nil, errors.New("native session store unavailable")
	}
	if strings.TrimSpace(conversationKey) == "" {
		return []*upstream.NativeSession{}, nil
	}
	return p.nativeSessions.List(ctx, conversationKey)
}

// ListNativeSessionsFamily 返回同族（跨模型）原生会话。
func (p *Provider) ListNativeSessionsFamily(ctx context.Context, family string) ([]*upstream.NativeSession, error) {
	if p == nil || p.nativeSessions == nil {
		return nil, errors.New("native session store unavailable")
	}
	if strings.TrimSpace(family) == "" {
		return []*upstream.NativeSession{}, nil
	}
	return p.nativeSessions.ListFamily(ctx, family)
}

// DeleteNativeSession 删除指定或全部原生会话分支（conversationID 为空表示全部）。
func (p *Provider) DeleteNativeSession(ctx context.Context, conversationKey, conversationID string) error {
	if p == nil || p.nativeSessions == nil {
		return errors.New("native session store unavailable")
	}
	return p.nativeSessions.Clear(ctx, conversationKey, conversationID)
}

// PruneNativeSessions 清理超过 TTL 的原生会话，同时清理过期历史图片与工具结果缓存。
func (p *Provider) PruneNativeSessions(ctx context.Context, ttl int64) error {
	if p == nil {
		return nil
	}
	if p.nativeSessions != nil {
		if err := p.nativeSessions.Prune(ctx, ttl); err != nil {
			return err
		}
	}
	if p.imageHistory != nil {
		_ = p.imageHistory.Prune(ctx, ttl)
	}
	return nil
}

// ToolResultChunk 按 offset/limit 读取被截断的工具结果缓存。
func (p *Provider) ToolResultChunk(callID string, offset, limit int) string {
	if p == nil || p.toolResults == nil {
		return ""
	}
	return p.toolResults.ReadChunk(callID, offset, limit)
}

// PutToolResult 缓存完整工具结果供 read_tool_result 回读。
func (p *Provider) PutToolResult(callID, text string) {
	if p == nil || p.toolResults == nil {
		return
	}
	p.toolResults.Put(callID, text)
}

func (p *Provider) sessionAccountCredentials(ctx context.Context, accountID string) (string, string, account.DeviceProfile, error) {
	if p == nil || p.accounts == nil {
		return "", "", account.DeviceProfile{}, errors.New("account store unavailable")
	}
	rec, err := p.accounts.Get(ctx, accountID)
	if err != nil || rec == nil {
		return "", "", account.DeviceProfile{}, errors.New("account not found")
	}
	secrets, err := p.accounts.Secrets(ctx, accountID)
	if err != nil || secrets.Token == "" {
		return "", "", account.DeviceProfile{}, errors.New("account has no token")
	}
	device, _ := p.accounts.Device(ctx, accountID)
	if device == nil {
		d := p.buildDevice(rec.UserID)
		device = &d
	}
	return rec.UserID, secrets.Token, *device, nil
}

// StopV5Session 停止/结束指定 V5 上下文。
func (p *Provider) StopV5Session(ctx context.Context, accountID, contextID, action string) bool {
	if p == nil || contextID == "" {
		return false
	}
	if action == "" {
		action = "cancel"
	}
	if action != "cancel" && action != "finish" {
		return false
	}
	userID, token, device, err := p.sessionAccountCredentials(ctx, accountID)
	if err != nil {
		return false
	}
	return upstream.V5Stop(ctx, p.client, p.cfg, p.endpoints, token, userID, device, contextID, action)
}

// CompactV5Session 手动压缩指定 V5 上下文并返回 compaction updates。
func (p *Provider) CompactV5Session(ctx context.Context, accountID, contextID string, historyIDs []string, histories []map[string]any, prompt string) ([]map[string]any, error) {
	if p == nil || contextID == "" || len(historyIDs) == 0 {
		return nil, errors.New("session has no v5 context to compact")
	}
	if strings.TrimSpace(prompt) == "" {
		prompt = "请压缩以上历史，保留关键信息与当前任务上下文。"
	}
	userID, token, device, err := p.sessionAccountCredentials(ctx, accountID)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"context_id":      contextID,
		"history_id_list": historyIDs,
		"turn": map[string]any{
			"user_message_id": "m_" + randomHex(8),
			"conversation_id": "",
			"agent_run_id":    "",
		},
		"prompt_source": map[string]any{
			"history_id_list": historyIDs,
			"input": map[string]any{
				"user_message": map[string]any{
					"messages": upstream.V5TextMessages(prompt),
				},
			},
			"intent_result": map[string]any{},
		},
	}
	updates, err := upstream.V5Compact(ctx, p.client, p.cfg, p.endpoints, token, userID, device, body)
	if err != nil {
		return nil, err
	}
	_ = histories
	return updates, nil
}

// NativeBillingBefore 手动登记一轮原生账单基线（排障/测试用）。
func (p *Provider) NativeBillingBefore(ctx context.Context, accountID, sessionID, token, requestID, model string) {
	if p == nil || p.billing == nil {
		return
	}
	p.billing.Before(ctx, sessionID, token, requestID, accountID, model)
}

// NativeBillingAfter 手动记录一轮原生 prompt 用量并启动结算。
func (p *Provider) NativeBillingAfter(ctx context.Context, sessionID, requestID string, promptTokens, reportedPrompt int, costWeight float64, completionTokens, cachedTokens int) {
	if p == nil || p.billing == nil {
		return
	}
	p.billing.After(ctx, sessionID, requestID, promptTokens, reportedPrompt, costWeight, completionTokens, cachedTokens)
}

// CloseNativeBilling 清空原生账单跟踪状态。
func (p *Provider) CloseNativeBilling() {
	if p != nil && p.billing != nil {
		p.billing.Close()
	}
}

// --- 指纹规则 ---

// FingerprintRules 返回内置/自定义/生效指纹规则。
func (p *Provider) FingerprintRules() map[string]any {
	if p == nil || p.fingerprint == nil {
		return map[string]any{"builtin": []any{}, "custom": []any{}, "effective": []any{}}
	}
	return p.fingerprint.ListFingerprintRules()
}

// ReloadFingerprint 重新加载自定义指纹规则。
func (p *Provider) ReloadFingerprint() {
	if p != nil && p.fingerprint != nil {
		p.fingerprint.Refresh()
	}
}

// SaveFingerprintRules 校验并保存自定义指纹规则。
func (p *Provider) SaveFingerprintRules(rules []upstream.FingerprintRule) (map[string]any, error) {
	if p == nil || p.fingerprint == nil {
		return nil, errors.New("fingerprint store unavailable")
	}
	return p.fingerprint.SaveFingerprintRules(rules)
}

// NativeGateWait 按账号限速等待原生请求发起时机（成功登记后需调用 NativeGateRelease）。
func (p *Provider) NativeGateWait(ctx context.Context, accountID string) bool {
	if p == nil || p.cfg == nil || p.cfg.NativeInterval <= 0 {
		return true
	}
	if p.gate == nil {
		p.mu.Lock()
		if p.gate == nil {
			p.gate = upstream.NewNativeGate()
		}
		p.mu.Unlock()
	}
	return p.gate.Acquire(ctx, accountID, p.cfg.NativeInterval)
}

// NativeGateRelease 归还原生请求节流闸的在途计数。
func (p *Provider) NativeGateRelease(accountID string) {
	if p == nil || p.gate == nil || accountID == "" {
		return
	}
	p.gate.Release(accountID)
}

var _ = time.Now

// PruneExpiredNativeSessions 按当前配置的 NativeHistoryTTL 清理过期原生会话与历史图片。
func (p *Provider) PruneExpiredNativeSessions(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	ttl := int64(0)
	if p.cfg != nil {
		ttl = int64(p.cfg.NativeHistoryTTL)
	}
	p.mu.Unlock()
	if ttl <= 0 {
		ttl = config.SecondsPerDay
	}
	return p.PruneNativeSessions(ctx, ttl)
}
