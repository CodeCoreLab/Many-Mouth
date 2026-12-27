package upstream

import (
	"bufio"
	"errors"
	"io"
	"strings"
)

// SSEEvent 是一条解析后的 SSE 事件。Name 来自 event: 行，可能为空；ID 来自 id: 行。
type SSEEvent struct {
	Name string
	Data string
	ID   string
}

// SSEReader 逐行解析 text/event-stream。
// 与参考实现保持一致：每个 data: 行立即产出一条事件，产出后清空 event 名；
// 空行与注释行忽略。
type SSEReader struct {
	reader *bufio.Reader
}

func NewSSEReader(r io.Reader) *SSEReader {
	// 与 Python 一致不设单行上限：超大工具参数事件不能被行长截断。
	return &SSEReader{reader: bufio.NewReaderSize(r, 64*1024)}
}

// Next 返回下一条事件；流结束返回 io.EOF。
func (r *SSEReader) Next() (SSEEvent, error) {
	pending := ""
	pendingID := ""
	for {
		raw, err := r.reader.ReadString('\n')
		if len(raw) > 0 {
			line := strings.TrimRight(raw, "\r\n")
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, ":") {
				if strings.HasPrefix(trimmed, "event:") {
					pending = strings.TrimSpace(trimmed[len("event:"):])
				} else if strings.HasPrefix(trimmed, "id:") {
					pendingID = strings.TrimSpace(trimmed[len("id:"):])
				} else if strings.HasPrefix(trimmed, "data:") {
					payload := strings.TrimSpace(trimmed[len("data:"):])
					ev := SSEEvent{Name: pending, Data: payload, ID: pendingID}
					pending = ""
					pendingID = ""
					return ev, nil
				}
				// retry:/其他行忽略
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return SSEEvent{}, io.EOF
			}
			return SSEEvent{}, err
		}
	}
}
