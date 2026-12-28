package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/media"
	"github.com/many-mouth/many-mouth/internal/core/adminapi"
	"github.com/many-mouth/many-mouth/internal/core/features"
	"github.com/many-mouth/many-mouth/internal/core/fingerprint"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// --- 模型别名 / 指纹规则 ---

func (a *Admin) handleModelAliases(w http.ResponseWriter, r *http.Request, userID string) {
	switch r.Method {
	case http.MethodGet:
		items := features.ListEntries()
		if items == nil {
			items = []features.Alias{}
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "items": items, "count": len(items)})
	case http.MethodPost:
		var body struct {
			Items []map[string]any `json:"items"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		items := make([]features.Alias, 0, len(body.Items))
		for _, raw := range body.Items {
			items = append(items, features.Alias{
				Alias: asString(raw["alias"]), Target: asString(raw["target"]), Note: asString(raw["note"]),
			})
		}
		saved, err := features.Save(r.Context(), a.db, items)
		if err != nil {
			var aliasErr *features.AliasError
			if errors.As(err, &aliasErr) {
				writeAdminError(w, http.StatusBadRequest, err.Error())
			} else {
				writeAdminError(w, http.StatusInternalServerError, err.Error())
			}
			return
		}
		a.audit(userID, "feature_model_aliases", fmt.Sprintf("%d aliases", len(saved)))
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "items": saved, "count": len(saved)})
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleFingerprintRules 读写当前后端命名空间的请求指纹清洗配置。
// 路径 /admin/api/<provider>/features/fingerprint-rules；未带后端前缀时按 trae 处理。
func (a *Admin) handleFingerprintRules(w http.ResponseWriter, r *http.Request, userID string) {
	provider := providerScope(r)
	if !fingerprint.ValidProvider(provider) {
		writeAdminError(w, http.StatusBadRequest, "unsupported provider")
		return
	}
	writeView := func(view fingerprint.RulesView) {
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "provider": view.Provider, "enabled": view.Enabled,
			"builtin": view.Builtin, "custom": view.Custom, "effective": view.Effective,
		})
	}
	switch r.Method {
	case http.MethodGet:
		writeView(fingerprint.ListRulesFor(provider))
	case http.MethodPost:
		var body struct {
			Enabled *bool            `json:"enabled"`
			Items   []map[string]any `json:"items"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		items := make([]fingerprint.Rule, 0, len(body.Items))
		for _, raw := range body.Items {
			items = append(items, fingerprint.Rule{
				Source: asString(raw["source"]), Target: asString(raw["target"]), Disabled: asBool(raw["disabled"]),
			})
		}
		enabled := fingerprint.EnabledFor(provider)
		if body.Enabled != nil {
			enabled = *body.Enabled
		}
		view, err := fingerprint.SaveFor(r.Context(), a.db, provider, enabled, items)
		if err != nil {
			var ruleErr *fingerprint.RuleError
			if errors.As(err, &ruleErr) {
				writeAdminError(w, http.StatusBadRequest, err.Error())
			} else {
				writeAdminError(w, http.StatusInternalServerError, err.Error())
			}
			return
		}
		a.audit(userID, "feature_fingerprint_rules", fmt.Sprintf("%s: %d rules", provider, len(view.Custom)))
		writeView(view)
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// --- 媒体生成 ---

func publicJob(job map[string]any) map[string]any {
	if job == nil {
		return nil
	}
	item := map[string]any{}
	for k, v := range job {
		item[k] = v
	}
	id := asString(job["id"])
	fileURL := asString(job["file_url"])
	if fileURL == "" && asString(job["file_path"]) != "" {
		fileURL = "/admin/api/trae/features/media/" + id
	}
	item["file_url"] = fileURL
	posterURL := asString(job["poster_url"])
	if posterURL == "" && asString(job["poster_path"]) != "" {
		posterURL = "/admin/api/trae/features/media/" + id + "/poster"
	}
	item["poster_url"] = posterURL
	delete(item, "file_path")
	delete(item, "poster_path")
	delete(item, "upstream_uri")
	delete(item, "api_key_id")
	created := asInt64(job["created_at"])
	finished := asInt64(job["finished_at"])
	if created > 0 && finished > 0 {
		latency := finished - created
		if latency < 0 {
			latency = 0
		}
		item["latency_ms"] = latency * 1000
	} else {
		item["latency_ms"] = int64(0)
	}
	return item
}

func (a *Admin) handleMediaUpload(w http.ResponseWriter, r *http.Request, userID string) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	if kind == "" {
		kind = "image"
	}
	limit, exists := media.UploadLimits[kind]
	if !exists {
		writeAdminError(w, http.StatusBadRequest, "不支持的参考文件类型")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "读取上传内容失败")
		return
	}
	if len(raw) == 0 {
		writeAdminError(w, http.StatusBadRequest, "参考文件为空")
		return
	}
	if int64(len(raw)) > limit {
		writeAdminError(w, http.StatusBadRequest, fmt.Sprintf("参考文件不能超过 %d MB", limit/(1024*1024)))
		return
	}
	info, err := p.MediaUpload(kind, raw)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	a.audit(userID, "feature_media_upload", fmt.Sprintf("%s %s", kind, asString(info["id"])))
	out := map[string]any{"ok": true}
	for k, v := range info {
		out[k] = v
	}
	adminapi.WriteJSON(w, http.StatusOK, out)
}

