package upstream

import (
	"bytes"
	"context"
	"encoding/hex"
	"testing"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
)

func TestNativeCreateBodyAvailableToolSources(t *testing.T) {
	t.Setenv(config.NativeAvailableToolsEnv, "EnvCustomTool")

	body := NativeCreateBody(&ResolvedModel{ConfigName: "cfg"}, &config.Config{NativeAvailableTools: "CfgToolA,CfgToolB"}, account.DeviceProfile{}, "conv1", "hi", nil, "", nil, "")
	list, ok := body["available_tool_list"].([]string)
	if !ok || len(list) < config.MinAvailableToolCount {
		t.Fatalf("unexpected available_tool_list: %#v", body["available_tool_list"])
	}
	foundCfg := false
	for _, n := range list {
		if n == "CfgToolA" {
			foundCfg = true
		}
		if n == "Shell" || n == "Read" || n == "EnvCustomTool" {
			t.Fatalf("unexpected tool %s in %v", n, list)
		}
	}
	if !foundCfg {
		t.Fatalf("cfg.NativeAvailableTools not applied: %v", list)
	}

	bodyEnv := NativeCreateBody(&ResolvedModel{ConfigName: "cfg"}, &config.Config{}, account.DeviceProfile{}, "conv1", "hi", nil, "", nil, "")
	listEnv := bodyEnv["available_tool_list"].([]string)
	foundEnv := false
	for _, n := range listEnv {
		if n == "EnvCustomTool" {
			foundEnv = true
		}
	}
	if !foundEnv {
		t.Fatalf("env fallback not applied: %v", listEnv)
	}
}

func TestV5BuildNewBodyAvailableToolOverride(t *testing.T) {
	body := V5BuildNewBody(&ResolvedModel{ConfigName: "cfg"}, nil, "hi", &NativeTurn{ConversationID: "c", UserMessageID: "u", AgentRunID: "a"}, V5BodyOptions{NativeAvailableTools: "MyCustomTool"})
	rc := body["run_context"].(map[string]any)
	caps := rc["capabilities"].(map[string]any)
	list := caps["available_tool_list"].([]string)
	found := map[string]bool{}
	for _, n := range list {
		found[n] = true
	}
	if !found["MyCustomTool"] || !found[V5SearchTool] || !found[V5DeferTool] || found["Shell"] || found["Read"] {
		t.Fatalf("unexpected V5 tool list: %v", list)
	}
}

func mustHexBytes(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestNativeMasterKeyFourTierPriority(t *testing.T) {
	bootHex := "1111111111111111111111111111111111111111111111111111111111111111"
	envHex := "2222222222222222222222222222222222222222222222222222222222222222"
	cfgHex := "3333333333333333333333333333333333333333333333333333333333333333"

	t.Setenv("TRAE_BOOT_CONFIG", "")
	t.Setenv("TRAE_BOOT_CONFIG_FILE", "")
	t.Setenv("TRAE_BOOT_CONFIG_PATH", "")
	t.Setenv("TRAE_BOOT_CONFIG_MICS_SJ3GY", bootHex)
	t.Setenv("TRAE_MOUTH_NATIVE_MASTER_KEY", "")

	if got := nativeMasterKey(nil); !bytes.Equal(got, mustHexBytes(t, bootHex)) {
		t.Fatal("boot-config tier not used")
	}
	t.Setenv("TRAE_MOUTH_NATIVE_MASTER_KEY", envHex)
	if got := nativeMasterKey(&config.Config{}); !bytes.Equal(got, mustHexBytes(t, envHex)) {
		t.Fatal("env tier should override boot-config")
	}
	if got := nativeMasterKey(&config.Config{NativeMasterKey: cfgHex}); !bytes.Equal(got, mustHexBytes(t, cfgHex)) {
		t.Fatal("cfg setting should override env")
	}
	if got := nativeMasterKey(&config.Config{NativeMasterKey: "bad-key"}); !bytes.Equal(got, mustHexBytes(t, envHex)) {
		t.Fatal("invalid cfg setting should fall back to env")
	}
}

func TestTraeRefererFollowsModelGateway(t *testing.T) {
	custom := "https://gateway.example.com"
	ep := Endpoints{ModelGateway: custom}
	cfg := &config.Config{ModelGateway: custom, IDEVersion: "3.4.46"}

	if got := nativeHeadersForPath(context.Background(), cfg, ep, "tok", "u1", account.DeviceProfile{}, "pin", 1, 0, NativeCreatePath)["referer"]; got != custom+NativeCreatePath {
		t.Fatalf("native referer not using ModelGateway: %s", got)
	}
	if got := batchDetailHeaders(ep, "tok", "u1", account.DeviceProfile{})["Referer"]; got != custom+"/api/ide/v1/batch_get_detail_param" {
		t.Fatalf("batchDetailHeaders referer: %s", got)
	}
	if got := resourceUploadHeaders(ep, "tok", "u1", account.DeviceProfile{}, "/api/ide/v1/check_content")["Referer"]; got != custom+"/api/ide/v1/check_content" {
		t.Fatalf("resourceUploadHeaders referer: %s", got)
	}
	if got := refererForGateway("", "/x"); got != DefaultModelGateway+"/x" {
		t.Fatalf("empty gateway fallback referer: %s", got)
	}
}
