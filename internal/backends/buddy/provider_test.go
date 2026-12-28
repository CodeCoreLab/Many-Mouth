package buddy

import (
	"context"
	"net/http"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/store"
)

// TestAccountConfigFromEnv 覆盖原生账号上游参数的环境变量：候选来源、熔断参数、设备令牌、安装标识与账号节奏。
func TestAccountConfigFromEnv(t *testing.T) {
	for _, key := range []string{"ENDPOINT", "ENDPOINTS", "DEVICE_TOKEN", "DEVICE_TOKEN_FILE", "DEVICE_TOKEN_UNAVAILABLE",
		"DEVICE_ID", "DEVICE_ID_FILE", "ACCOUNT_MIN_INTERVAL"} {
		t.Setenv("BUDDY_"+key, "")
	}

	// 都没有配置：按官方的三个来源依次故障转移，熔断参数与官方一致，账号间隔默认 1 秒。
	client := account.NewClient(accountConfigFromEnv(), nil)
	if got := client.Endpoints(); !reflect.DeepEqual(got, account.DefaultEndpoints) {
		t.Fatalf("endpoints=%v, want %v", got, account.DefaultEndpoints)
	}
	if client.Config().Endpoint != account.DefaultEndpoint {
		t.Fatalf("endpoint=%q, want %q", client.Config().Endpoint, account.DefaultEndpoint)
	}
	circuit := client.Router().Settings()
	if circuit.FailureWindow != 60*time.Second || circuit.InfraFailureThreshold != 3 || circuit.OpenDuration != 15*time.Second ||
		!reflect.DeepEqual(circuit.FailedProbeBackoff, []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second}) {
		t.Fatalf("circuit settings must match the official client, got %+v", circuit)
	}
	if client.AccountMinInterval() != time.Second {
		t.Fatalf("account interval=%v, want 1s", client.AccountMinInterval())
	}

	// 只配置了自定义接口地址：只用它，不混入官方来源。
	t.Setenv("BUDDY_ENDPOINT", "https://mirror.example.invalid/")
	client = account.NewClient(accountConfigFromEnv(), nil)
	if got := client.Endpoints(); !reflect.DeepEqual(got, []string{"https://mirror.example.invalid"}) {
		t.Fatalf("a custom endpoint must be used alone, got %v", got)
	}

	// 同时配置候选来源：首选地址排在最前，其余按配置顺序。
	t.Setenv("BUDDY_ENDPOINTS", " https://b.example.invalid , https://a.example.invalid ")
	client = account.NewClient(accountConfigFromEnv(), nil)
	if got := client.Endpoints(); !reflect.DeepEqual(got, []string{
		"https://mirror.example.invalid", "https://b.example.invalid", "https://a.example.invalid"}) {
		t.Fatalf("endpoints=%v", got)
	}

	// 只配置候选来源：第一个就是首选地址。
	t.Setenv("BUDDY_ENDPOINT", "")
	client = account.NewClient(accountConfigFromEnv(), nil)
	if got := client.Endpoints(); !reflect.DeepEqual(got, []string{"https://b.example.invalid", "https://a.example.invalid"}) ||
		client.PreferredEndpoint() != "https://b.example.invalid" {
		t.Fatalf("endpoints=%v preferred=%q", got, client.PreferredEndpoint())
	}

	// 设备令牌、安装标识与账号节奏。
	t.Setenv("BUDDY_DEVICE_TOKEN", "fake-device-token")
	t.Setenv("BUDDY_DEVICE_TOKEN_FILE", "device-token.txt")
	t.Setenv("BUDDY_DEVICE_TOKEN_UNAVAILABLE", "TURING_NOT_CONFIGURED")
	t.Setenv("BUDDY_DEVICE_ID", "configured-device-id")
	t.Setenv("BUDDY_DEVICE_ID_FILE", "device-id.txt")
	t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "250ms")
	cfg := accountConfigFromEnv()
	if cfg.DeviceToken != "fake-device-token" || cfg.DeviceTokenFile != "device-token.txt" ||
		cfg.DeviceTokenUnavailable != "TURING_NOT_CONFIGURED" || cfg.DeviceID != "configured-device-id" ||
		cfg.DeviceIDFile != "device-id.txt" || cfg.AccountMinInterval != 250*time.Millisecond {
		t.Fatalf("unexpected account config: %+v", cfg)
	}
	t.Setenv("BUDDY_ACCOUNT_MIN_INTERVAL", "2")
	if got := accountConfigFromEnv().AccountMinInterval; got != 2*time.Second {
		t.Fatalf("a plain number is read as seconds, got %v", got)
	}
}

// TestAccountPoolDeviceIDFileDefault 覆盖：没有显式配置时，安装标识文件放在数据目录下。
func TestAccountPoolDeviceIDFileDefault(t *testing.T) {
	t.Setenv("BUDDY_ENDPOINT", "http://example.invalid")
	t.Setenv("BUDDY_ENDPOINTS", "")
	t.Setenv("BUDDY_DEVICE_ID", "")
	t.Setenv("BUDDY_DEVICE_ID_FILE", "")
	t.Setenv("BUDDY_CREDITS_REFRESH", "0")
	dataDir := t.TempDir()

	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	p := New(&config.Config{MasterKey: key, DataDir: dataDir}, db).(*Provider)
	if p.acctClient == nil {
		t.Fatal("account client must be initialised")
	}
	if got := p.acctClient.Config().DeviceIDFile; got != filepath.Join(dataDir, "buddy-device-id") {
		t.Fatalf("device id file=%q", got)
	}
	// 自定义接口地址不会混入官方来源，候选来源只有它自己。
	if got := p.acctClient.Endpoints(); !reflect.DeepEqual(got, []string{"http://example.invalid"}) {
		t.Fatalf("endpoints=%v", got)
	}
}

// TestUnconfigured 覆盖：没有原生账号池时模型目录为空，OpenChat 返回 503。
func TestUnconfigured(t *testing.T) {
	p := New(nil, nil)
	if p.ID() != "buddy" {
		t.Fatalf("unexpected ID: %q", p.ID())
	}
	models, err := p.Models(context.Background())
	if err != nil {
		t.Fatalf("Models error: %v", err)
	}
	if len(models) != 0 {
		t.Fatalf("want no models without native accounts, got %d", len(models))
	}
	_, err = p.OpenChat(context.Background(), &model.ChatRequest{
		Model:    "gpt-4o",
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
	}, nil)
	apiErr, ok := err.(*model.APIError)
	if !ok {
		t.Fatalf("want *model.APIError, got %T: %v", err, err)
	}
	if apiErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %d", apiErr.Status)
	}
}
