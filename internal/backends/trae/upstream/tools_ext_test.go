package upstream

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestScanDSMLNested(t *testing.T) {
	text := `<｜｜DSML｜｜ calls><｜｜DSML｜｜ invoke name="Read"><｜｜DSML｜｜ parameter name="file_path" string="true">a.txt</｜｜DSML｜｜ parameter></｜｜DSML｜｜ invoke></｜｜DSML｜｜ calls>`
	visible, calls, tail, truncated := scanDSML(text, true)
	if strings.TrimSpace(visible) != "" || tail != "" || truncated {
		t.Fatalf("unexpected scan result visible=%q tail=%q truncated=%v", visible, tail, truncated)
	}
	if len(calls) != 1 || calls[0].Name != "Read" {
		t.Fatalf("unexpected calls: %+v", calls)
	}
	if got := calls[0].Arguments["file_path"]; got != "a.txt" {
		t.Fatalf("file_path = %v, want a.txt", got)
	}
}

func TestExtractNativeToolCallFormats(t *testing.T) {
	cases := []struct {
		name string
		text string
	}{
		{"tool_call_json", `<tool_call>{"name":"Bash","arguments":{"command":"ls"}}</tool_call>`},
		{"doubao", `<|FunctionCallBegin|>[{"function":{"name":"Read","arguments":"{\"path\":\"x\"}"}}]<|FunctionCallEnd|>`},
		{"xml", `<tool_call><function=Read><parameter=path>a.txt</parameter></function></tool_call>`},
		{"legacy", `[client tool call] id=c1 name=Read arguments={"path":"x"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := NewToolBlockFilter(true)
			visible, calls := f.Feed(tc.text, true)
			if strings.TrimSpace(visible) != "" {
				t.Fatalf("visible = %q", visible)
			}
			if len(calls) != 1 {
				t.Fatalf("calls = %+v", calls)
			}
		})
	}
}

func TestRecoverFencedJSONCalls(t *testing.T) {
	schemas := map[string]map[string]any{
		"Read": {"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []any{"path"}},
	}
	text := "我来读取\n```json\n{\"path\":\"a.txt\"}\n```"
	clean, calls, suspicious := RecoverFencedJSONCalls(text, schemas)
	if suspicious || len(calls) != 1 || calls[0].Name != "Read" {
		t.Fatalf("clean=%q calls=%+v suspicious=%v", clean, calls, suspicious)
	}
	if clean != "我来读取" {
		t.Fatalf("clean = %q", clean)
	}
}

func TestMarkdownCodeRegionsAreNotToolCalls(t *testing.T) {
	cases := []struct {
		name string
		text string
	}{
		{
			name: "inline backtick",
			text: "模型只输出 `<tool_call><function=...><parameter=...>` 这种块，然后继续正文。",
		},
		{
			name: "inline trae marker",
			text: "旧协议使用 `<trae_mouth_tool_call>{...}</trae_mouth_tool_call>` 标记。",
		},
		{
			name: "fenced json block",
			text: "示例：\n```xml\n<tool_call><function=Read><parameter=path>a.txt</parameter></function></tool_call>\n```\n后面的正文。",
		},
		{
			name: "fenced tilde block",
			text: "示例：\n~~~\n<tool_call>{\"name\":\"Read\"}</tool_call>\n~~~\n后面的正文。",
		},
		{
			name: "inline dsml",
			text: "DSML `<｜DSML｜ invoke name=\"Read\">` 示例。",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := &Translator{
				ToolsExpected:      true,
				ReasoningAsContent: true,
				StrictToolArgs:     true,
				ToolSchemas: map[string]map[string]any{
					"Read": {"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []any{"path"}},
				},
			}
			var text strings.Builder
			for _, ev := range tr.FeedEvent("text_delta", map[string]any{"delta": tc.text}) {
				if ev.Type == model.EventTextDelta {
					text.WriteString(ev.Text)
				}
				if ev.Type == model.EventToolCallDelta {
					t.Fatalf("markdown code misdetected as tool call: %+v", ev.ToolCall)
				}
			}
			var finish *model.ChatEvent
			for _, ev := range tr.FeedEvent("done", map[string]any{"finish_reason": "stop"}) {
				if ev.Type == model.EventTextDelta {
					text.WriteString(ev.Text)
				}
				if ev.Type == model.EventError {
					t.Fatalf("unexpected error: %+v", ev.Err)
				}
				if ev.Type == model.EventFinish {
					copied := ev
					finish = &copied
				}
			}
			if text.String() != tc.text {
				t.Fatalf("text = %q, want %q", text.String(), tc.text)
			}
			if finish == nil || finish.FinishReason != "stop" || finish.Truncated {
				t.Fatalf("finish = %+v, want stop/not truncated", finish)
			}
		})
	}
}

func TestMarkdownCodeRegionsStreamingChunks(t *testing.T) {
	chunks := []string{"模型只输出 `", "<tool_call>", "<function=...>", "` 这种块，", "然后继续正文。"}
	tr := &Translator{
		ToolsExpected:      true,
		ReasoningAsContent: true,
		ToolSchemas: map[string]map[string]any{
			"Read": {"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []any{"path"}},
		},
	}
	var text strings.Builder
	for _, chunk := range chunks {
		for _, ev := range tr.FeedEvent("text_delta", map[string]any{"delta": chunk}) {
			if ev.Type == model.EventTextDelta {
				text.WriteString(ev.Text)
			}
		}
	}
	var finish *model.ChatEvent
	for _, ev := range tr.FeedEvent("done", map[string]any{"finish_reason": "stop"}) {
		if ev.Type == model.EventTextDelta {
			text.WriteString(ev.Text)
		}
		if ev.Type == model.EventFinish {
			copied := ev
			finish = &copied
		}
	}
	want := strings.Join(chunks, "")
	if text.String() != want {
		t.Fatalf("text = %q, want %q", text.String(), want)
	}
	if finish == nil || finish.FinishReason != "stop" || finish.Truncated {
		t.Fatalf("finish = %+v, want stop/not truncated", finish)
	}
}

func TestToolCallOutsideMarkdownCodeStillWorks(t *testing.T) {
	tr := &Translator{
		ToolsExpected:  true,
		StrictToolArgs: true,
		ToolSchemas: map[string]map[string]any{
			"Read": {"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []any{"path"}},
		},
	}
	var found bool
	var text strings.Builder
	events := tr.FeedEvent("text_delta", map[string]any{"delta": "示例 `<tool_call>` 只是说明。\n真正调用：<tool_call>{\"name\":\"Read\",\"arguments\":{\"path\":\"a.txt\"}}</tool_call>"})
	events = append(events, tr.FeedEvent("done", map[string]any{})...)
	for _, ev := range events {
		if ev.Type == model.EventTextDelta {
			text.WriteString(ev.Text)
		}
		if ev.Type == model.EventToolCallDelta && ev.ToolCall != nil && ev.ToolCall.Name == "Read" {
			found = true
		}
	}
	if !found {
		t.Fatalf("real tool call outside code was missed, text=%q", text.String())
	}
	if !strings.Contains(text.String(), "示例 `<tool_call>` 只是说明。") {
		t.Fatalf("text = %q", text.String())
	}
}

func TestTranslatorToolCallFromReasoning(t *testing.T) {
	tr := &Translator{
		ToolsExpected:      true,
		ReasoningAsContent: true,
		StrictToolArgs:     true,
		StreamToolArgs:     true,
		ToolSchemas: map[string]map[string]any{
			"Read": {"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []any{"path"}},
		},
	}
	tr.FeedEvent("reasoning_delta", map[string]any{"delta": `<tool_call>{"name":"Read","arguments":{"path":"a.txt"}}</tool_call>`})
	evs := tr.FeedEvent("done", map[string]any{"finish_reason": "stop"})
	foundTool := false
	finish := ""
	for _, ev := range evs {
		if ev.Type == model.EventToolCallDelta && ev.ToolCall != nil && ev.ToolCall.Name == "Read" {
			foundTool = true
		}
		if ev.Type == model.EventFinish {
			finish = ev.FinishReason
		}
	}
	if !foundTool || finish != "tool_calls" {
		t.Fatalf("evs=%+v", evs)
	}
}

func TestTranslatorStrictToolArgsNormalizes(t *testing.T) {
	tr := &Translator{
		ToolsExpected:  true,
		StrictToolArgs: true,
		ToolSchemas: map[string]map[string]any{
			"Count": {"type": "object", "properties": map[string]any{"n": map[string]any{"type": "integer"}}},
		},
	}
	evs := tr.FeedEvent("text_delta", map[string]any{"delta": `<tool_call>{"name":"Count","arguments":{"n":"5"}}</tool_call>`})
	evs = append(evs, tr.FeedEvent("done", map[string]any{})...)
	for _, ev := range evs {
		if ev.Type == model.EventToolCallDelta && ev.ToolCall != nil && ev.ToolCall.Name == "Count" {
			var args map[string]any
			if err := json.Unmarshal([]byte(ev.ToolCall.Arguments), &args); err != nil {
				t.Fatalf("invalid args %q: %v", ev.ToolCall.Arguments, err)
			}
			if args["n"] != float64(5) {
				t.Fatalf("n = %#v", args["n"])
			}
			return
		}
	}
	t.Fatalf("tool call not found: %+v", evs)
}

func TestIncrementalParamsWriter(t *testing.T) {
	w := NewIncrementalParamsWriter()
	fragments := []string{}
	fragments = append(fragments, w.Apply(map[string]any{"path": "src"})...)
	fragments = append(fragments, w.Apply(map[string]any{"path": "/app.py", "score": 98})...)
	fragments = append(fragments, w.Finish()...)
	text := strings.Join(fragments, "")
	var parsed map[string]any
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		t.Fatalf("invalid json %q: %v", text, err)
	}
	if parsed["path"] != "src/app.py" || parsed["score"] != float64(98) {
		t.Fatalf("parsed = %#v text=%s", parsed, text)
	}
}
