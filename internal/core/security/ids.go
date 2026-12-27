package security

import (
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// namespaceURL 是 UUID v5 的 URL 命名空间，与 Python uuid.NAMESPACE_URL 一致。
var namespaceURL = []byte{0x6b, 0xa7, 0xb8, 0x11, 0x9d, 0xad, 0x11, 0xd1, 0x80, 0xb4, 0x00, 0xc0, 0x4f, 0xd4, 0x30, 0xc8}

// UUID5 按 RFC 4122 v5（SHA-1）生成命名空间 UUID，与 Python uuid.uuid5(uuid.NAMESPACE_URL, ...) 一致。
func UUID5(namespace []byte, name string) string {
	h := sha1.New()
	h.Write(namespace)
	h.Write([]byte(name))
	sum := h.Sum(nil)[:16]
	sum[6] = (sum[6] & 0x0f) | 0x50
	sum[8] = (sum[8] & 0x3f) | 0x80
	hexStr := hex.EncodeToString(sum)
	return fmt.Sprintf("%s-%s-%s-%s-%s", hexStr[0:8], hexStr[8:12], hexStr[12:16], hexStr[16:20], hexStr[20:32])
}

// UUID4 生成随机 UUID（v4）。
func UUID4() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		n := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(n >> uint(i%8*8))
		}
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

// AsUUID 规范化外部会话 ID；非法输入按 uuid5(NAMESPACE_URL, ...) 派生。
func AsUUID(value string) string {
	text := strings.TrimSpace(value)
	if text == "" {
		return ""
	}
	if normalized, ok := ParseUUID(text); ok {
		return normalized
	}
	return UUID5(namespaceURL, "trae-mouth-explicit:"+text)
}

// ParseUUID 解析并规范化 UUID 字符串（支持无连字符与 urn:uuid: 前缀）。
func ParseUUID(text string) (string, bool) {
	cleaned := strings.ToLower(strings.TrimSpace(text))
	cleaned = strings.TrimPrefix(cleaned, "urn:uuid:")
	cleaned = strings.Trim(cleaned, "{}")
	parts := strings.Split(cleaned, "-")
	if len(parts) != 5 {
		if len(cleaned) == 32 {
			parts = []string{cleaned[0:8], cleaned[8:12], cleaned[12:16], cleaned[16:20], cleaned[20:32]}
		} else {
			return "", false
		}
	}
	if len(parts[0]) != 8 || len(parts[1]) != 4 || len(parts[2]) != 4 || len(parts[3]) != 4 || len(parts[4]) != 12 {
		return "", false
	}
	if _, err := hex.DecodeString(strings.Join(parts, "")); err != nil {
		return "", false
	}
	return strings.Join(parts, "-"), true
}

// ScopedSessionKey 按 namespace 作用域派生内部会话键。
func ScopedSessionKey(external, namespace string) string {
	external = AsUUID(external)
	if external == "" {
		return ""
	}
	material := strings.Join([]string{"trae-mouth-explicit-conversation-v1", namespace, external}, "\x1f")
	return UUID5(namespaceURL, material)
}
