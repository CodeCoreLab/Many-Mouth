package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/provider"
)

type nativeFallbackMockProvider struct {
	*mockProvider
}

func (p *nativeFallbackMockProvider) NativeTextFallback() bool { return true }

func TestModelServiceUnavailableTriesTwoNativeAccountsThenText(t *testing.T) {
	cfg := testConfig()
	cfg.NativeTools = true
	db := newTestDB(t)
	reg := provider.NewRegistry()
	mp := &nativeFallbackMockProvider{mockProvider: &mockProvider{id: "trae", order: []string{"a1", "a2", "a3"}}}
	var mu sync.Mutex
	var calls []string
	fault := false
	mp.open = func(req *model.ChatRequest, acct *model.AccountRef) (model.ChatStream, error) {
		mu.Lock()
		if req.ForceText {
			calls = append(calls, acct.ID+":text")
		} else {
			calls = append(calls, acct.ID+":native")
		}
		mu.Unlock()
		if !req.ForceText {
			return &mockStream{events: []model.ChatEvent{{
				Type: model.EventError,
				Err: &model.APIError{
					Status:       503,
					Code:         "3003",
					Message:      "model service is unavailable\nerror, status code: 500, message: The service encountered an unexpected internal error.",
					AccountFault: &fault,
				},
			}}}, nil
		}
		return &mockStream{events: []model.ChatEvent{
			{Type: model.EventTextDelta, Text: "text-ok"},
			{Type: model.EventFinish, FinishReason: "stop"},
		}}, nil
	}
	if err := reg.Register(mp); err != nil {
		t.Fatal(err)
	}
	g := New(cfg, db, reg, nil)
	mux := http.NewServeMux()
	g.Routes(mux)
	body := `{"model":"trae/test","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"echo","parameters":{"type":"object","properties":{}}}}]}`
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-static")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "text-ok") {
		t.Fatalf("body=%s, want text fallback output", rec.Body.String())
	}
	mu.Lock()
	gotCalls := append([]string(nil), calls...)
	mu.Unlock()
	want := []string{"a1:native", "a2:native", "a1:text"}
	if len(gotCalls) != len(want) {
		t.Fatalf("calls=%v, want %v", gotCalls, want)
	}
	for i := range want {
		if gotCalls[i] != want[i] {
			t.Fatalf("calls=%v, want %v", gotCalls, want)
		}
	}
	mp.mu.Lock()
	failures := append([]string(nil), mp.failures...)
	mp.mu.Unlock()
	if len(failures) != 0 {
		t.Fatalf("3003 must not report account failures: %v", failures)
	}
}
