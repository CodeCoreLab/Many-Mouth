package admin

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/egress"
)

type egressPoolView struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Name     string `json:"name"`
}

type egressProfileBody struct {
	Name     *string `json:"name"`
	Type     *string `json:"type"`
	Host     *string `json:"host"`
	Port     *int    `json:"port"`
	Username *string `json:"username"`
	Password *string `json:"password"`
	Enabled  *bool   `json:"enabled"`
}

// handleEgress 返回出口列表、绑定关系与可供绑定的账号池/后端。
func (a *Admin) handleEgress(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	profiles := egress.Default().Profiles()
	if profiles == nil {
		profiles = []egress.Profile{}
	}
	bindings := egress.Default().Bindings()
	if bindings == nil {
		bindings = []egress.Binding{}
	}
	providers := []string{"trae"}
	if a.reg != nil {
		if ids := a.reg.IDs(); len(ids) > 0 {
			providers = ids
		}
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "profiles": profiles, "bindings": bindings,
		"pools": a.egressPools(r), "providers": providers,
	})
}

func (a *Admin) egressPools(r *http.Request) []egressPoolView {
	out := []egressPoolView{}
	if a.db == nil || a.db.Read() == nil {
		return out
	}
	rows, err := a.db.Read().QueryContext(r.Context(),
		"SELECT id, COALESCE(NULLIF(provider, ''), 'trae') AS provider, name FROM account_pools ORDER BY provider, sort_order, created_at")
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var item egressPoolView
		if err := rows.Scan(&item.ID, &item.Provider, &item.Name); err != nil {
			continue
		}
		out = append(out, item)
	}
	return out
}

func applyProfileBody(p *egress.Profile, body egressProfileBody) {
	if body.Name != nil {
		p.Name = *body.Name
	}
	if body.Type != nil {
		p.Type = *body.Type
	}
	if body.Host != nil {
		p.Host = *body.Host
	}
	if body.Port != nil {
		p.Port = *body.Port
	}
	if body.Username != nil {
		p.Username = *body.Username
	}
	if body.Password != nil {
		p.Password = *body.Password
	}
	if body.Enabled != nil {
		p.Enabled = *body.Enabled
	}
}

// handleEgressProfile 新增（POST /profiles）或更新、删除（PATCH/DELETE /profiles/{id}）单个出口。
func (a *Admin) handleEgressProfile(w http.ResponseWriter, r *http.Request, userID, id string) {
	switch r.Method {
	case http.MethodPost:
		if id != "" {
			writeAdminError(w, http.StatusBadRequest, "新增出口不能指定 ID")
			return
		}
		var body egressProfileBody
		if err := decodeJSON(r, &body); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		p := egress.Profile{Enabled: true}
		applyProfileBody(&p, body)
		saved, err := egress.Default().UpsertProfile(r.Context(), p)
		if err != nil {
			writeEgressError(w, err)
			return
		}
		a.audit(userID, "feature_egress_profile", fmt.Sprintf("create %s (%s)", saved.Name, saved.ID))
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "profile": saved})
	case http.MethodPatch:
		existing, ok := egress.Default().Profile(id)
		if !ok {
			writeAdminError(w, http.StatusNotFound, "网络出口不存在")
			return
		}
		var body egressProfileBody
		if err := decodeJSON(r, &body); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		applyProfileBody(&existing, body)
		saved, err := egress.Default().UpsertProfile(r.Context(), existing)
		if err != nil {
			writeEgressError(w, err)
			return
		}
		a.audit(userID, "feature_egress_profile", fmt.Sprintf("update %s (%s)", saved.Name, saved.ID))
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "profile": saved})
	case http.MethodDelete:
		if id == "" {
			writeAdminError(w, http.StatusBadRequest, "缺少出口 ID")
			return
		}
		if err := egress.Default().DeleteProfile(r.Context(), id); err != nil {
			writeEgressError(w, err)
			return
		}
		a.audit(userID, "feature_egress_profile", "delete "+id)
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleEgressBindings 整体保存账号池/后端与出口的绑定关系。
func (a *Admin) handleEgressBindings(w http.ResponseWriter, r *http.Request, userID string) {
	if r.Method != http.MethodPut && r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		Bindings []egress.Binding `json:"bindings"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	for _, b := range body.Bindings {
		if err := a.validateEgressBinding(r, b); err != nil {
			writeEgressError(w, err)
			return
		}
	}
	saved, err := egress.Default().SetBindings(r.Context(), body.Bindings)
	if err != nil {
		writeEgressError(w, err)
		return
	}
	a.audit(userID, "feature_egress_bindings", fmt.Sprintf("%d bindings", len(saved)))
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "bindings": saved})
}

func (a *Admin) validateEgressBinding(r *http.Request, b egress.Binding) error {
	provider := strings.ToLower(strings.TrimSpace(b.Provider))
	if provider == "" {
		return &egress.ValidationError{Message: "绑定目标缺少后端"}
	}
	if a.reg != nil {
		if _, ok := a.reg.Get(provider); !ok {
			return &egress.ValidationError{Message: fmt.Sprintf("后端 %q 不存在", provider)}
		}
	}
	poolID := strings.TrimSpace(b.PoolID)
	if poolID == "" || poolID == egress.PoolAll || poolID == egress.PoolNone {
		return nil
	}
	if a.db == nil || a.db.Read() == nil {
		return nil
	}
	var foundProvider string
	err := a.db.Read().QueryRowContext(r.Context(),
		"SELECT COALESCE(NULLIF(provider, ''), 'trae') FROM account_pools WHERE id = ?", poolID).Scan(&foundProvider)
	if err != nil {
		return &egress.ValidationError{Message: "账号池不存在"}
	}
	if strings.ToLower(foundProvider) != provider {
		return &egress.ValidationError{Message: "账号池不属于所选后端"}
	}
	return nil
}

// handleEgressTest 经指定出口请求 IP 回显服务，验证出口可用性并返回实际出口 IP。
func (a *Admin) handleEgressTest(w http.ResponseWriter, r *http.Request, userID string) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		egressProfileBody
		ID string `json:"id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	var p egress.Profile
	if strings.TrimSpace(body.ID) != "" {
		existing, ok := egress.Default().Profile(strings.TrimSpace(body.ID))
		if !ok {
			writeAdminError(w, http.StatusNotFound, "网络出口不存在")
			return
		}
		p = existing
	}
	applyProfileBody(&p, body.egressProfileBody)
	if strings.TrimSpace(p.Password) == "" && p.ID != "" {
		if existing, ok := egress.Default().Profile(p.ID); ok {
			p.Password = existing.Password
		}
	}
	p.ID = "test"
	result, err := egress.TestProfile(r.Context(), p)
	if err != nil {
		msg := strings.TrimSpace(err.Error())
		if msg == "" {
			msg = "egress test failed"
		}
		writeAdminError(w, http.StatusBadGateway, msg)
		return
	}
	_ = userID
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "ip": result.IP, "latency_ms": result.LatencyMS})
}

func writeEgressError(w http.ResponseWriter, err error) {
	var ve *egress.ValidationError
	if errors.As(err, &ve) {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeAdminError(w, http.StatusInternalServerError, err.Error())
}
