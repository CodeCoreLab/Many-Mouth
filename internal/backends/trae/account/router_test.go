package account

import (
	"reflect"
	"testing"
)

func idsOf(records []AccountRecord) []string {
	out := make([]string, 0, len(records))
	for _, rec := range records {
		out = append(out, rec.ID)
	}
	return out
}

func TestFilterCandidatesStatusAndCooldown(t *testing.T) {
	now := int64(1000)
	records := []AccountRecord{
		{ID: "a1", Status: StatusActive, ModelRequestsEnabled: true},
		{ID: "a2", Status: StatusActive, ModelRequestsEnabled: false},
		{ID: "a3", Status: StatusCooldown, CooldownUntil: 999, ModelRequestsEnabled: true},
		{ID: "a4", Status: StatusCooldown, CooldownUntil: 1001, ModelRequestsEnabled: true},
		{ID: "a5", Status: StatusCooldown, CooldownUntil: 999, ModelRequestsEnabled: false},
		{ID: "a6", Status: StatusDisabled, ModelRequestsEnabled: true},
		{ID: "a7", Status: StatusRelogin, ModelRequestsEnabled: true},
	}
	got, reactivated := FilterCandidates(records, nil, nil, now)
	if want := []string{"a1", "a3"}; !reflect.DeepEqual(idsOf(got), want) {
		t.Fatalf("candidates = %v, want %v", idsOf(got), want)
	}
	if want := []string{"a3", "a5"}; !reflect.DeepEqual(reactivated, want) {
		t.Fatalf("reactivated = %v, want %v", reactivated, want)
	}
}

func TestFilterCandidatesAllowedAndExcluded(t *testing.T) {
	records := []AccountRecord{
		{ID: "a1", Status: StatusActive, ModelRequestsEnabled: true},
		{ID: "a2", Status: StatusActive, ModelRequestsEnabled: true},
		{ID: "a3", Status: StatusActive, ModelRequestsEnabled: true},
	}
	allowed := map[string]struct{}{"a1": {}, "a2": {}}
	excluded := map[string]struct{}{"a2": {}}
	got, _ := FilterCandidates(records, allowed, excluded, 1000)
	if want := []string{"a1"}; !reflect.DeepEqual(idsOf(got), want) {
		t.Fatalf("candidates = %v, want %v", idsOf(got), want)
	}
	// 空白名单（非 nil）表示池内没有账号，不回落全部账号。
	got, _ = FilterCandidates(records, map[string]struct{}{}, nil, 1000)
	if len(got) != 0 {
		t.Fatalf("empty whitelist should yield no candidate, got %v", idsOf(got))
	}
}

func TestSelectIndexLeastLoadedWithRotation(t *testing.T) {
	records := []AccountRecord{
		{ID: "a", ConcurrencyLimit: 1},
		{ID: "b", ConcurrencyLimit: 1},
		{ID: "c", ConcurrencyLimit: 1},
	}
	inflight := map[string]int{"a": 0, "b": 1, "c": 0}
	if idx := selectIndex(records, inflight, 1, 0); idx != 0 {
		t.Fatalf("cursor 0: idx = %d, want 0", idx)
	}
	// 从 b 开始：b 已满跳过，c 空闲选中。
	if idx := selectIndex(records, inflight, 1, 1); idx != 2 {
		t.Fatalf("cursor 1: idx = %d, want 2", idx)
	}
}

func TestSelectIndexAllFullFallbackToLeastLoaded(t *testing.T) {
	records := []AccountRecord{
		{ID: "a", ConcurrencyLimit: 1},
		{ID: "b", ConcurrencyLimit: 1},
		{ID: "c", ConcurrencyLimit: 1},
	}
	inflight := map[string]int{"a": 2, "b": 1, "c": 3}
	if idx := selectIndex(records, inflight, 1, 0); idx != 1 {
		t.Fatalf("idx = %d, want 1 (least loaded)", idx)
	}
}

func TestSelectIndexUsesDefaultConcurrency(t *testing.T) {
	records := []AccountRecord{
		{ID: "a", ConcurrencyLimit: 0},
		{ID: "b", ConcurrencyLimit: 0},
	}
	inflight := map[string]int{"a": 2, "b": 1}
	// 默认容量 2：a 已满，应选 b。
	if idx := selectIndex(records, inflight, 2, 0); idx != 1 {
		t.Fatalf("idx = %d, want 1", idx)
	}
	if idx := selectIndex(nil, inflight, 2, 0); idx != -1 {
		t.Fatalf("empty candidates idx = %d, want -1", idx)
	}
}

func TestSelectIndexEmpty(t *testing.T) {
	if idx := selectIndex(nil, nil, 3, 0); idx != -1 {
		t.Fatalf("idx = %d, want -1", idx)
	}
}
