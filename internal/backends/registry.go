package backends

import (
	"github.com/many-mouth/many-mouth/internal/backends/buddy"
	"github.com/many-mouth/many-mouth/internal/backends/trae"
	"github.com/many-mouth/many-mouth/internal/backends/xhx"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/provider"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

// Build 注册所有内置后端 provider。
func Build(cfg *config.Config, db *store.DB) (*provider.Registry, error) {
	reg := provider.NewRegistry()
	for _, p := range []provider.Provider{
		trae.New(cfg, db),
		xhx.New(cfg, db),
		buddy.New(cfg, db),
	} {
		if err := reg.Register(p); err != nil {
			return nil, err
		}
	}
	return reg, nil
}
