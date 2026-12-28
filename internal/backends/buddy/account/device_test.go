package account

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

var uuidShape = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func failingMachineID() (string, error) { return "", errors.New("machine id unavailable in test") }

// TestDeviceIDFallbackAndPersistence 覆盖安装标识的兜底：读不到机器码时生成随机 UUID 并持久化，重启后不变。
func TestDeviceIDFallbackAndPersistence(t *testing.T) {
	file := filepath.Join(t.TempDir(), "nested", "buddy-device-id")

	first := newDeviceIdentity("", file)
	first.readMaster = failingMachineID
	id := first.get()
	if !uuidShape.MatchString(id) {
		t.Fatalf("generated device id must be a UUID")
	}
	raw, err := os.ReadFile(file)
	if err != nil || strings.TrimSpace(string(raw)) != id {
		t.Fatalf("generated device id must be persisted: file=%q err=%v", strings.TrimSpace(string(raw)), err)
	}
	if id != first.get() {
		t.Fatal("device id must be resolved once and stay stable")
	}

	second := newDeviceIdentity("", file)
	second.readMaster = failingMachineID
	if second.get() != id {
		t.Fatal("a later start must read the persisted device id instead of generating a new one")
	}
	// 机器码仍不可用时，客户端读出的是持久化下来的同一个标识。
	client := NewClient(Config{DeviceIDFile: file}, nil)
	client.device.readMaster = failingMachineID
	if client.DeviceID() != id {
		t.Fatal("the client must expose the persisted device id")
	}
}

// TestDeviceIDSourcePriority 覆盖安装标识的优先级：显式配置 > 机器码 > 持久化文件。
func TestDeviceIDSourcePriority(t *testing.T) {
	machine := func() (string, error) { return "  0E2F5B1A-1111-2222-3333-444455556666 ", nil }
	file := filepath.Join(t.TempDir(), "buddy-device-id")

	fromMachine := newDeviceIdentity("", file)
	fromMachine.readMaster = machine
	if got := fromMachine.get(); got != "0e2f5b1a-1111-2222-3333-444455556666" {
		t.Fatalf("machine id must be normalised to lower case, got %q", got)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("nothing needs to be persisted when the machine id is available")
	}

	explicit := newDeviceIdentity(" configured-device-id ", file)
	explicit.readMaster = machine
	if explicit.get() != "configured-device-id" {
		t.Fatalf("an explicit device id must win, got %q", explicit.get())
	}

	unsafe := newDeviceIdentity("bad\r\ninjected: value", file)
	unsafe.readMaster = machine
	if unsafe.get() != "0e2f5b1a-1111-2222-3333-444455556666" {
		t.Fatalf("unsafe explicit values must be ignored, got %q", unsafe.get())
	}
}

// TestMachineIDReadsRegistry 覆盖平台实现：Windows 读注册表里的 MachineGuid，其它平台返回错误交给兜底。
// 标识本身不输出到测试日志。
func TestMachineIDReadsRegistry(t *testing.T) {
	id, err := machineID()
	if runtime.GOOS != "windows" {
		if !errors.Is(err, errNoMachineID) {
			t.Fatalf("non-windows platforms must report an unavailable machine id, got %v", err)
		}
		return
	}
	if err != nil {
		t.Fatalf("MachineGuid must be readable on Windows: %v", err)
	}
	if !uuidShape.MatchString(id) {
		t.Fatalf("MachineGuid must look like a UUID (length %d)", len(id))
	}
}

// TestDeviceTokenPerAccountSource 覆盖设备令牌按账号隔离：账号专属文件优先，否则按账号确定性派生。
func TestDeviceTokenPerAccountSource(t *testing.T) {
	file := filepath.Join(t.TempDir(), "device-token")
	if err := os.WriteFile(file, []byte("base-token\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	if err := os.WriteFile(file+".acct-a", []byte("token-acct-a\n"), 0o600); err != nil {
		t.Fatalf("write account token file: %v", err)
	}
	src := newDeviceTokenSource("", file)
	bucket := func(id string) DeviceBucket { return DeviceBucket{Key: "acct:" + id} }
	if got := src.getFor("acct-a", bucket("acct-a")); got != "token-acct-a" {
		t.Fatalf("account-specific token file must win, got %q", got)
	}
	b1, b2 := src.getFor("acct-b", bucket("acct-b")), src.getFor("acct-b", bucket("acct-b"))
	if b1 == "" || b1 == "base-token" || b1 != b2 {
		t.Fatalf("account token must be derived and stable: %q / %q", b1, b2)
	}
	if c := src.getFor("acct-c", bucket("acct-c")); c == "" || c == b1 || c == "base-token" {
		t.Fatalf("different accounts must not share device tokens: %q / %q", b1, c)
	}
	if got := src.getFor("", DeviceBucket{Key: "install"}); got != "base-token" {
		t.Fatalf("anonymous flow must keep base token, got %q", got)
	}
}

// TestDeviceTokenSource 覆盖设备令牌来源：配置值优先；文件内容变化后重新读取，文件消失后不再发送。
func TestDeviceTokenSource(t *testing.T) {
	file := filepath.Join(t.TempDir(), "device-token")
	if err := os.WriteFile(file, []byte("token-from-file\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}

	fixed := newDeviceTokenSource(" token-from-config ", file)
	if fixed.get() != "token-from-config" {
		t.Fatalf("a configured token must win over the file, got %q", fixed.get())
	}

	fromFile := newDeviceTokenSource("", file)
	if fromFile.get() != "token-from-file" {
		t.Fatalf("token must be read from the file, got %q", fromFile.get())
	}
	// 同一个文件、内容更新：修改时间变化后重新读取。
	base := time.Now().Add(-time.Hour)
	_ = os.Chtimes(file, base, base)
	fromFile.get()
	if err := os.WriteFile(file, []byte("token-rotated"), 0o600); err != nil {
		t.Fatalf("rewrite token file: %v", err)
	}
	_ = os.Chtimes(file, base.Add(time.Minute), base.Add(time.Minute))
	if got := fromFile.get(); got != "token-rotated" {
		t.Fatalf("a changed token file must be re-read, got %q", got)
	}
	// 文件被移走：不再返回上一次读到的令牌。
	if err := os.Remove(file); err != nil {
		t.Fatalf("remove token file: %v", err)
	}
	if got := fromFile.get(); got != "" {
		t.Fatalf("a missing token file must yield no token, got %q", got)
	}

	// 没有配置任何来源：没有令牌。
	empty := newDeviceTokenSource("", "")
	missing := newDeviceTokenSource("", filepath.Join(t.TempDir(), "missing"))
	if empty.get() != "" || missing.get() != "" {
		t.Fatal("no configured source must yield an empty token")
	}
}
