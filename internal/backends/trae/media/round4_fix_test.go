package media

import (
	"net/http"
	"testing"
	"time"
)

func TestParseImageSize(t *testing.T) {
	cases := []struct {
		in   string
		w, h int
		ok   bool
	}{
		{"2560x1440", 2560, 1440, true},
		{"2560 × 1440", 2560, 1440, true},
		{" 1024 X 768 ", 1024, 768, true},
		{"auto", 0, 0, false},
		{"0x1440", 0, 0, false},
		{"1024x0", 0, 0, false},
		{"1024", 0, 0, false},
		{"1024x", 0, 0, false},
		{"axb", 0, 0, false},
		{"-1024x768", 0, 0, false},
	}
	for _, c := range cases {
		w, h, ok := ParseImageSize(c.in)
		if w != c.w || h != c.h || ok != c.ok {
			t.Fatalf("ParseImageSize(%q) = (%d,%d,%v), want (%d,%d,%v)", c.in, w, h, ok, c.w, c.h, c.ok)
		}
	}
}

func TestPublicMediaURLsIncludeTraePrefix(t *testing.T) {
	s := &MediaService{}
	out := s.Public(map[string]any{"id": "j1", "file_path": "a.png", "poster_path": "p.png"})
	if out["file_url"] != "/admin/api/trae/features/media/j1" || out["poster_url"] != "/admin/api/trae/features/media/j1/poster" {
		t.Fatalf("unexpected media urls: %+v", out)
	}
}

func TestNewVideoHTTPClientUsesSeparateTimeouts(t *testing.T) {
	client := newVideoHTTPClient(&http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()})
	if client.Timeout != 0 {
		t.Fatalf("video client must not have a total timeout, got %v", client.Timeout)
	}
	wrapped, ok := client.Transport.(*idleTimeoutTransport)
	if !ok || wrapped.idle != mediaReadIdleTimeout {
		t.Fatalf("transport = %#v, want idle read timeout %v", client.Transport, mediaReadIdleTimeout)
	}
	base, ok := wrapped.base.(*http.Transport)
	if !ok {
		t.Fatalf("base transport = %T, want *http.Transport", wrapped.base)
	}
	if base.ResponseHeaderTimeout != mediaConnectTimeout || base.TLSHandshakeTimeout != mediaConnectTimeout {
		t.Fatalf("connect/header timeout = %v/%v, want %v", base.ResponseHeaderTimeout, base.TLSHandshakeTimeout, mediaConnectTimeout)
	}
	if mediaReadIdleTimeout != 300*time.Second {
		t.Fatalf("read idle timeout = %v, want 300s", mediaReadIdleTimeout)
	}
}
