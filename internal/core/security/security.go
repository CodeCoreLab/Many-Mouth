package security

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/scrypt"
)

const (
	secretAAD     = "trae-mouth"
	secretVersion = "v1."

	scryptN     = 1 << 14
	scryptR     = 8
	scryptP     = 1
	scryptDKLen = 32
)

// SecretBox 使用 AES-256-GCM 加解密凭据，密文格式必须与 Python 版兼容：
// "v1." + base64url(nonce[12] + ciphertext + tag)，AAD = "trae-mouth"。
type SecretBox struct {
	aead cipher.AEAD
}

var ErrNotImplemented = errors.New("not implemented")

func NewSecretBox(key []byte) (*SecretBox, error) {
	if len(key) != 32 {
		return nil, errors.New("master key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &SecretBox{aead: aead}, nil
}

func (b *SecretBox) Encrypt(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := b.aead.Seal(nil, nonce, []byte(plaintext), []byte(secretAAD))
	raw := make([]byte, 0, len(nonce)+len(sealed))
	raw = append(raw, nonce...)
	raw = append(raw, sealed...)
	return secretVersion + base64.RawURLEncoding.EncodeToString(raw), nil
}

func (b *SecretBox) Decrypt(blob string) (string, error) {
	if blob == "" {
		return "", nil
	}
	if !strings.HasPrefix(blob, secretVersion) {
		return "", errors.New("unsupported secret envelope")
	}
	raw, err := decodeB64URL(blob[len(secretVersion):])
	if err != nil {
		return "", err
	}
	if len(raw) < 13 {
		return "", errors.New("truncated secret envelope")
	}
	nonceSize := b.aead.NonceSize()
	if len(raw) < nonceSize+1 {
		return "", errors.New("truncated secret envelope")
	}
	plain, err := b.aead.Open(nil, raw[:nonceSize], raw[nonceSize:], []byte(secretAAD))
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// HashPassword 生成 scrypt$N$r$p$salt$hash 格式的密码哈希。
func HashPassword(password string) (string, error) {
	if utf8.RuneCountInString(password) < 8 {
		return "", errors.New("password must be at least 8 characters")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	digest, err := scrypt.Key([]byte(password), salt, scryptN, scryptR, scryptP, scryptDKLen)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("scrypt$%d$%d$%d$%s$%s", scryptN, scryptR, scryptP,
		base64.RawURLEncoding.EncodeToString(salt),
		base64.RawURLEncoding.EncodeToString(digest)), nil
}

func VerifyPassword(password, stored string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 6 || parts[0] != "scrypt" {
		return false
	}
	n, errN := strconv.Atoi(parts[1])
	r, errR := strconv.Atoi(parts[2])
	p, errP := strconv.Atoi(parts[3])
	if errN != nil || errR != nil || errP != nil || n <= 0 || r <= 0 || p <= 0 {
		return false
	}
	salt, err := decodeB64URL(parts[4])
	if err != nil {
		return false
	}
	want, err := decodeB64URL(parts[5])
	if err != nil || len(want) == 0 {
		return false
	}
	got, err := scrypt.Key([]byte(password), salt, n, r, p, len(want))
	if err != nil {
		return false
	}
	return hmac.Equal(got, want)
}

func NewToken(nbytes int) string {
	if nbytes <= 0 {
		return ""
	}
	buf := make([]byte, nbytes)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ClientIP 按 trustProxy 决定是否采信 X-Real-IP / X-Forwarded-For 最后一跳。
func ClientIP(r *http.Request, trustProxy bool) string {
	host := remoteHost(r)
	if !trustProxy {
		return host
	}
	if real := strings.TrimSpace(r.Header.Get("X-Real-IP")); real != "" {
		return real
	}
	if forwarded := r.Header.Get("X-Forwarded-For"); forwarded != "" {
		parts := strings.Split(forwarded, ",")
		last := ""
		for _, part := range parts {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				last = trimmed
			}
		}
		if last != "" {
			return last
		}
	}
	return host
}

func remoteHost(r *http.Request) string {
	if r == nil {
		return ""
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return strings.Trim(strings.TrimSpace(r.RemoteAddr), "[]")
}

func DecodeJWTPayload(token string) map[string]any {
	if token == "" || strings.Count(token, ".") < 2 {
		return map[string]any{}
	}
	parts := strings.Split(token, ".")
	raw, err := decodeB64URL(parts[1])
	if err != nil {
		return map[string]any{}
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
		return map[string]any{}
	}
	return payload
}

func JWTUserID(token string) string {
	payload := DecodeJWTPayload(token)
	for _, candidate := range []any{payload["data"], payload} {
		values, ok := candidate.(map[string]any)
		if !ok {
			continue
		}
		for _, key := range []string{"id", "user_id", "userId", "sub"} {
			value, exists := values[key]
			if !exists || value == nil {
				continue
			}
			if s, ok := value.(string); ok && s == "" {
				continue
			}
			return stringifyValue(value)
		}
	}
	return ""
}

func JWTExpiry(token string) *int64 {
	payload := DecodeJWTPayload(token)
	for _, key := range []string{"exp", "expire", "expiredAt"} {
		value, exists := payload[key]
		if !exists || value == nil {
			continue
		}
		var number float64
		switch v := value.(type) {
		case float64:
			number = v
		case int:
			number = float64(v)
		case int64:
			number = float64(v)
		default:
			continue
		}
		if number <= 0 {
			continue
		}
		var ts int64
		if number > 1e11 {
			ts = int64(number / 1000)
		} else {
			ts = int64(number)
		}
		return &ts
	}
	return nil
}

func stringifyValue(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) && v == math.Trunc(v) && math.Abs(v) < 1e18 {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'g', -1, 64)
	case bool:
		if v {
			return "True"
		}
		return "False"
	default:
		return fmt.Sprint(v)
	}
}

// decodeB64URL 兼容 Python 的 b64d：自动补齐填充，同时接受 URL 与标准字母表。
func decodeB64URL(value string) ([]byte, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return []byte{}, nil
	}
	if rem := len(value) % 4; rem != 0 {
		value += strings.Repeat("=", 4-rem)
	}
	if out, err := base64.URLEncoding.DecodeString(value); err == nil {
		return out, nil
	}
	if out, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(value, "=")); err == nil {
		return out, nil
	}
	return base64.StdEncoding.DecodeString(value)
}
