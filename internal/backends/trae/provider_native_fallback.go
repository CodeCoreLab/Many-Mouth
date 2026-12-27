package trae

import (
	"time"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func isFallbackError(err *model.APIError) bool {
	return err != nil && err.Code == "native_fallback"
}

const nativeUnsupportedTTL = 600 * time.Second

// nativeUnsupported 判断该账号与模型最近是否被判过原生确定性不可用。
func (p *Provider) nativeUnsupported(accountID, modelName string) bool {
	if p == nil {
		return false
	}
	key := accountID + "\x00" + modelName
	p.nativeUnsupportedMu.Lock()
	defer p.nativeUnsupportedMu.Unlock()
	until, ok := p.nativeUnsupportedUntil[key]
	if !ok {
		return false
	}
	if !time.Now().Before(until) {
		delete(p.nativeUnsupportedUntil, key)
		return false
	}
	return true
}

// noteNativeUnsupported 记住该账号与模型短时间走文本桥，省掉重复失败。
func (p *Provider) noteNativeUnsupported(accountID, modelName string) {
	if p == nil {
		return
	}
	key := accountID + "\x00" + modelName
	p.nativeUnsupportedMu.Lock()
	if p.nativeUnsupportedUntil == nil {
		p.nativeUnsupportedUntil = map[string]time.Time{}
	}
	p.nativeUnsupportedUntil[key] = time.Now().Add(nativeUnsupportedTTL)
	p.nativeUnsupportedMu.Unlock()
}
