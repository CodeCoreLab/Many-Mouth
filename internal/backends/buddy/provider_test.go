package buddy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

func TestUnconfigured(t *testing.T) {
	t.Setenv("BUDDY_BASE_URL", "")
	t.Setenv("BUDDY_MODELS", "gpt-4o")
	p := New(nil, nil)
	if p.ID() != "buddy" {
		t.Fatalf("unexpected ID: %q", p.ID())
	}
	models, err := p.Models(context.Background())
	if err != nil {
		t.Fatalf("Models error: %v", err)
	}
	// 既没有原生账号也没配置中转地址：只返回手填模型，不展示内置目录。
	if len(models) != 1 || models[0].ID != "gpt-4o" {
		t.Fatalf("want only configured gpt-4o, got %d models", len(models))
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

func TestModelsAndPickAccount(t *testing.T) {
	t.Setenv("BUDDY_BASE_URL", "http://example.invalid/v1")
	t.Setenv("BUDDY_MODELS", "gpt-4o, claude-3-5-sonnet ,, gpt-4o")
	p := New(nil, nil)
	models, err := p.Models(context.Background())
	if err != nil {
		t.Fatalf("Models error: %v", err)
	}
	if len(models) != len(builtinCatalog)+2 {
		t.Fatalf("want builtin catalog plus 2 configured models, got %d", len(models))
	}
	configured := models[len(builtinCatalog):]
	if configured[0].ID != "gpt-4o" || configured[1].ID != "claude-3-5-sonnet" {
		t.Fatalf("unexpected configured models: %+v", configured)
	}
	if configured[0].Provider != "buddy" {
		t.Fatalf("unexpected provider: %q", configured[0].Provider)
	}
	acct, err := p.PickAccount(context.Background(), &model.ChatRequest{Model: "gpt-4o"}, model.PickPolicy{})
	if err != nil {
		t.Fatalf("PickAccount error: %v", err)
	}
	if acct.ID != "buddy-relay" || acct.Provider != "buddy" || acct.Status != "active" || !acct.ModelRequestsEnabled {
		t.Fatalf("unexpected account ref: %+v", acct)
	}
}

func TestModelsMergeCatalog(t *testing.T) {
	t.Setenv("BUDDY_BASE_URL", "http://example.invalid/v1")
	// 手填的 ID 与内置目录重复时只保留一条，并带上目录里的信息。
	t.Setenv("BUDDY_MODELS", "glm-5.3,custom-model")
	p := New(nil, nil)
	models, err := p.Models(context.Background())
	if err != nil {
		t.Fatalf("Models error: %v", err)
	}
	if len(models) != len(builtinCatalog)+1 {
		t.Fatalf("want builtin catalog plus 1 extra model, got %d", len(models))
	}
	seen := map[string]int{}
	var glm model.Model
	for _, m := range models {
		seen[m.ID]++
		if m.ID == "glm-5.3" {
			glm = m
		}
	}
	if seen["glm-5.3"] != 1 || seen["custom-model"] != 1 {
		t.Fatalf("unexpected model ids: %v", seen)
	}
	if glm.Provider != "buddy" || glm.Name != "GLM-5.3" || glm.ContextWindow != 1000000 || glm.MaxOutput != 64000 ||
		!glm.ToolsSupported || !glm.Multimodal || glm.UsageCost == nil || *glm.UsageCost != 0.69 {
		t.Fatalf("glm-5.3 should carry catalog metadata: %+v", glm)
	}
	last := models[len(models)-1]
	if last.ID != "custom-model" || last.Name != "custom-model" || last.ContextWindow != 0 || last.UsageCost != nil {
		t.Fatalf("unexpected extra model: %+v", last)
	}
}

func TestOpenChatStream(t *testing.T) {
	var gotPath, gotAuth, gotModel string
	var gotStream bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel, _ = body["model"].(string)
		gotStream, _ = body["stream"].(bool)

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`{"choices":[{"delta":{"reasoning_content":"think"}}]}`,
			`{"choices":[{"delta":{"content":"Hel"}}]}`,
			`{"choices":[{"delta":{"content":"lo"}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"BJ\"}"}}]},"finish_reason":"tool_calls"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
		}
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", c)
			if flusher != nil {
				flusher.Flush()
			}
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	t.Setenv("BUDDY_BASE_URL", srv.URL+"/v1")
	t.Setenv("BUDDY_API_KEY", "sk-test")
	t.Setenv("BUDDY_MODELS", "gpt-4o")
	t.Setenv("BUDDY_MODEL_PREFIX", "")
	p := New(nil, nil)

	req := &model.ChatRequest{
		Model:  "gpt-4o",
		Stream: true,
		Messages: []model.Message{{
			Role:    model.RoleUser,
			Content: []model.ContentPart{{Type: "text", Text: "hi"}},
		}},
		Tools: []model.Tool{{Type: "function", Function: model.ToolFunctionDefinition{Name: "get_weather"}}},
	}
	stream, err := p.OpenChat(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("OpenChat error: %v", err)
	}
	defer stream.Close()

	var text, reasoning, toolArgs, finish string
	var toolDone bool
	var usage *model.Usage
	for {
		ev, err := stream.Next(context.Background())
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Next error: %v", err)
		}
		switch ev.Type {
		case model.EventTextDelta:
			text += ev.Text
		case model.EventReasoningDelta:
			reasoning += ev.Reasoning
		case model.EventToolCallDelta:
			toolArgs += ev.ToolCall.Arguments
		case model.EventToolCallDone:
			toolDone = true
			if ev.ToolCall.ID != "call_1" || ev.ToolCall.Name != "get_weather" || ev.ToolCall.Arguments != `{"city":"BJ"}` {
				t.Fatalf("unexpected tool done: %+v", ev.ToolCall)
			}
		case model.EventUsage:
			usage = ev.Usage
		case model.EventFinish:
			finish = ev.FinishReason
		}
	}
	if gotPath != "/v1/chat/completions" || gotAuth != "Bearer sk-test" || gotModel != "gpt-4o" || !gotStream {
		t.Fatalf("unexpected upstream request: path=%q auth=%q model=%q stream=%v", gotPath, gotAuth, gotModel, gotStream)
	}
	if text != "Hello" || reasoning != "think" || toolArgs != `{"city":"BJ"}` || !toolDone {
		t.Fatalf("unexpected stream result: text=%q reasoning=%q args=%q toolDone=%v", text, reasoning, toolArgs, toolDone)
	}
	if usage == nil || usage.PromptTokens != 10 || usage.CompletionTokens != 5 || usage.TotalTokens != 15 {
		t.Fatalf("unexpected usage: %+v", usage)
	}
	if finish != "tool_calls" {
		t.Fatalf("unexpected finish: %q", finish)
	}
}

func TestOpenChatNonStream(t *testing.T) {
	var gotModel string
	var gotStream bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel, _ = body["model"].(string)
		gotStream, _ = body["stream"].(bool)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"hi there","tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	}))
	defer srv.Close()

	t.Setenv("BUDDY_BASE_URL", srv.URL)
	t.Setenv("BUDDY_MODEL_PREFIX", "upstream/")
	p := New(nil, nil)

	req := &model.ChatRequest{
		Model:    "gpt-4o",
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
	}
	stream, err := p.OpenChat(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("OpenChat error: %v", err)
	}
	defer stream.Close()

	var text, finish string
	var toolDelta, toolDone bool
	var usage *model.Usage
	for {
		ev, err := stream.Next(context.Background())
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Next error: %v", err)
		}
		switch ev.Type {
		case model.EventTextDelta:
			text += ev.Text
		case model.EventToolCallDelta:
			toolDelta = true
		case model.EventToolCallDone:
			toolDone = true
		case model.EventUsage:
			usage = ev.Usage
		case model.EventFinish:
			finish = ev.FinishReason
		}
	}
	if gotModel != "upstream/gpt-4o" || gotStream {
		t.Fatalf("unexpected upstream request: model=%q stream=%v", gotModel, gotStream)
	}
	if text != "hi there" || !toolDelta || !toolDone || finish != "stop" {
		t.Fatalf("unexpected result: text=%q toolDelta=%v toolDone=%v finish=%q", text, toolDelta, toolDone, finish)
	}
	if usage == nil || usage.TotalTokens != 5 {
		t.Fatalf("unexpected usage: %+v", usage)
	}
}

func TestOpenChatUpstreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"rate limited","type":"rate_limit_error","code":"rate_limit_exceeded"}}`)
	}))
	defer srv.Close()

	t.Setenv("BUDDY_BASE_URL", srv.URL)
	p := New(nil, nil)
	_, err := p.OpenChat(context.Background(), &model.ChatRequest{
		Model:    "gpt-4o",
		Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
	}, nil)
	apiErr, ok := err.(*model.APIError)
	if !ok {
		t.Fatalf("want *model.APIError, got %T: %v", err, err)
	}
	if apiErr.Status != http.StatusTooManyRequests || apiErr.Message != "rate limited" || apiErr.Code != "rate_limit_exceeded" {
		t.Fatalf("unexpected api error: %+v", apiErr)
	}
}
