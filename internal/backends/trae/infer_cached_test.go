package trae

import "testing"

const (
	testInferCost = 0.06
	testInferA    = 1021.1043
	testInferB    = 28.1149
	testInferC    = 153.8664
)

func TestInferCachedFromCreditsMatchesProbe(t *testing.T) {
	cases := []struct {
		name       string
		prompt     int
		completion int
		credits    float64
		wantCached int
	}{
		// 2026-12-31 本地实测三笔账单，用 5 位小数积分反推的命中量。
		{"fixed prefix hit", 10559, 56, 0.35080, 4979},
		{"repeat prompt hit", 10559, 30, 0.03160, 10332},
		{"share prefix hit", 6554, 53, 0.02960, 6251},
	}
	for _, tc := range cases {
		got, ok := inferCachedFromCredits(testInferCost, testInferA, testInferB, testInferC, []int{tc.prompt}, []int{tc.completion}, tc.credits)
		if !ok || len(got) != 1 {
			t.Fatalf("%s: ok=%v got=%v", tc.name, ok, got)
		}
		if diff := got[0] - tc.wantCached; diff < -2 || diff > 2 {
			t.Fatalf("%s: cached=%d, want ~%d", tc.name, got[0], tc.wantCached)
		}
	}
}

func TestInferCachedFromCreditsClampsAndRejects(t *testing.T) {
	// 积分不低于全未命中价（0.006219）：没有缓存折扣，命中量为 0。
	got, ok := inferCachedFromCredits(testInferCost, testInferA, testInferB, testInferC, []int{100}, []int{10}, 1)
	if !ok || len(got) != 1 || got[0] != 0 {
		t.Fatalf("no discount: ok=%v got=%v, want 0", ok, got)
	}
	// 积分极低：命中占比超过 1，按满命中截断。
	got, ok = inferCachedFromCredits(testInferCost, testInferA, testInferB, testInferC, []int{100}, []int{10}, 0.0001)
	if !ok || len(got) != 1 || got[0] != 100 {
		t.Fatalf("full hit: ok=%v got=%v, want 100", ok, got)
	}
	// 缺价格或系数异常时不反推。
	if _, ok := inferCachedFromCredits(0, testInferA, testInferB, testInferC, []int{100}, nil, 0.1); ok {
		t.Fatal("cost=0 must not infer")
	}
	if _, ok := inferCachedFromCredits(testInferCost, 20, 30, 100, []int{100}, nil, 0.1); ok {
		t.Fatal("b>=a must not infer")
	}
}

func TestInferCachedFromCreditsSplitsMultiRound(t *testing.T) {
	// 两轮合并结算：同会话只用同一个命中占比，分摊到每轮各自的 prompt。
	got, ok := inferCachedFromCredits(testInferCost, testInferA, testInferB, testInferC,
		[]int{10559, 10559}, []int{56, 30}, 0.35080+0.03160)
	if !ok || len(got) != 2 {
		t.Fatalf("ok=%v got=%v", ok, got)
	}
	for _, n := range got {
		if diff := n - 7655; diff < -2 || diff > 2 {
			t.Fatalf("multi-round cached=%v, want ~7655", got)
		}
	}
}
