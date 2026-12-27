package provider

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

// Provider 是一个上游后端需要实现的核心接口。
type Provider interface {
	ID() string
	DisplayName() string
	Capabilities() model.ProviderCapabilities
	Models(ctx context.Context) ([]model.Model, error)
	PickAccount(ctx context.Context, req *model.ChatRequest, policy model.PickPolicy) (*model.AccountRef, error)
	OpenChat(ctx context.Context, req *model.ChatRequest, acct *model.AccountRef) (model.ChatStream, error)
	ReleaseAccount(accountID string)
	ReportFailure(accountID string, err error)
}

// CatalogRefresher 是可选能力：主动刷新模型目录。
type CatalogRefresher interface {
	RefreshModels(ctx context.Context) error
}

// ModelIDSeparator 是可选能力：声明模型在管理接口里的 ID 前缀分隔符，
// 例如分隔符为 "-" 时模型 ID 形如 buddy-glm-5.3，与 /v1/models 的写法一致。
type ModelIDSeparator interface {
	ModelIDSeparator() string
}

// ModelIDPrefixSep 返回后端在管理接口里使用的模型 ID 前缀分隔符；后端未声明时为 "/"。
func ModelIDPrefixSep(p any) string {
	if s, ok := p.(ModelIDSeparator); ok && s.ModelIDSeparator() != "" {
		return s.ModelIDSeparator()
	}
	return "/"
}

// Registry 保存已注册的后端。
type Registry struct {
	mu        sync.RWMutex
	providers map[string]Provider
	order     []string
}

func NewRegistry() *Registry {
	return &Registry{providers: make(map[string]Provider)}
}

func (r *Registry) Register(p Provider) error {
	if p == nil {
		return errors.New("provider is nil")
	}
	id := p.ID()
	if id == "" {
		return errors.New("provider id is empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.providers[id]; ok {
		return fmt.Errorf("provider %q already registered", id)
	}
	r.providers[id] = p
	r.order = append(r.order, id)
	return nil
}

func (r *Registry) Get(id string) (Provider, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[id]
	return p, ok
}

func (r *Registry) List() []Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Provider, 0, len(r.order))
	for _, id := range r.order {
		if p, ok := r.providers[id]; ok {
			out = append(out, p)
		}
	}
	return out
}

func (r *Registry) IDs() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, len(r.order))
	copy(out, r.order)
	return out
}
