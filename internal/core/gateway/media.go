package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/provider"
)

type imageGenerationRequest struct {
	Model           string   `json:"model"`
	Prompt          string   `json:"prompt"`
	Size            string   `json:"size"`
	N               *int     `json:"n"`
	ResponseFormat  string   `json:"response_format"`
	Watermark       bool     `json:"watermark"`
	Image           string   `json:"image"`
	ReferenceImages []string `json:"reference_images"`
}

type videoGenerationRequest struct {
	Model           string   `json:"model"`
	Prompt          string   `json:"prompt"`
	Resolution      string   `json:"resolution"`
	Ratio           string   `json:"ratio"`
	Duration        *int     `json:"duration"`
	Watermark       bool     `json:"watermark"`
	ReferenceImages []string `json:"reference_images"`
	ReferenceVideo  string   `json:"reference_video"`
}

// mediaProvider 选取第一个实现 MediaProvider 能力的后端（优先 trae）。
func (g *Gateway) mediaProvider() (provider.Provider, provider.MediaProvider, bool) {
	if g == nil || g.reg == nil {
		return nil, nil, false
	}
	if p, ok := g.reg.Get("trae"); ok {
		if mp, ok := p.(provider.MediaProvider); ok {
			return p, mp, true
		}
	}
	for _, p := range g.reg.List() {
		if mp, ok := p.(provider.MediaProvider); ok {
			return p, mp, true
		}
	}
	return nil, nil, false
}

func (g *Gateway) requireMediaScope(w http.ResponseWriter, r *http.Request) (*Auth, bool) {
	auth, apiErr := g.authorize(r)
	if apiErr != nil {
		g.writeError(w, r, apiErr)
		return nil, false
	}
	providerID := "trae"
	if p, _, ok := g.mediaProvider(); ok && p != nil {
		providerID = p.ID()
	}
	if !auth.backendAllowed(providerID) {
		auth.ReleaseQuota()
		g.writeError(w, r, model.NewAPIError(http.StatusForbidden, "backend_not_allowed",
			"api key is restricted to "+auth.ServiceBackend+" backend"))
		return nil, false
	}
	if !auth.allows("chat") && !auth.allows("media") {
		auth.ReleaseQuota()
		g.writeError(w, r, model.NewAPIError(http.StatusForbidden, "scope_denied", "api key scope denied"))
		return nil, false
	}
	return auth, true
}

func (g *Gateway) decodeMediaBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	var maxBytes int64
	if g.cfg != nil {
		maxBytes = g.cfg.MaxRequestBytes
	}
	var reader io.Reader = r.Body
	if maxBytes > 0 {
		reader = io.LimitReader(r.Body, maxBytes+1)
	}
	raw, err := io.ReadAll(reader)
	if err != nil {
		g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_json", "invalid JSON body"))
		return false
	}
	if maxBytes > 0 && int64(len(raw)) > maxBytes {
		g.writeError(w, r, model.NewAPIError(http.StatusRequestEntityTooLarge, "request_too_large", "request body too large"))
		return false
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_json", "invalid JSON body"))
		return false
	}
	return true
}

func mediaErrorStatus(err error) int {
	if err == nil {
		return http.StatusBadRequest
	}
	msg := err.Error()
	if strings.Contains(msg, "没有可用") || strings.Contains(msg, "no available") || strings.Contains(msg, "unavailable") {
		return http.StatusServiceUnavailable
	}
	return http.StatusBadRequest
}

// parseDataURL 拆出 data URL 的 MIME 与字节，仅接受 image/* base64。
func parseDataURL(value string) (string, []byte, bool) {
	if !strings.HasPrefix(value, "data:") {
		return "", nil, false
	}
	header, payload, ok := strings.Cut(value[5:], ",")
	if !ok || !strings.Contains(header, ";base64") {
		return "", nil, false
	}
	mime := strings.ToLower(strings.TrimSpace(strings.Split(header, ";")[0]))
	if !strings.HasPrefix(mime, "image/") {
		return "", nil, false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(payload))
	if err != nil {
		raw, err = decodeAnyBase64(payload)
	}
	if err != nil || len(raw) == 0 {
		return "", nil, false
	}
	return mime, raw, true
}

