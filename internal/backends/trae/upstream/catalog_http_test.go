package upstream

import (
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestNewHTTPClientPoolSettings(t *testing.T) {
	client := NewHTTPClient()
	if client.Timeout != 0 {
		t.Fatalf("client timeout = %v, want 0 for streaming", client.Timeout)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T, want *http.Transport", client.Transport)
	}
	if tr.Proxy == nil {
		t.Fatal("proxy is nil")
	}
	if tr.DialContext == nil {
		t.Fatal("dial context is nil")
	}
	if !tr.ForceAttemptHTTP2 {
		t.Fatal("ForceAttemptHTTP2 should be enabled")
	}
	if tr.MaxIdleConns != 512 || tr.MaxIdleConnsPerHost != 128 {
		t.Fatalf("idle pool = %d/%d, want 512/128", tr.MaxIdleConns, tr.MaxIdleConnsPerHost)
	}
	if tr.IdleConnTimeout != 90*time.Second {
		t.Fatalf("IdleConnTimeout = %v, want 90s", tr.IdleConnTimeout)
	}
	if tr.TLSHandshakeTimeout != 10*time.Second {
		t.Fatalf("TLSHandshakeTimeout = %v, want 10s", tr.TLSHandshakeTimeout)
	}
	if tr.ExpectContinueTimeout != time.Second {
		t.Fatalf("ExpectContinueTimeout = %v, want 1s", tr.ExpectContinueTimeout)
	}
	if tr.ResponseHeaderTimeout != 60*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want 60s", tr.ResponseHeaderTimeout)
	}
}

func TestHTTPClientResponseHeaderTimeoutFollowsFirstTokenTimeout(t *testing.T) {
	if got := ResponseHeaderTimeoutForFirstToken(0); got != 60*time.Second {
		t.Fatalf("zero first token timeout -> %v, want 60s", got)
	}
	if got := ResponseHeaderTimeoutForFirstToken(120); got <= 120*time.Second {
		t.Fatalf("120s first token timeout -> %v, want > 120s", got)
	}
	client := NewHTTPClientWithTimeout(90 * time.Second)
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T, want *http.Transport", client.Transport)
	}
	if tr.ResponseHeaderTimeout != 90*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want 90s", tr.ResponseHeaderTimeout)
	}
}

func TestDynamicTransportHotUpdate(t *testing.T) {
	dt := NewDynamicTransport(60 * time.Second)
	if got := dt.ResponseHeaderTimeout(); got != 60*time.Second {
		t.Fatalf("initial timeout = %v, want 60s", got)
	}
	dt.SetResponseHeaderTimeout(300 * time.Second)
	if got := dt.ResponseHeaderTimeout(); got != 300*time.Second {
		t.Fatalf("updated timeout = %v, want 300s", got)
	}
	dt.SetResponseHeaderTimeout(0)
	if got := dt.ResponseHeaderTimeout(); got != 60*time.Second {
		t.Fatalf("fallback timeout = %v, want 60s", got)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				dt.SetResponseHeaderTimeout(time.Duration(60+n) * time.Second)
				_ = dt.ResponseHeaderTimeout()
			}
		}(i)
	}
	wg.Wait()
}
