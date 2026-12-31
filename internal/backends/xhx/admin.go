package xhx

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/egress"
	reasoningmap "github.com/many-mouth/many-mouth/internal/core/reasoning"
)

// AdminHandler 返回 /admin/api/xhx/ 下的后端自有管理接口。
func (p *Provider) AdminHandler(deps adminapi.Deps) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimSuffix(r.URL.Path, "/")
		if path == "" {
			path = "/"
		}
		switch {
		case path == "/" || path == "/overview" || path == "/dashboard":
			p.handleAdminOverview(w, r)
		case path == "/config" || path == "/settings":
			p.handleAdminConfig(w, r)
		case path == "/models":
			p.handleAdminModels(w, r)
		case path == "/accounts":
			p.handleAdminAccounts(w, r)
		case path == "/accounts/order":
			p.handleAdminAccountOrder(w, r)
		case path == "/accounts/refresh-all":
			p.handleAdminRefreshAll(w, r)
		case path == "/accounts/export":
			p.handleAdminExportAccounts(w, r)
		case path == "/accounts/import/json":
			p.handleAdminImportJSON(w, r)
		case path == "/pools":
			p.handleAdminPools(w, r)
		case path == "/pools/order":
			p.handleAdminPoolOrder(w, r)
		case strings.HasPrefix(path, "/pools/"):
			p.handleAdminPoolItem(w, r, strings.TrimPrefix(path, "/pools/"))
		case path == "/credits":
			p.handleAdminCredits(w, r)
		case path == "/credits/refresh":
			p.handleAdminPointsRefresh(w, r)
		case path == "/credits/history":
			p.handleAdminCreditsHistory(w, r)
		case path == "/metrics":
			p.handleAdminMetrics(w, r)
		case path == "/maintenance":
			p.handleAdminMaintenance(w, r)
		case path == "/checkin/auto":
			p.handleAdminCheckinAuto(w, r)
		case path == "/checkin/today":
			p.handleAdminCheckinToday(w, r)
		case strings.HasPrefix(path, "/accounts/"):
			p.handleAdminAccountAction(w, r, strings.Split(strings.TrimPrefix(path, "/accounts/"), "/"))
		case path == "/daily-claim/status":
			p.handleAdminDailyClaimStatus(w, r)
		case path == "/device":
			p.handleAdminDevice(w, r)
		case path == "/usage" || path == "/usage/overview":
			p.handleAdminUsage(w, r)
		case path == "/usage/trend":
			p.handleAdminUsageTrend(w, r)
		case path == "/usage/history":
			p.handleAdminUsageHistory(w, r)
		case path == "/logs":
			p.handleAdminLogs(w, r)
		case path == "/login/password":
			p.handleAdminLoginPassword(w, r)
		case path == "/login/sms/send":
			p.handleAdminLoginSMSSend(w, r)
		case path == "/login/sms":
			p.handleAdminLoginSMS(w, r)
		case path == "/login/qr":
			p.handleAdminLoginQR(w, r)
		case strings.HasPrefix(path, "/login/qr/"):
			p.handleAdminLoginQRCode(w, r, strings.TrimPrefix(path, "/login/qr/"))
		case path == "/login/import":
			p.handleAdminLoginImport(w, r)
		default:
			adminapi.WriteJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": "not found", "code": "not_found"}})
		}
	})
}

func writeAdminError(w http.ResponseWriter, status int, message string) {
	adminapi.WriteJSON(w, status, map[string]any{"error": map[string]any{"message": message, "code": "admin_error"}, "ok": false})
}

func decodeAdminJSON(r *http.Request, out any) error {
	if err := adminapi.DecodeJSON(r, out); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func (p *Provider) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, p.overviewData(r))
}

var xhxWritableConfigKeys = map[string]bool{
	"origin": true, "points_refresh_time": true, "credit_refresh_times": true, "points_refresh_times": true,
	"token_refresh_times": true, "auto_renew_times": true, "account_stagger_seconds": true,
	"account_jitter_seconds": true, "schedule_jitter_minutes": true, "refresh_days": true,
	"cooldown": true, "request_timeout": true, "request_retries": true, "heartbeat_interval": true,
	"catalog_refresh_hours": true, "catalog_refresh_time": true, "max_inflight": true,
	"auto_renew": true, "token_refresh_enabled": true, "prefer_expiring": true,
	"min_account_credits": true, "session_credit_share": true, "device_heartbeat": true,
	"runtime_heartbeat": true, "forward_sampling_params": true, "renderer_platform": true,
	"v1_fallback_on_200114":   true,
	"renderer_client_version": true, "renderer_language": true, "account_requests_per_hour": true,
}

var xhxCheckinSettingKeys = map[string]bool{
	"checkin_auto": true, "checkin_auto_time": true, "checkin_ungrouped": true,
}