func (a *Admin) handleMediaStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	stats := p.MediaStats(r.Context())
	defaults := func(kind string) map[string]int {
		out := map[string]int{"count": 0, "succeeded": 0, "failed": 0, "bytes": 0}
		if item, ok := stats[kind]; ok && item != nil {
			for k, v := range item {
				out[k] = v
			}
		}
		return out
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "image": defaults("image"), "video": defaults("video"),
	})
}

func (a *Admin) handleMediaGeneration(w http.ResponseWriter, r *http.Request, userID, kind string) {
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		page := 1
		if n, err := strconv.Atoi(q.Get("page")); err == nil {
			page = n
		}
		pageSize := 24
		if n, err := strconv.Atoi(q.Get("page_size")); err == nil {
			pageSize = n
		}
		if pageSize < 1 {
			pageSize = 1
		}
		if pageSize > 100 {
			pageSize = 100
		}
		if page < 1 {
			page = 1
		}
		res := p.MediaHistory(r.Context(), kind, pageSize, (page-1)*pageSize, q.Get("q"), q.Get("status"))
		items := []map[string]any{}
		if list, ok := res["items"].([]map[string]any); ok && list != nil {
			items = list
		}
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "items": items, "count": len(items),
			"total": asInt64(res["total"]), "page": page, "page_size": pageSize,
		})
	case http.MethodPost:
		if kind == "image" {
			var body struct {
				Prompt       string   `json:"prompt"`
				Size         string   `json:"size"`
				Watermark    bool     `json:"watermark"`
				ReferenceIDs []string `json:"reference_ids"`
			}
			if err := decodeJSON(r, &body); err != nil {
				writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
				return
			}
			prompt := strings.TrimSpace(body.Prompt)
			if prompt == "" {
				writeAdminError(w, http.StatusBadRequest, "提示词不能为空")
				return
			}
			size := media.NormalizeImageSize(body.Size)
			if errMsg := media.ImageSizeError(size); errMsg != "" {
				writeAdminError(w, http.StatusBadRequest, errMsg)
				return
			}
			if len(body.ReferenceIDs) > media.MaxImageRefs {
				writeAdminError(w, http.StatusBadRequest, "最多上传 2 张参考图")
				return
			}
			if size == media.ImageStandardSize && (body.Watermark || len(body.ReferenceIDs) > 0) {
				writeAdminError(w, http.StatusBadRequest, "标准 1024×1024 不支持参考图或水印，请选择高清尺寸")
				return
			}
			job, err := p.GenerateImage(r.Context(), media.ImageRequest{
				Prompt: prompt, Size: size, Watermark: body.Watermark, ReferenceIDs: body.ReferenceIDs,
			})
			if err != nil {
				writeAdminError(w, http.StatusBadRequest, err.Error())
				return
			}
			a.audit(userID, "feature_image_generate", asString(job["id"]))
			adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "job": publicJob(job)})
			return
		}
		var body struct {
			Prompt            string   `json:"prompt"`
			Resolution        *string  `json:"resolution"`
			Ratio             *string  `json:"ratio"`
			Duration          *int     `json:"duration"`
			Watermark         bool     `json:"watermark"`
			ReferenceImageIDs []string `json:"reference_image_ids"`
			ReferenceVideoID  string   `json:"reference_video_id"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		prompt := strings.TrimSpace(body.Prompt)
		if prompt == "" {
			writeAdminError(w, http.StatusBadRequest, "提示词不能为空")
			return
		}
		resolution := "720p"
		if body.Resolution != nil {
			resolution = strings.TrimSpace(*body.Resolution)
		}
		ratio := "adaptive"
		if body.Ratio != nil {
			ratio = strings.TrimSpace(*body.Ratio)
		}
		duration := 5
		if body.Duration != nil {
			duration = *body.Duration
		}
		if !slices.Contains(media.VideoResolutions, resolution) {
			writeAdminError(w, http.StatusBadRequest, "不支持的视频分辨率")
			return
		}
		if !slices.Contains(media.VideoRatios, ratio) {
			writeAdminError(w, http.StatusBadRequest, "不支持的视频比例")
			return
		}
		if !slices.Contains(media.VideoDurations, duration) {
			writeAdminError(w, http.StatusBadRequest, "不支持的视频时长")
			return
		}
		if len(body.ReferenceImageIDs) > media.MaxVideoRefs {
			writeAdminError(w, http.StatusBadRequest, "最多上传 2 张参考图")
			return
		}
		job, err := p.GenerateVideo(r.Context(), media.VideoRequest{
			Prompt: prompt, Resolution: resolution, Ratio: ratio, Duration: duration,
			Watermark: body.Watermark, ImageIDs: body.ReferenceImageIDs, VideoID: body.ReferenceVideoID,
		})
		if err != nil {
			writeAdminError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.audit(userID, "feature_video_generate", asString(job["id"]))
		adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "job": publicJob(job)})
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (a *Admin) handleMediaFile(w http.ResponseWriter, r *http.Request, jobID string, poster bool) {
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	path := p.MediaFile(r.Context(), jobID, poster)
	if path == "" {
		if poster {
			writeAdminError(w, http.StatusNotFound, "封面不存在")
		} else {
			writeAdminError(w, http.StatusNotFound, "文件不存在")
		}
		return
	}
	f, err := os.Open(path)
	if err != nil {
		writeAdminError(w, http.StatusNotFound, "文件不存在")
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		writeAdminError(w, http.StatusNotFound, "文件不存在")
		return
	}
	suffix := strings.ToLower(filepath.Ext(path))
	contentType := "image/jpeg"
	if suffix == ".mp4" {
		contentType = "video/mp4"
	} else if suffix == ".png" {
		contentType = "image/png"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeContent(w, r, filepath.Base(path), info.ModTime(), f)
}

func (a *Admin) mediaJobRow(ctx context.Context, jobID string) map[string]any {
	if a.db == nil || a.db.Read() == nil {
		return nil
	}
	row, err := queryRowMap(a.db.Read(), "SELECT kind, status FROM media_jobs WHERE id = ?", jobID)
	if err != nil {
		return nil
	}
	return row
}

func (a *Admin) handleMediaDelete(w http.ResponseWriter, r *http.Request, userID, kind, jobID string) {
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	row := a.mediaJobRow(r.Context(), jobID)
	if row == nil || asString(row["kind"]) != kind {
		writeAdminError(w, http.StatusNotFound, "记录不存在")
		return
	}
	status := asString(row["status"])
	if status == media.StatusQueued || status == media.StatusRunning {
		writeAdminError(w, http.StatusConflict, "生成中的任务不能删除")
		return
	}
	p.MediaDelete(r.Context(), jobID)
	a.audit(userID, "feature_"+kind+"_delete", jobID)
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *Admin) handleMediaCancel(w http.ResponseWriter, r *http.Request, userID, kind, jobID string) {
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	row := a.mediaJobRow(r.Context(), jobID)
	if row == nil || asString(row["kind"]) != kind {
		writeAdminError(w, http.StatusNotFound, "记录不存在")
		return
	}
	job := p.MediaCancel(r.Context(), jobID)
	a.audit(userID, "feature_"+kind+"_cancel", jobID)
	var jobOut any
	if job != nil {
		jobOut = publicJob(job)
	}
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "job": jobOut})
}

func (a *Admin) handleMediaRetry(w http.ResponseWriter, r *http.Request, userID, kind, jobID string) {
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	row := a.mediaJobRow(r.Context(), jobID)
	if row == nil || asString(row["kind"]) != kind {
		writeAdminError(w, http.StatusNotFound, "记录不存在")
		return
	}
	created, err := p.MediaRetry(r.Context(), jobID)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	a.audit(userID, "feature_"+kind+"_retry", asString(created["id"]))
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "job": publicJob(created)})
}

// --- Playground ---

func usageToMap(u *model.Usage) map[string]any {
	if u == nil {
		return nil
	}
	raw, _ := json.Marshal(u)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return out
}

func writeSSEEvent(w http.ResponseWriter, flusher http.Flusher, payload any) {
	raw, err := marshalNoEscape(payload)
	if err != nil {
		return
	}
	_, _ = w.Write([]byte("data: " + raw + "\n\n"))
	if flusher != nil {
		flusher.Flush()
	}
}

func (a *Admin) handlePlayground(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAdminError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := a.traeProvider(w)
	if !ok {
		return
	}
	var body struct {
		Model           string `json:"model"`
		Message         string `json:"message"`
		AccountID       string `json:"account_id"`
		OneM            *bool  `json:"one_m"`
		ReasoningEffort string `json:"reasoning_effort"`
		Stream          *bool  `json:"stream"`
		Probe           bool   `json:"probe"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	modelID := strings.TrimSpace(body.Model)
	message := strings.TrimSpace(body.Message)
	accountID := strings.TrimSpace(body.AccountID)
	oneM := true
	if body.OneM != nil {
		oneM = *body.OneM
	}
	stream := true
	if body.Stream != nil {
		stream = *body.Stream
	}
	if modelID == "" {
		writeAdminError(w, http.StatusBadRequest, "invalid_model")
		return
	}
	if message == "" {
		writeAdminError(w, http.StatusBadRequest, "empty_message")
		return
	}
	if accountID == "" {
		writeAdminError(w, http.StatusBadRequest, "account_id required")
		return
	}
	rec, err := p.GetAccount(r.Context(), accountID)
	if err != nil || rec == nil {
		writeAdminError(w, http.StatusNotFound, "account not found")
		return
	}
	// 令牌临期先刷一次，与 Python _playground_account 一致（经刷新器门控，关闭开关时不换新令牌）。
	if (a.cfg == nil || a.cfg.TokenRefreshEnabled) && rec.TokenExpiresAt > 0 && rec.TokenExpiresAt <= time.Now().Unix()+60 && rec.HasRefreshToken {
		_, _ = p.RefreshAccountToken(r.Context(), accountID, false)
		if updated, _ := p.GetAccount(r.Context(), accountID); updated != nil {
			rec = updated
		}
	}
	if a.db != nil && a.db.Read() != nil {
		var tokenEnc string
		if err := a.db.Read().QueryRowContext(r.Context(),
			"SELECT COALESCE(token_enc, '') FROM account_secrets WHERE account_id = ?", accountID).Scan(&tokenEnc); err != nil || tokenEnc == "" {
			writeAdminError(w, http.StatusBadRequest, "account has no token")
			return
		}
	}
	a.ensureLocalDevice(r.Context(), p, accountID)
	lowerModel := strings.ToLower(modelID)
	if oneM && !strings.HasSuffix(lowerModel, ":1m") && !strings.HasSuffix(lowerModel, "-1m") && !strings.HasSuffix(lowerModel, "__max") {
		modelID += ":1m"
	}
	req := &model.ChatRequest{
		RequestID: "playground-" + randomID(), Model: modelID, Stream: true,
		Messages:        []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: message}}}},
		ReasoningEffort: body.ReasoningEffort,
	}
	if body.Probe {
		// 原生通道注入无参测试工具，验证工具调用链路；
		// 探针不受 native_tools 开关影响，强制走原生通道。
		req.Tools = []model.Tool{{
			Type: "function",
			Function: model.ToolFunctionDefinition{
				Name: "get_current_time", Description: "返回当前时间（测试用，无参数）",
				Parameters: json.RawMessage(`{"type":"object","properties":{},"required":[]}`),
			},
		}}
		req.ForceNative = true
	}
	chatStream, err := p.PlaygroundChat(r.Context(), req, accountID)
	if err != nil {
		status := http.StatusBadGateway
		var apiErr *model.APIError
		if errors.As(err, &apiErr) && apiErr.Status > 0 {
			status = apiErr.Status
		}
		writeAdminError(w, status, err.Error())
		return
	}
	defer chatStream.Close()

	flusher, _ := w.(http.Flusher)
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
	}
	type callEntry struct {
		ID   string
		Name string
		Args string
	}
	calls := map[string]*callEntry{}
	callIndex := map[string]int{}
	callOrder := []string{}
	var content, reasoning strings.Builder
	var usage *model.Usage
	streamErr := ""
	for {
		ev, err := chatStream.Next(r.Context())
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, model.ErrStreamDone) || strings.Contains(err.Error(), "EOF") {
				break
			}
			streamErr = err.Error()
			break
		}
		switch ev.Type {
		case model.EventTextDelta:
			if ev.Text != "" {
				content.WriteString(ev.Text)
				if stream {
					writeSSEEvent(w, flusher, map[string]any{"type": "text", "text": ev.Text})
				}
			}
		case model.EventReasoningDelta:
			reasoning.WriteString(ev.Reasoning)
		case model.EventToolCallDelta:
			if !body.Probe || ev.ToolCall == nil {
				continue
			}
			key := ev.ToolCall.ID
			if key == "" {
				key = fmt.Sprintf("idx:%d", ev.ToolCall.Index)
			}
			entry := calls[key]
			if entry == nil {
				entry = &callEntry{ID: ev.ToolCall.ID}
				calls[key] = entry
				callIndex[key] = len(callOrder)
				callOrder = append(callOrder, key)
			}
			if ev.ToolCall.ID != "" {
				entry.ID = ev.ToolCall.ID
			}
			if ev.ToolCall.Name != "" {
				entry.Name = ev.ToolCall.Name
			}
			if ev.ToolCall.Done {
				entry.Args = ev.ToolCall.Arguments
			} else if ev.ToolCall.Arguments != "" {
				entry.Args += ev.ToolCall.Arguments
			}
			if stream {
				writeSSEEvent(w, flusher, map[string]any{
					"type": "tool_call", "index": callIndex[key],
					"name": entry.Name, "arguments": entry.Args,
				})
			}
		case model.EventUsage:
			if ev.Usage != nil {
				usage = ev.Usage
			}
		case model.EventError:
			if ev.Err != nil {
				streamErr = ev.Err.Message
				if streamErr == "" {
					streamErr = "upstream error"
				}
				if ev.Err.Code != "" && ev.Err.Code != "0" {
					streamErr = fmt.Sprintf("%s (code %s)", streamErr, ev.Err.Code)
				}
			} else {
				streamErr = "upstream error"
			}
			if body.Probe {
				streamErr = "native tool channel failed: " + streamErr
			}
		}
		if streamErr != "" {
			break
		}
	}
	if streamErr != "" {
		if !stream {
			writeAdminError(w, http.StatusBadGateway, streamErr)
			return
		}
		writeSSEEvent(w, flusher, map[string]any{"type": "error", "message": streamErr})
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		return
	}
	toolCalls := make([]map[string]any, 0, len(callOrder))
	for _, key := range callOrder {
		entry := calls[key]
		toolCalls = append(toolCalls, map[string]any{
			"id": entry.ID, "name": entry.Name, "arguments": entry.Args,
		})
	}
	usageMap := usageToMap(usage)
	resultObj := map[string]any{
		"content": content.String(), "reasoning": reasoning.String(),
		"tool_calls": toolCalls, "usage": usageMap,
	}
	if !stream {
		adminapi.WriteJSON(w, http.StatusOK, resultObj)
		return
	}
	writeSSEEvent(w, flusher, map[string]any{"type": "result", "result": resultObj})
	if usageMap != nil {
		payload := map[string]any{"type": "usage"}
		for k, v := range usageMap {
			payload[k] = v
		}
		writeSSEEvent(w, flusher, payload)
	}
	finishReason := "stop"
	if body.Probe && len(callOrder) > 0 {
		finishReason = "tool_calls"
	}
	writeSSEEvent(w, flusher, map[string]any{"type": "finish", "reason": finishReason})
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
	if flusher != nil {
		flusher.Flush()
	}
}
