package upstream

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/egress"
)

const (
	RemoteImageMaxBytes = 20 * 1024 * 1024
	uploadCacheLimit    = 256
)

type uploadCacheKey struct{ accountID, kind, digest string }

var (
	uploadCacheMu sync.Mutex
	uploadCache   = map[uploadCacheKey]string{}
	uploadOrder   []uploadCacheKey
)

func ClearUploadCache() {
	uploadCacheMu.Lock()
	uploadCache = map[uploadCacheKey]string{}
	uploadOrder = nil
	uploadCacheMu.Unlock()
}

func cacheGet(accountID, kind, digest string) string {
	if accountID == "" {
		return ""
	}
	uploadCacheMu.Lock()
	defer uploadCacheMu.Unlock()
	return uploadCache[uploadCacheKey{accountID, kind, digest}]
}

func cachePut(accountID, kind, digest, resourceID string) {
	if accountID == "" || resourceID == "" {
		return
	}
	uploadCacheMu.Lock()
	defer uploadCacheMu.Unlock()
	key := uploadCacheKey{accountID, kind, digest}
	if _, exists := uploadCache[key]; !exists {
		uploadOrder = append(uploadOrder, key)
	}
	uploadCache[key] = resourceID
	for len(uploadOrder) > uploadCacheLimit {
		oldest := uploadOrder[0]
		uploadOrder = uploadOrder[1:]
		delete(uploadCache, oldest)
	}
}

func hostIsPublic(host string) bool {
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		return false
	}
	for _, ip := range ips {
		if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
			ip.IsMulticast() || ip.IsUnspecified() || !ip.IsGlobalUnicast() {
			return false
		}
	}
	return true
}

func remoteMediaType(raw []byte, declared string) string {
	if strings.HasPrefix(declared, "image/") {
		return declared
	}
	if bytes.HasPrefix(raw, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		return "image/png"
	}
	if len(raw) >= 2 && raw[0] == 0xff && raw[1] == 0xd8 {
		return "image/jpeg"
	}
	if bytes.HasPrefix(raw, []byte("GIF87a")) || bytes.HasPrefix(raw, []byte("GIF89a")) {
		return "image/gif"
	}
	if len(raw) >= 12 && bytes.Equal(raw[:4], []byte("RIFF")) && bytes.Equal(raw[8:12], []byte("WEBP")) {
		return "image/webp"
	}
	return ""
}

// RemoteImageDataURL 下载远程图片并转成 data URL，只允许公网地址与 3 次重定向。
func RemoteImageDataURL(ctx context.Context, client *http.Client, rawURL string) string {
	if client == nil {
		client = egress.NewHTTPClient(30 * time.Second)
	}
	noRedirect := &http.Client{
		Transport: client.Transport,
		Timeout:   client.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	current := rawURL
	for i := 0; i < 4; i++ {
		parsed, err := url.Parse(current)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
			return ""
		}
		if !hostIsPublic(parsed.Hostname()) {
			return ""
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, current, nil)
		if err != nil {
			return ""
		}
		req.Header.Set("Accept", "image/*")
		resp, err := noRedirect.Do(req)
		if err != nil {
			return ""
		}
		switch resp.StatusCode {
		case 301, 302, 303, 307, 308:
			location := resp.Header.Get("Location")
			resp.Body.Close()
			if location == "" {
				return ""
			}
			if base, err := url.Parse(current); err == nil {
				if ref, err := url.Parse(location); err == nil {
					current = base.ResolveReference(ref).String()
					continue
				}
			}
			return ""
		case 200:
			if resp.ContentLength > RemoteImageMaxBytes {
				resp.Body.Close()
				return ""
			}
			data, err := io.ReadAll(io.LimitReader(resp.Body, RemoteImageMaxBytes+1))
			resp.Body.Close()
			if err != nil || len(data) == 0 || len(data) > RemoteImageMaxBytes {
				return ""
			}
			declared := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
			media := remoteMediaType(data, declared)
			if media == "" {
				return ""
			}
			return "data:" + media + ";base64," + base64.StdEncoding.EncodeToString(data)
		default:
			resp.Body.Close()
			return ""
		}
	}
	return ""
}