func (p *Provider) handleAdminConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		adminapi.WriteJSON(w, http.StatusOK, p.configPayload(r.Context(), p.configSnapshot(), nil))
	case http.MethodPatch, http.MethodPost, http.MethodPut:
		var raw map[string]any
		if err := decodeAdminJSON(r, &raw); err != nil {
			writeAdminError(w, http.StatusBadRequest, "请求体不是合法 JSON")
			return
		}
		patch := raw
		if values, ok := raw["values"].(map[string]any); ok {
			patch = values
		}
		if patch == nil {
			patch = map[string]any{}
		}
		unknown := []string{}
		configPatch := map[string]any{}
		checkinPatch := map[string]any{}
		for key, value := range patch {
			switch {
			case xhxCheckinSettingKeys[key]:
				checkinPatch[key] = value
			case xhxWritableConfigKeys[key]:
				configPatch[key] = value
			default:
				unknown = append(unknown, key)
			}
		}
		if len(unknown) > 0 {
			sort.Strings(unknown)
			writeAdminError(w, http.StatusBadRequest, "settings_not_writable: "+unknown[0])
			return
		}
		checkin := p.loadCheckinSettings(r.Context())
		if len(checkinPatch) > 0 {
			if raw, ok := checkinPatch["checkin_auto"]; ok {
				value, ok := raw.(bool)
				if !ok {
					writeAdminError(w, http.StatusBadRequest, "签到自动开关需要布尔值")
					return
				}
				checkin.Enabled = value
			}
			if raw, ok := checkinPatch["checkin_auto_time"]; ok {
				value, ok := raw.(string)
				if !ok {
					writeAdminError(w, http.StatusBadRequest, "签到时间段格式无效，请使用 HH:MM，多个用逗号隔开（最多两个）")
					return
				}
				normalized, ok := normalizeCheckinTimeText(value)
				if !ok {
					writeAdminError(w, http.StatusBadRequest, "签到时间段格式无效，请使用 HH:MM，多个用逗号隔开（最多两个）")
					return
				}
				checkin.Time = normalized
			}
			if raw, ok := checkinPatch["checkin_ungrouped"]; ok {
				value, ok := raw.(bool)
				if !ok {
					writeAdminError(w, http.StatusBadRequest, "未分组参与签到需要布尔值")
					return
				}
				checkin.Ungrouped = value
			}
		}
		cfg := p.configSnapshot()
		restart := []string{}
		if len(configPatch) > 0 {
			updated, changed, err := p.updateConfig(r.Context(), configPatch)
			if err != nil {
				writeAdminError(w, http.StatusBadRequest, err.Error())
				return
			}
			cfg, restart = updated, changed
		}
		if len(checkinPatch) > 0 {
			if err := p.saveCheckinSettings(r.Context(), checkin); err != nil {
				writeAdminError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		adminapi.WriteJSON(w, http.StatusOK, p.configPayload(r.Context(), cfg, restart))
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (p *Provider) configPayload(ctx context.Context, cfg Config, restart []string) map[string]any {
	if restart == nil {
		restart = []string{}
	}
	raw, _ := json.Marshal(cfg)
	settings := map[string]any{}
	_ = json.Unmarshal(raw, &settings)
	checkin := p.loadCheckinSettings(ctx)
	settings["checkin_auto"] = checkin.Enabled
	settings["checkin_auto_time"] = checkin.Time
	settings["checkin_ungrouped"] = checkin.Ungrouped
	settings["token_refresh_enabled"] = cfg.AutoRenew
	return map[string]any{
		"ok": true, "provider": p.id, "display_name": p.displayName,
		"configured": strings.TrimSpace(cfg.Origin) != "",
		"config":     settings, "settings": settings, "raw": settings,
		"restart_required": restart,
	}
}

func (p *Provider) handleAdminModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	refresh := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("refresh")), "true") || r.URL.Query().Get("refresh") == "1"
	adminapi.WriteJSON(w, http.StatusOK, p.modelsData(r, refresh))
}

func (p *Provider) handleAdminAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	accounts, counts := p.snapshotAccounts(r.Context())
	methodFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("login_method")))
	if methodFilter != "" && methodFilter != "all" {
		filtered := make([]map[string]any, 0, len(accounts))
		for _, item := range accounts {
			if strings.EqualFold(asStringValue(item["login_method"]), methodFilter) {
				filtered = append(filtered, item)
			}
		}
		accounts = filtered
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": accounts, "counts": counts})
}

// handleAdminAccountOrder 重排账号页顺序：不传 pool_id 写全局顺序，传了（含空串）写该池内顺序。
func (p *Provider) handleAdminAccountOrder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		IDs    []string `json:"ids"`
		PoolID *string  `json:"pool_id"`
	}
	if err := adminapi.DecodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	var (
		ordered []string
		err     error
	)
	if body.PoolID != nil {
		ordered, err = p.store.SetPoolOrder(r.Context(), *body.PoolID, body.IDs)
	} else {
		ordered, err = p.store.SetOrder(r.Context(), body.IDs)
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "order": ordered})
}

// xhxDeviceView 把后端虚拟设备档案映射为账号详情抽屉使用的字段。
// appVersion 取自当前 apiClient 的版本策略（未取到时为编译期常量）。
func xhxDeviceView(acc *Account, dev *DeviceProfile, appVersion string) map[string]any {
	out := map[string]any{"device_id": acc.DeviceID, "client_device_id": acc.ClientDeviceID}
	if dev == nil {
		return out
	}
	machine := dev.Machine
	osName := firstNonEmptyString(strValue(machine["os_name"]), strValue(machine["os"]), "windows")
	osVersion := firstNonEmptyString(dev.OsVersion, strValue(machine["os_version"]))
	screenWidth, screenHeight := 0, 0
	if parts := strings.Split(strings.ToLower(strValue(machine["screen"])), "x"); len(parts) == 2 {
		screenWidth, _ = strconv.Atoi(strings.TrimSpace(parts[0]))
		screenHeight, _ = strconv.Atoi(strings.TrimSpace(parts[1]))
	}
	out["device_name"] = dev.DeviceName
	out["client_device_id"] = dev.ClientDeviceID
	out["device_id"] = acc.DeviceID
	out["device_model"] = strValue(machine["device_model"])
	out["device_manufacturer"] = strValue(machine["device_manufacturer"])
	out["device_type"] = firstNonEmptyString(strValue(machine["device_type"]), "windows")
	out["platform"] = firstNonEmptyString(strValue(machine["platform"]), "desktop-windows")
	out["platform_code"] = firstNonEmptyString(strValue(machine["platform_code"]), "desktop-windows")
	out["os_name"] = osName
	out["os_version"] = osVersion
	out["os_kernel"] = firstNonEmptyString(strValue(machine["os_kernel"]), osVersion)
	out["cpu_brand"] = strValue(machine["cpu"])
	out["cpu_manufacturer"] = strValue(machine["cpu_manufacturer"])
	out["cpu_model"] = ""
	out["cpu_count"] = intFromAny(machine["cpu_cores"])
	if memoryGB := intFromAny(machine["memory_gb"]); memoryGB > 0 {
		out["memory"] = memoryGB * 1024 * 1024 * 1024
	}
	if screenWidth > 0 && screenHeight > 0 {
		out["screen_width"] = screenWidth
		out["screen_height"] = screenHeight
	}
	out["language"] = strValue(machine["locale"])
	out["machine_id"] = strValue(machine["machine_guid"])
	out["app_version"] = appVersion
	return out
}

