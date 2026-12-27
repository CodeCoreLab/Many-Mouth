package buddy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

// TestBuddyLiveSmoke 是单账号真实接口冒烟测试，默认跳过；显式开启：
// BUDDY_LIVE_SMOKE=1 go test ./internal/backends/buddy -run TestBuddyLiveSmoke -v
// 可选：BUDDY_LIVE_SMOKE_ROOT 指定根目录，BUDDY_LIVE_SMOKE_ACCOUNT_ID 指定账号，BUDDY_LIVE_SMOKE_MODEL 指定模型。
// 只发送一条极短的流式对话请求，用来确认账号令牌能否直接调用官方对话接口。
func TestBuddyLiveSmoke(t *testing.T) {
	if os.Getenv("BUDDY_LIVE_SMOKE") != "1" {
		t.Skip("set BUDDY_LIVE_SMOKE=1 to run single-account live smoke")
	}
	root := os.Getenv("BUDDY_LIVE_SMOKE_ROOT")
	if root == "" {
		root = filepath.Join("..", "..", "..")
	}
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	db, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()
	box, err := security.NewSecretBox(cfg.MasterKey)
	if err != nil {
		t.Fatalf("secret box: %v", err)
	}
	st := account.NewStore(db, box)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	records, err := st.List(ctx)
	if err != nil {
		t.Fatalf("list accounts: %v", err)
	}
	wantID := os.Getenv("BUDDY_LIVE_SMOKE_ACCOUNT_ID")
	var rec *account.Record
	var tokens account.Tokens
	for i := range records {
		item := &records[i]
		if account.PendingAccount(item.ID) || item.EffectiveStatus() != account.StatusActive {
			continue
		}
		if wantID != "" && item.ID != wantID {
			continue
		}
		loaded, err := st.LoadTokens(ctx, item.ID)
		if err != nil || loaded.AccessToken == "" {
			continue
		}
		rec, tokens = item, loaded
		break
	}
	if rec == nil {
		t.Fatalf("no usable account found (set BUDDY_LIVE_SMOKE_ACCOUNT_ID to pick one)")
	}

	endpoint := strings.TrimRight(rec.Endpoint, "/")
	if endpoint == "" {
		endpoint = account.DefaultEndpoint
	}
	model := os.Getenv("BUDDY_LIVE_SMOKE_MODEL")
	if model == "" {
		model = "deepseek-v4.1-flash"
	}
	// 上游只支持流式对话，非流式请求会被拒绝。
	body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"max_tokens":16,"stream":true}`
	// 官方客户端的模型请求地址是 endpoint + /v2。
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/v2/chat/completions", bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+tokens.AccessToken)
	// 与官方客户端一致的身份与客户端标识头；不带设备令牌。
	req.Header.Set("X-User-Id", rec.UID)
	if rec.EnterpriseID != "" {
		req.Header.Set("X-Enterprise-Id", rec.EnterpriseID)
		req.Header.Set("X-Tenant-Id", rec.EnterpriseID)
	}
	if domain := firstNonEmpty(rec.Domain, endpoint); domain != "" {
		req.Header.Set("X-Domain", domain)
	}
	req.Header.Set("User-Agent", account.DefaultUserAgent)
	req.Header.Set("X-IDE-Version", account.DefaultIDEVersion)
	req.Header.Set("X-Agent-Intent", "craft")
	req.Header.Set("X-Model-ID", model)
	req.Header.Set("X-Language", "zh")

	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("chat request: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	text := strings.ReplaceAll(string(raw), tokens.AccessToken, "<redacted>")
	t.Logf("account=%s model=%s status=%d content-type=%s", maskID(rec.ID), model, resp.StatusCode, resp.Header.Get("Content-Type"))
	if len(text) > 3000 {
		t.Logf("body(head)=%s", text[:3000])
		// 末尾分片带用量信息，单独输出便于核对字段。
		t.Logf("body(tail)=%s", text[len(text)-600:])
	} else {
		t.Logf("body=%s", text)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat request failed: status=%d", resp.StatusCode)
	}
	// 流式响应是 SSE：每条 data 一行，以 [DONE] 结束。
	dataLines := 0
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "data:") {
			dataLines++
		}
	}
	t.Logf("sse data lines=%d done=%v choices=%v usage=%v", dataLines,
		strings.Contains(text, "[DONE]"), strings.Contains(text, `"choices"`), strings.Contains(text, `"usage"`))
	if dataLines == 0 || !strings.Contains(text, `"choices"`) {
		t.Fatalf("response is not an OpenAI-style SSE stream")
	}
}

func maskID(id string) string {
	if len(id) <= 4 {
		return strings.Repeat("*", len(id))
	}
	return id[:2] + strings.Repeat("*", len(id)-2)
}
