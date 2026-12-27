package upstream

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
)

// orderedJSONNode 保留 JSON 对象的字段顺序。Go 的 map 无序，而参考实现依赖
// Python dict 的插入顺序（工具参数流式下发、历史参数渲染等）。
type orderedJSONNode struct {
	kind    byte
	str     string
	num     string
	boolean bool
	keys    []string
	obj     map[string]*orderedJSONNode
	arr     []*orderedJSONNode
}

func parseOrderedJSON(data []byte) (*orderedJSONNode, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	node, err := decodeOrderedNode(dec)
	if err != nil {
		return nil, err
	}
	if tok, err := dec.Token(); err != io.EOF {
		if err == nil {
			_ = tok
			return nil, errors.New("unexpected trailing JSON value")
		}
		return nil, err
	}
	return node, nil
}

func decodeOrderedNode(dec *json.Decoder) (*orderedJSONNode, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			node := &orderedJSONNode{kind: '{', obj: map[string]*orderedJSONNode{}}
			seen := map[string]bool{}
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyTok.(string)
				if !ok {
					return nil, errors.New("invalid JSON object key")
				}
				child, err := decodeOrderedNode(dec)
				if err != nil {
					return nil, err
				}
				if !seen[key] {
					seen[key] = true
					node.keys = append(node.keys, key)
				}
				node.obj[key] = child
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return node, nil
		case '[':
			node := &orderedJSONNode{kind: '['}
			for dec.More() {
				child, err := decodeOrderedNode(dec)
				if err != nil {
					return nil, err
				}
				node.arr = append(node.arr, child)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return node, nil
		}
		return nil, errors.New("invalid JSON delimiter")
	case string:
		return &orderedJSONNode{kind: 's', str: v}, nil
	case json.Number:
		return &orderedJSONNode{kind: 'n', num: v.String()}, nil
	case bool:
		return &orderedJSONNode{kind: 'b', boolean: v}, nil
	case nil:
		return &orderedJSONNode{kind: 'z'}, nil
	default:
		return nil, errors.New("unsupported JSON token")
	}
}

func (n *orderedJSONNode) toAny() any {
	if n == nil {
		return nil
	}
	switch n.kind {
	case '{':
		out := make(map[string]any, len(n.keys))
		for _, key := range n.keys {
			out[key] = n.obj[key].toAny()
		}
		return out
	case '[':
		out := make([]any, 0, len(n.arr))
		for _, item := range n.arr {
			out = append(out, item.toAny())
		}
		return out
	case 's':
		return n.str
	case 'n':
		return json.Number(n.num)
	case 'b':
		return n.boolean
	default:
		return nil
	}
}

func orderedNodeToAny(n *orderedJSONNode, path string, orders map[string][]string) any {
	if n == nil {
		return nil
	}
	switch n.kind {
	case '{':
		if orders != nil {
			orders[path] = append([]string(nil), n.keys...)
		}
		out := make(map[string]any, len(n.keys))
		for _, key := range n.keys {
			childPath := key
			if path != "" {
				childPath = path + "." + key
			}
			out[key] = orderedNodeToAny(n.obj[key], childPath, orders)
		}
		return out
	case '[':
		out := make([]any, 0, len(n.arr))
		for i, item := range n.arr {
			out = append(out, orderedNodeToAny(item, path+".["+strconv.Itoa(i)+"]", orders))
		}
		return out
	default:
		return n.toAny()
	}
}

// parseOrderedJSONObject 解析顶层 JSON 对象，返回 map 与顶层字段顺序。
func parseOrderedJSONObject(data []byte) (map[string]any, []string, bool) {
	node, err := parseOrderedJSON(data)
	if err != nil || node == nil || node.kind != '{' {
		return nil, nil, false
	}
	obj := node.toAny().(map[string]any)
	return obj, append([]string(nil), node.keys...), true
}

// parseOrderedJSONWithOrders 解析顶层 JSON 对象，并记录各对象路径的键顺序。
func parseOrderedJSONWithOrders(data []byte) (map[string]any, map[string][]string, bool) {
	node, err := parseOrderedJSON(data)
	if err != nil || node == nil || node.kind != '{' {
		return nil, nil, false
	}
	orders := map[string][]string{}
	obj := orderedNodeToAny(node, "", orders).(map[string]any)
	return obj, orders, true
}

func marshalJSONNoEscape(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "null"
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func renderOrderedJSONNode(n *orderedJSONNode) string {
	if n == nil {
		return "null"
	}
	switch n.kind {
	case '{':
		var b strings.Builder
		b.WriteByte('{')
		for i, key := range n.keys {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(marshalJSONNoEscape(key))
			b.WriteByte(':')
			b.WriteString(renderOrderedJSONNode(n.obj[key]))
		}
		b.WriteByte('}')
		return b.String()
	case '[':
		var b strings.Builder
		b.WriteByte('[')
		for i, item := range n.arr {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(renderOrderedJSONNode(item))
		}
		b.WriteByte(']')
		return b.String()
	case 's':
		return marshalJSONNoEscape(n.str)
	case 'n':
		return n.num
	case 'b':
		if n.boolean {
			return "true"
		}
		return "false"
	default:
		return "null"
	}
}

func orderedKeysPresent(order []string, fields map[string]any) []string {
	if len(order) == 0 {
		return nil
	}
	out := make([]string, 0, len(order))
	seen := map[string]bool{}
	for _, key := range order {
		if key == "" || seen[key] {
			continue
		}
		if _, ok := fields[key]; !ok {
			continue
		}
		seen[key] = true
		out = append(out, key)
	}
	return out
}

func appendMissingOrderedKeys(dst []string, fields map[string]any, seen map[string]bool) []string {
	var rest []string
	for key := range fields {
		if !seen[key] {
			rest = append(rest, key)
		}
	}
	for i := 1; i < len(rest); i++ {
		for j := i; j > 0 && rest[j] < rest[j-1]; j-- {
			rest[j], rest[j-1] = rest[j-1], rest[j]
		}
	}
	return append(dst, rest...)
}
