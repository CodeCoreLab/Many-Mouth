package upstream

import (
	"encoding/json"
	"log"
	"strings"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

type streamCallRecord struct {
	name           string
	args           string
	index          int
	seen           map[string]int
	streamedValues map[string]string
	streamedOrder  []string
	openKey        string
	added          bool
	streamed       string
}

func (t *Translator) ensureStreamRecord(callID, name string) *streamCallRecord {
	if callID == "" {
		return nil
	}
	t.initState()
	record := t.streamCalls[callID]
	if record == nil {
		if name == "" {
			return nil
		}
		if len(t.ToolSchemas) > 0 {
			if _, ok := t.ToolSchemas[name]; !ok {
				return nil
			}
		} else if !t.ToolsExpected {
			return nil
		}
		record = &streamCallRecord{name: name, index: t.assignIndex(callID)}
		t.streamCalls[callID] = record
	}
	if !t.openedCalls[callID] {
		t.openCall(map[string]any{"tool_call": map[string]any{"id": callID, "name": record.name}})
		if !t.openedCalls[callID] {
			return nil
		}
	}
	return record
}

func (t *Translator) openCall(data map[string]any) []model.ChatEvent {
	t.initState()
	item, _ := data["tool_call"].(map[string]any)
	if item == nil {
		item = data
	}
	callID := stringField(item, "id")
	name := stringField(item, "name")
	if callID == "" || name == "" || t.openedCalls[callID] {
		return nil
	}
	if len(t.ToolSchemas) > 0 {
		if _, ok := t.ToolSchemas[name]; !ok {
			return nil
		}
	} else if !t.ToolsExpected {
		return nil
	}
	t.openedCalls[callID] = true
	if _, ok := t.streamCalls[callID]; !ok {
		idx := t.assignIndex(callID)
		t.streamCalls[callID] = &streamCallRecord{name: name, index: idx}
	}
	idx := t.assignIndex(callID)
	return []model.ChatEvent{{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{
		Index: idx, ID: callID, Name: name,
	}}}
}

func (t *Translator) streamCallDelta(data map[string]any) {
	callID := firstString(data, "id", "call_id")
	name := stringField(data, "name")
	delta := stringField(data, "arguments_delta")
	if callID == "" {
		return
	}
	record := t.ensureStreamRecord(callID, name)
	if record == nil {
		return
	}
	if delta != "" {
		record.args += delta
	}
}

func jsonStringFragment(text string) string {
	raw, _ := json.Marshal(text)
	if len(raw) >= 2 {
		return string(raw[1 : len(raw)-1])
	}
	return ""
}

func (t *Translator) streamableField(name, key string) bool {
	schema, ok := t.ToolSchemas[name]
	if !ok {
		return false
	}
	props, _ := schema["properties"].(map[string]any)
	if props == nil {
		return false
	}
	prop, _ := props[key].(map[string]any)
	if prop == nil {
		return false
	}
	expected := prop["type"]
	if arr, ok := expected.([]any); ok {
		for _, item := range arr {
			if item != "null" {
				expected = item
				break
			}
		}
	}
	if expected != "string" {
		return false
	}
	if _, hasEnum := prop["enum"].([]any); hasEnum {
		return false
	}
	return true
}

func (t *Translator) emitArgsFragment(record *streamCallRecord, fragment string) []model.ChatEvent {
	if fragment == "" {
		return nil
	}
	record.streamed += fragment
	return []model.ChatEvent{{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{
		Index: record.index, Arguments: fragment,
	}}}
}

func paramsFieldsMap(raw any) map[string]any {
	switch v := raw.(type) {
	case map[string]any:
		return v
	case map[string]string:
		out := make(map[string]any, len(v))
		for key, value := range v {
			out[key] = value
		}
		return out
	default:
		return nil
	}
}

func paramsOrderList(data map[string]any) []string {
	raw, ok := data["params_order"]
	if !ok || raw == nil {
		return nil
	}
	switch list := raw.(type) {
	case []string:
		return list
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func (t *Translator) streamCallParams(data map[string]any) []model.ChatEvent {
	if !t.StreamToolArgs {
		return nil
	}
	callID := firstString(data, "id", "call_id")
	name := stringField(data, "name")
	fields := paramsFieldsMap(data["params"])
	if callID == "" || fields == nil {
		return nil
	}
	record := t.ensureStreamRecord(callID, name)
	if record == nil {
		return nil
	}
	name = record.name
	if _, ok := t.ToolSchemas[name]; !ok {
		return nil
	}
	if record.seen == nil {
		record.seen = map[string]int{}
		record.streamedValues = map[string]string{}
	}
	openKey := record.openKey
	// 字段顺序：优先上游 JSON 插入顺序；调度不到时先沿已经下发的字段顺序，
	// 再把剩余字段按字典序补齐，避免 map range 随机性让新字段抢在未闭合字段前。
	upstreamOrder := paramsOrderList(data)
	order := orderedKeysPresent(upstreamOrder, fields)
	seenOrder := map[string]bool{}
	for _, key := range order {
		seenOrder[key] = true
	}
	for _, key := range record.streamedOrder {
		if seenOrder[key] {
			continue
		}
		if _, ok := fields[key]; !ok {
			continue
		}
		seenOrder[key] = true
		order = append(order, key)
	}
	order = appendMissingOrderedKeys(order, fields, seenOrder)
	type grewField struct{ key, value string }
	var grew []grewField
	for _, key := range order {
		raw := fields[key]
		value, ok := raw.(string)
		if !ok {
			continue
		}
		previous, had := record.seen[key]
		record.seen[key] = len(value)
		if had && len(value) <= previous {
			continue
		}
		if _, streamed := record.streamedValues[key]; streamed && key != openKey {
			// 已闭合的字段又在变长：已下发的 JSON 无法回头追加，
			// 收尾时按最终值重发同名键覆盖（见 finishStreamedArguments）。
			continue
		}
		if !t.streamableField(name, key) {
			continue
		}
		grew = append(grew, grewField{key, value})
	}
	var out []model.ChatEvent
	// 先补当前未闭合字段的增量：同一帧里既有老字段增长又有新字段出现时，
	// 不能先闭合老字段，否则老字段后续增长只能靠收尾重发。
	initialOpen := openKey
	for _, item := range grew {
		if item.key != initialOpen || item.value == "" {
			continue
		}
		emitted := record.streamedValues[item.key]
		if !strings.HasPrefix(item.value, emitted) || len(item.value) <= len(emitted) {
			continue
		}
		record.streamedValues[item.key] = item.value
		out = append(out, t.emitArgsFragment(record, jsonStringFragment(item.value[len(emitted):]))...)
	}
	for _, item := range grew {
		key, value := item.key, item.value
		if key == initialOpen || value == "" {
			continue
		}
		if _, streamed := record.streamedValues[key]; streamed {
			continue
		}
		fragment := "{"
		if openKey != "" {
			fragment = "\""
		}
		if len(record.streamedOrder) > 0 {
			fragment += ","
		}
		encodedKey, _ := json.Marshal(key)
		fragment += string(encodedKey) + ":\""
		fragment += jsonStringFragment(value)
		record.streamedOrder = append(record.streamedOrder, key)
		record.streamedValues[key] = value
		record.openKey = key
		openKey = key
		out = append(out, t.emitArgsFragment(record, fragment)...)
	}
	return out
}

func finishArgumentKeys(parsed map[string]any, order []string) []string {
	keys := orderedKeysPresent(order, parsed)
	seen := map[string]bool{}
	for _, key := range keys {
		seen[key] = true
	}
	return appendMissingOrderedKeys(keys, parsed, seen)
}

func (t *Translator) finishStreamedArguments(record *streamCallRecord, parsed map[string]any, name string, parsedOrders ...[]string) string {
	var parsedOrder []string
	if len(parsedOrders) > 0 {
		parsedOrder = parsedOrders[0]
	}
	openKey := record.openKey
	var suffix strings.Builder
	// completed 记录已经完整出现在已下发 JSON 里的字段；其余字段（从未下发的、
	// 以及闭合后又继续增长的）在收尾时按最终值补发。重发的键名与前面重复，
	// JSON 解析按后写覆盖先写，保证最终参数完整。
	completed := map[string]bool{}
	if openKey != "" {
		emitted := record.streamedValues[openKey]
		if finalStr, ok := parsed[openKey].(string); ok && strings.HasPrefix(finalStr, emitted) {
			suffix.WriteString(jsonStringFragment(finalStr[len(emitted):]))
			completed[openKey] = true
		} else {
			// 最终参数没有以已下发内容为前缀：上游或拼装阶段少了一段，记录便于定位。
			finalLen := -1
			if finalStr, ok := parsed[openKey].(string); ok {
				finalLen = len(finalStr)
			}
			log.Printf("[trae] native v5 streamed args mismatch: tool=%s key=%s emitted_bytes=%d final_bytes=%d", name, openKey, len(emitted), finalLen)
		}
		suffix.WriteString("\"")
	}
	for key, emitted := range record.streamedValues {
		if key == openKey || completed[key] {
			continue
		}
		finalStr, ok := parsed[key].(string)
		if ok && finalStr == emitted {
			completed[key] = true
			continue
		}
		if !ok || len(finalStr) < len(emitted) {
			log.Printf("[trae] native v5 streamed args shorter than emitted: tool=%s key=%s emitted_bytes=%d final_bytes=%d", name, key, len(emitted), len(finalStr))
		}
	}
	for _, key := range finishArgumentKeys(parsed, parsedOrder) {
		if completed[key] {
			continue
		}
		value := parsed[key]
		encodedKey, _ := json.Marshal(key)
		encodedVal, _ := json.Marshal(value)
		suffix.WriteString(",")
		suffix.WriteString(string(encodedKey))
		suffix.WriteString(":")
		suffix.WriteString(string(encodedVal))
	}
	suffix.WriteString("}")
	return suffix.String()
}

func (t *Translator) streamCallDone(data map[string]any) []model.ChatEvent {
	t.initState()
	callID := firstString(data, "id", "call_id")
	record := t.streamCalls[callID]
	if record == nil {
		name := stringField(data, "name")
		if callID == "" || name == "" {
			return nil
		}
		idx := t.assignIndex(callID)
		record = &streamCallRecord{name: name, index: idx}
		t.streamCalls[callID] = record
	}
	if record.added {
		return nil
	}
	name := stringField(data, "name")
	if name == "" {
		name = record.name
	}
	arguments := stringField(data, "arguments")
	if arguments == "" {
		arguments = record.args
		if arguments == "" {
			arguments = "{}"
		}
	}
	parsedObj, parsedOrder, ok := parseOrderedJSONObject([]byte(arguments))
	if !ok || parsedObj == nil {
		t.invalidToolArguments = true
		return nil
	}
	if len(t.ToolSchemas) > 0 {
		if _, ok := t.ToolSchemas[name]; !ok {
			return nil
		}
	}
	var parsed any = parsedObj
	if schema, ok := t.ToolSchemas[name]; ok {
		normalized, err := NormalizeToolArguments(name, parsedObj, schema, t.StrictToolArgs)
		if err != nil {
			t.invalidToolArguments = true
			return nil
		}
		parsed = normalized
	}
	var out []model.ChatEvent
	if !t.openedCalls[callID] {
		out = append(out, t.openCall(map[string]any{"tool_call": map[string]any{"id": callID, "name": name}})...)
		if !t.openedCalls[callID] {
			return out
		}
	}
	if record.streamed != "" {
		parsedMap, _ := parsed.(map[string]any)
		suffix := t.finishStreamedArguments(record, parsedMap, name, parsedOrder)
		out = append(out, t.emitArgsFragment(record, suffix)...)
		arguments = record.streamed
	} else {
		raw, _ := json.Marshal(parsed)
		arguments = string(raw)
		out = append(out, model.ChatEvent{Type: model.EventToolCallDelta, ToolCall: &model.ToolCallDelta{
			Index: record.index, Arguments: arguments,
		}})
	}
	record.added = true
	record.args = arguments
	call := map[string]any{
		"id": callID, "type": "function",
		"function": map[string]any{"name": name, "arguments": arguments},
	}
	t.calls = append(t.calls, call)
	t.emittedCallIndexes[len(t.calls)-1] = true
	return out
}