func (p *Provider) handleAdminAccountEvents(w http.ResponseWriter, r *http.Request, accountID string) {
	acc, err := p.store.getAccount(r.Context(), accountID)
	if err != nil || acc == nil {
		writeAdminError(w, http.StatusNotFound, "没有账号 "+accountID)
		return
	}
	q := r.URL.Query()
	limit := 50
	if n, err := strconv.Atoi(q.Get("limit")); err == nil {
		limit = n
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 500 {
		limit = 500
	}
	before := int64(0)
	if n, err := strconv.ParseInt(q.Get("before"), 10, 64); err == nil && n > 0 {
		before = n
	}
	category := strings.TrimSpace(q.Get("category"))
	events, counts, hasMore, err := p.store.accountEvents(r.Context(), accountID, category, limit, before)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "events": events, "counts": counts, "has_more": hasMore,
	})
}

func (p *Provider) handleAdminAccountAction(w http.ResponseWriter, r *http.Request, parts []string) {
	if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	accountID := parts[0]
	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
			acc, err := p.store.getAccount(r.Context(), accountID)
			if err != nil || acc == nil {
				writeAdminError(w, http.StatusNotFound, "没有账号 "+accountID)
				return
			}
			accounts, _ := p.snapshotAccounts(r.Context())
			var compat map[string]any
			for _, item := range accounts {
				if asStringValue(item["uid"]) == accountID {
					compat = item
					break
				}
			}
			dev, _ := p.store.ensureDevice(r.Context(), accountID)
			device := xhxDeviceView(acc, dev, p.api.currentClientVersion())
			adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "account": compat, "device": device})
		case http.MethodPatch:
			var body struct {
				Disabled             *bool   `json:"disabled"`
				ModelRequestsEnabled *bool   `json:"model_requests_enabled"`
				PoolID               *string `json:"pool_id"`
				Note                 *string `json:"note"`
			}
			if err := decodeAdminJSON(r, &body); err != nil || (body.Disabled == nil && body.ModelRequestsEnabled == nil && body.PoolID == nil && body.Note == nil) {
				writeAdminError(w, http.StatusBadRequest, "只支持修改 disabled / model_requests_enabled / pool_id / note")
				return
			}
			targetPool := ""
			if acc, _ := p.store.getAccount(r.Context(), accountID); acc != nil {
				targetPool = acc.PoolID
			}
			if body.PoolID != nil {
				targetPool = strings.TrimSpace(*body.PoolID)
			}
			// 由号池管理停用的账号（所在号池已停用）不支持单个启用，要先移出该号池。
			enabling := (body.Disabled != nil && !*body.Disabled) || (body.ModelRequestsEnabled != nil && *body.ModelRequestsEnabled)
			if enabling && p.xhxPoolDisabled(r.Context(), targetPool) {
				writeAdminError(w, http.StatusConflict, adminapi.PoolDisabledEnableMessage)
				return
			}
			if body.PoolID != nil {
				if err := p.store.setPoolID(r.Context(), accountID, strings.TrimSpace(*body.PoolID)); err != nil {
					writeAdminError(w, http.StatusInternalServerError, err.Error())
					return
				}
				if body.Disabled == nil && body.ModelRequestsEnabled == nil && body.Note == nil {
					adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": accountID, "pool_id": strings.TrimSpace(*body.PoolID)})
					return
				}
			}
			if body.Note != nil {
				if err := p.store.setNote(r.Context(), accountID, *body.Note); err != nil {
					writeAdminError(w, http.StatusInternalServerError, err.Error())
					return
				}
				p.store.addEvent(r.Context(), "account", accountID, "note_updated", "备注已更新")
			}
			if body.Disabled == nil && body.ModelRequestsEnabled == nil {
				acc, _ := p.store.getAccount(r.Context(), accountID)
				if acc == nil {
					writeAdminError(w, http.StatusNotFound, "没有账号 "+accountID)
					return
				}
				adminapi.WriteJSON(w, http.StatusOK, map[string]any{
					"ok": true, "uid": accountID, "note": acc.Note,
					"disabled": acc.Disabled, "model_requests_enabled": !acc.ModelDisabled,
					"account": p.accountView(acc),
				})
				return
			}
			if body.Disabled != nil {
				if err := p.store.setDisabled(r.Context(), accountID, *body.Disabled); err != nil {
					writeAdminError(w, http.StatusInternalServerError, err.Error())
					return
				}
				// 手动启用/停用都清掉冷却：启用后不再被旧的积分耗尽冷却拦住，停用后也不再参与签到/续期。
				p.clearPenalty(accountID)
				if *body.Disabled {
					p.store.addEvent(r.Context(), "status", accountID, "disable", "账号已停用")
				} else {
					p.store.addEvent(r.Context(), "status", accountID, "enable", "账号已启用")
				}
			}
			if body.ModelRequestsEnabled != nil {
				modelDisabled := !*body.ModelRequestsEnabled
				if err := p.store.setModelDisabled(r.Context(), accountID, modelDisabled); err != nil {
					writeAdminError(w, http.StatusInternalServerError, err.Error())
					return
				}
				if modelDisabled {
					p.store.addEvent(r.Context(), "status", accountID, "model_disable", "已停用模型请求（仅签到）")
				} else {
					p.store.addEvent(r.Context(), "status", accountID, "model_enable", "已恢复模型请求")
				}
			}
			acc, _ := p.store.getAccount(r.Context(), accountID)
			if acc == nil {
				writeAdminError(w, http.StatusNotFound, "没有账号 "+accountID)
				return
			}
			adminapi.WriteJSON(w, http.StatusOK, map[string]any{
				"ok": true, "uid": accountID,
				"disabled": acc.Disabled, "model_requests_enabled": !acc.ModelDisabled,
				"account": p.accountView(acc),
			})
		case http.MethodDelete:
			if err := p.store.deleteAccount(r.Context(), accountID); err != nil {
				writeAdminError(w, http.StatusInternalServerError, err.Error())
				return
			}
			p.store.addEvent(r.Context(), "account", accountID, "delete", "账号已删除")
			adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": accountID, "deleted": true})
		default:
			writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}
	action := parts[1]
	if action == "events" && r.Method == http.MethodGet {
		p.handleAdminAccountEvents(w, r, accountID)
		return
	}
	if r.Method != http.MethodPost && !(action == "rewards" && r.Method == http.MethodGet) {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body map[string]any
	_ = decodeAdminJSON(r, &body)
	if body == nil {
		body = map[string]any{}
	}
	switch action {
	case "refresh":
		if acc, err := p.renewAccount(r.Context(), accountID, false); err == nil && acc != nil {
			adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "account": p.accountView(acc)})
			return
		}
		if acc, _ := p.store.getAccount(r.Context(), accountID); acc != nil && acc.Disabled {
			adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "skipped": true, "disabled": true, "message": "账号已过期且无法续期，已自动停用"})
			return
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "skipped": true, "message": "暂无可续期的 legacy refresh_token"})
	case "renew":
		acc, err := p.renewAccount(r.Context(), accountID, true)
		if err != nil {
			p.store.addEvent(r.Context(), "token", accountID, "failed", err.Error())
			writeAdminError(w, http.StatusBadGateway, err.Error())
			return
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "account": p.accountView(acc)})
	case "bind":
		result, err := p.bindAccount(r.Context(), accountID, asStringValue(body["device_name"]))
		if err != nil {
			p.store.addEvent(r.Context(), "device", accountID, "failed", err.Error())
			writeAdminError(w, http.StatusBadGateway, err.Error())
			return
		}
		adminapi.WriteJSON(w, http.StatusOK, result)
	case "grants":
		result, err := p.claimGrants(r.Context(), accountID, body["mobile"] == true)
		if err != nil {
			writeAdminError(w, http.StatusBadGateway, err.Error())
			return
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": accountID, "grants": result})
	case "rewards":
		if r.Method == http.MethodGet {
			tasks, mobile, err := p.rewardStates(r.Context(), accountID)
			if err != nil {
				writeAdminError(w, http.StatusBadGateway, err.Error())
				return
			}
			adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": accountID, "tasks": tasks, "mobile_reward": mobile})
			return
		}
		result, err := p.claimMissingRewards(r.Context(), accountID, body["mobile"] == true)
		if err != nil {
			writeAdminError(w, http.StatusBadGateway, err.Error())
			return
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": accountID, "result": result})
	case "daily-claim-prepare":
		p.handleAccountDailyClaimPrepare(w, r, accountID)
	case "daily-claim":
		p.handleAccountDailyClaim(w, r, accountID, asStringValue(body["claim_token"]), asStringValue(body["captcha_param"]))
	case "claim":
		result, err := p.claimDaily(r.Context(), accountID, asStringValue(body["captcha_param"]))
		if err != nil {
			adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": false, "uid": accountID, "error": err.Error()})
			return
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": accountID, "result": result})
	case "test":
		result := p.testAccount(r.Context(), accountID, asStringValue(body["model"]))
		adminapi.WriteJSON(w, http.StatusOK, result)
	default:
		writeAdminError(w, http.StatusNotFound, "not found")
	}
}

func (p *Provider) handleAdminPointsRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		UID       string `json:"uid"`
		AccountID string `json:"account_id"`
		PoolID    string `json:"pool_id"`
	}
	_ = decodeAdminJSON(r, &body)
	accountID := strings.TrimSpace(firstNonEmptyString(body.AccountID, body.UID))
	if accountID == "" {
		accountID = strings.TrimSpace(r.URL.Query().Get("account_id"))
	}
	if strings.TrimSpace(body.PoolID) == "" {
		body.PoolID = r.URL.Query().Get("pool_id")
	}
	if accountID != "" {
		// 行内单账号按钮：同步返回结果，方便立刻给出成功/失败提示。
		results, err := p.refreshPoints(r.Context(), accountID)
		if err != nil {
			writeAdminError(w, http.StatusBadRequest, err.Error())
			return
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "refreshed": results})
		return
	}
	// 顶部批量按钮：与自动积分快照同一套轮次，后台错峰执行并立即返回。
	started := p.startPointsPass(strings.TrimSpace(body.PoolID))
	message := ""
	if !started {
		message = "已有一轮积分刷新在进行，完成后自动更新"
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "started": started, "message": message,
		"refreshing": p.pointsRefreshing.Load(), "refreshed": []any{},
	})
}

