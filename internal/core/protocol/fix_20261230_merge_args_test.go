package protocol

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestResponsesStreamFragmentedScalarArgs(t *testing.T) {
	cases := [][]string{
		{`{"service":"node`, `-a`, `","incident_id":"INC-`, `48271`, `"}`},
		{`{"enabled":`, `true`, `,"port":`, `8080`, `}`},
		{`{"tag":`, `"INC-48271"`, `,"flag":`, `false`, `}`},
		{`{"`, `nested":`, `{"`, `k":`, `"v"`, `}}`},
	}
	for _, frags := range cases {
		enc := NewResponsesStreamEncoder(Options{Model: "m"})
		var raw []byte
		write := func(ev model.ChatEvent) {
			b, err := enc.Encode(ev)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			raw = append(raw, b...)
		}
		write(model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 0, ID: "call_1", Name: "fn"}})
		var deltaJoined strings.Builder
		for _, f := range frags {
			write(model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{Index: 0, Arguments: f}})
		}
		write(model.ChatEvent{Type: model.EventToolCallDone, ToolCall: &model.ToolCallDelta{Index: 0, Done: true}})
		write(model.ChatEvent{Type: model.EventFinish, FinishReason: "tool_calls"})
		tail, err := enc.Finish()
		if err != nil {
			t.Fatalf("finish: %v", err)
		}
		raw = append(raw, tail...)
		items := parseSSE(t, raw)
		want := strings.Join(frags, "")
		var doneArgs, itemArgs, completedArgs string
		for _, it := range items {
			switch it.event {
			case "response.function_call_arguments.delta":
				deltaJoined.WriteString(it.data["delta"].(string))
			case "response.function_call_arguments.done":
				doneArgs = it.data["arguments"].(string)
			case "response.output_item.done":
				item := it.data["item"].(map[string]any)
				if item["type"] == "function_call" {
					itemArgs = item["arguments"].(string)
				}
			case "response.completed":
				resp := it.data["response"].(map[string]any)
				for _, o := range resp["output"].([]any) {
					m := o.(map[string]any)
					if m["type"] == "function_call" {
						completedArgs = m["arguments"].(string)
					}
				}
			}
		}
		if deltaJoined.String() != want || doneArgs != want || itemArgs != want || completedArgs != want {
			t.Fatalf("args mismatch for %q: delta=%q done=%q item=%q completed=%q", want, deltaJoined.String(), doneArgs, itemArgs, completedArgs)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(doneArgs), &parsed); err != nil {
			t.Fatalf("done args not valid JSON %q: %v", doneArgs, err)
		}
	}
}
