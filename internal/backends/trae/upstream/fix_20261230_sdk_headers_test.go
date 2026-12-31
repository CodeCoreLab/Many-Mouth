package upstream

import (
	"context"
	"testing"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
)

// 2026-12-26 起 Trae CN 网关对 create_agent_task 校验 SDK 头：缺 X-Helios 或 X-Medusa
// 任一即返回 403 {"code":4011,"message":"access_rejected [U002]"}，任意值即可通过
// （magpie-community/plugins#2998 实测）。这里锁住 V3 与 V5 两条路径都带上这两个头。
func TestNativeHeadersCarryHeliosAndMedusa(t *testing.T) {
	clearHeaderEnv(t)
	cfg := &config.Config{IDEVersion: "3.4.46"}
	ep := DefaultEndpoints()
	device := account.DeviceProfile{DeviceID: "dev", MachineID: "machine", DeviceModel: "82RC", OSName: "windows"}
	paths := []string{
		NativeCreatePath,
		NativeCommitPath,
		"/api/agent/v3/llm_utils_chat",
		"/api/agent/v5/generate",
	}
	for _, path := range paths {
		headers := nativeHeadersForPath(context.Background(), cfg, ep, "tok", "uid", device, "pin", 100, 100000, path)
		for _, name := range []string{"x-helios", "x-medusa"} {
			if headers[name] == "" {
				t.Fatalf("%s: missing %s header (Trae CN answers 4011 access_rejected [U002] without it)", path, name)
			}
		}
	}
}
