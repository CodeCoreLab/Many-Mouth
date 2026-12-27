package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/provider"
)

func TestContextLengthExceededNotAccountFault(t *testing.T) {
	cfg := testConfig()
	db := newTestDB(t)
	reg := provider.NewRegistry()
	mp := &mockProvider{id: "mock", order: []string{"a1", "a2"}}
	_ = reg.Register(mp)
	g := New(cfg, db, reg, nil)
	mux := http.NewServeMux()
	g.Routes(mux)

	fault := false
	calls := 0
	mp.open = func(req *model.ChatRequest, acct *model.AccountRef) (model.ChatStream, error) {
		calls++
		return &mockStream{events: []model.ChatEvent{{
			Type: model.EventError,
			Err: &model.APIError{
				Status: 400, Code: "4026",
				Message:      "We're sorry, your context length has exceeded the maximum limit. (code 4026)",
				AccountFault: &fault,
			},
		}}}, nil
	}

	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"mock/test","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-static")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s, want 400", rec.Code, rec.Body.String())
	}
	if calls != 1 {
		t.Fatalf("context length error must not failover: calls=%d", calls)
	}
	if len(mp.failures) != 0 {
		t.Fatalf("context length error must not report account failure: %+v", mp.failures)
	}

	mp.failures = nil
	mp.open = func(req *model.ChatRequest, acct *model.AccountRef) (model.ChatStream, error) {
		return &mockStream{events: []model.ChatEvent{
			{Type: model.EventTextDelta, Text: "partial"},
			{Type: model.EventError, Err: &model.APIError{
				Status: 400, Code: "4026",
				Message:      "We're sorry, your context length has exceeded the maximum limit. (code 4026)",
				AccountFault: &fault,
			}},
		}}, nil
	}
	sreq := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"mock/test","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	sreq.Header.Set("Authorization", "Bearer sk-static")
	mux.ServeHTTP(httptest.NewRecorder(), sreq)
	if len(mp.failures) != 0 {
		t.Fatalf("mid-stream context length error must not report failure: %+v", mp.failures)
	}
}
