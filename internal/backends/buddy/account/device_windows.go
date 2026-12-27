//go:build windows

package account

import (
	"strings"

	"golang.org/x/sys/windows/registry"
)

// machineID 读取注册表里的 MachineGuid，与官方客户端在 Windows 上的做法一致。
func machineID() (string, error) {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Cryptography`, registry.QUERY_VALUE)
	if err != nil {
		return "", err
	}
	defer key.Close()
	guid, _, err := key.GetStringValue("MachineGuid")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(guid), nil
}
