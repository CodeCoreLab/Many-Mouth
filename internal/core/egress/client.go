package egress

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// sharedHTTPTransport 是默认出站 HTTP 客户端复用的连接池。
var sharedHTTPTransport = &http.Transport{
	Proxy: http.ProxyFromEnvironment,
	DialContext: (&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext,
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          100,
	MaxIdleConnsPerHost:   32,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   10 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
}

var httpClientCache sync.Map // time.Duration -> *http.Client

// NewHTTPClient 返回复用共享连接池的 HTTP 客户端；timeout>0 时设置整体请求超时，<=0 时不设总超时（由 ctx 控制）。
func NewHTTPClient(timeout time.Duration) *http.Client {
	if cached, ok := httpClientCache.Load(timeout); ok {
		return cached.(*http.Client)
	}
	client := &http.Client{Transport: sharedHTTPTransport, Timeout: timeout}
	actual, _ := httpClientCache.LoadOrStore(timeout, client)
	return actual.(*http.Client)
}
