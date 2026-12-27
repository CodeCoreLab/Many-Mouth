package trae

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

var traeUUIDShape = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// TestDialogEgressSessionAndDeviceIsolation 覆盖会话 id 按账号/会话稳定，以及设备标识按账号隔离且稳定。
func TestDialogEgressSessionAndDeviceIsolation(t *testing.T) {
	a1 := dialogEgressSessionUUID("acct-a", "conv-1")
	if a1 != dialogEgressSessionUUID("acct-a", "conv-1") {
		t.Fatal("same account/conversation must keep stable session id")
	}
	if a1 == dialogEgressSessionUUID("acct-b", "conv-1") || a1 == dialogEgressSessionUUID("acct-a", "conv-2") {
		t.Fatal("session ids must differ across accounts/conversations")
	}
	if !traeUUIDShape.MatchString(a1) {
		t.Fatalf("session id %q must be UUID shaped", a1)
	}
	if dialogEgressSessionUUID("acct-a", "") == dialogEgressSessionUUID("acct-a", "") {
		t.Fatal("empty conversation must get a fresh random id")
	}

	base := account.DeviceProfile{
		DeviceID: "1234567890123456", MachineID: strings.Repeat("a", 64), WebID: "shared-web-id",
		DeviceName: "SHARED-PC", DeviceModel: "Model X", CPUBrand: "CPU X", OSVersion: "Windows 11",
	}
	isolatedA := isolateDialogEgressDevice("acct-a", base)
	isolatedB := isolateDialogEgressDevice("acct-b", base)
	if isolatedA.DeviceID == base.DeviceID || isolatedA.MachineID == base.MachineID || isolatedA.WebID == base.WebID || isolatedA.DeviceName == base.DeviceName {
		t.Fatalf("dialog egress device must be isolated from shared input: %+v", isolatedA)
	}
	if isolatedA != isolateDialogEgressDevice("acct-a", base) {
		t.Fatal("isolated device must be stable per account")
	}
	if isolatedA.DeviceID == isolatedB.DeviceID || isolatedA.MachineID == isolatedB.MachineID || isolatedA.WebID == isolatedB.WebID || isolatedA.DeviceName == isolatedB.DeviceName {
		t.Fatalf("different accounts must not share device identifiers: %+v / %+v", isolatedA, isolatedB)
	}
	if len(isolatedA.DeviceID) != 16 || strings.Trim(isolatedA.DeviceID, "0123456789") != "" {
		t.Fatalf("isolated device id %q must be 16 digits", isolatedA.DeviceID)
	}
	if len(isolatedA.MachineID) != 64 || len(isolatedA.WebID) != 32 {
		t.Fatalf("unexpected derived machine/web ids: %q / %q", isolatedA.MachineID, isolatedA.WebID)
	}
	if isolatedA.DeviceModel != base.DeviceModel || isolatedA.CPUBrand != base.CPUBrand || isolatedA.OSVersion != base.OSVersion {
		t.Fatalf("non-identifier device attributes must stay unchanged: %+v", isolatedA)
	}
}

// TestProviderIsolateDeviceRespectsSanitize 覆盖活动/目录/积分等路径使用的设备隔离开关：
// 脱敏开启时返回按账号派生的设备副本，关闭时原样返回。
func TestProviderIsolateDeviceRespectsSanitize(t *testing.T) {
	base := &account.DeviceProfile{
		DeviceID: "1234567890", MachineID: strings.Repeat("a", 64), WebID: "shared-web-id", DeviceName: "SHARED-PC",
	}
	p := &Provider{}
	if got := p.isolateDevice("acct-a", base); got != base {
		t.Fatalf("dialog egress off must keep original device pointer: %+v", got)
	}
	p.ApplyConfig(&config.Config{DialogEgressSanitize: true})
	gotA := p.isolateDevice("acct-a", base)
	gotA2 := p.isolateDevice("acct-a", base)
	gotB := p.isolateDevice("acct-b", base)
	if gotA == base || gotA.DeviceID == base.DeviceID || gotA.DeviceID != gotA2.DeviceID {
		t.Fatalf("isolated device must be derived and stable per account: %+v / %+v", gotA, gotA2)
	}
	if gotA.DeviceID == gotB.DeviceID || gotA.MachineID == gotB.MachineID {
		t.Fatalf("different accounts must not share isolated device ids: %+v / %+v", gotA, gotB)
	}
	if gotA.DeviceID != isolateDialogEgressDevice("acct-a", *base).DeviceID {
		t.Fatalf("provider isolation must match isolateDialogEgressDevice: %q", gotA.DeviceID)
	}
	if base.DeviceID != "1234567890" {
		t.Fatalf("original device profile must not be mutated: %+v", base)
	}
}

type traeTextCapture struct {
	Headers map[string]string
	Session string
	Conv    string
}