// ParseDataURL 拆出 data URL 的 MIME 与字节，仅接受 image/* base64。
func ParseDataURL(value string) (string, []byte, bool) {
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

// ImageSize 读取 PNG/GIF/JPEG/WebP 宽高，认不出返回 0,0。
func ImageSize(raw []byte) (int, int) {
	width, height := 0, 0
	if len(raw) >= 24 && bytes.HasPrefix(raw, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) && string(raw[12:16]) == "IHDR" {
		width = int(binary.BigEndian.Uint32(raw[16:20]))
		height = int(binary.BigEndian.Uint32(raw[20:24]))
	} else if len(raw) >= 10 && (bytes.HasPrefix(raw, []byte("GIF87a")) || bytes.HasPrefix(raw, []byte("GIF89a"))) {
		width = int(binary.LittleEndian.Uint16(raw[6:8]))
		height = int(binary.LittleEndian.Uint16(raw[8:10]))
	} else if len(raw) >= 2 && raw[0] == 0xff && raw[1] == 0xd8 {
		width, height = jpegSize(raw)
	} else if len(raw) >= 12 && bytes.Equal(raw[:4], []byte("RIFF")) && bytes.Equal(raw[8:12], []byte("WEBP")) {
		width, height = webpSize(raw)
	}
	if width <= 0 || width > 8192 || height <= 0 || height > 8192 {
		return 0, 0
	}
	return width, height
}

func jpegSize(raw []byte) (int, int) {
	index := 2
	total := len(raw)
	for index+9 < total {
		if raw[index] != 0xFF {
			index++
			continue
		}
		marker := raw[index+1]
		if marker == 0x01 || marker == 0xD8 || marker == 0xD9 || (marker >= 0xD0 && marker <= 0xD7) {
			index += 2
			continue
		}
		length := int(binary.BigEndian.Uint16(raw[index+2 : index+4]))
		if length < 2 {
			break
		}
		switch marker {
		case 0xC0, 0xC1, 0xC2, 0xC3, 0xC5, 0xC6, 0xC7, 0xC9, 0xCA, 0xCB, 0xCD, 0xCE, 0xCF:
			height := int(binary.BigEndian.Uint16(raw[index+5 : index+7]))
			width := int(binary.BigEndian.Uint16(raw[index+7 : index+9]))
			return width, height
		}
		index += 2 + length
	}
	return 0, 0
}

func webpSize(raw []byte) (int, int) {
	if len(raw) < 16 {
		return 0, 0
	}
	chunk := string(raw[12:16])
	switch chunk {
	case "VP8X":
		if len(raw) >= 30 {
			width := int(raw[24]) | int(raw[25])<<8 | int(raw[26])<<16
			height := int(raw[27]) | int(raw[28])<<8 | int(raw[29])<<16
			return width + 1, height + 1
		}
	case "VP8 ":
		if len(raw) >= 30 {
			width := int(binary.LittleEndian.Uint16(raw[26:28])) & 0x3FFF
			height := int(binary.LittleEndian.Uint16(raw[28:30])) & 0x3FFF
			return width, height
		}
	case "VP8L":
		if len(raw) >= 25 {
			bits := binary.LittleEndian.Uint32(raw[21:25])
			return int(bits&0x3FFF) + 1, int((bits>>14)&0x3FFF) + 1
		}
	}
	return 0, 0
}

func crc32Hex(raw []byte) string {
	return fmt.Sprintf("%08x", crc32.ChecksumIEEE(raw))
}

// UploadOptions 控制上传目标账号。
type UploadOptions struct {
	AccountID string
	Client    *http.Client
}

type uploadResourceOptions struct {
	Target    string
	BizType   string
	Kind      string
	AccountID string
	Client    *http.Client
	Ep        Endpoints
}

// resourceUploadHeaders 对齐官方图片上传两个 JSON 接口的请求头（Electron UA、aha、req_+UUID）。
func resourceUploadHeaders(ep Endpoints, token, userID string, device account.DeviceProfile, path string) map[string]string {
	h := IDEHeaders(ep, token, userID, device, "chat_v3", "req_"+randomUUID(), "")
	h["Accept"] = "*/*"
	h["Content-Type"] = "application/json"
	h["x-bridge-transport"] = "aha"
	h["x-harness"] = "1"
	h["x-ss-dp"] = "787976"
	h["x-user-region"] = "CN"
	h["sec-fetch-dest"] = "empty"
	h["sec-fetch-mode"] = "no-cors"
	h["sec-fetch-site"] = "none"
	h["x-tt-trace-id"] = "00-" + randomHex(16) + "-" + randomHex(8) + "-01"
	h["Referer"] = strings.TrimRight(DefaultModelGateway, "/") + path
	delete(h, "X-Ide-Function")
	delete(h, "X-Plugin-Channel")
	delete(h, "request-traffic-type")
	delete(h, "X-Ide-Token")
	return h
}

func uploadResource(ctx context.Context, token, userID string, device account.DeviceProfile, mime string, raw []byte, opts uploadResourceOptions) string {
	digestSum := sha256.Sum256(raw)
	digest := hex.EncodeToString(digestSum[:])
	if cached := cacheGet(opts.AccountID, opts.Kind, digest); cached != "" {
		return cached
	}
	base := strings.TrimRight(opts.Ep.ModelGateway, "/")
	if base == "" {
		return ""
	}
	client := opts.Client
	if client == nil {
		client = egress.NewHTTPClient(120 * time.Second)
	}
	headers := resourceUploadHeaders(opts.Ep, token, userID, device, "/api/ide/v1/get_resource_upload_url")
	payload := map[string]any{"targets": []string{opts.Target}, "biz_type": opts.BizType}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/ide/v1/get_resource_upload_url", bytes.NewReader(body))
	if err != nil {
		return ""
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		return ""
	}
	var parsed map[string]any
	if json.Unmarshal(data, &parsed) != nil {
		return ""
	}
	infos := mapSlice(parsed["store_infos"])
	hosts := stringSlice(parsed["upload_hosts"])
	if len(infos) == 0 || len(hosts) == 0 {
		return ""
	}
	info := infos[0]
	host := hosts[0]
	storeURI := stringField(info, "store_uri")
	if host == "" || storeURI == "" {
		return ""
	}
	putURL := "https://" + host + "/" + strings.TrimLeft(storeURI, "/")
	putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, putURL, bytes.NewReader(raw))
	if err != nil {
		return ""
	}
	if mime == "" {
		mime = "application/octet-stream"
	}
	putReq.Header.Set("Content-Type", mime)
	putReq.Header.Set("Authorization", stringField(info, "auth"))
	putReq.Header.Set("Content-CRC32", crc32Hex(raw))
	putResp, err := client.Do(putReq)
	if err != nil {
		return ""
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(putResp.Body, 1<<20))
	putResp.Body.Close()
	if putResp.StatusCode >= http.StatusBadRequest {
		return ""
	}
	if sessionKey := stringField(parsed, "session_key"); sessionKey != "" {
		commit := map[string]any{
			"success_oids": []string{storeURI},
			"session_key":  sessionKey, "biz_type": opts.BizType,
		}
		cbody, _ := json.Marshal(commit)
		creq, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/ide/v1/commit_resource_upload_result", bytes.NewReader(cbody))
		if creq != nil {
			for k, v := range resourceUploadHeaders(opts.Ep, token, userID, device, "/api/ide/v1/commit_resource_upload_result") {
				creq.Header.Set(k, v)
			}
			if cresp, err := client.Do(creq); err == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(cresp.Body, 1<<20))
				cresp.Body.Close()
			}
		}
	}
	resourceID := stringField(info, "override_resource_id")
	if resourceID == "" {
		resourceID = storeURI
	}
	cachePut(opts.AccountID, opts.Kind, digest, resourceID)
	return resourceID
}