func (p *Provider) handleAdminDevice(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	accounts, err := p.store.listAccounts(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]map[string]any, 0, len(accounts))
	for _, acc := range accounts {
		dev, _ := p.store.ensureDevice(r.Context(), acc.AccountID)
		clientDeviceID, deviceName, osVersion := "", "", ""
		machine := map[string]any{}
		if dev != nil {
			clientDeviceID = dev.ClientDeviceID
			deviceName = dev.DeviceName
			osVersion = dev.OsVersion
			if dev.Machine != nil {
				machine = dev.Machine
			}
		}
		bound := acc.DeviceBound
		if bound != "bound" && bound != "unbound" {
			bound = "unknown"
		}
		label := acc.Nickname
		if label == "" {
			label = acc.AccountID
		}
		out = append(out, map[string]any{
			"uid": acc.AccountID, "label": label, "nickname": acc.Nickname,
			"device_bound": bound, "device_id": acc.DeviceID,
			"client_device_id": clientDeviceID, "device_name": deviceName,
			"os_version": osVersion, "machine": machine,
			"checked_at": parseTimeValue(acc.DeviceCheckedAt), "bound_at": parseTimeValue(acc.DeviceBoundAt),
		})
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": out})
}

func parseTimeValue(value string) int64 {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t.Unix()
	}
	if n, err := strconv.ParseInt(value, 10, 64); err == nil {
		return n
	}
	return 0
}

// ---- 登录 / 导入 -----------------------------------------------------

func (p *Provider) handleAdminLoginPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		Phone      string `json:"phone"`
		Password   string `json:"password"`
		NationCode string `json:"nation_code"`
		Remember   bool   `json:"remember"`
		PoolID     string `json:"pool_id"`
	}
	if err := decodeAdminJSON(r, &body); err != nil || strings.TrimSpace(body.Phone) == "" || body.Password == "" {
		writeAdminError(w, http.StatusBadRequest, "phone 与 password 必填")
		return
	}
	poolID, ok := p.loginPoolID(w, body.PoolID)
	if !ok {
		return
	}
	ctx := withLoginPool(r.Context(), poolID)
	acc, err := p.loginPassword(ctx, body.Phone, body.Password, body.NationCode, body.Remember)
	if err != nil {
		writeAdminError(w, http.StatusBadGateway, err.Error())
		return
	}
	if !p.assignLoginPool(w, r, acc, poolID) {
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "account": p.accountView(acc), "password_saved": acc.Password != ""})
}

