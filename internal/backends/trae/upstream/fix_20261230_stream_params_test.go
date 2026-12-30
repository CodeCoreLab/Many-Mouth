package upstream

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func streamParamsTestTranslator() *Translator {
	return &Translator{
		StreamToolArgs: true,
		ToolsExpected:  true,
		ToolSchemas: map[string]map[string]any{
			"write": {
				"type": "object",
				"properties": map[string]any{
					"file_path": map[string]any{"type": "string"},
					"content":   map[string]any{"type": "string"},
					"notes":     map[string]any{"type": "string"},
				},
			},
		},
	}
}

func streamParamsArgs(out ...[]model.ChatEvent) string {
	var sb strings.Builder
	for _, evs := range out {
		for _, ev := range evs {
			if ev.ToolCall != nil {
				sb.WriteString(ev.ToolCall.Arguments)
			}
		}
	}
	return sb.String()
}

func decodeStreamParamsArgs(t *testing.T, raw string) map[string]any {
	t.Helper()
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatalf("invalid arguments JSON: %v raw=%s", err, raw)
	}
	return parsed
}

// 上游字段交错增长：content 写到一半时插进 file_path，随后 content 继续变长。
// 修复前已闭合的 content 后续增长被丢弃，最终只写入前半段。
func TestStreamCallParamsInterleavedGrowthKeepsFullContent(t *testing.T) {
	tr := streamParamsTestTranslator()
	part1 := strings.Repeat("A", 150)
	fullContent := part1 + strings.Repeat("B", 150)
	path := "E:/WorkSpace/test.txt"
	order := []any{"content", "file_path"}

	out1 := tr.streamCallParams(map[string]any{
		"id": "call_1", "name": "write",
		"params":       map[string]any{"content": part1},
		"params_order": order,
	})
	out2 := tr.streamCallParams(map[string]any{
		"id": "call_1", "name": "write",
		"params":       map[string]any{"content": part1, "file_path": path},
		"params_order": order,
	})
	out3 := tr.streamCallParams(map[string]any{
		"id": "call_1", "name": "write",
		"params":       map[string]any{"content": fullContent, "file_path": path},
		"params_order": order,
	})
	finalRaw, _ := json.Marshal(map[string]any{"content": fullContent, "file_path": path})
	out4 := tr.streamCallDone(map[string]any{
		"id": "call_1", "name": "write", "arguments": string(finalRaw),
	})

	parsed := decodeStreamParamsArgs(t, streamParamsArgs(out1, out2, out3, out4))
	if got := stringField(parsed, "content"); got != fullContent {
		t.Fatalf("content truncated: got len=%d want len=%d", len(got), len(fullContent))
	}
	if got := stringField(parsed, "file_path"); got != path {
		t.Fatalf("file_path = %q want %q", got, path)
	}
}

// 上游 params_order 中途换序，且旧字段同一帧继续增长。
func TestStreamCallParamsOrderSwapKeepsFullContent(t *testing.T) {
	tr := streamParamsTestTranslator()
	part1 := strings.Repeat("A", 150)
	fullContent := part1 + strings.Repeat("B", 150)
	path := "E:/WorkSpace/test.txt"

	out1 := tr.streamCallParams(map[string]any{
		"id": "call_1", "name": "write",
		"params":       map[string]any{"content": part1},
		"params_order": []any{"content", "file_path"},
	})
	out2 := tr.streamCallParams(map[string]any{
		"id": "call_1", "name": "write",
		"params":       map[string]any{"content": fullContent, "file_path": path},
		"params_order": []any{"file_path", "content"},
	})
	finalRaw, _ := json.Marshal(map[string]any{"content": fullContent, "file_path": path})
	out3 := tr.streamCallDone(map[string]any{
		"id": "call_1", "name": "write", "arguments": string(finalRaw),
	})

	parsed := decodeStreamParamsArgs(t, streamParamsArgs(out1, out2, out3))
	if got := stringField(parsed, "content"); got != fullContent {
		t.Fatalf("content truncated: got len=%d want len=%d", len(got), len(fullContent))
	}
}

