package security

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/crypto/scrypt"
)

func TestSecretBoxCompatible(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	box, err := NewSecretBox(key)
	if err != nil {
		t.Fatalf("NewSecretBox: %v", err)
	}
	if _, err := NewSecretBox(key[:31]); err == nil {
		t.Fatal("短密钥应当报错")
	}

	plain := "hello 世界"
	blob, err := box.Encrypt(plain)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if !strings.HasPrefix(blob, "v1.") {
		t.Fatalf("密文前缀错误: %q", blob)
	}
	if strings.Contains(blob[3:], "=") {
		t.Fatalf("密文应为无填充 base64url: %q", blob)
	}
	got, err := box.Decrypt(blob)
	if err != nil || got != plain {
		t.Fatalf("Decrypt = %q, %v", got, err)
	}

	// Python b64e 带填充，解密必须兼容
	raw, err := base64.RawURLEncoding.DecodeString(blob[3:])
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	padded := "v1." + base64.URLEncoding.EncodeToString(raw)
	if got, err := box.Decrypt(padded); err != nil || got != plain {
		t.Fatalf("带填充密文解密失败: %q, %v", got, err)
	}

	// 与 Python AESGCM 相同的固定向量（nonce 固定，AAD trae-mouth）
	block, _ := aes.NewCipher(key)
	aead, _ := cipher.NewGCM(block)
	nonce := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	sealed := aead.Seal(nil, nonce, []byte("python-compatible"), []byte("trae-mouth"))
	vector := "v1." + base64.RawURLEncoding.EncodeToString(append(append([]byte{}, nonce...), sealed...))
	if got, err := box.Decrypt(vector); err != nil || got != "python-compatible" {
		t.Fatalf("兼容向量解密失败: %q, %v", got, err)
	}

	// 空值与异常格式
	if v, err := box.Encrypt(""); err != nil || v != "" {
		t.Fatalf("空明文: %q, %v", v, err)
	}
	if v, err := box.Decrypt(""); err != nil || v != "" {
		t.Fatalf("空密文: %q, %v", v, err)
	}
	if _, err := box.Decrypt("v2.abc"); err == nil {
		t.Fatal("错误版本前缀应报错")
	}
	if _, err := box.Decrypt("v1." + base64.RawURLEncoding.EncodeToString([]byte("short"))); err == nil {
		t.Fatal("截断密文应报错")
	}
	tampered := append([]byte{}, raw...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := box.Decrypt("v1." + base64.RawURLEncoding.EncodeToString(tampered)); err == nil {
		t.Fatal("篡改密文应报错")
	}
}

func TestPasswordHash(t *testing.T) {
	if _, err := HashPassword("1234567"); err == nil {
		t.Fatal("少于 8 位应报错")
	}
	stored, err := HashPassword("password123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	parts := strings.Split(stored, "$")
	if len(parts) != 6 || parts[0] != "scrypt" || parts[1] != "16384" || parts[2] != "8" || parts[3] != "1" {
		t.Fatalf("哈希格式错误: %q", stored)
	}
	if strings.Contains(parts[4], "=") || strings.Contains(parts[5], "=") {
		t.Fatalf("salt/hash 应为无填充 base64url: %q", stored)
	}
	if !VerifyPassword("password123", stored) {
		t.Fatal("正确密码校验失败")
	}
	if VerifyPassword("wrong-password", stored) {
		t.Fatal("错误密码不应通过")
	}
	for _, bad := range []string{"", "scrypt$bad", "bcrypt$1$2$3$4$5", "scrypt$0$8$1$YQ$YQ"} {
		if VerifyPassword("password123", bad) {
			t.Fatalf("非法哈希不应通过: %q", bad)
		}
	}

	// Python b64e 生成的带填充哈希也应兼容
	salt := []byte("0123456789abcdef")
	digest, err := scrypt.Key([]byte("password123"), salt, 16384, 8, 1, 32)
	if err != nil {
		t.Fatalf("scrypt: %v", err)
	}
	pyStored := "scrypt$16384$8$1$" + base64.URLEncoding.EncodeToString(salt) + "$" + base64.URLEncoding.EncodeToString(digest)
	if !VerifyPassword("password123", pyStored) {
		t.Fatal("带填充的 Python 格式哈希校验失败")
	}
}

func TestTokens(t *testing.T) {
	tok := NewToken(32)
	if len(tok) != 43 {
		t.Fatalf("token 长度 = %d", len(tok))
	}
	if raw, err := base64.RawURLEncoding.DecodeString(tok); err != nil || len(raw) != 32 {
		t.Fatalf("token 解码失败: %v", err)
	}
	if NewToken(32) == tok {
		t.Fatal("两次生成的 token 不应相同")
	}
	if NewToken(0) != "" {
		t.Fatal("0 字节 token 应为空")
	}
	sum := sha256.Sum256([]byte(tok))
	if got := HashToken(tok); got != hex.EncodeToString(sum[:]) {
		t.Fatalf("HashToken = %q", got)
	}
	if len(HashToken(tok)) != 64 {
		t.Fatal("HashToken 应为 64 位十六进制")
	}
}

func TestClientIP(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.5:12345"
	r.Header.Set("X-Real-IP", "198.51.100.7")
	r.Header.Set("X-Forwarded-For", "1.1.1.1, 203.0.113.9")

	if got := ClientIP(r, false); got != "10.0.0.5" {
		t.Fatalf("trustProxy=false = %q", got)
	}
	if got := ClientIP(r, true); got != "198.51.100.7" {
		t.Fatalf("X-Real-IP 优先 = %q", got)
	}
	r.Header.Del("X-Real-IP")
	if got := ClientIP(r, true); got != "203.0.113.9" {
		t.Fatalf("XFF 取最后一跳 = %q", got)
	}
	r.Header.Set("X-Forwarded-For", "1.1.1.1, , ")
	if got := ClientIP(r, true); got != "1.1.1.1" {
		t.Fatalf("XFF 忽略空项 = %q", got)
	}
	r.Header.Del("X-Forwarded-For")
	if got := ClientIP(r, true); got != "10.0.0.5" {
		t.Fatalf("无代理头回落 host = %q", got)
	}
	r.RemoteAddr = "[2001:db8::1]:443"
	if got := ClientIP(r, false); got != "2001:db8::1" {
		t.Fatalf("IPv6 host = %q", got)
	}
}

func makeJWT(t *testing.T, payload any) string {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	return header + "." + base64.RawURLEncoding.EncodeToString(body) + ".sig"
}

func TestJWT(t *testing.T) {
	nested := makeJWT(t, map[string]any{
		"data": map[string]any{"user_id": 12345},
		"exp":  1700000000000,
	})
	if got := JWTUserID(nested); got != "12345" {
		t.Fatalf("data.user_id = %q", got)
	}
	if exp := JWTExpiry(nested); exp == nil || *exp != 1700000000 {
		t.Fatalf("毫秒 exp = %v", exp)
	}

	direct := makeJWT(t, map[string]any{"sub": "abc", "expiredAt": 1700000000})
	if got := JWTUserID(direct); got != "abc" {
		t.Fatalf("sub = %q", got)
	}
	if exp := JWTExpiry(direct); exp == nil || *exp != 1700000000 {
		t.Fatalf("秒 expiredAt = %v", exp)
	}

	// data 优先于顶层
	both := makeJWT(t, map[string]any{
		"id":   "outer",
		"data": map[string]any{"id": "inner"},
	})
	if got := JWTUserID(both); got != "inner" {
		t.Fatalf("data 优先 = %q", got)
	}

	// 带填充的 payload 也应能解码
	body, _ := json.Marshal(map[string]any{"userId": "u1"})
	padded := base64.RawURLEncoding.EncodeToString([]byte(`{}`)) + "." + base64.URLEncoding.EncodeToString(body) + ".sig"
	if got := JWTUserID(padded); got != "u1" {
		t.Fatalf("带填充 payload = %q", got)
	}

	for _, bad := range []string{"", "abc", "a.b.c", "a." + base64.RawURLEncoding.EncodeToString([]byte("[1,2]")) + ".c"} {
		if len(DecodeJWTPayload(bad)) != 0 {
			t.Fatalf("非法 token 应返回空: %q", bad)
		}
		if JWTUserID(bad) != "" || JWTExpiry(bad) != nil {
			t.Fatalf("非法 token 解析异常: %q", bad)
		}
	}
}