// loginPoolID 校验登录时选定的号池：空串表示未分组；号池不存在时直接写 404 并返回 ok=false。
func (p *Provider) loginPoolID(w http.ResponseWriter, raw string) (string, bool) {
	poolID := strings.TrimSpace(raw)
	if poolID == "" {
		return "", true
	}
	if p.queryPoolRow(poolID) == nil {
		writeAdminError(w, http.StatusNotFound, "账号池不存在")
		return "", false
	}
	return poolID, true
}

// withLoginPool 把登录请求标记为该号池所属，上游请求经该池绑定的网络出口发出。
func withLoginPool(ctx context.Context, poolID string) context.Context {
	if poolID == "" {
		return ctx
	}
	return egress.WithPool(ctx, providerID, poolID)
}

// assignLoginPool 把新登录/导入的账号写入选定的号池；失败时写 500 并返回 false。
func (p *Provider) assignLoginPool(w http.ResponseWriter, r *http.Request, acc *Account, poolID string) bool {
	if poolID == "" || acc == nil {
		return true
	}
	if err := p.store.setPoolID(r.Context(), acc.AccountID, poolID); err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	acc.PoolID = poolID
	return true
}

func (p *Provider) handleAdminLoginSMSSend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		Phone      string `json:"phone"`
		Captcha    string `json:"captcha_param"`
		NationCode string `json:"nation_code"`
	}
	if err := decodeAdminJSON(r, &body); err != nil || strings.TrimSpace(body.Phone) == "" || strings.TrimSpace(body.Captcha) == "" {
		writeAdminError(w, http.StatusBadRequest, "phone 与 captcha_param 必填（验证码票据无法绕过）")
		return
	}
	result, err := p.sendSMS(r.Context(), body.Phone, body.Captcha, body.NationCode)
	if err != nil {
		writeAdminError(w, http.StatusBadGateway, err.Error())
		return
	}
	if ok, _ := result["ok"].(bool); !ok {
		adminapi.WriteJSON(w, http.StatusBadRequest, result)
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, result)
}

func (p *Provider) handleAdminLoginSMS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		Phone       string         `json:"phone"`
		Code        string         `json:"code"`
		NationCode  string         `json:"nation_code"`
		Inviter     string         `json:"inviter_user_id"`
		UTMSource   string         `json:"utm_source"`
		Attribution map[string]any `json:"registration_attribution"`
		PoolID      string         `json:"pool_id"`
	}
	if err := decodeAdminJSON(r, &body); err != nil || strings.TrimSpace(body.Phone) == "" || strings.TrimSpace(body.Code) == "" {
		writeAdminError(w, http.StatusBadRequest, "phone 与 code 必填")
		return
	}
	poolID, ok := p.loginPoolID(w, body.PoolID)
	if !ok {
		return
	}
	ctx := withLoginPool(r.Context(), poolID)
	acc, err := p.loginSMS(ctx, body.Phone, body.Code, body.NationCode, body.Inviter, body.UTMSource, body.Attribution)
	if err != nil {
		writeAdminError(w, http.StatusBadGateway, err.Error())
		return
	}
	if !p.assignLoginPool(w, r, acc, poolID) {
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "account": p.accountView(acc)})
}

func (p *Provider) handleAdminLoginQR(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	poolID, ok := p.loginPoolID(w, r.URL.Query().Get("pool_id"))
	if !ok {
		return
	}
	ctx := withLoginPool(r.Context(), poolID)
	result, err := p.createLoginQR(ctx)
	if err != nil {
		writeAdminError(w, http.StatusBadGateway, err.Error())
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, result)
}

func (p *Provider) handleAdminLoginQRCode(w http.ResponseWriter, r *http.Request, code string) {
	switch r.Method {
	case http.MethodGet:
		poolID, ok := p.loginPoolID(w, r.URL.Query().Get("pool_id"))
		if !ok {
			return
		}
		ctx := withLoginPool(r.Context(), poolID)
		result, err := p.pollLoginQR(ctx, code, poolID)
		if err != nil {
			writeAdminError(w, http.StatusBadGateway, err.Error())
			return
		}
		adminapi.WriteJSON(w, http.StatusOK, result)
	case http.MethodDelete:
		_ = p.cancelLoginQR(r.Context(), code)
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"status": "canceled", "code": code})
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (p *Provider) handleAdminLoginImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body map[string]any
	if err := decodeAdminJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	payload := strings.TrimSpace(asStringValue(body["payload"]))
	if payload == "" {
		payload = strings.TrimSpace(asStringValue(body["token"]))
	}
	if payload == "" {
		for _, key := range []string{"access_token", "at", "xhx_token", "auth_token"} {
			if strings.TrimSpace(asStringValue(body[key])) != "" {
				raw, _ := json.Marshal(body)
				payload = string(raw)
				break
			}
		}
	}
	if payload == "" {
		writeAdminError(w, http.StatusBadRequest, "payload 不能为空（JSON / 裸 token / 授权回跳链接）")
		return
	}
	poolID, ok := p.loginPoolID(w, asStringValue(body["pool_id"]))
	if !ok {
		return
	}
	ctx := withLoginPool(r.Context(), poolID)
	acc, err := p.importAccount(ctx, payload)
	if err != nil {
		writeAdminError(w, http.StatusBadGateway, err.Error())
		return
	}
	if !p.assignLoginPool(w, r, acc, poolID) {
		return
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "account": p.accountView(acc)})
}

// ---- 账号导出 / 批量导入（小浣熊 JSON 格式）--------------------------

func (p *Provider) raccoonAccountJSON(acc *Account) map[string]any {
	points := 0
	if st := p.statFor(acc.AccountID); st != nil {
		p.statsMu.Lock()
		points = st.points
		p.statsMu.Unlock()
	}
	return raccoonAccountJSON(acc, points)
}

