package xhx

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/many-mouth/many-mouth/internal/core/devicespec"
)

const machineSchema = 4

var (
	namePrefixes = []string{"DESKTOP", "LAPTOP", "PC"}
	nameAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

	macOUI = []string{
		"3C:7C:3F", "8C:16:45", "54:EE:75", "D8:12:65", "68:F7:28",
		"8C:C6:81", "94:E6:F7", "A4:BB:6D",
		"18:DB:F2", "44:A8:42",
		"30:8D:99", "9C:B6:54",
		"1C:87:2C", "2C:FD:A1",
	}
)

// 小浣熊客户端是 Windows 桌面应用，模拟设备固定为 Windows，不跟随服务端所在系统。
func deviceClientPlatform() string { return "desktop-windows" }

func virtualDeviceName(accountID string) string {
	sum := sha256.Sum256([]byte("r2-device:" + accountID))
	var code strings.Builder
	code.Grow(7)
	for _, b := range sum[:7] {
		code.WriteByte(nameAlphabet[int(b)%len(nameAlphabet)])
	}
	prefix := namePrefixes[int(sum[0])%len(namePrefixes)]
	return prefix + "-" + code.String()
}

func formatUUID(b []byte) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// virtualMachine 按 uid 确定性生成一整台虚拟电脑的硬件档案。
// 规格与 Trae 后端共用 devicespec，固定为 Windows 桌面设备。
func virtualMachine(accountID string) map[string]any {
	sum := sha256.Sum256([]byte("r2-machine:" + accountID))
	digest := sum[:]
	spec := devicespec.Specs[int(digest[6])%len(devicespec.Specs)]
	mac := macOUI[int(digest[1])%len(macOUI)] + fmt.Sprintf(":%02X:%02X:%02X", digest[2], digest[3], digest[4])
	var guidBytes [16]byte
	copy(guidBytes[:], digest[:16])
	guidBytes[6] = (guidBytes[6] & 0x0f) | 0x40
	guidBytes[8] = (guidBytes[8] & 0x3f) | 0x80
	return map[string]any{
		"schema":              machineSchema,
		"computer_name":       virtualDeviceName(accountID),
		"os":                  clientOS,
		"os_name":             clientOS,
		"os_version":          spec.OSRelease,
		"os_release":          spec.OSVersion,
		"os_kernel":           spec.OSRelease,
		"device_type":         "windows",
		"device_model":        spec.Model,
		"device_manufacturer": spec.Manufacturer,
		"platform":            deviceClientPlatform(),
		"platform_code":       deviceClientPlatform(),
		"cpu":                 spec.CPUBrand,
		"cpu_manufacturer":    spec.CPUManufacturer,
		"cpu_cores":           spec.Cores,
		"cpu_threads":         spec.Threads,
		"gpu":                 spec.GPU,
		"memory_gb":           spec.MemoryGB,
		"disk":                spec.Disk,
		"disk_serial":         strings.ToUpper(hex.EncodeToString(digest[11:15])),
		"screen":              fmt.Sprintf("%dx%d", spec.ScreenWidth, spec.ScreenHeight),
		"mac":                 mac,
		"machine_guid":        formatUUID(guidBytes[:]),
		"locale":              "zh-CN",
		"timezone":            "Asia/Shanghai",
	}
}

type deviceIdentity struct {
	ClientDeviceID string
	DeviceName     string
	OsVersion      string
	Machine        map[string]any
}

// newDeviceIdentity 生成一台虚拟设备身份：UUID 随机，主机名与机器档案按 uid 确定。
func newDeviceIdentity(accountID string) deviceIdentity {
	machine := virtualMachine(accountID)
	osVersion, _ := machine["os_version"].(string)
	return deviceIdentity{
		ClientDeviceID: newUUID(),
		DeviceName:     virtualDeviceName(accountID),
		OsVersion:      osVersion,
		Machine:        machine,
	}
}
