package xhx

import (
	"context"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

// ExportAllAccounts 导出全部 Xhx 账号为小浣熊 JSON（与后台导出格式一致），供卸载备份使用。
// 只构造账号存储，不启动 provider 的后台循环。
func ExportAllAccounts(ctx context.Context, cfg *config.Config, db *store.DB) ([]map[string]any, error) {
	var box *security.SecretBox
	if cfg != nil && len(cfg.MasterKey) == 32 {
		if b, err := security.NewSecretBox(cfg.MasterKey); err == nil {
			box = b
		}
	}
	st := newAccountStore(db, box)
	accounts, err := st.listAccounts(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(accounts))
	for i := range accounts {
		out = append(out, raccoonAccountJSON(&accounts[i], 0))
	}
	return out, nil
}
