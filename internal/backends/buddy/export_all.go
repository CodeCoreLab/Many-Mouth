package buddy

import (
	"context"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/backends/buddy/migrations"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/storage"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

// ExportAllAccounts 导出全部 Buddy 账号（含明文令牌），供卸载备份使用。
// 只构造账号存储，不启动 provider 的后台循环。
func ExportAllAccounts(ctx context.Context, cfg *config.Config, db *store.DB) ([]account.ExportItem, error) {
	var cipher storage.Cipher
	if cfg != nil && len(cfg.MasterKey) == 32 {
		if box, err := security.NewSecretBox(cfg.MasterKey); err == nil && box != nil {
			cipher = box
		}
	}
	if err := migrations.Apply(ctx, db); err != nil {
		return nil, err
	}
	return account.NewStore(db, cipher).ExportAll(ctx)
}
