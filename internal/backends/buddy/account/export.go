package account

import "context"

// ExportItem 是一条导出记录，含明文令牌。
// 仅在管理员显式导出时使用：只走一次性下载，不落服务端文件、不写日志。
type ExportItem struct {
	// ID 是本地账号主键，仅用于写审计事件，不随导出内容下发。
	ID string `json:"-"`

	UID              string `json:"uid"`
	Nickname         string `json:"nickname"`
	Label            string `json:"label"`
	Domain           string `json:"domain"`
	Endpoint         string `json:"endpoint"`
	AccountType      string `json:"account_type"`
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresAt        int64  `json:"expires_at"`
	RefreshExpiresAt int64  `json:"refresh_expires_at"`
}

// ExportAll 读取全部账号及其明文令牌；没有任何令牌的账号不导出。
func (s *Store) ExportAll(ctx context.Context) ([]ExportItem, error) {
	if !s.Ready() {
		return nil, ErrNoDB
	}
	records, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ExportItem, 0, len(records))
	for _, rec := range records {
		tokens, err := s.LoadTokens(ctx, rec.ID)
		if err != nil {
			return nil, err
		}
		if tokens.AccessToken == "" && tokens.RefreshToken == "" {
			continue
		}
		out = append(out, ExportItem{
			ID:               rec.ID,
			UID:              rec.UID,
			Nickname:         rec.Nickname,
			Label:            rec.Label,
			Domain:           rec.Domain,
			Endpoint:         rec.Endpoint,
			AccountType:      rec.AccountType,
			AccessToken:      tokens.AccessToken,
			RefreshToken:     tokens.RefreshToken,
			ExpiresAt:        tokens.AccessExpiresAt,
			RefreshExpiresAt: tokens.RefreshExpiresAt,
		})
	}
	return out, nil
}
