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

func TestModelServiceUnavailableFailsOverNativeWithoutTextBridge(t *testing.T) {
	cfg := testConfig()
	db := newTestDB(t)
	reg := provider.NewRegistry()
	mp := &mockProvider{id: "trae", order: []string{"a1", "a2", "a3"}}
	var mu sync.Mutex
	var calls []string
	fault := false
	mp.open = func(req *model.ChatRequest, acct *model.AccountRef) (model.ChatStream, error) {
		mu.Lock()
		calls = append(calls, acct.ID)
		mu.Unlock()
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
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s, want 503 without text fallback", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "text-ok") {
		t.Fatalf("unexpected text bridge output: %s", rec.Body.String())
	}
	mu.Lock()
	gotCalls := append([]string(nil), calls...)
	mu.Unlock()
	if len(gotCalls) < 2 {
		t.Fatalf("native account failover calls=%v, want at least 2 attempts", gotCalls)
	}
	mp.mu.Lock()
	failures := append([]string(nil), mp.failures...)
	mp.mu.Unlock()
	if len(failures) != 0 {
		t.Fatalf("3003 must not report account failures: %v", failures)
	}
}

func TestXhxModelUnservedIsModelLevelFailure(t *testing.T) {
	err := model.NewAPIError(http.StatusNotFound, "xhx_model_unserved", "this account does not serve model")
	if !isModelLevelFailureCode(errorCode(err)) || !shouldFailoverErr(err) {
		t.Fatal("xhx_model_unserved should trigger account failover without cooling")
	}
}
