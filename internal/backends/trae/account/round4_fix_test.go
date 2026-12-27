package account

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/many-mouth/many-mouth/internal/core/store"
)

type round4Codec struct{}

func (round4Codec) Encrypt(plaintext string) (string, error) { return "enc:" + plaintext, nil }
func (round4Codec) Decrypt(blob string) (string, error)      { return strings.TrimPrefix(blob, "enc:"), nil }

func round4Store(t *testing.T) *Store {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewStore(db, round4Codec{}, 1)
}

func TestAddManualPreservesExistingDeviceUnlessReplaced(t *testing.T) {
	st := round4Store(t)
	ctx := context.Background()
	realDevice := DeviceProfile{MachineID: "machine-real", DeviceID: "device-real", Brand: "RealBrand", WebID: "user-dev"}
	rec, created, err := st.AddManual(ctx, ManualAccount{UserID: "user-dev", Token: "tok-1", Device: &realDevice})
	if err != nil || !created {
		t.Fatalf("first AddManual created=%v err=%v", created, err)
	}
	otherDevice := DeviceProfile{MachineID: "machine-other", DeviceID: "device-other", Brand: "Other", WebID: "user-dev"}
	if _, _, err := st.AddManual(ctx, ManualAccount{UserID: "user-dev", Token: "tok-2", Device: &otherDevice}); err != nil {
		t.Fatalf("reimport AddManual: %v", err)
	}
	got, err := st.Device(ctx, rec.ID)
	if err != nil || got == nil {
		t.Fatalf("device = %#v err=%v", got, err)
	}
	if got.MachineID != "machine-real" || got.DeviceID != "device-real" {
		t.Fatalf("existing device overwritten: %+v", got)
	}
	if _, _, err := st.AddManual(ctx, ManualAccount{UserID: "user-dev", Token: "tok-3", Device: &otherDevice, ReplaceDevice: true}); err != nil {
		t.Fatalf("replace AddManual: %v", err)
	}
	got, err = st.Device(ctx, rec.ID)
	if err != nil || got == nil || got.MachineID != "machine-other" || got.DeviceID != "device-other" {
		t.Fatalf("replace device = %#v err=%v", got, err)
	}
}

func TestLogEventTruncatesDetailByRunes(t *testing.T) {
	st := round4Store(t)
	ctx := context.Background()
	rec, _, err := st.AddManual(ctx, ManualAccount{UserID: "user-evt", Token: "tok"})
	if err != nil {
		t.Fatalf("add account: %v", err)
	}
	if err := st.LogEvent(ctx, rec.ID, "account_test", strings.Repeat("中", 2500)); err != nil {
		t.Fatalf("log event: %v", err)
	}
	events, err := st.Events(ctx, rec.ID, 1, 0, "")
	if err != nil || len(events) != 1 {
		t.Fatalf("events = %+v err=%v", events, err)
	}
	detail := events[0].Detail
	if !utf8.ValidString(detail) || len([]rune(detail)) != 2000 {
		t.Fatalf("detail runes=%d valid=%v, want 2000 valid runes", len([]rune(detail)), utf8.ValidString(detail))
	}
}

func TestInt64ValueAcceptsNumericString(t *testing.T) {
	expire := time.Now().Unix() + 3600
	cases := []any{
		int64(expire),
		float64(expire),
		"  " + itoa64(expire) + " ",
		"0",
	}
	for _, value := range cases {
		if got := int64Value(value); got != expire && !(value == "0" && got == 0) {
			t.Fatalf("int64Value(%#v) = %d, want %d", value, got, expire)
		}
	}
	if got := int64Value("not-a-number"); got != 0 {
		t.Fatalf("invalid string = %d, want 0", got)
	}
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	buf := [24]byte{}
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
