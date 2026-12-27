package trae

import (
	"context"
	"net/http"

	"github.com/many-mouth/many-mouth/internal/backends/trae/media"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

// --- MediaProvider ---

// ValidateImage 校验并归一化图片生成尺寸与参考图数量。
func (p *Provider) ValidateImage(size string, watermark bool, refCount int) (string, *model.APIError) {
	size = media.NormalizeImageSize(size)
	if size == "" {
		size = media.ImageStandardSize
	}
	if refCount > media.MaxImageRefs {
		return "", model.NewAPIError(http.StatusBadRequest, "invalid_request", "too many reference images")
	}
	if sizeErr := media.ImageSizeError(size); sizeErr != "" {
		return "", model.NewAPIError(http.StatusBadRequest, "invalid_request", sizeErr)
	}
	if size == media.ImageStandardSize && (watermark || refCount > 0) {
		return "", model.NewAPIError(http.StatusBadRequest, "invalid_request", "watermark and reference images require a high-resolution size")
	}
	return size, nil
}

// ValidateVideo 校验视频生成参数。
func (p *Provider) ValidateVideo(resolution, ratio string, duration, refCount int) *model.APIError {
	if !mediaContainsString(media.VideoResolutions, resolution) {
		return model.NewAPIError(http.StatusBadRequest, "invalid_request", "unsupported resolution")
	}
	if !mediaContainsString(media.VideoRatios, ratio) {
		return model.NewAPIError(http.StatusBadRequest, "invalid_request", "unsupported ratio")
	}
	if !mediaContainsInt(media.VideoDurations, duration) {
		return model.NewAPIError(http.StatusBadRequest, "invalid_request", "unsupported duration")
	}
	if refCount > media.MaxVideoRefs {
		return model.NewAPIError(http.StatusBadRequest, "invalid_request", "too many reference images")
	}
	return nil
}

func mediaContainsString(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

func mediaContainsInt(list []int, target int) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

func (p *Provider) DefaultImageSize() string  { return media.ImageStandardSize }
func (p *Provider) DefaultImageModel() string { return media.ImageModel }
func (p *Provider) DefaultVideoModel() string { return media.VideoModel }

// GenerateImageRequest 把统一图片入参转换为 Trae 媒体请求并创建任务。
func (p *Provider) GenerateImageRequest(ctx context.Context, req model.MediaImageInput) (map[string]any, error) {
	return p.GenerateImage(ctx, media.ImageRequest{
		Prompt: req.Prompt, Size: req.Size, Watermark: req.Watermark,
		ReferenceIDs: req.ReferenceIDs, APIKeyID: req.APIKeyID, IdempotencyKey: req.IdempotencyKey,
	})
}

// GenerateVideoRequest 把统一视频入参转换为 Trae 媒体请求并创建任务。
func (p *Provider) GenerateVideoRequest(ctx context.Context, req model.MediaVideoInput) (map[string]any, error) {
	return p.GenerateVideo(ctx, media.VideoRequest{
		Prompt: req.Prompt, Resolution: req.Resolution, Ratio: req.Ratio, Duration: req.Duration,
		Watermark: req.Watermark, ImageIDs: req.ImageIDs, VideoID: req.VideoID,
		APIKeyID: req.APIKeyID, IdempotencyKey: req.IdempotencyKey,
	})
}

// MediaFindIdempotent 按幂等键查找已有媒体任务。
func (p *Provider) MediaFindIdempotent(ctx context.Context, kind, key, apiKeyID string) map[string]any {
	if p == nil || p.media == nil || p.media.Store == nil {
		return nil
	}
	return p.media.Store.FindIdempotent(ctx, kind, key, apiKeyID)
}

// MediaJob 按任务 ID 读取媒体任务。
func (p *Provider) MediaJob(ctx context.Context, jobID string) map[string]any {
	if p == nil || p.media == nil || p.media.Store == nil {
		return nil
	}
	return p.media.Store.Get(ctx, jobID)
}
