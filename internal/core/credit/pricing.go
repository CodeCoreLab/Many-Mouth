package credit

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/many-mouth/many-mouth/internal/core/store"
)

// XhxModelPriceMultiplier 从 xhx_catalog 缓存读取模型当前生效的积分消耗倍率。
func XhxModelPriceMultiplier(ctx context.Context, db *store.DB, modelName string) float64 {
	if db == nil || db.Read() == nil {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var payload string
	if err := db.Read().QueryRowContext(ctx, "SELECT payload FROM xhx_catalog WHERE id = 1").Scan(&payload); err != nil {
		return 0
	}
	var models []struct {
		Name                       string  `json:"name"`
		Multiplier                 float64 `json:"multiplier"`
		PointsMultiplier           float64 `json:"points_multiplier"`
		BillingMultiplier          float64 `json:"billing_multiplier"`
		BillingEffectiveMultiplier float64 `json:"billing_effective_multiplier"`
		BillingStatus              string  `json:"billing_status"`
	}
	if json.Unmarshal([]byte(payload), &models) != nil {
		return 0
	}
	key := strings.TrimSpace(modelName)
	for _, m := range models {
		if !strings.EqualFold(strings.TrimSpace(m.Name), key) {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(m.BillingStatus)) {
		case "limited_free":
			return 0
		case "discount":
			if m.BillingEffectiveMultiplier > 0 {
				return m.BillingEffectiveMultiplier
			}
		}
		if m.BillingMultiplier > 0 {
			return m.BillingMultiplier
		}
		if m.PointsMultiplier > 0 {
			return m.PointsMultiplier
		}
		if m.BillingEffectiveMultiplier > 0 {
			return m.BillingEffectiveMultiplier
		}
		return m.Multiplier
	}
	return 0
}