func raccoonAccountJSON(acc *Account, points int) map[string]any {
	phone := acc.Phone
	password := acc.Password
	access := acc.AccessToken
	refresh := acc.RefreshToken
	loginAt := ""
	if ts, err := time.Parse(time.RFC3339, acc.ImportedAt); err == nil {
		loginAt = ts.Format("2006-01-02 15:04:05")
	} else if acc.UpdatedAt > 0 {
		loginAt = time.Unix(acc.UpdatedAt, 0).Format("2006-01-02 15:04:05")
	}
	expiresSeconds := int64(0)
	if acc.ExpiresAt > 0 {
		expiresSeconds = acc.ExpiresAt / 1000
	}
	nested := map[string]any{
		"phone": phone, "login_account": phone, "password": password, "password_status": "",
		"uid": acc.AccountID, "user_id": acc.AccountID, "nickname": acc.Nickname,
		"at": access, "rt": refresh, "ck": "", "token": access,
	}
	return map[string]any{
		"phone": phone, "login_account": phone, "password": password, "password_status": "",
		"uid": acc.AccountID, "nickname": acc.Nickname,
		"at": access, "rt": refresh, "ck": "", "token": access,
		"access_token": access, "refresh_token": refresh, "cookie": "", "xhx_token": access,
		"session_id": acc.DeviceSessionID, "device_id": acc.DeviceID,
		"office_identity": acc.OfficeIdentity, "office_org_name": acc.OfficeOrgName, "office_org_role": acc.OfficeOrgRole,
		"register_time": acc.RegisterAt, "login_at": loginAt, "expires_at": expiresSeconds,
		"points": map[string]any{
			"available_points": points, "daily_points": 0, "monthly_points": 0, "reward_points": 0,
			"topup_points": 0, "enterprise_topup_points": 0, "total_chargeable_points": points,
			"enterprise_reserved": false, "topup_frozen": false, "owner_type": "users", "owner_id": 0,
		},
		"user_info": map[string]any{}, "login_response": map[string]any{},
		"source": "protocol", "extra": map[string]any{},
		"user_id": acc.AccountID, "userId": acc.AccountID, "account": nested,
	}
}

func (p *Provider) handleAdminExportAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		AccountIDs []string `json:"account_ids"`
		Disable    bool     `json:"disable"`
	}
	if err := decodeAdminJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	seen := map[string]bool{}
	ids := make([]string, 0, len(body.AccountIDs))
	for _, raw := range body.AccountIDs {
		id := strings.TrimSpace(raw)
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		writeAdminError(w, http.StatusBadRequest, "未选择要导出的账号")
		return
	}
	exported := make([]map[string]any, 0, len(ids))
	for _, accountID := range ids {
		acc, err := p.store.getAccount(r.Context(), accountID)
		if err != nil || acc == nil {
			writeAdminError(w, http.StatusNotFound, "account not found: "+accountID)
			return
		}
		exported = append(exported, p.raccoonAccountJSON(acc))
	}
	disabled := 0
	if body.Disable {
		for _, accountID := range ids {
			if err := p.store.setDisabled(r.Context(), accountID, true); err == nil {
				disabled++
			}
		}
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "filename": "xhx-accounts-" + time.Now().Format("20060102-150405") + ".json",
		"accounts": exported, "exported": len(exported), "disabled": disabled,
	})
}

func (p *Provider) handleAdminImportJSON(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		Accounts []any  `json:"accounts"`
		PoolID   string `json:"pool_id"`
	}
	if err := decodeAdminJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if len(body.Accounts) == 0 {
		writeAdminError(w, http.StatusBadRequest, "JSON 中没有可导入的账号")
		return
	}
	poolID := strings.TrimSpace(body.PoolID)
	if poolID == "" {
		poolID = strings.TrimSpace(r.URL.Query().Get("pool_id"))
	}
	if poolID != "" && p.queryPoolRow(poolID) == nil {
		writeAdminError(w, http.StatusNotFound, "账号池不存在")
		return
	}
	ctx := r.Context()
	existing := map[string]bool{}
	if list, err := p.store.listAccounts(ctx); err == nil {
		for _, acc := range list {
			existing[acc.AccountID] = true
		}
	}
	created, updated := 0, 0
	added := make([]map[string]any, 0, len(body.Accounts))
	failed := make([]map[string]any, 0)
	for idx, raw := range body.Accounts {
		item, ok := raw.(map[string]any)
		if !ok || len(item) == 0 {
			failed = append(failed, map[string]any{"index": idx + 1, "error": "账号条目不是 JSON 对象"})
			continue
		}
		rawBytes, _ := json.Marshal(item)
		acc, err := p.importAccount(ctx, string(rawBytes))
		if err != nil {
			failed = append(failed, map[string]any{"index": idx + 1, "error": err.Error()})
			continue
		}
		if poolID != "" {
			_ = p.store.setPoolID(ctx, acc.AccountID, poolID)
		}
		if existing[acc.AccountID] {
			updated++
		} else {
			created++
			existing[acc.AccountID] = true
		}
		added = append(added, p.accountView(acc))
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "created": created, "updated": updated, "failed": failed, "accounts": added,
	})
}

// ---- 用量 / 日志 -----------------------------------------------------

func queryAdminRows(db *sql.DB, query string, args ...any) ([]map[string]any, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		item := make(map[string]any, len(cols))
		for i, col := range cols {
			switch v := vals[i].(type) {
			case []byte:
				item[col] = string(v)
			case nil:
				item[col] = nil
			default:
				item[col] = v
			}
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func adminRangeStart(raw string, now time.Time) (time.Time, int64) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "week":
		offset := (int(now.Weekday()) + 6) % 7
		start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).AddDate(0, 0, -offset)
		return start, start.Unix()
	case "month":
		start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
		return start, start.Unix()
	case "all":
		return time.Unix(0, 0), 0
	default:
		start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		return start, start.Unix()
	}
}

