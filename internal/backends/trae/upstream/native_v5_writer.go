package upstream

import (
	"encoding/json"
	"strings"
)

// IncrementalParamsWriter 把 V5 结构化 params 增量拼成合法 JSON 字符串增量，
// 参考 native_v5.py IncrementalParamsWriter。
type IncrementalParamsWriter struct {
	root    *paramNode
	stack   []*paramNode
	pending []string
	textBuf strings.Builder
	broken  bool
	opened  bool
}

type paramNode struct {
	kind     string
	children map[string]*paramNode
	order    []string
	items    []*paramNode
	emitted  int
	value    any
	opened   bool
	emittedS bool
}

func newParamNode(value any) *paramNode {
	switch value.(type) {
	case map[string]any:
		return &paramNode{kind: "obj", children: map[string]*paramNode{}}
	case []any:
		return &paramNode{kind: "arr"}
	case string:
		return &paramNode{kind: "str"}
	default:
		return &paramNode{kind: "scalar", value: value}
	}
}

func NewIncrementalParamsWriter() *IncrementalParamsWriter {
	return &IncrementalParamsWriter{root: &paramNode{kind: "obj", children: map[string]*paramNode{}}}
}

func (w *IncrementalParamsWriter) Text() string {
	if w.pending != nil && len(w.pending) > 0 {
		// pending 尚未被调用方取走时，不包含在已发文本里
	}
	return w.textBuf.String()
}

func (w *IncrementalParamsWriter) emit(value string) {
	if value != "" {
		w.pending = append(w.pending, value)
	}
}

func (w *IncrementalParamsWriter) take() []string {
	if len(w.pending) == 0 {
		return nil
	}
	out := w.pending
	w.pending = nil
	for _, item := range out {
		w.textBuf.WriteString(item)
	}
	return out
}

func (w *IncrementalParamsWriter) stackIndex(node *paramNode) int {
	for i, item := range w.stack {
		if item == node {
			return i
		}
	}
	return -1
}

func (w *IncrementalParamsWriter) closeTo(depth int) {
	for len(w.stack) > depth {
		node := w.stack[len(w.stack)-1]
		w.stack = w.stack[:len(w.stack)-1]
		switch node.kind {
		case "obj":
			w.emit("}")
		case "arr":
			w.emit("]")
		case "str":
			if node.opened {
				w.emit("\"")
			} else {
				w.emit("\"\"")
			}
		}
	}
}

func (w *IncrementalParamsWriter) openRoot() {
	if !w.opened {
		w.opened = true
		w.emit("{")
		w.stack = append(w.stack, w.root)
	}
}

func (w *IncrementalParamsWriter) applyObj(node *paramNode, delta map[string]any) {
	keys := sortedKeysStable(delta)
	for _, key := range keys {
		if child, ok := node.children[key]; ok {
			w.applyValue(child, delta[key], key)
		}
	}
	for _, key := range keys {
		if _, ok := node.children[key]; ok {
			continue
		}
		idx := w.stackIndex(node)
		if idx < 0 {
			w.broken = true
			continue
		}
		w.closeTo(idx + 1)
		if node.emitted > 0 {
			w.emit(",")
		}
		w.emit(jsonString(key))
		w.emit(":")
		node.emitted++
		node.order = append(node.order, key)
		child := newParamNode(delta[key])
		node.children[key] = child
		w.applyNew(child, delta[key])
	}
}

func (w *IncrementalParamsWriter) applyArr(node *paramNode, delta []any) {
	for i, value := range delta {
		if i < len(node.items) {
			w.applyValue(node.items[i], value, strconvItoa(i))
		}
	}
	for i, value := range delta {
		if i < len(node.items) {
			continue
		}
		idx := w.stackIndex(node)
		if idx < 0 {
			w.broken = true
			continue
		}
		if i != len(node.items) {
			w.broken = true
			continue
		}
		w.closeTo(idx + 1)
		if node.emitted > 0 {
			w.emit(",")
		}
		node.emitted++
		child := newParamNode(value)
		node.items = append(node.items, child)
		w.applyNew(child, value)
	}
}

func (w *IncrementalParamsWriter) applyNew(node *paramNode, value any) {
	switch node.kind {
	case "obj":
		w.emit("{")
		w.stack = append(w.stack, node)
		if m, ok := value.(map[string]any); ok {
			w.applyObj(node, m)
		}
	case "arr":
		w.emit("[")
		w.stack = append(w.stack, node)
		if list, ok := value.([]any); ok {
			w.applyArr(node, list)
		}
	case "str":
		w.stack = append(w.stack, node)
		if s, ok := value.(string); ok && s != "" {
			node.opened = true
			node.value = s
			w.emit("\"")
			w.emit(jsonStringFragment(s))
		}
	default:
		node.emittedS = true
		w.emit(mustCompactJSON(node.value))
	}
}

func (w *IncrementalParamsWriter) convertPlaceholder(node *paramNode, value any) {
	if w.stackIndex(node) < 0 {
		w.broken = true
		return
	}
	if len(w.stack) == 0 || w.stack[len(w.stack)-1] != node {
		w.broken = true
		return
	}
	w.stack = w.stack[:len(w.stack)-1]
	node.kind = "scalar"
	node.value = value
	node.emittedS = true
	node.opened = false
	w.emit(mustCompactJSON(value))
}

func (w *IncrementalParamsWriter) applyValue(node *paramNode, value any, path string) {
	switch node.kind {
	case "obj":
		if m, ok := value.(map[string]any); ok {
			w.applyObj(node, m)
		}
	case "arr":
		if list, ok := value.([]any); ok {
			w.applyArr(node, list)
		}
	case "str":
		str, isStr := value.(string)
		if !isStr {
			if !node.opened {
				w.convertPlaceholder(node, value)
			}
			return
		}
		if str == "" {
			return
		}
		idx := w.stackIndex(node)
		if idx < 0 || w.stack[len(w.stack)-1] != node {
			w.broken = true
			return
		}
		if !node.opened {
			node.opened = true
			w.emit("\"")
		}
		prev, _ := node.value.(string)
		node.value = prev + str
		w.emit(jsonStringFragment(str))
	default:
		node.value = value
	}
}

func (w *IncrementalParamsWriter) Apply(params any) []string {
	if params == nil {
		return nil
	}
	m, ok := params.(map[string]any)
	if !ok {
		w.broken = true
		return nil
	}
	w.openRoot()
	w.applyObj(w.root, m)
	return w.take()
}

func (w *IncrementalParamsWriter) Finish() []string {
	w.openRoot()
	w.closeTo(0)
	return w.take()
}

func jsonString(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

func mustCompactJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "null"
	}
	return string(raw)
}

func sortedKeysStable(m map[string]any) []string {
	// JSON 输入解析后 Go map 无序；这里尽量保持稳定顺序。
	// 调用方来自 JSON 对象，顺序不可控，但键名排序可复现。
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// 简单插入排序避免额外 import
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

func strconvItoa(i int) string {
	if i == 0 {
		return "0"
	}
	neg := i < 0
	if neg {
		i = -i
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		buf[pos] = '-'
	}
	return string(buf[pos:])
}
