package account

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

// ExpiringAccounts 返回 window 秒内会过期且有剩余额度的账号最近到期时间。
// 数据来自最近一次积分查询落盘的 buddy_billing 快照。
func (s *Store) ExpiringAccounts(ctx context.Context, window int64) map[string]int64 {
	out := map[string]int64{}
	if !s.Ready() {
		return out
	}
	rows, err := s.db.Read().QueryContext(ctx, "SELECT account_id, snapshot_json FROM buddy_billing")
	if err != nil {
		return out
	}
	defer rows.Close()
	now := time.Now().Unix()
	deadline := now + max(0, window)
	for rows.Next() {
		var accountID, raw string
		if err := rows.Scan(&accountID, &raw); err != nil {
			continue
		}
		var snap BillingSnapshot
		if json.Unmarshal([]byte(raw), &snap) != nil {
			continue
		}
		var earliest int64
		for _, pack := range snap.Expiring {
			if pack.Remaining <= 0 || pack.ExpireAt <= now || pack.ExpireAt > deadline {
				continue
			}
			if earliest == 0 || pack.ExpireAt < earliest {
				earliest = pack.ExpireAt
			}
		}
		if earliest > 0 {
			out[accountID] = earliest
		}
	}
	return out
}

// ConversationAffinity 返回会话绑定的账号与最后活跃时间。
func (s *Store) ConversationAffinity(ctx context.Context, conversationKey string) (string, int64, bool) {
	if s == nil || !s.Ready() || s.aff == nil || strings.TrimSpace(conversationKey) == "" {
		return "", 0, false
	}
	return s.aff.Get(ctx, ProviderID, conversationKey)
}

// BindConversationAccount 记录会话粘性绑定；purgeBefore 大于 0 时顺带清理更早的记录。
func (s *Store) BindConversationAccount(ctx context.Context, conversationKey, accountID string, purgeBefore int64) error {
	if s == nil || !s.Ready() || s.aff == nil || conversationKey == "" || accountID == "" {
		return nil
	}
	return s.aff.Bind(ctx, ProviderID, conversationKey, accountID, purgeBefore)
}

// UnbindConversationAccount 删除会话粘性绑定。
func (s *Store) UnbindConversationAccount(ctx context.Context, conversationKey string) error {
	if s == nil || !s.Ready() || s.aff == nil || conversationKey == "" {
		return nil
	}
	return s.aff.Unbind(ctx, ProviderID, conversationKey)
}

// ConversationCredits 返回对话在指定账号上已消耗积分合计。
func (s *Store) ConversationCredits(ctx context.Context, conversationKey, accountID string) float64 {
	if s == nil || !s.Ready() || conversationKey == "" || accountID == "" {
		return 0
	}
	var total float64
	_ = s.db.Read().QueryRowContext(ctx,
		"SELECT COALESCE(SUM(credits), 0) FROM usage_events WHERE provider = ? AND conversation_key = ? AND account_id = ?",
		ProviderID, conversationKey, accountID).Scan(&total)
	return total
}
