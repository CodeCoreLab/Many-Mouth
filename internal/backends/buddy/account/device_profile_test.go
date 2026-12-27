package account

import (
	"context"
	"testing"
)

func TestEnsureDeviceCreatesStableSimulatedProfile(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	device, err := st.EnsureDevice(ctx, "acc-1", "5.13.2")
	if err != nil {
		t.Fatalf("EnsureDevice: %v", err)
	}
	if device == nil {
		t.Fatal("device is nil")
	}
	if device.DeviceID == "" || device.DeviceName == "" || device.DeviceModel == "" || device.DeviceManufacturer == "" || device.MachineID == "" {
		t.Fatalf("device fields incomplete: %+v", device)
	}
	if device.DeviceType != "windows" || device.Platform != buddyDevicePlatform || device.OSName != "Windows" {
		t.Fatalf("device platform fields = %+v", device)
	}
	if device.CPU == "" || device.CPUCount <= 0 || device.Memory <= 0 || device.ScreenWidth <= 0 || device.ScreenHeight <= 0 {
		t.Fatalf("device hardware fields incomplete: %+v", device)
	}
	if device.AppVersion != "5.13.2" || device.Language != "zh-CN" {
		t.Fatalf("device meta = %+v", device)
	}

	again, err := st.EnsureDevice(ctx, "acc-1", "5.13.2")
	if err != nil {
		t.Fatalf("EnsureDevice again: %v", err)
	}
	if again.DeviceID != device.DeviceID || again.DeviceName != device.DeviceName || again.MachineID != device.MachineID {
		t.Fatalf("device changed between calls: %+v vs %+v", device, again)
	}

	updated, err := st.EnsureDevice(ctx, "acc-1", "1.122.1")
	if err != nil {
		t.Fatalf("EnsureDevice updated version: %v", err)
	}
	if updated.DeviceID != device.DeviceID || updated.AppVersion != "1.122.1" {
		t.Fatalf("app version update = %+v", updated)
	}

	other, err := st.EnsureDevice(ctx, "acc-2", "5.13.2")
	if err != nil {
		t.Fatalf("EnsureDevice other: %v", err)
	}
	if other.DeviceID == device.DeviceID {
		t.Fatalf("different accounts share device_id: %q", other.DeviceID)
	}

	if err := st.Delete(ctx, "acc-1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got, err := st.getDevice(ctx, "acc-1"); err != nil || got != nil {
		t.Fatalf("device after delete = %+v err=%v", got, err)
	}
}
