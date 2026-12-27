//go:build !windows

package account

// machineID 在非 Windows 平台没有与官方一致的读取方式：返回错误，交给上层生成并持久化随机标识。
func machineID() (string, error) {
	return "", errNoMachineID
}
