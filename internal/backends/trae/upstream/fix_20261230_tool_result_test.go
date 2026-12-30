package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestMergeFragmentPartialJSONObjects(t *testing.T) {
	fragments := []string{
		`{}`,
		`{"file_path":"D:\\wo"}`,
		`{"file_path":"rk\\hello.txt"}`,
		`{"content":"hello,"}`,
		`{"content":" world\n"}`,
	}
	merged := ""
	for _, fragment := range fragments {
		merged = mergeFragment(merged, fragment)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(merged), &parsed); err != nil {
		t.Fatalf("merged arguments not JSON: %v (%q)", err, merged)
	}
	if got := stringField(parsed, "file_path"); got != `D:\work\hello.txt` {
		t.Fatalf("file_path = %q, want D:\\work\\hello.txt (merged=%q)", got, merged)
	}
	if got := stringField(parsed, "content"); got != "hello, world\n" {
		t.Fatalf("content = %q, merged=%q", got, merged)
	}
}

func TestMergeFragmentSnapshotAndRawDelta(t *testing.T) {
	if got := mergeFragment(`{"a":"1"}`, `{"a":"12"}`); got != `{"a":"12"}` {
		t.Fatalf("snapshot prefix = %q", got)
	}
	if got := mergeFragment("abc", "def"); got != "abcdef" {
		t.Fatalf("raw delta = %q", got)
	}
}

func TestToolResultConflictNotAccountFault(t *testing.T) {
	msg := "tool result conflicts with source or duplicates a result"
	if ErrorIsAccountFault("5300001", msg) {
		t.Fatal("5300001 must not be account fault")
	}
	if ErrorIsAccountFault("", msg) {
		t.Fatal("conflict marker must not be account fault")
	}
	err := V5RaiseError(map[string]any{"code": "5300001", "message": msg})
	var na *NativeUnavailable
	if !errors.As(err, &na) {
		t.Fatalf("V5RaiseError(5300001) = %T %v, want *NativeUnavailable fallback", err, err)
	}
}

func TestNativeAdaptToolResultConflictRequestSide(t *testing.T) {
	events := make(chan NativeSSEEvent, 1)
	events <- NativeSSEEvent{Event: "error", Data: map[string]any{
		"code":    "5300001",
		"message": "tool result conflicts with source or duplicates a result",
	}}
	close(events)
	out := NativeAdapt(context.Background(), events, &NativeTurn{ConversationID: "c1"}, nil, NativeAdaptOptions{})
	var got map[string]any
	for ev := range out {
		if ev["event"] == "error" {
			got, _ = ev["data"].(map[string]any)
		}
	}
	if got == nil {
		t.Fatal("expected error event")
	}
	if fallback, _ := got["fallback"].(bool); !fallback {
		t.Fatalf("want fallback=true, got %#v", got)
	}
	if _, ok := got["account_fault"]; ok {
		t.Fatalf("request-side conflict must not mark account_fault: %#v", got)
	}
}

func TestStreamCallDoneCompleteArgumentsWhenStreamingDisabled(t *testing.T) {
	full := strings.Repeat("A", 150) + strings.Repeat("B", 150)
	path := "E:/WorkSpace/test.txt"
	tr := &Translator{
		StreamToolArgs: false,
		ToolsExpected:  true,
		ToolSchemas: map[string]map[string]any{
			"write": {"type": "object", "properties": map[string]any{
				"file_path": map[string]any{"type": "string"},
				"content":   map[string]any{"type": "string"},
			}},
		},
	}
	if ev := tr.streamCallParams(map[string]any{"id": "call_1", "name": "write", "params": map[string]any{"content": full[:150]}, "params_order": []any{"content"}}); len(ev) != 0 {
		t.Fatalf("streamCallParams must be no-op when StreamToolArgs=false: %+v", ev)
	}
	raw, _ := json.Marshal(map[string]any{"content": full, "file_path": path})
	evs := tr.streamCallDone(map[string]any{"id": "call_1", "name": "write", "arguments": string(raw)})
	var args strings.Builder
	for _, ev := range evs {
		if ev.ToolCall != nil {
			args.WriteString(ev.ToolCall.Arguments)
		}
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(args.String()), &parsed); err != nil {
		t.Fatalf("invalid arguments JSON: %v (%q)", err, args.String())
	}
	if parsed["content"] != full || parsed["file_path"] != path {
		t.Fatalf("arguments truncated: content len=%d want %d", len(stringField(parsed, "content")), len(full))
	}
}
