package upstream

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
)

func decryptV5TestBody(body, pin []byte, at int64) ([]byte, error) {
	raw := make([]byte, base64.StdEncoding.DecodedLen(len(body)))
	n, err := base64.StdEncoding.Decode(raw, body)
	if err != nil {
		return nil, err
	}
	raw = raw[:n]
	if len(raw) < 12+16 {
		return nil, fmt.Errorf("ciphertext too short: %d", len(raw))
	}
	block, err := aes.NewCipher(maskKey(nativeMasterKey(), pin))
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, raw[:12], raw[12:], []byte(strconv.FormatInt(at, 10)))
}

// readV5WireBody 解密请求体，并在带 x-trae-body-encoding: zstd 时先解压，返回原始 JSON。
func readV5WireBody(r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	pin, err := hex.DecodeString(r.Header.Get("x-request-pin"))
	if err != nil {
		return nil, err
	}
	at, err := strconv.ParseInt(r.Header.Get("x-requested-at"), 10, 64)
	if err != nil {
		return nil, err
	}
	plain, err := decryptV5TestBody(body, pin, at)
	if err != nil {
		return nil, err
	}
	if r.Header.Get("x-trae-body-encoding") != "zstd" {
		return plain, nil
	}
	zr, err := zstd.NewReader(bytes.NewReader(plain))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(zr)
}

func TestV5GenerateRequestZstdCompression(t *testing.T) {
	t.Setenv("TRAE_V5_ZSTD_THRESHOLD", "")
	body := map[string]any{
		"input": map[string]any{"user_message": map[string]any{"messages": []map[string]any{{
			"type": "text", "text_content": strings.Repeat("zstd-compress-me ", 2000),
		}}}},
	}
	want, err := NativeWireBytes(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var mu sync.Mutex
	var gotEncoding string
	var gotPlain []byte
	var gotErr error
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plain, derr := readV5WireBody(r)
		mu.Lock()
		gotEncoding = r.Header.Get("x-trae-body-encoding")
		gotPlain = append([]byte(nil), plain...)
		gotErr = derr
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {}\n\n")
	}))
	defer srv.Close()
	cfg := &config.Config{ModelGateway: srv.URL, UsageAPIHost: srv.URL}
	ep := Endpoints{ModelGateway: srv.URL}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ch, closeFn, err := NativeStream(ctx, srv.Client(), cfg, ep, "tok", "uid", account.DeviceProfile{DeviceID: "dev"}, body, V5GeneratePath, 0)
	if err != nil {
		t.Fatalf("NativeStream: %v", err)
	}
	for range ch {
	}
	closeFn()
	mu.Lock()
	defer mu.Unlock()
	if gotErr != nil {
		t.Fatalf("decode body: %v", gotErr)
	}
	if gotEncoding != "zstd" {
		t.Fatalf("x-trae-body-encoding = %q, want zstd", gotEncoding)
	}
	if !bytes.Equal(gotPlain, want) {
		t.Fatalf("decompressed body mismatch: got %d bytes want %d", len(gotPlain), len(want))
	}
}

func TestV5ZstdFallbackOnBadRequest(t *testing.T) {
	t.Setenv("TRAE_V5_ZSTD_THRESHOLD", "")
	body := map[string]any{"input": strings.Repeat("fallback-compress ", 2000)}
	want, err := NativeWireBytes(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var mu sync.Mutex
	var encodings []string
	var plains [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plain, derr := readV5WireBody(r)
		enc := r.Header.Get("x-trae-body-encoding")
		mu.Lock()
		encodings = append(encodings, enc)
		plains = append(plains, append([]byte(nil), plain...))
		mu.Unlock()
		if derr != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if enc != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"code":400,"message":"unsupported body encoding"}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {}\n\n")
	}))
	defer srv.Close()
	cfg := &config.Config{ModelGateway: srv.URL, UsageAPIHost: srv.URL}
	ep := Endpoints{ModelGateway: srv.URL}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ch, closeFn, err := NativeStream(ctx, srv.Client(), cfg, ep, "tok", "uid", account.DeviceProfile{DeviceID: "dev"}, body, V5GeneratePath, 0)
	if err != nil {
		t.Fatalf("NativeStream: %v", err)
	}
	for range ch {
	}
	closeFn()
	mu.Lock()
	defer mu.Unlock()
	if len(encodings) != 2 || encodings[0] != "zstd" || encodings[1] != "" {
		t.Fatalf("encodings = %#v, want [zstd empty]", encodings)
	}
	if !bytes.Equal(plains[1], want) {
		t.Fatalf("fallback body mismatch: got %d bytes want %d", len(plains[1]), len(want))
	}
}

func TestV5ZstdCompressionDisabledByThreshold(t *testing.T) {
	t.Setenv("TRAE_V5_ZSTD_THRESHOLD", "0")
	body := map[string]any{"input": strings.Repeat("disabled-compress ", 2000)}
	want, err := NativeWireBytes(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var mu sync.Mutex
	var gotEncoding string
	var gotPlain []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plain, _ := readV5WireBody(r)
		mu.Lock()
		gotEncoding = r.Header.Get("x-trae-body-encoding")
		gotPlain = append([]byte(nil), plain...)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {}\n\n")
	}))
	defer srv.Close()
	cfg := &config.Config{ModelGateway: srv.URL, UsageAPIHost: srv.URL}
	ep := Endpoints{ModelGateway: srv.URL}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ch, closeFn, err := NativeStream(ctx, srv.Client(), cfg, ep, "tok", "uid", account.DeviceProfile{DeviceID: "dev"}, body, V5GeneratePath, 0)
	if err != nil {
		t.Fatalf("NativeStream: %v", err)
	}
	for range ch {
	}
	closeFn()
	mu.Lock()
	defer mu.Unlock()
	if gotEncoding != "" {
		t.Fatalf("x-trae-body-encoding = %q, want empty when disabled", gotEncoding)
	}
	if !bytes.Equal(gotPlain, want) {
		t.Fatalf("body mismatch: got %d bytes want %d", len(gotPlain), len(want))
	}
}

func TestV5InvokeRequestZstdCompression(t *testing.T) {
	t.Setenv("TRAE_V5_ZSTD_THRESHOLD", "")
	body := map[string]any{"tool_names": []string{strings.Repeat("tool-name ", 2000)}}
	want, err := NativeWireBytes(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var mu sync.Mutex
	var gotEncoding string
	var gotPlain []byte
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plain, _ := readV5WireBody(r)
		mu.Lock()
		gotPath = r.URL.Path
		gotEncoding = r.Header.Get("x-trae-body-encoding")
		gotPlain = append([]byte(nil), plain...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"tool_result":{"content":"ok"}}`)
	}))
	defer srv.Close()
	cfg := &config.Config{ModelGateway: srv.URL, UsageAPIHost: srv.URL}
	ep := Endpoints{ModelGateway: srv.URL}
	if _, err := V5Invoke(context.Background(), srv.Client(), cfg, ep, "tok", "uid", account.DeviceProfile{DeviceID: "dev"}, body); err != nil {
		t.Fatalf("V5Invoke: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotPath != V5InvokePath || gotEncoding != "zstd" {
		t.Fatalf("path=%q encoding=%q", gotPath, gotEncoding)
	}
	if !bytes.Equal(gotPlain, want) {
		t.Fatalf("invoke body mismatch: got %d bytes want %d", len(gotPlain), len(want))
	}
}