// UploadImage 上传图片（data URL 或 http 直链）并返回上游引用编号。
func UploadImage(ctx context.Context, ep Endpoints, token, userID string, device account.DeviceProfile, dataURL string, opts UploadOptions) string {
	value := dataURL
	if strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://") {
		value = RemoteImageDataURL(ctx, opts.Client, value)
		if value == "" {
			return ""
		}
	}
	mime, raw, ok := ParseDataURL(value)
	if !ok {
		return ""
	}
	width, height := ImageSize(raw)
	suffix := ""
	if width > 0 && height > 0 {
		suffix = fmt.Sprintf("_%dx%d", width, height)
	}
	ext := "jpg"
	switch strings.ToLower(mime) {
	case "image/png":
		ext = "png"
	case "image/webp":
		ext = "webp"
	case "image/gif":
		ext = "gif"
	}
	target := strconv.FormatInt(time.Now().UnixMilli(), 10) + "_" + randomHex(6)[:11] + "_" + ext + suffix
	return uploadResource(ctx, token, userID, device, mime, raw, uploadResourceOptions{
		Target: target, BizType: "image", Kind: "image",
		AccountID: opts.AccountID, Client: opts.Client, Ep: ep,
	})
}

// UploadUserImage 按官方用户发图链路调用 /api/ide/v1/report/multimodal，返回 ToB-... image_id。
// 注意：与工具结果图片/媒体资源使用的 UploadImage（TOS store_uri）不同，用户消息 messages[].image_id 填这里返回的 ID。
func UploadUserImage(ctx context.Context, ep Endpoints, token, userID string, device account.DeviceProfile, dataURL string, opts UploadOptions) string {
	value := strings.TrimSpace(dataURL)
	if strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://") {
		value = RemoteImageDataURL(ctx, opts.Client, value)
		if value == "" {
			return ""
		}
	}
	mime, raw, ok := ParseDataURL(value)
	if !ok || len(raw) == 0 {
		return ""
	}
	digestSum := sha256.Sum256(raw)
	digest := hex.EncodeToString(digestSum[:])
	if cached := cacheGet(opts.AccountID, "user_image", digest); cached != "" {
		return cached
	}
	base := strings.TrimRight(ep.ModelGateway, "/")
	if base == "" {
		base = strings.TrimRight(DefaultModelGateway, "/")
	}
	width, height := ImageSize(raw)
	if width <= 0 {
		width = 1
	}
	if height <= 0 {
		height = 1
	}
	ext := "png"
	switch strings.ToLower(mime) {
	case "image/jpeg":
		ext = "jpg"
	case "image/webp":
		ext = "webp"
	case "image/gif":
		ext = "gif"
	}
	const base36 = "0123456789abcdefghijklmnopqrstuvwxyz"
	var rnd [8]byte
	_, _ = randRead(rnd[:])
	randPart := make([]byte, len(rnd))
	for i, b := range rnd {
		randPart[i] = base36[int(b)%len(base36)]
	}
	imageID := "ToB-" + strings.TrimSpace(userID) + "_" + strconv.FormatInt(time.Now().UnixMilli(), 10) + "_" + string(randPart) +
		"_" + ext + "_" + strconv.Itoa(width) + "_" + strconv.Itoa(height)
	dispRaw, _ := json.Marshal(map[string]any{"image_id": imageID, "width": width, "height": height})
	wireDataURL := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(raw)
	payload := map[string]any{
		"raw_body":            wireDataURL,
		"content_disposition": string(dispRaw),
		"content_type":        "Multimodal_Image",
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/ide/v1/report/multimodal", bytes.NewReader(body))
	if err != nil {
		return ""
	}
	headers := IDEHeaders(ep, token, userID, device, "chat_v3", "", "")
	headers["Content-Type"] = "application/json"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := opts.Client
	if client == nil {
		client = egress.NewHTTPClient(120 * time.Second)
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		return ""
	}
	var parsed map[string]any
	if json.Unmarshal(data, &parsed) == nil && parsed != nil {
		if c, exists := parsed["code"]; exists && c != nil {
			if n, ok := toInt(c); !ok || n != 0 {
				return ""
			}
		}
	}
	cachePut(opts.AccountID, "user_image", digest, imageID)
	return imageID
}

// UploadVideo 上传参考视频并返回上游引用编号。
func UploadVideo(ctx context.Context, ep Endpoints, token, userID string, device account.DeviceProfile, raw []byte, mime string, opts UploadOptions) string {
	if len(raw) == 0 {
		return ""
	}
	if mime == "" {
		mime = "video/mp4"
	}
	suffix := ".mp4"
	if strings.Contains(mime, "quicktime") {
		suffix = ".mov"
	}
	return uploadResource(ctx, token, userID, device, mime, raw, uploadResourceOptions{
		Target: randomUUID() + suffix, BizType: "video", Kind: "video",
		AccountID: opts.AccountID, Client: opts.Client, Ep: ep,
	})
}

var errUploadFailed = errors.New("upload failed")
