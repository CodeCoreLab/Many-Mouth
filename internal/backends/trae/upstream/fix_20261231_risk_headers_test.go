package upstream

import (
	"encoding/base64"
	"encoding/binary"
	"testing"
	"time"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
)

// 锁住 x-helios / x-medusa 的生成形态与挂载范围：
// helios = 2B 随机 + 0000 + 32B 随机（36B）；medusa = LE 时间戳 + 随机体 + feff0000/ffff0000（588/596B）。
func TestTraeRiskHeadersShape(t *testing.T) {
	now := time.Unix(1798564525, 0)
	for i := 0; i < 40; i++ {
		hb, err := base64.StdEncoding.DecodeString(traeRiskHelios())
		if err != nil {
			t.Fatalf("helios base64: %v", err)
		}
		if len(hb) != 36 || hb[2] != 0 || hb[3] != 0 {
			t.Fatalf("helios shape: len=%d head=%x", len(hb), hb[:4])
		}
		mb, err := base64.StdEncoding.DecodeString(traeRiskMedusa(now))
		if err != nil {
			t.Fatalf("medusa base64: %v", err)
		}
		if len(mb) != 588 && len(mb) != 596 {
			t.Fatalf("medusa len=%d", len(mb))
		}
		if got := binary.LittleEndian.Uint32(mb[:4]); got != 1798564525 {
			t.Fatalf("medusa ts=%d", got)
		}
		tail := string(mb[len(mb)-4:])
		if tail != "\xfe\xff\x00\x00" && tail != "\xff\xff\x00\x00" {
			t.Fatalf("medusa tail=%x", mb[len(mb)-4:])
		}
	}
}

func TestTraeRiskHeadersAttached(t *testing.T) {
	cfg := &config.Config{IDEVersion: "3.4.46"}
	ep := DefaultEndpoints()
	device := account.DeviceProfile{DeviceID: "dev", MachineID: "machine"}
	sets := map[string]map[string]string{
		"IDEHeaders":           IDEHeaders(ep, "tok", "uid", device, "chat_v3", "", ""),
		"sessionUsageHeaders":  sessionUsageHeaders(ActivityOptions{IDEVersion: cfg.IDEVersion}, "tok"),
		"nativeHeadersForPath": nativeHeadersForPath(t.Context(), cfg, ep, "tok", "uid", device, "pin", 1, 1000, NativeCreatePath),
	}
	for set, headers := range sets {
		for _, name := range []string{"x-helios", "x-medusa"} {
			if headers[name] == "" {
				t.Fatalf("%s missing %s", set, name)
			}
		}
	}
}