func (p *Provider) handleAdminUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if p.db == nil || p.db.Read() == nil {
		writeAdminError(w, http.StatusInternalServerError, "database unavailable")
		return
	}
	rangeKey := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("range")))
	if rangeKey != "week" && rangeKey != "month" && rangeKey != "all" {
		rangeKey = "day"
	}
	now := time.Now()
	start, since := adminRangeStart(rangeKey, now)
	summary := map[string]any{
		"requests": int64(0), "errors": int64(0), "prompt_tokens": int64(0),
		"completion_tokens": int64(0), "tokens": int64(0), "credits": 0.0, "models": int64(0),
	}
	if rows, err := queryAdminRows(p.db.Read(),
		"SELECT COUNT(*) AS requests, COALESCE(SUM(CASE WHEN status >= 400 THEN 1 ELSE 0 END),0) AS errors, "+
			"COALESCE(SUM(prompt_tokens),0) AS prompt_tokens, COALESCE(SUM(completion_tokens),0) AS completion_tokens, "+
			"COALESCE(SUM(total_tokens),0) AS tokens, COALESCE(SUM(credits),0) AS credits, "+
			"COUNT(DISTINCT CASE WHEN model <> '' THEN model END) AS models "+
			"FROM usage_events WHERE COALESCE(NULLIF(provider,''),'trae') = 'xhx' AND created_at >= ?", since); err == nil && len(rows) > 0 {
		row := rows[0]
		summary["requests"] = asInt64Value(row["requests"])
		summary["errors"] = asInt64Value(row["errors"])
		summary["prompt_tokens"] = asInt64Value(row["prompt_tokens"])
		summary["completion_tokens"] = asInt64Value(row["completion_tokens"])
		summary["tokens"] = asInt64Value(row["tokens"])
		summary["credits"] = float64(int64(floatValue(row["credits"])*10000+0.5)) / 10000
		summary["models"] = asInt64Value(row["models"])
	}
	keyNames := map[string]string{}
	if rows, err := queryAdminRows(p.db.Read(), "SELECT id, name FROM api_keys"); err == nil {
		for _, row := range rows {
			if id := asStringValue(row["id"]); id != "" {
				keyNames[id] = asStringValue(row["name"])
			}
		}
	}
	modelRows, _ := queryAdminRows(p.db.Read(),
		"SELECT model AS id, COUNT(*) AS requests, COALESCE(SUM(total_tokens),0) AS tokens, "+
			"COALESCE(SUM(credits),0) AS credits FROM usage_events "+
			"WHERE COALESCE(NULLIF(provider,''),'trae') = 'xhx' AND created_at >= ? GROUP BY model", since)
	keyRows, _ := queryAdminRows(p.db.Read(),
		"SELECT api_key_id AS id, COUNT(*) AS requests, COALESCE(SUM(total_tokens),0) AS tokens, "+
			"COALESCE(SUM(credits),0) AS credits FROM usage_events "+
			"WHERE COALESCE(NULLIF(provider,''),'trae') = 'xhx' AND created_at >= ? GROUP BY api_key_id", since)
	byModel := buildAdminRanking(modelRows, keyNames, "model")
	byKey := buildAdminRanking(keyRows, keyNames, "key")
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "provider": p.id, "range": rangeKey,
		"range_info":   map[string]any{"start": since, "end": now.Unix(), "start_day": start.Format("2006-01-02")},
		"generated_at": now.Unix(), "summary": summary,
		"by_model": byModel, "by_key": byKey,
		"live": map[string]any{
			"concurrency":           map[string]any{"active": p.totalInflight(), "limit": p.configSnapshot().MaxInflight, "accounts": p.inflightAccounts(), "models": 0},
			"avg_tokens_per_second": 0.0,
			"request_rate":          map[string]any{"per_minute": make([]int, 24), "today_avg": 0.0, "today_peak": 0, "max_peak": 0, "min_peak": 0},
		},
		"breakdown_range": rangeKey,
		"breakdown_totals": map[string]any{
			"tokens": summary["tokens"], "credits": summary["credits"], "requests": summary["requests"],
		},
		"month": map[string]any{"tokens": summary["tokens"], "credits": summary["credits"], "models": summary["models"]},
	})
}

func buildAdminRanking(rows []map[string]any, keyNames map[string]string, kind string) []map[string]any {
	type item struct {
		id       string
		requests int64
		tokens   int64
		credits  float64
	}
	items := make([]item, 0, len(rows))
	var totalTokens int64
	var totalCredits float64
	for _, row := range rows {
		it := item{id: asStringValue(row["id"]), requests: asInt64Value(row["requests"]), tokens: asInt64Value(row["tokens"]), credits: floatValue(row["credits"])}
		totalTokens += it.tokens
		totalCredits += it.credits
		items = append(items, it)
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		name := it.id
		if name == "" {
			if kind == "key" {
				name = "未绑定 Key"
			} else {
				name = "未知模型"
			}
		} else if kind == "key" {
			if v := keyNames[it.id]; v != "" {
				name = v
			}
		}
		tokenShare, creditShare := 0.0, 0.0
		if totalTokens > 0 {
			tokenShare = float64(int64(float64(it.tokens)/float64(totalTokens)*10000+0.5)) / 100
		}
		if totalCredits > 0 {
			creditShare = float64(int64(it.credits/totalCredits*10000+0.5)) / 100
		}
		out = append(out, map[string]any{
			"id": it.id, "name": name, "requests": it.requests, "tokens": it.tokens, "credits": it.credits,
			"token_share": tokenShare, "credit_share": creditShare,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a := asInt64Value(out[i]["tokens"]) + int64(floatValue(out[i]["credits"])*1000)
		b := asInt64Value(out[j]["tokens"]) + int64(floatValue(out[j]["credits"])*1000)
		return a > b
	})
	return out
}

func floatValue(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int64:
		return float64(n)
	case int:
		return float64(n)
	case string:
		f, _ := strconv.ParseFloat(n, 64)
		return f
	}
	return 0
}

