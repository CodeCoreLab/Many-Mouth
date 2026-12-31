package upstream

import (
	"encoding/json"
	"testing"
)

func TestExactSessionCreditsFromGroupDetails(t *testing.T) {
	decode := func(raw string) map[string]any {
		var group map[string]any
		if err := json.Unmarshal([]byte(raw), &group); err != nil {
			t.Fatal(err)
		}
		return group
	}
	// 真实账单片段：credits_float 只有 2 位，credits_by_source 保留 5 位。
	group := decode(`{"credits_float":1.28,"usage_group_details":[{"credits_by_source":{"trae":"1.28400"}}]}`)
	if got := exactSessionCredits(group); got != 1.284 {
		t.Fatalf("exact credits = %v, want 1.284", got)
	}
	// 多条明细累加。
	group = decode(`{"usage_group_details":[{"credits_by_source":{"trae":"0.10050"}},{"credits_by_source":{"trae":"0.20025"}}]}`)
	if got := exactSessionCredits(group); got != 0.30075 {
		t.Fatalf("summed credits = %v, want 0.30075", got)
	}
	// 缺明细时返回 0，由调用方回退 credits_float。
	if got := exactSessionCredits(map[string]any{"credits_float": 0.35}); got != 0 {
		t.Fatalf("missing details = %v, want 0", got)
	}
}
