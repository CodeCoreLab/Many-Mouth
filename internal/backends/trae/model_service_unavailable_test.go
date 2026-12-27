package trae

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

func firstStreamAPIError(t *testing.T, ctx context.Context, stream model.ChatStream) *model.APIError {
	t.Helper()
	for {
		ev, err := stream.Next(ctx)
		if err != nil {
			if err == io.EOF {
				return nil
			}
			t.Fatalf("stream.Next: %v", err)
		}
		if ev.Type == model.EventError {
			return ev.Err
		}
	}
}

func TestNativeModelServiceUnavailableDoesNotFallbackText(t *testing.T) {
	cases := []struct {
		name string
		v5   bool
	}{
		{name: "v3"},
		{name: "v5", v5: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var v5Hits, v3Hits, textHits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				switch {
				case tc.v5 && strings.Contains(r.URL.Path, "/api/agent/v5/generate"):
					v5Hits.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, "event: error\ndata: {\"code\":\"3003\",\"message\":\"model service is unavailable\\nerror, status code: 500, message: The service encountered an unexpected internal error.\"}\n\n")
				case strings.Contains(r.URL.Path, "/api/agent/v3/"):
					v3Hits.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, "event: error\ndata: {\"code\":\"3003\",\"message\":\"model service is unavailable\\nerror, status code: 500, message: The service encountered an unexpected internal error.\"}\n\n")
				case strings.Contains(r.URL.Path, "llm_raw_chat"):
					textHits.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, "event: text_delta\ndata: {\"delta\":\"text-ok\"}\n\nevent: done\ndata: {}\n\n")
				case strings.Contains(r.URL.Path, "/api/agent/v5/stop"):
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"code":0}`)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			db := newTestDB(t)
			p := newTestProvider(t, &config.Config{
				ModelGateway: server.URL, UsageAPIHost: server.URL, NativeTools: true, NativeV5: tc.v5,
				NativeV5SkipCompaction: true, NativeRetries: 0,
			}, db)
			p.billing = nil
			ctx := context.Background()
			rec := addTestAccount(t, p, "user-msu-"+tc.name, time.Now().Unix()+3600)
			insertTestCatalog(t, p, "m1")
			tool := model.Tool{Type: "function", Function: model.ToolFunctionDefinition{
				Name: "echo", Parameters: []byte(`{"type":"object","properties":{}}`),
			}}
			acct := &model.AccountRef{ID: rec.ID, Provider: "trae", UserID: rec.UserID}
			req := &model.ChatRequest{
				RequestID: "req-msu-" + tc.name, ConversationID: "conv-msu-" + tc.name, Model: "ide-m1", Stream: true,
				Tools:    []model.Tool{tool},
				Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "hi"}}}},
			}
			stream, err := p.OpenChat(ctx, req, acct)
			if err != nil {
				t.Fatalf("OpenChat: %v", err)
			}
			apiErr := firstStreamAPIError(t, ctx, stream)
			_ = stream.Close()
			if apiErr == nil || apiErr.Status != 503 || apiErr.Code != "3003" {
				t.Fatalf("error = %+v, want status 503 code 3003", apiErr)
			}
			if apiErr.AccountFault == nil || *apiErr.AccountFault {
				t.Fatalf("account_fault = %v, want false", apiErr.AccountFault)
			}
			if textHits.Load() != 0 {
				t.Fatalf("3003 must not fallback to text bridge: textHits=%d", textHits.Load())
			}
			if tc.v5 && v3Hits.Load() != 0 {
				t.Fatalf("v5 3003 must not fallback to v3 native: v3Hits=%d", v3Hits.Load())
			}
			if v5Hits.Load()+v3Hits.Load() == 0 {
				t.Fatal("native channel was not attempted")
			}
			if p.nativeUnsupported(rec.ID, "ide-m1") {
				t.Fatal("3003 must not poison account+model native cache")
			}
		})
	}
}
