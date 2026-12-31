package xhx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func resetVersionPolicyForTest() {
	versionPolicyMu.Lock()
	versionPolicyLatest = ""
	versionPolicyLastTry = time.Time{}
	versionPolicyMu.Unlock()
}

func policyServer(t *testing.T, body string, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != versionPolicyPath {
			t.Errorf("path = %q, want %q", r.URL.Path, versionPolicyPath)
		}
		q := r.URL.Query()
		if q.Get("platform") != "windows" || q.Get("arch") != "x64" || q.Get("channel") != "stable" || q.Get("current_version") == "" {
			t.Errorf("query = %q, want platform=windows&arch=x64&channel=stable&current_version=...", r.URL.RawQuery)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// 策略拉取成功：全局版本号与各请求头构造器全部改成 latest_version，不再用写死常量。
func TestVersionPolicyUpdatesClientVersion(t *testing.T) {
	resetVersionPolicyForTest()
	t.Cleanup(resetVersionPolicyForTest)

	srv := policyServer(t, `{"code":0,"message":"success","data":{"platform":"windows","arch":"x64","channel":"stable","current_version":"1.3.7","normalized_current_version":"1.3.7","min_supported_version":"1.2.9","latest_version":"1.4.0","need_upgrade":true,"force_upgrade":false}}`, http.StatusOK)
	c := newAPIClient(srv.URL, 5*time.Second)
	pol, err := c.fetchVersionPolicy(context.Background())
	if err != nil {
		t.Fatalf("fetchVersionPolicy err = %v", err)
	}
	if pol.LatestVersion != "1.4.0" || !pol.NeedUpgrade || pol.ForceUpgrade {
		t.Fatalf("policy = %+v, want latest 1.4.0 need_upgrade force_upgrade=false", pol)
	}
	if got := currentClientVersion(); got != "1.4.0" {
		t.Fatalf("currentClientVersion = %q, want 1.4.0", got)
	}
	if got := currentClientVersionV(); got != "v1.4.0" {
		t.Fatalf("currentClientVersionV = %q, want v1.4.0", got)
	}
	if got := c.rendererHeaders("")["X-Client-Version"]; got != "1.4.0" {
		t.Fatalf("rendererHeaders X-Client-Version = %q, want 1.4.0", got)
	}
	if got := c.rendererVersionWithV(); got != "v1.4.0" {
		t.Fatalf("rendererVersionWithV = %q, want v1.4.0", got)
	}
	if got := deviceHeaders("dev-1")["X-Client-Version"]; got != "1.4.0" {
		t.Fatalf("deviceHeaders X-Client-Version = %q, want 1.4.0", got)
	}
	// 对话身份头（box-agent / chatHeaders）固定对齐插件实测的 1.3.0，不跟随版本策略；
	// 跟随策略的只有渲染层与设备/心跳头（上层已断言）。
	if got := clientHeaders("https://xiaohuanxiong.com", "personal", "10.0.0.26100")["x-client-version"]; got != chatClientVersionV {
		t.Fatalf("clientHeaders x-client-version = %q, want %q", got, chatClientVersionV)
	}
}

// 响应形状不对（缺字段/类型错/非成功码）必须报错且保持常量回退，不能被坏数据带偏。
func TestVersionPolicyInvalidKeepsFallback(t *testing.T) {
	cases := map[string]string{
		"missing_latest":   `{"code":0,"data":{"platform":"windows","arch":"x64","channel":"stable","min_supported_version":"1.2.9","need_upgrade":false,"force_upgrade":false}}`,
		"wrong_platform":   `{"code":0,"data":{"platform":"linux","arch":"x64","channel":"stable","min_supported_version":"1.2.9","latest_version":"1.4.0","need_upgrade":false,"force_upgrade":false}}`,
		"need_upgrade_str": `{"code":0,"data":{"platform":"windows","arch":"x64","channel":"stable","min_supported_version":"1.2.9","latest_version":"1.4.0","need_upgrade":"false","force_upgrade":false}}`,
		"bad_semver":       `{"code":0,"data":{"platform":"windows","arch":"x64","channel":"stable","min_supported_version":"1.2.9","latest_version":"1.4","need_upgrade":false,"force_upgrade":false}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			resetVersionPolicyForTest()
			t.Cleanup(resetVersionPolicyForTest)
			srv := policyServer(t, body, http.StatusOK)
			c := newAPIClient(srv.URL, 5*time.Second)
			if _, err := c.fetchVersionPolicy(context.Background()); err == nil {
				t.Fatalf("fetchVersionPolicy err = nil, want validation error")
			}
			if got := currentClientVersion(); got != clientVersion {
				t.Fatalf("currentClientVersion = %q, want fallback %q", got, clientVersion)
			}
		})
	}
}

// 已成功拿到新版本后，后续拉取失败不能把版本回退成常量，也不能改掉旧值。
func TestVersionPolicyFailureKeepsLastSuccess(t *testing.T) {
	resetVersionPolicyForTest()
	t.Cleanup(resetVersionPolicyForTest)

	ok := policyServer(t, `{"code":0,"data":{"platform":"windows","arch":"x64","channel":"stable","min_supported_version":"1.2.9","latest_version":"1.4.1","need_upgrade":true,"force_upgrade":false}}`, http.StatusOK)
	if _, err := newAPIClient(ok.URL, 5*time.Second).fetchVersionPolicy(context.Background()); err != nil {
		t.Fatalf("seed fetch err = %v", err)
	}
	bad := policyServer(t, `{"code":500,"message":"boom"}`, http.StatusInternalServerError)
	if _, err := newAPIClient(bad.URL, 5*time.Second).fetchVersionPolicy(context.Background()); err == nil {
		t.Fatalf("fetchVersionPolicy err = nil, want upstream error")
	}
	if got := currentClientVersion(); got != "1.4.1" {
		t.Fatalf("currentClientVersion = %q, want kept 1.4.1", got)
	}
}

// 后台策略只影响默认值；配置里显式定制的版本号必须优先。
func TestExplicitRendererVersionOverridesPolicy(t *testing.T) {
	resetVersionPolicyForTest()
	t.Cleanup(resetVersionPolicyForTest)

	srv := policyServer(t, `{"code":0,"data":{"platform":"windows","arch":"x64","channel":"stable","min_supported_version":"1.2.9","latest_version":"1.4.0","need_upgrade":true,"force_upgrade":false}}`, http.StatusOK)
	c := newAPIClient(srv.URL, 5*time.Second)
	if _, err := c.fetchVersionPolicy(context.Background()); err != nil {
		t.Fatalf("fetchVersionPolicy err = %v", err)
	}
	c.applyConfig(Config{RendererPlatform: clientPlatform, RendererClientVersion: "9.9.9"})
	if got := c.rendererHeaders("")["X-Client-Version"]; got != "9.9.9" {
		t.Fatalf("rendererHeaders X-Client-Version = %q, want explicit 9.9.9", got)
	}
	if got := c.rendererVersionWithV(); got != "v9.9.9" {
		t.Fatalf("rendererVersionWithV = %q, want v9.9.9", got)
	}
}

// 非官方域名（本地上游/测试）不触发后台版本策略请求。
func TestRefreshVersionPolicySkipsNonOfficialOrigin(t *testing.T) {
	resetVersionPolicyForTest()
	t.Cleanup(resetVersionPolicyForTest)

	srv := policyServer(t, `{"code":0,"data":{}}`, http.StatusOK)
	p := &Provider{api: newAPIClient(srv.URL, 5*time.Second)}
	p.refreshVersionPolicyIfDue(context.Background())
	if got := currentClientVersion(); got != clientVersion {
		t.Fatalf("currentClientVersion = %q, want untouched fallback %q", got, clientVersion)
	}
}
