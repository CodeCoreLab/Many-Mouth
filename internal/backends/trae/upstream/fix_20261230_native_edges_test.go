package upstream

import (
	"strings"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestPendingCommitStrictBoundaries(t *testing.T) {
	backMap := map[string]string{"mcp_local_get_weather": "get_weather"}
	pending := []map[string]any{
		{"id": "call_a", "name": "mcp_local_get_weather", "arguments": `{}`},
		{"id": "call_b", "name": "mcp_local_get_weather", "arguments": `{}`},
	}
	session := &NativeSession{Pending: pending}
	u := model.Message{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "查北京和上海天气"}}}
	asst := model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{
		{ID: "call_a", Function: model.ToolFunction{Name: "get_weather"}},
		{ID: "call_b", Function: model.ToolFunction{Name: "get_weather"}},
	}}
	ta := model.Message{Role: model.RoleTool, ToolCallID: "call_a", Content: []model.ContentPart{{Type: "text", Text: "-3"}}}
	tb := model.Message{Role: model.RoleTool, ToolCallID: "call_b", Content: []model.ContentPart{{Type: "text", Text: "5"}}}
	inter := model.Message{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "插话：别查了"}}}

	if HasFollowupInstruction(session, []model.Message{u, asst, ta, tb}, backMap) {
		t.Fatal("complete pure tool results should allow commit")
	}
	if !HasFollowupInstruction(session, []model.Message{u, asst, ta}, backMap) {
		t.Fatal("missing declared pending result must block pure commit")
	}
	session.ChainSig = PendingPrefixSig([]model.Message{u, asst}, pending)
	if HasFollowupInstruction(session, []model.Message{u, asst, ta, tb}, backMap) {
		t.Fatal("matching prefix with complete results should allow commit")
	}
	if !HasFollowupInstruction(session, []model.Message{u, inter, asst, ta, tb}, backMap) {
		t.Fatal("user message inserted before pending assistant must block commit")
	}
	uEdited := model.Message{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "查天气，顺便报时间"}}}
	if !HasFollowupInstruction(session, []model.Message{uEdited, asst, ta, tb}, backMap) {
		t.Fatal("edited prefix user message must block commit")
	}
	noAnchorSession := &NativeSession{Pending: pending}
	asstNoCalls := model.Message{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "我来查"}}}
	if !HasFollowupInstruction(noAnchorSession, []model.Message{u, asstNoCalls, inter, ta, tb}, backMap) {
		t.Fatal("interjection after assistant without tool_calls must block commit")
	}
}

func TestPendingSessionBaseSigRoundTrip(t *testing.T) {
	backMap := map[string]string{"mcp_local_get_weather": "get_weather"}
	u1 := model.Message{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "查上海天气"}}}
	turn1Req := []model.Message{u1}
	pending := []map[string]any{{"id": "call_x", "name": "mcp_local_get_weather", "arguments": `{}`}}
	baseSig := PendingSessionBaseSig(turn1Req, pending)
	if !strings.HasPrefix(baseSig, "pp1:") {
		t.Fatalf("base sig must be non-empty pp1 hash, got %q", baseSig)
	}
	session := &NativeSession{Pending: pending, ChainSig: baseSig}
	// 第 2 轮客户端回传 assistant（含 content 文本，不影响签名）与 tool 结果
	turn2 := []model.Message{
		u1,
		{Role: model.RoleAssistant, Content: []model.ContentPart{{Type: "text", Text: "我来查一下"}}, ToolCalls: []model.ToolCall{{ID: "call_x", Type: "function", Function: model.ToolFunction{Name: "get_weather", Arguments: `{"city":"上海"}`}}}},
		{Role: model.RoleTool, ToolCallID: "call_x", Content: []model.ContentPart{{Type: "text", Text: "14度"}}},
	}
	if HasFollowupInstruction(session, turn2, backMap) {
		t.Fatal("round-trip base sig should match normal turn 2 commit")
	}
	uEdited := model.Message{Role: model.RoleUser, Content: []model.ContentPart{{Type: "text", Text: "查上海天气，补充口令 PLUM"}}}
	turn2Edited := append([]model.Message{uEdited}, turn2[1:]...)
	if !HasFollowupInstruction(session, turn2Edited, backMap) {
		t.Fatal("round-trip base sig must detect prefix user edit")
	}
}

func TestTruncateNativeBlocksPreservesInterjection(t *testing.T) {
	big := strings.Repeat("log line ", 800)
	blocks := []string{
		"[user]\n初始问题",
		"[assistant]\n好的",
		"[user]\n千万记住插话口令 PINEAPPLE_123",
		"[tool result for c1]\n" + big,
		"[tool result for c2]\n" + big,
	}
	out := truncateNativeBlocks(blocks, 3000)
	if !strings.Contains(out, "PINEAPPLE_123") {
		t.Fatalf("interjection lost during truncation: %s", out)
	}
	if len([]rune(out)) > 3200 {
		t.Fatalf("truncated output exceeds budget: len=%d", len([]rune(out)))
	}
}

func TestNativeToolsNoneAndInternalBackMapClean(t *testing.T) {
	entries, backMap := NativeToolsForRequest(nil, &model.ToolChoice{Mode: "none"}, false, true)
	if len(entries) != 0 || len(backMap) != 0 {
		t.Fatalf("none mode still injected tools: entries=%v backMap=%v", entries, backMap)
	}
	_, backMap = NativeToolsForRequest([]model.Tool{{Type: "function", Function: model.ToolFunctionDefinition{Name: "Bash"}}}, nil, false, true)
	for _, v := range backMap {
		if v == ViewImageName || v == ReadToolResultName {
			t.Fatalf("internal tool %q leaked into backMap values", v)
		}
	}
	if NativeIsClientTool("mcp_local_read_tool_result", "{}", backMap, nil) {
		t.Fatal("internal read_tool_result reported as client tool")
	}
}

func TestNativeClientCallPrefersRawMcpLocalName(t *testing.T) {
	backMap := map[string]string{
		"mcp_local_mcp_local_Read": "mcp_local_Read",
		"mcp_local_Read":           "Read",
	}
	got, _ := NativeClientCall("run_mcp", `{"tool_name":"mcp_local_Read","args":{"path":"/tmp/a"}}`, backMap)
	if got != "mcp_local_Read" {
		t.Fatalf("run_mcp mcp_local_Read mapped to %q, want mcp_local_Read", got)
	}
	got2, _ := NativeClientCall("run_mcp", `{"tool_name":"mcp_local_Read","args":{}}`, map[string]string{"mcp_local_Read": "Read"})
	if got2 != "Read" {
		t.Fatalf("fallback mapping broken: got %q", got2)
	}
}

func TestMultiToolParallelExpandedDistinctIDs(t *testing.T) {
	tr := &Translator{ToolSchemas: map[string]map[string]any{"fa": {"type": "object"}, "fb": {"type": "object"}}}
	evs := tr.addExpanded("multi_tool_use.parallel", map[string]any{"tool_uses": []any{
		map[string]any{"recipient_name": "functions.fa", "parameters": map[string]any{"x": 1}},
		map[string]any{"recipient_name": "functions.fb", "parameters": map[string]any{"y": 2}},
	}}, "call_outer")
	ids := map[string]bool{}
	for _, ev := range evs {
		if ev.ToolCall != nil && ev.ToolCall.ID != "" {
			ids[ev.ToolCall.ID] = true
		}
	}
	if len(ids) != 2 {
		t.Fatalf("expected 2 distinct tool call IDs, got %v (events=%+v)", ids, evs)
	}
}