// TestOpenChatDialogEgressTextChannel 覆盖文本通道开启对话出站脱敏：会话 id 按账号/会话稳定，
// 请求级标识与追踪头每请求随机，设备类头按账号隔离；关闭开关时保持原有行为。
func TestOpenChatDialogEgressTextChannel(t *testing.T) {
	var mu sync.Mutex
	var captured []traeTextCapture
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "llm_raw_chat") {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			item := traeTextCapture{Headers: map[string]string{}, Session: fmt.Sprint(body["session_id"]), Conv: fmt.Sprint(body["conversation_id"])}
			for _, name := range []string{"X-Request-Id", "X-Custom-Trace-Id", "X-Flow-Traceparent", "X-Device-Id", "X-Machine-Id", "X-Web-Id", "X-Device-Brand"} {
				item.Headers[name] = r.Header.Get(name)
			}
			mu.Lock()
			captured = append(captured, item)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: text_delta\ndata: {\"delta\":\"ok\"}\n\nevent: done\ndata: {}\n\n")
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "not found")
	}))
	defer srv.Close()
	ctx := context.Background()
	db := newTestDB(t)
	p := newTestProvider(t, &config.Config{
		ModelGateway: srv.URL, UsageAPIHost: srv.URL, DialogEgressSanitize: true,
	}, db)
	p.billing = nil
	accA := addTestAccount(t, p, "user-a", time.Now().Unix()+3600)
	accB := addTestAccount(t, p, "user-b", time.Now().Unix()+3600)
	insertTestCatalog(t, p, "m1")
	run := func(provider *Provider, acct *account.AccountRecord, requestID string) {
		t.Helper()
		req := &model.ChatRequest{
			RequestID: requestID, ConversationID: "conv-1", Model: "ide-m1", Stream: true,
			Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
		}
		stream, err := provider.OpenChat(ctx, req, &model.AccountRef{ID: acct.ID, Provider: "trae", UserID: acct.UserID})
		if err != nil {
			t.Fatalf("OpenChat %s: %v", requestID, err)
		}
		_ = drainTestStream(t, ctx, stream)
	}
	run(p, accA, "req-a1")
	run(p, accA, "req-a2")
	run(p, accB, "req-b1")
	mu.Lock()
	seen := append([]traeTextCapture(nil), captured...)
	mu.Unlock()
	if len(seen) != 3 {
		t.Fatalf("captured %d requests, want 3", len(seen))
	}
	wantSessionA := dialogEgressSessionUUID(accA.ID, "conv-1")
	if seen[0].Session != wantSessionA || seen[0].Conv != wantSessionA || seen[1].Session != wantSessionA {
		t.Fatalf("account A session must be stable and isolated: %+v / want %q", seen[:2], wantSessionA)
	}
	wantSessionB := dialogEgressSessionUUID(accB.ID, "conv-1")
	if seen[2].Session != wantSessionB || seen[2].Session == seen[0].Session {
		t.Fatalf("account B session must differ from A: %q / %q", seen[2].Session, seen[0].Session)
	}
	for name := range map[string]bool{"X-Request-Id": true, "X-Custom-Trace-Id": true, "X-Flow-Traceparent": true} {
		if seen[0].Headers[name] == "" || seen[0].Headers[name] == seen[1].Headers[name] || seen[0].Headers[name] == seen[2].Headers[name] || seen[1].Headers[name] == seen[2].Headers[name] {
			t.Fatalf("%s must be random per request: %+v", name, seen)
		}
	}
	// 设备类头使用按账号隔离后的设备值，不泄露共享设备档案。
	devA, err := p.accounts.Device(ctx, accA.ID)
	if err != nil || devA == nil {
		t.Fatalf("load device A: %v", err)
	}
	devB, err := p.accounts.Device(ctx, accB.ID)
	if err != nil || devB == nil {
		t.Fatalf("load device B: %v", err)
	}
	if seen[0].Headers["X-Device-Id"] != isolateDialogEgressDevice(accA.ID, *devA).DeviceID || seen[0].Headers["X-Machine-Id"] != isolateDialogEgressDevice(accA.ID, *devA).MachineID {
		t.Fatalf("account A device headers not isolated: %+v", seen[0].Headers)
	}
	if seen[2].Headers["X-Device-Id"] != isolateDialogEgressDevice(accB.ID, *devB).DeviceID || seen[2].Headers["X-Device-Id"] == seen[0].Headers["X-Device-Id"] {
		t.Fatalf("account B device id must differ from A: %+v", seen)
	}

	// 关闭开关：保持每请求随机 session_id 与原始设备头。
	mu.Lock()
	captured = nil
	mu.Unlock()
	db2 := newTestDB(t)
	p2 := newTestProvider(t, &config.Config{ModelGateway: srv.URL, UsageAPIHost: srv.URL}, db2)
	p2.billing = nil
	acc2 := addTestAccount(t, p2, "user-off", time.Now().Unix()+3600)
	insertTestCatalog(t, p2, "m1")
	run(p2, acc2, "req-off-1")
	run(p2, acc2, "req-off-2")
	mu.Lock()
	offSeen := append([]traeTextCapture(nil), captured...)
	mu.Unlock()
	if len(offSeen) != 2 {
		t.Fatalf("captured %d off requests, want 2", len(offSeen))
	}
	if offSeen[0].Session == offSeen[1].Session {
		t.Fatalf("dialog egress off must keep per-request random session id: %q", offSeen[0].Session)
	}
	devOff, _ := p2.accounts.Device(ctx, acc2.ID)
	if devOff == nil || offSeen[0].Headers["X-Device-Id"] != devOff.DeviceID {
		t.Fatalf("dialog egress off must keep original device id, got %q want %+v", offSeen[0].Headers["X-Device-Id"], devOff)
	}
}