func decodeAnyBase64(value string) ([]byte, error) {
	v := strings.TrimSpace(value)
	if rem := len(v) % 4; rem != 0 {
		v += strings.Repeat("=", 4-rem)
	}
	if out, err := base64.URLEncoding.DecodeString(v); err == nil {
		return out, nil
	}
	if out, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(v, "=")); err == nil {
		return out, nil
	}
	return base64.StdEncoding.DecodeString(v)
}

func (g *Gateway) saveImageReference(ctx context.Context, p provider.MediaProvider, value string) (string, *model.APIError) {
	_, raw, ok := parseDataURL(value)
	if !ok {
		return "", model.NewAPIError(http.StatusBadRequest, "invalid_request", "reference image must be data:image/...;base64")
	}
	info, err := p.MediaUpload("image", raw)
	if err != nil {
		return "", model.NewAPIError(http.StatusBadRequest, "invalid_request", err.Error())
	}
	return anyString(info["id"]), nil
}

func (g *Gateway) saveVideoReference(ctx context.Context, p provider.MediaProvider, value string) (string, *model.APIError) {
	if !strings.HasPrefix(value, "data:") {
		return "", model.NewAPIError(http.StatusBadRequest, "invalid_request", "reference video must be data:video/...;base64")
	}
	header, payload, _ := strings.Cut(value[5:], ",")
	if !strings.Contains(header, ";base64") {
		return "", model.NewAPIError(http.StatusBadRequest, "invalid_request", "reference video must be data:video/...;base64")
	}
	mimeType := strings.ToLower(strings.TrimSpace(strings.Split(header, ";")[0]))
	if !strings.HasPrefix(mimeType, "video/") {
		return "", model.NewAPIError(http.StatusBadRequest, "invalid_request", "reference video must be data:video/...;base64")
	}
	cleaned := strings.Join(strings.Fields(payload), "")
	raw, err := base64.StdEncoding.DecodeString(cleaned)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(cleaned)
	}
	if err != nil || len(raw) == 0 {
		return "", model.NewAPIError(http.StatusBadRequest, "invalid_request", "invalid reference video")
	}
	info, err := p.MediaUpload("video", raw)
	if err != nil {
		return "", model.NewAPIError(http.StatusBadRequest, "invalid_request", err.Error())
	}
	return anyString(info["id"]), nil
}

// --- 签名 URL ---

func (g *Gateway) mediaSignature(jobID string, expires int64) string {
	secret := []byte{}
	if g.cfg != nil {
		secret = g.cfg.MasterKey
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(fmt.Sprintf("%s:%d", jobID, expires)))
	return hex.EncodeToString(mac.Sum(nil))
}

func (g *Gateway) mediaToken(jobID string) string {
	expires := time.Now().Unix() + 3600
	return fmt.Sprintf("%d.%s", expires, g.mediaSignature(jobID, expires))
}

func (g *Gateway) mediaTokenValid(jobID, token string) bool {
	if token == "" {
		return false
	}
	expiresRaw, signature, ok := strings.Cut(token, ".")
	if !ok {
		return false
	}
	expires, err := strconv.ParseInt(expiresRaw, 10, 64)
	if err != nil {
		return false
	}
	if expires < time.Now().Unix() {
		return false
	}
	expected := g.mediaSignature(jobID, expires)
	return hmac.Equal([]byte(signature), []byte(expected))
}

func (g *Gateway) publicBase(r *http.Request) string {
	if g.cfg != nil && strings.TrimSpace(g.cfg.PublicBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(g.cfg.PublicBaseURL), "/")
	}
	scheme := "http"
	if r != nil {
		if r.TLS != nil {
			scheme = "https"
		}
		if g.cfg != nil && g.cfg.TrustProxy {
			if proto := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])); proto == "http" || proto == "https" {
				scheme = proto
			}
		}
	}
	host := "localhost"
	if r != nil && r.Host != "" {
		host = r.Host
	}
	return scheme + "://" + host
}

