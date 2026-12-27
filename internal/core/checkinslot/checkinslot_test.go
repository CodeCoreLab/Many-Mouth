package checkinslot

import (
	"reflect"
	"testing"
)

func TestNormalizeTimes(t *testing.T) {
	cases := []struct {
		input string
		want  []string
		ok    bool
	}{
		{"09:00,21:00", []string{"09:00", "21:00"}, true},
		{"21:00,09:00", []string{"09:00", "21:00"}, true},
		{" 08:30 ", []string{"08:30", "21:00"}, true},
		{"21:00", []string{"09:00", "21:00"}, true},
		{"09:00，15:30", []string{"09:00", "15:30"}, true},
		{"09:00,09:00", []string{"09:00", "21:00"}, true},
		{"", nil, false},
		{"9:00", nil, false},
		{"24:00", nil, false},
		{"09:00,abc", nil, false},
		{"09:00,12:00,21:00", nil, false},
	}
	for _, tc := range cases {
		got, ok := NormalizeTimes(tc.input)
		if ok != tc.ok || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("NormalizeTimes(%q) = %v, %v; want %v, %v", tc.input, got, ok, tc.want, tc.ok)
		}
	}
}

func TestParseTimesFallsBackToTwoDefaults(t *testing.T) {
	if got := ParseTimes(""); !reflect.DeepEqual(got, []string{"09:00", "21:00"}) {
		t.Fatalf("ParseTimes(empty) = %v", got)
	}
	if got := ParseTimes("09:00,12:00,21:00"); !reflect.DeepEqual(got, []string{"09:00", "21:00"}) {
		t.Fatalf("ParseTimes(invalid) = %v", got)
	}
}

func TestSplitAndSelectHalves(t *testing.T) {
	ids := []string{"c", "a", "b", "d"}
	groups := Split(ids, 2)
	if !reflect.DeepEqual(groups[0], []string{"a", "b"}) || !reflect.DeepEqual(groups[1], []string{"c", "d"}) {
		t.Fatalf("unexpected split: %v", groups)
	}
	// 奇数个账号时第一个时间段多分一个。
	groups = Split([]string{"a", "b", "c"}, 2)
	if !reflect.DeepEqual(groups[0], []string{"a", "b"}) || !reflect.DeepEqual(groups[1], []string{"c"}) {
		t.Fatalf("unexpected odd split: %v", groups)
	}
	// 第一个时间段只签一半，第二个时间段到达后全部可签。
	first := Select(ids, 1, 2)
	if len(first) != 2 || !first["a"] || !first["b"] {
		t.Fatalf("unexpected first slot select: %v", first)
	}
	both := Select(ids, 2, 2)
	if len(both) != 4 {
		t.Fatalf("unexpected second slot select: %v", both)
	}
	if none := Select(ids, 0, 2); len(none) != 0 {
		t.Fatalf("nothing should be due before the first slot: %v", none)
	}
	if single := Select(ids, 1, 1); len(single) != 4 {
		t.Fatalf("single slot should cover all accounts: %v", single)
	}
}
