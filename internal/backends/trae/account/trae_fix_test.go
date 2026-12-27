package account

import (
	"bytes"
	"strings"
	"testing"
)

func TestEncryptTCGzipRoundTrip(t *testing.T) {
	for _, raw := range [][]byte{
		[]byte("{}"),
		[]byte(strings.Repeat("trae-aha-payload-", 32)),
		[]byte(`{"header":{"aid":787976},"magic_tag":"ss_app_log"}`),
	} {
		enc, err := EncryptTC(raw)
		if err != nil {
			t.Fatalf("EncryptTC: %v", err)
		}
		if !bytes.HasPrefix(enc, tcMagic) || len(enc) <= len(tcMagic)+32 {
			t.Fatalf("unexpected envelope: %x", enc[:min(len(enc), 16)])
		}
		dec, err := DecryptTC(enc)
		if err != nil {
			t.Fatalf("DecryptTC: %v", err)
		}
		if !bytes.Equal(dec, raw) {
			t.Fatalf("round trip mismatch: got %q want %q", dec, raw)
		}
	}
}

func TestExtractPlanRequiresEntitlementBaseInfo(t *testing.T) {
	data := map[string]any{"user_entitlement_pack_list": []any{
		map[string]any{"display_desc": "Pro", "group_name": "Pro"},
	}}
	if got := ExtractPlan(data, "fallback"); got != "fallback" {
		t.Fatalf("missing entitlement_base_info must not default product_type=0: got %q", got)
	}
	data = map[string]any{"user_entitlement_pack_list": []any{
		map[string]any{"display_desc": "Pro", "entitlement_base_info": map[string]any{"product_type": 0}},
	}}
	if got := ExtractPlan(data, "fallback"); got != "Pro" {
		t.Fatalf("product_type=0 plan = %q, want Pro", got)
	}
}

func TestCheckinDeviceIDStableAndRotates(t *testing.T) {
	base := CheckinDeviceID("user-123", 0)
	if len(base) != 16 {
		t.Fatalf("device id length = %d, want 16: %q", len(base), base)
	}
	if base != CheckinDeviceID("user-123", 0) {
		t.Fatal("device id should be deterministic")
	}
	if base == CheckinDeviceID("user-123", 1) {
		t.Fatal("generation should change device id")
	}
	if base == CheckinDeviceID("user-456", 0) {
		t.Fatal("different identities should differ")
	}
	for _, ch := range base {
		if ch < '0' || ch > '9' {
			t.Fatalf("device id should be digits only: %q", base)
		}
	}
}