// 顺序增长（先写完一个字段再出现下一个）应保持原有流式形态，不产生重复键。
func TestStreamCallParamsSequentialGrowthControl(t *testing.T) {
	tr := streamParamsTestTranslator()
	part1 := strings.Repeat("A", 150)
	fullContent := part1 + strings.Repeat("B", 150)
	path := "E:/WorkSpace/test.txt"
	order := []any{"content", "file_path"}

	out1 := tr.streamCallParams(map[string]any{
		"id": "call_1", "name": "write",
		"params":       map[string]any{"content": part1},
		"params_order": order,
	})
	out2 := tr.streamCallParams(map[string]any{
		"id": "call_1", "name": "write",
		"params":       map[string]any{"content": fullContent},
		"params_order": order,
	})
	out3 := tr.streamCallParams(map[string]any{
		"id": "call_1", "name": "write",
		"params":       map[string]any{"content": fullContent, "file_path": path},
		"params_order": order,
	})
	finalRaw, _ := json.Marshal(map[string]any{"content": fullContent, "file_path": path})
	out4 := tr.streamCallDone(map[string]any{
		"id": "call_1", "name": "write", "arguments": string(finalRaw),
	})

	got := streamParamsArgs(out1, out2, out3, out4)
	parsed := decodeStreamParamsArgs(t, got)
	if stringField(parsed, "content") != fullContent || stringField(parsed, "file_path") != path {
		t.Fatalf("sequential growth corrupted: %s", got)
	}
	if strings.Count(got, `"content":`) != 1 || strings.Count(got, `"file_path":`) != 1 {
		t.Fatalf("sequential growth should not re-emit keys: %s", got)
	}
}

// 三个字段交替增长时，每个字段最终都完整。
func TestStreamCallParamsAlternatingFieldsComplete(t *testing.T) {
	tr := streamParamsTestTranslator()
	contentA := strings.Repeat("A", 100)
	contentB := contentA + strings.Repeat("B", 100)
	notesA := strings.Repeat("N", 80)
	notesB := notesA + strings.Repeat("M", 80)
	path := "E:/WorkSpace/alt.txt"
	order := []any{"content", "notes", "file_path"}

	var outs [][]model.ChatEvent
	outs = append(outs, tr.streamCallParams(map[string]any{
		"id": "c", "name": "write",
		"params": map[string]any{"content": contentA}, "params_order": order,
	}))
	outs = append(outs, tr.streamCallParams(map[string]any{
		"id": "c", "name": "write",
		"params": map[string]any{"content": contentA, "notes": notesA}, "params_order": order,
	}))
	outs = append(outs, tr.streamCallParams(map[string]any{
		"id": "c", "name": "write",
		"params": map[string]any{"content": contentB, "notes": notesA}, "params_order": order,
	}))
	outs = append(outs, tr.streamCallParams(map[string]any{
		"id": "c", "name": "write",
		"params": map[string]any{"content": contentB, "notes": notesB, "file_path": path}, "params_order": order,
	}))
	finalRaw, _ := json.Marshal(map[string]any{"content": contentB, "notes": notesB, "file_path": path})
	outs = append(outs, tr.streamCallDone(map[string]any{
		"id": "c", "name": "write", "arguments": string(finalRaw),
	}))

	parsed := decodeStreamParamsArgs(t, streamParamsArgs(outs...))
	if stringField(parsed, "content") != contentB {
		t.Fatalf("content len=%d want %d", len(stringField(parsed, "content")), len(contentB))
	}
	if stringField(parsed, "notes") != notesB {
		t.Fatalf("notes len=%d want %d", len(stringField(parsed, "notes")), len(notesB))
	}
	if stringField(parsed, "file_path") != path {
		t.Fatalf("file_path = %q want %q", stringField(parsed, "file_path"), path)
	}
}
