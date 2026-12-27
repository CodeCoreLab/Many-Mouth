package upstream

import (
	"context"
	"testing"
	"time"
)

func runNativeAdaptEvents(t *testing.T, convID string, evs []NativeSSEEvent) []map[string]any {
	t.Helper()
	ch := make(chan NativeSSEEvent, len(evs))
	for _, e := range evs {
		ch <- e
	}
	close(ch)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out := NativeAdapt(ctx, ch, &NativeTurn{ConversationID: convID, TaskID: "task-" + convID}, nil, NativeAdaptOptions{})
	var res []map[string]any
	for ev := range out {
		res = append(res, ev)
	}
	return res
}

func v3UsagePayloads(t *testing.T, evs []map[string]any) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, ev := range evs {
		if ev["event"] == "token_usage" {
			if d, ok := ev["data"].(map[string]any); ok {
				out = append(out, d)
			}
		}
	}
	return out
}

func v3Usage(prompt float64) NativeSSEEvent {
	return NativeSSEEvent{Event: "token_usage", Data: map[string]any{
		"usage": map[string]any{"prompt_tokens": prompt, "completion_tokens": float64(10)},
	}}
}

func TestV3CompactEventsMarkTokenUsage(t *testing.T) {
	for _, name := range []string{"compact", "compact_finish", "compact_token_usage", "generate_summary"} {
		conv := "conv-v3-signal-" + name
		evs := []NativeSSEEvent{
			{Event: name, Data: map[string]any{"compact_id": "c1", "history_id": "h1"}},
			v3Usage(110983),
			{Event: "done", Data: map[string]any{}},
		}
		u := v3UsagePayloads(t, runNativeAdaptEvents(t, conv, evs))
		if len(u) != 1 || u[0]["upstream_compaction"] != true {
			t.Fatalf("event %s should mark upstream_compaction=true, got %+v", name, u)
		}
	}
}

func TestV3ContextDemandOnlyLogsAndDoesNotMarkUsage(t *testing.T) {
	conv := "conv-v3-demand-only"
	evs := []NativeSSEEvent{
		{Event: "required_context", Data: map[string]any{"types": []any{"history"}}},
		{Event: "obtain_context", Data: map[string]any{"types": []any{"files"}}},
		v3Usage(694154),
		{Event: "done", Data: map[string]any{}},
	}
	all := runNativeAdaptEvents(t, conv, evs)
	u := v3UsagePayloads(t, all)
	if len(u) != 1 || u[0]["upstream_compaction"] == true {
		t.Fatalf("context demand should not mark compaction: %+v", u)
	}
	for _, ev := range all {
		if ev["event"] == "required_context" || ev["event"] == "obtain_context" {
			t.Fatalf("demand event leaked downstream: %+v", ev)
		}
	}
}

func TestV3CrossTurnPromptDropAndNoFalsePositiveAfterDrop(t *testing.T) {
	conv := "conv-v3-drop-turns"
	evs1 := []NativeSSEEvent{v3Usage(695784), {Event: "done", Data: map[string]any{}}}
	u1 := v3UsagePayloads(t, runNativeAdaptEvents(t, conv, evs1))
	if len(u1) != 1 || u1[0]["upstream_compaction"] == true {
		t.Fatalf("normal high baseline turn marked compacted: %+v", u1)
	}

	evs2 := []NativeSSEEvent{v3Usage(111000), {Event: "done", Data: map[string]any{}}}
	u2 := v3UsagePayloads(t, runNativeAdaptEvents(t, conv, evs2))
	if len(u2) != 1 || u2[0]["upstream_compaction"] != true {
		t.Fatalf("cross-turn drop without compact event not detected: %+v", u2)
	}

	evs3 := []NativeSSEEvent{v3Usage(112500), {Event: "done", Data: map[string]any{}}}
	u3 := v3UsagePayloads(t, runNativeAdaptEvents(t, conv, evs3))
	if len(u3) != 1 || u3[0]["upstream_compaction"] == true {
		t.Fatalf("turn after compaction baseline drop should not be flagged again: %+v", u3)
	}
}

func TestV3WithinTurnPromptDropMarksOnlyDroppedUsage(t *testing.T) {
	conv := "conv-v3-within-turn"
	evs := []NativeSSEEvent{v3Usage(690000), v3Usage(110000), {Event: "done", Data: map[string]any{}}}
	u := v3UsagePayloads(t, runNativeAdaptEvents(t, conv, evs))
	if len(u) != 2 {
		t.Fatalf("want 2 usage payloads, got %d", len(u))
	}
	if u[0]["upstream_compaction"] == true {
		t.Fatalf("first pre-compaction usage should not be marked: %+v", u[0])
	}
	if u[1]["upstream_compaction"] != true {
		t.Fatalf("dropped usage should be marked: %+v", u[1])
	}
}