func (g *Gateway) mediaURL(r *http.Request, jobID string, poster bool) string {
	suffix := ""
	if poster {
		suffix = "/poster"
	}
	return fmt.Sprintf("%s/v1/media/%s%s?token=%s", g.publicBase(r), jobID, suffix, g.mediaToken(jobID))
}

func (g *Gateway) jobURL(r *http.Request, jobID string) string {
	return fmt.Sprintf("%s/v1/videos/generations/%s", g.publicBase(r), jobID)
}

func (g *Gateway) ownedJob(ctx context.Context, jobID string, auth *Auth) (map[string]any, *model.APIError) {
	_, mp, ok := g.mediaProvider()
	if !ok {
		return nil, model.NewAPIError(http.StatusServiceUnavailable, "media_unavailable", "media service unavailable")
	}
	job := mp.MediaJob(ctx, jobID)
	if job == nil || anyString(job["api_key_id"]) != auth.KeyID {
		return nil, model.NewAPIError(http.StatusNotFound, "not_found", "media job not found")
	}
	return job, nil
}

func (g *Gateway) waitImage(ctx context.Context, jobID string, timeout time.Duration) (map[string]any, *model.APIError) {
	deadline := time.Now().Add(timeout)
	_, mp, ok := g.mediaProvider()
	if !ok {
		return nil, model.NewAPIError(http.StatusServiceUnavailable, "media_unavailable", "media service unavailable")
	}
	for {
		job := mp.MediaJob(ctx, jobID)
		if job == nil {
			return nil, model.NewAPIError(http.StatusNotFound, "not_found", "media job not found")
		}
		status := anyString(job["status"])
		if status == model.MediaStatusSucceeded || status == model.MediaStatusFailed {
			return job, nil
		}
		if time.Now().After(deadline) {
			return nil, model.NewAPIError(http.StatusGatewayTimeout, "timeout", "image generation timed out")
		}
		select {
		case <-ctx.Done():
			return nil, model.NewAPIError(model.StatusClientClosedRequest, "client_disconnected", "client disconnected")
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (g *Gateway) imagePayload(ctx context.Context, r *http.Request, p provider.MediaProvider, job map[string]any, format string) (map[string]any, *model.APIError) {
	if anyString(job["status"]) != model.MediaStatusSucceeded {
		msg := anyString(job["error"])
		if msg == "" {
			msg = "image generation failed"
		}
		return nil, model.NewAPIError(http.StatusBadGateway, "generation_failed", msg)
	}
	var data map[string]any
	switch format {
	case "url":
		data = map[string]any{"url": g.mediaURL(r, anyString(job["id"]), false)}
	case "b64_json":
		path := p.MediaFile(ctx, anyString(job["id"]), false)
		if path == "" {
			return nil, model.NewAPIError(http.StatusNotFound, "not_found", "generated image not found")
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, model.NewAPIError(http.StatusNotFound, "not_found", "generated image not found")
		}
		data = map[string]any{"b64_json": base64.StdEncoding.EncodeToString(raw)}
	default:
		return nil, model.NewAPIError(http.StatusBadRequest, "invalid_request", "response_format must be url or b64_json")
	}
	modelName := anyString(job["model"])
	if modelName == "" {
		modelName = p.DefaultImageModel()
	}
	return map[string]any{
		"created": asInt64(job["created_at"]),
		"data":    []map[string]any{data},
		"model":   modelName,
	}, nil
}

func (g *Gateway) videoPayload(ctx context.Context, r *http.Request, p provider.MediaProvider, job map[string]any) map[string]any {
	id := anyString(job["id"])
	modelName := anyString(job["model"])
	if modelName == "" && p != nil {
		modelName = p.DefaultVideoModel()
	}
	status := anyString(job["status"])
	g.recordMediaUsageOnce(ctx, job)
	payload := map[string]any{
		"id": id, "object": "video.generation", "model": modelName,
		"status": status, "created": asInt64(job["created_at"]),
		"status_url": g.jobURL(r, id),
	}
	if status == model.MediaStatusSucceeded {
		payload["url"] = g.mediaURL(r, id, false)
		if p != nil && p.MediaFile(ctx, id, true) != "" {
			payload["poster_url"] = g.mediaURL(r, id, true)
		}
	} else if status == model.MediaStatusFailed {
		msg := anyString(job["error"])
		if msg == "" {
			msg = "video generation failed"
		}
		payload["error"] = msg
	}
	return payload
}

func (g *Gateway) handleImageGenerations(w http.ResponseWriter, r *http.Request) {
	g.metrics.RequestsTotal.Add(1)
	if r.Method != http.MethodPost {
		g.writeError(w, r, model.NewAPIError(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed"))
		return
	}
	auth, ok := g.requireMediaScope(w, r)
	if !ok {
		return
	}
	defer auth.ReleaseQuota()
	_, p, ok := g.mediaProvider()
	if !ok {
		g.writeError(w, r, model.NewAPIError(http.StatusServiceUnavailable, "media_unavailable", "media service unavailable"))
		return
	}
	var body imageGenerationRequest
	if !g.decodeMediaBody(w, r, &body) {
		return
	}
	prompt := strings.TrimSpace(body.Prompt)
	if prompt == "" {
		g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_request", "prompt is required"))
		return
	}
	if len(prompt) > 4000 {
		g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_request", "prompt is too long"))
		return
	}
	n := 1
	if body.N != nil {
		n = *body.N
	}
	if n != 1 {
		g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_request", "n must be 1"))
		return
	}
	format := strings.ToLower(strings.TrimSpace(body.ResponseFormat))
	if format == "" {
		format = "url"
	}
	if format != "url" && format != "b64_json" {
		g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_request", "response_format must be url or b64_json"))
		return
	}
	references := make([]string, 0, len(body.ReferenceImages)+1)
	if strings.TrimSpace(body.Image) != "" {
		references = append(references, body.Image)
	}
	references = append(references, body.ReferenceImages...)
	size := strings.TrimSpace(body.Size)
	if size == "" {
		size = p.DefaultImageSize()
	}
	normalizedSize, apiErr := p.ValidateImage(size, body.Watermark, len(references))
	if apiErr != nil {
		g.writeError(w, r, apiErr)
		return
	}
	size = normalizedSize
	idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	ctx := r.Context()
	if idempotencyKey != "" {
		if existing := p.MediaFindIdempotent(ctx, "image", idempotencyKey, auth.KeyID); existing != nil {
			job, apiErr := g.waitImage(ctx, anyString(existing["id"]), 180*time.Second)
			if apiErr != nil {
				g.writeError(w, r, apiErr)
				return
			}
			g.recordMediaUsageOnce(ctx, job)
			payload, apiErr := g.imagePayload(ctx, r, p, job, format)
			if apiErr != nil {
				g.writeError(w, r, apiErr)
				return
			}
			writeJSON(w, http.StatusOK, payload)
			return
		}
	}
	referenceIDs := make([]string, 0, len(references))
	for _, item := range references {
		id, apiErr := g.saveImageReference(ctx, p, item)
		if apiErr != nil {
			g.writeError(w, r, apiErr)
			return
		}
		referenceIDs = append(referenceIDs, id)
	}
	job, err := p.GenerateImageRequest(ctx, model.MediaImageInput{
		Prompt: prompt, Size: size, Watermark: body.Watermark,
		ReferenceIDs: referenceIDs, APIKeyID: auth.KeyID, IdempotencyKey: idempotencyKey,
	})
	if err != nil {
		g.writeError(w, r, model.NewAPIError(mediaErrorStatus(err), "generation_failed", err.Error()))
		return
	}
	g.recordKeyUsage(auth.KeyID)
	job, apiErr = g.waitImage(ctx, anyString(job["id"]), 180*time.Second)
	if apiErr != nil {
		g.writeError(w, r, apiErr)
		return
	}
	g.recordMediaUsageOnce(ctx, job)
	payload, apiErr := g.imagePayload(ctx, r, p, job, format)
	if apiErr != nil {
		g.writeError(w, r, apiErr)
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (g *Gateway) handleVideoGenerations(w http.ResponseWriter, r *http.Request) {
	g.metrics.RequestsTotal.Add(1)
	if r.Method != http.MethodPost {
		g.writeError(w, r, model.NewAPIError(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed"))
		return
	}
	auth, ok := g.requireMediaScope(w, r)
	if !ok {
		return
	}
	defer auth.ReleaseQuota()
	_, p, ok := g.mediaProvider()
	if !ok {
		g.writeError(w, r, model.NewAPIError(http.StatusServiceUnavailable, "media_unavailable", "media service unavailable"))
		return
	}
	var body videoGenerationRequest
	if !g.decodeMediaBody(w, r, &body) {
		return
	}
	prompt := strings.TrimSpace(body.Prompt)
	if prompt == "" {
		g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_request", "prompt is required"))
		return
	}
	if len(prompt) > 4000 {
		g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_request", "prompt is too long"))
		return
	}
	resolution := strings.TrimSpace(body.Resolution)
	if resolution == "" {
		resolution = "720p"
	}
	ratio := strings.TrimSpace(body.Ratio)
	if ratio == "" {
		ratio = "adaptive"
	}
	duration := 5
	if body.Duration != nil {
		duration = *body.Duration
	}
	if apiErr := p.ValidateVideo(resolution, ratio, duration, len(body.ReferenceImages)); apiErr != nil {
		g.writeError(w, r, apiErr)
		return
	}
	idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	ctx := r.Context()
	if idempotencyKey != "" {
		if existing := p.MediaFindIdempotent(ctx, "video", idempotencyKey, auth.KeyID); existing != nil {
			writeJSON(w, http.StatusAccepted, g.videoPayload(ctx, r, p, existing))
			return
		}
	}
	imageIDs := make([]string, 0, len(body.ReferenceImages))
	for _, item := range body.ReferenceImages {
		id, apiErr := g.saveImageReference(ctx, p, item)
		if apiErr != nil {
			g.writeError(w, r, apiErr)
			return
		}
		imageIDs = append(imageIDs, id)
	}
	videoID := ""
	if strings.TrimSpace(body.ReferenceVideo) != "" {
		id, apiErr := g.saveVideoReference(ctx, p, body.ReferenceVideo)
		if apiErr != nil {
			g.writeError(w, r, apiErr)
			return
		}
		videoID = id
	}
	job, err := p.GenerateVideoRequest(ctx, model.MediaVideoInput{
		Prompt: prompt, Resolution: resolution, Ratio: ratio, Duration: duration,
		Watermark: body.Watermark, ImageIDs: imageIDs, VideoID: videoID,
		APIKeyID: auth.KeyID, IdempotencyKey: idempotencyKey,
	})
	if err != nil {
		g.writeError(w, r, model.NewAPIError(mediaErrorStatus(err), "generation_failed", err.Error()))
		return
	}
	g.recordKeyUsage(auth.KeyID)
	writeJSON(w, http.StatusAccepted, g.videoPayload(ctx, r, p, job))
}

func (g *Gateway) handleVideoJob(w http.ResponseWriter, r *http.Request) {
	g.metrics.RequestsTotal.Add(1)
	auth, ok := g.requireMediaScope(w, r)
	if !ok {
		return
	}
	defer auth.ReleaseQuota()
	_, p, ok := g.mediaProvider()
	if !ok {
		g.writeError(w, r, model.NewAPIError(http.StatusServiceUnavailable, "media_unavailable", "media service unavailable"))
		return
	}
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/videos/generations/"), "/")
	if path == "" {
		g.writeError(w, r, model.NewAPIError(http.StatusNotFound, "not_found", "media job not found"))
		return
	}
	parts := strings.Split(path, "/")
	jobID := parts[0]
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}
	ctx := r.Context()
	if action == "" {
		if r.Method != http.MethodGet {
			g.writeError(w, r, model.NewAPIError(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed"))
			return
		}
		job, apiErr := g.ownedJob(ctx, jobID, auth)
		if apiErr != nil {
			g.writeError(w, r, apiErr)
			return
		}
		writeJSON(w, http.StatusOK, g.videoPayload(ctx, r, p, job))
		return
	}
	if r.Method != http.MethodPost {
		g.writeError(w, r, model.NewAPIError(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed"))
		return
	}
	switch action {
	case "cancel":
		if _, apiErr := g.ownedJob(ctx, jobID, auth); apiErr != nil {
			g.writeError(w, r, apiErr)
			return
		}
		job := p.MediaCancel(ctx, jobID)
		if job == nil {
			g.writeError(w, r, model.NewAPIError(http.StatusNotFound, "not_found", "media job not found"))
			return
		}
		writeJSON(w, http.StatusOK, g.videoPayload(ctx, r, p, job))
	case "retry":
		if _, apiErr := g.ownedJob(ctx, jobID, auth); apiErr != nil {
			g.writeError(w, r, apiErr)
			return
		}
		created, err := p.MediaRetry(ctx, jobID)
		if err != nil {
			g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_request", err.Error()))
			return
		}
		g.recordKeyUsage(auth.KeyID)
		writeJSON(w, http.StatusAccepted, g.videoPayload(ctx, r, p, created))
	default:
		g.writeError(w, r, model.NewAPIError(http.StatusNotFound, "not_found", "not found"))
	}
}

func mediaContentType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4":
		return "video/mp4"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	}
	return "image/jpeg"
}

func (g *Gateway) handlePublicMedia(w http.ResponseWriter, r *http.Request) {
	g.metrics.RequestsTotal.Add(1)
	if r.Method != http.MethodGet {
		g.writeError(w, r, model.NewAPIError(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed"))
		return
	}
	_, p, ok := g.mediaProvider()
	if !ok {
		g.writeError(w, r, model.NewAPIError(http.StatusServiceUnavailable, "media_unavailable", "media service unavailable"))
		return
	}
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/media/"), "/")
	parts := strings.Split(path, "/")
	if len(parts) == 0 || parts[0] == "" {
		g.writeError(w, r, model.NewAPIError(http.StatusNotFound, "not_found", "media job not found"))
		return
	}
	jobID := parts[0]
	poster := len(parts) > 1 && parts[1] == "poster"
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	var job map[string]any
	if token != "" && g.mediaTokenValid(jobID, token) {
		job = p.MediaJob(r.Context(), jobID)
		if job == nil {
			g.writeError(w, r, model.NewAPIError(http.StatusNotFound, "not_found", "media job not found"))
			return
		}
	} else {
		auth, ok := g.requireMediaScope(w, r)
		if !ok {
			return
		}
		defer auth.ReleaseQuota()
		var apiErr *model.APIError
		job, apiErr = g.ownedJob(r.Context(), jobID, auth)
		if apiErr != nil {
			g.writeError(w, r, apiErr)
			return
		}
	}
	filePath := p.MediaFile(r.Context(), anyString(job["id"]), poster)
	if filePath == "" {
		msg := "generated media not found"
		if poster {
			msg = "poster not found"
		}
		g.writeError(w, r, model.NewAPIError(http.StatusNotFound, "not_found", msg))
		return
	}
	f, err := os.Open(filePath)
	if err != nil {
		g.writeError(w, r, model.NewAPIError(http.StatusNotFound, "not_found", "generated media not found"))
		return
	}
	defer f.Close()
	info, _ := f.Stat()
	w.Header().Set("Content-Type", mediaContentType(filePath))
	w.Header().Set("Cache-Control", "private, max-age=3600")
	if info != nil {
		http.ServeContent(w, r, filepath.Base(filePath), info.ModTime(), f)
		return
	}
	_, _ = io.Copy(w, f)
}