func (p *Provider) handleAdminLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		if p.db == nil || p.db.Write() == nil {
			writeAdminError(w, http.StatusInternalServerError, "database unavailable")
			return
		}
		res, err := p.db.Write().ExecContext(r.Context(), "DELETE FROM usage_events WHERE COALESCE(NULLIF(provider,''),'trae') = 'xhx'")
		if err != nil {
			writeAdminError(w, http.StatusInternalServerError, err.Error())
			return
		}
		removed, _ := res.RowsAffected()
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": removed})
		return
	}
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if p.db == nil || p.db.Read() == nil {
		writeAdminError(w, http.StatusInternalServerError, "database unavailable")
		return
	}
	q := r.URL.Query()
	days := 1
	switch strings.ToLower(strings.TrimSpace(q.Get("range"))) {
	case "7d":
		days = 7
	case "14d":
		days = 14
	case "30d":
		days = 30
	case "90d":
		days = 90
	}
	since := time.Now().Unix() - int64(days)*config.SecondsPerDay
	clauses := []string{"COALESCE(NULLIF(provider,''),'trae') = 'xhx'", "created_at >= ?"}
	args := []any{since}
	if v := strings.TrimSpace(q.Get("key")); v != "" {
		clauses = append(clauses, "api_key_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(q.Get("model")); v != "" {
		clauses = append(clauses, "model LIKE ?")
		args = append(args, "%"+v+"%")
	}
	if v := strings.TrimSpace(q.Get("request_id")); v != "" {
		clauses = append(clauses, "request_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(q.Get("ip")); v != "" {
		clauses = append(clauses, "source_ip LIKE ?")
		args = append(args, "%"+v+"%")
	}
	// 扣费类型：与每行 charge_type 的判定保持一致（路径含 images 为图片，含 videos 为视频，其余为文本）。
	switch strings.ToLower(strings.TrimSpace(q.Get("charge_type"))) {
	case "image":
		clauses = append(clauses, "instr(COALESCE(endpoint,''), 'images') > 0")
	case "video":
		clauses = append(clauses, "instr(COALESCE(endpoint,''), 'images') = 0 AND instr(COALESCE(endpoint,''), 'videos') > 0")
	case "text":
		clauses = append(clauses, "instr(COALESCE(endpoint,''), 'images') = 0 AND instr(COALESCE(endpoint,''), 'videos') = 0")
	}
	if q.Get("errors") == "true" || q.Get("errors") == "1" {
		clauses = append(clauses, "(status >= 400 OR error <> '')")
	}
	if q.Get("success") == "true" || q.Get("success") == "1" {
		clauses = append(clauses, "(status >= 200 AND status < 400 AND error = '')")
	}
	limit := 50
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 {
		limit = n
	}
	if limit > 200 {
		limit = 200
	}
	offset, _ := strconv.Atoi(q.Get("offset"))
	if offset < 0 {
		offset = 0
	}
	where := " WHERE " + strings.Join(clauses, " AND ")
	accountLabels := map[string]string{}
	if accounts, err := p.store.listAccounts(r.Context()); err == nil {
		for _, acc := range accounts {
			accountLabels[acc.AccountID] = firstNonEmptyString(acc.Nickname, acc.AccountID)
		}
	}
	items := []map[string]any{}
	total := int64(0)
	queryArgs := append(append([]any{}, args...), limit, offset)
	billIndexes := map[string]map[string]map[string]any{}
	if rows, err := queryAdminRows(p.db.Read(), "SELECT * FROM usage_events"+where+" ORDER BY id DESC LIMIT ? OFFSET ?", queryArgs...); err == nil {
		for _, row := range rows {
			accountID := asStringValue(row["account_id"])
			requestID := asStringValue(row["request_id"])
			billIndex := billIndexes[accountID]
			if billIndex == nil {
				billIndex = p.accountBillIndex(r.Context(), accountID)
				billIndexes[accountID] = billIndex
			}
			billingType := asStringValue(row["billing_type"])
			if billingType == "" {
				if v, ok := row["billing_ok"].(int64); ok && v != 0 {
					billingType = "bill"
				} else {
					billingType = "unknown"
				}
			}
			var credits any
			turnKey := xhxTurnIDFor(accountID, requestID)
			if turnKey == "" {
				turnKey = requestID
			}
			bill := billIndex[turnKey]
			if !isConsumeBill(bill) {
				if legacy := xhxTurnID(requestID); legacy != "" && legacy != turnKey {
					if candidate := billIndex[legacy]; isConsumeBill(candidate) {
						bill = candidate
					}
				}
			}
			if isConsumeBill(bill) {
				credits = xhxRound(-floatValue(bill["points"]), 4)
				billingType = "bill"
			} else if billingType == "bill" || billingType == "estimated" {
				if v := floatValue(row["credits"]); v != 0 {
					credits = float64(int64(v*10000+0.5)) / 10000
				}
			} else {
				// 结算窗口内未出账单前保持空值，与 trae 未结算日志一致。
				billingType = "unknown"
			}
			endpoint := asStringValue(row["endpoint"])
			chargeType := "text"
			if strings.Contains(endpoint, "images") {
				chargeType = "image"
			} else if strings.Contains(endpoint, "videos") {
				chargeType = "video"
			}
			promptTokens := asInt64Value(row["prompt_tokens"])
			cachedTokens := asInt64Value(row["cached_tokens"])
			cacheHitRate := 0.0
			if promptTokens > 0 && cachedTokens > 0 {
				cacheHitRate = xhxRound(float64(cachedTokens)/float64(promptTokens)*100, 2)
			}
			effort := asStringValue(row["reasoning_effort"])
			if p.reasoningMappingEnabled() {
				effort = reasoningmap.ToOpenAI(p.id, effort)
			}
			items = append(items, map[string]any{
				"id": asInt64Value(row["id"]), "request_id": requestID,
				"time": asInt64Value(row["created_at"]), "key_id": asStringValue(row["api_key_id"]),
				"ip": asStringValue(row["source_ip"]), "account_id": accountID, "account_label": firstNonEmptyString(accountLabels[accountID], accountID),
				"model": asStringValue(row["model"]), "endpoint": endpoint,
				"status": asInt64Value(row["status"]), "prompt_tokens": promptTokens,
				"completion_tokens": asInt64Value(row["completion_tokens"]),
				"total_tokens":      asInt64Value(row["total_tokens"]), "cached_tokens": cachedTokens,
				"cache_hit_rate": cacheHitRate,
				"first_token_ms": asInt64Value(row["first_token_ms"]), "total_ms": asInt64Value(row["latency_ms"]),
				"credits": credits, "error_code": asStringValue(row["error"]),
				"reasoning_effort": effort, "provider": p.id,
				"context_window": asInt64Value(row["context_window"]), "billing_type": billingType,
				"charge_type": chargeType, "tools_used": false, "tool_calls": asInt64Value(row["tool_calls"]),
				"transport": asStringValue(row["transport"]), "truncated": false,
			})
		}
	}
	if rows, err := queryAdminRows(p.db.Read(), "SELECT COUNT(*) AS n FROM usage_events"+where, args...); err == nil && len(rows) > 0 {
		total = asInt64Value(rows[0]["n"])
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "total": total, "limit": limit, "offset": offset})
}
