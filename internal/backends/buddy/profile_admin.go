package buddy

import (
	"context"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/egress"
)

// profileTimeout 是同步一次套餐资料与资源包列表的时长上限。
const profileTimeout = 15 * time.Second

// saveAccountProfile 同步账号的套餐资料与资源包列表。billing 是积分刷新刚取到的结果：
// 带上它时资源包列表与订阅信息直接复用，只请求账号列表，不再重复请求资源包接口。
func (p *Provider) saveAccountProfile(ctx context.Context, rec account.Record, billing *account.Billing) (profileErr, packagesErr string) {
	ctx = egress.WithAccount(ctx, providerID, rec.ID)
	if p.acctClient == nil {
		return "buddy: upstream client unavailable", "buddy: upstream client unavailable"
	}
	tokens, err := p.accounts.LoadTokens(ctx, rec.ID)
	if err != nil {
		return err.Error(), err.Error()
	}
	if tokens.AccessToken == "" {
		return "缺少访问令牌，无法查询套餐资料", "缺少访问令牌，无法查询资源包列表"
	}
	now := time.Now().Unix()
	if prof, err := p.acctClient.Profile(ctx, tokens.AccessToken, rec.UID, rec.EnterpriseID, rec.Domain); err != nil {
		profileErr = err.Error()
	} else {
		prof.SyncedAt = now
		if billing != nil {
			// 订阅名称取自资源包汇总；汇总判定为付费用户时补上付费标记。
			prof.Plan, prof.IsPro = billing.Plan.Name, prof.IsPro || billing.Plan.IsPaid
		}

		if err := p.accounts.SaveProfile(ctx, rec.ID, prof); err != nil {
			profileErr = err.Error()
		}
	}
	// 资源包只对个人账号有意义：企业账号的额度按用量计，积分查询同样不查资源包。
	if rec.EnterpriseID != "" {
		return profileErr, ""
	}
	if billing != nil {
		if billing.PackagesError != "" {
			return profileErr, billing.PackagesError
		}
		if err := p.accounts.SavePackages(ctx, rec.ID, account.PackagesSnapshot{Packages: billing.Packages, SyncedAt: now}); err != nil {
			return profileErr, err.Error()
		}
		return profileErr, ""
	}
	packs, err := p.acctClient.Packages(ctx, tokens.AccessToken, rec.UID, rec.EnterpriseID, rec.Domain)
	if err != nil {
		return profileErr, err.Error()
	}
	if err := p.accounts.SavePackages(ctx, rec.ID, account.PackagesSnapshot{Packages: packs, SyncedAt: now}); err != nil {
		return profileErr, err.Error()
	}
	return profileErr, ""
}

// syncAccountProfile 在积分刷新成功后同步账号的套餐资料与资源包列表：任何失败都不上抛，也不影响积分刷新。
// 资源包列表复用这次积分刷新取到的结果，只额外请求一次账号列表。
// 同步单独计时，不占用积分刷新的截止时间，避免上游变慢时挤掉后面账号的积分查询。
// 只在资源包列表没取到时记一条 credit_packages_failed；logPackagesError 为 false 表示本次刷新已经记过同类事件。
func (p *Provider) syncAccountProfile(rec account.Record, billing account.Billing, logPackagesError bool) {
	ctx, cancel := context.WithTimeout(context.Background(), profileTimeout)
	defer cancel()
	if _, packagesErr := p.saveAccountProfile(ctx, rec, &billing); packagesErr != "" && logPackagesError {
		_ = p.accounts.LogEvent(ctx, rec.ID, "credit_packages_failed", packagesErr)
	}
}

// StoredProfile 返回账号最近一次同步的套餐资料；没有同步过或数据库不可用时返回 nil，不请求上游。
func (p *Provider) StoredProfile(ctx context.Context, accountID string) *account.Profile {
	prof, err := p.accounts.LoadProfile(ctx, accountID)
	if err != nil {
		return nil
	}
	return prof
}

// StoredPackages 返回账号最近一次同步的资源包列表；没有同步过或数据库不可用时返回 nil，不请求上游。
func (p *Provider) StoredPackages(ctx context.Context, accountID string) *account.PackagesSnapshot {
	snap, err := p.accounts.LoadPackages(ctx, accountID)
	if err != nil {
		return nil
	}
	return snap
}

// StoredPlanName 返回账号的套餐名称；没有同步过套餐资料时退回账号类型，不请求上游。
func (p *Provider) StoredPlanName(ctx context.Context, rec account.Record) string {
	prof := p.StoredProfile(ctx, rec.ID)
	if prof == nil {
		return rec.AccountType
	}
	var packs []account.Package
	if snap := p.StoredPackages(ctx, rec.ID); snap != nil {
		packs = snap.Packages
	}
	return prof.PlanName(packs)
}
