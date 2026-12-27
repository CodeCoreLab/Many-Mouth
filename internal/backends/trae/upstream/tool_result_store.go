package upstream

import (
	"container/list"
	"fmt"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	ReadToolResultName = "read_tool_result"
	ChunkMaxChars      = 4000
	ChunkMaxBytes      = 12000
)

type toolResultEntry struct {
	callID string
	at     time.Time
	text   string
	size   int
}

// ToolResultStore 按 tool_call_id 缓存被截断的工具结果全文，参考 app/tool_result_store.py。
type ToolResultStore struct {
	mu         sync.Mutex
	maxEntries int
	maxBytes   int
	ttl        time.Duration
	entries    map[string]*list.Element
	order      *list.List
	totalBytes int
}

func NewToolResultStore(maxEntries, maxBytes, ttlSeconds int) *ToolResultStore {
	if maxEntries <= 0 {
		maxEntries = 64
	}
	if maxBytes <= 0 {
		maxBytes = 32 * 1024 * 1024
	}
	return &ToolResultStore{
		maxEntries: maxEntries, maxBytes: maxBytes, ttl: time.Duration(ttlSeconds) * time.Second,
		entries: map[string]*list.Element{}, order: list.New(),
	}
}

func (s *ToolResultStore) dropLocked(el *list.Element) {
	if el == nil {
		return
	}
	entry := el.Value.(*toolResultEntry)
	s.totalBytes -= entry.size
	delete(s.entries, entry.callID)
	s.order.Remove(el)
}

func (s *ToolResultStore) pruneLocked(now time.Time) {
	if s.ttl > 0 {
		cutoff := now.Add(-s.ttl)
		for el := s.order.Front(); el != nil; {
			next := el.Next()
			if el.Value.(*toolResultEntry).at.Before(cutoff) {
				s.dropLocked(el)
			}
			el = next
		}
	}
	for s.order.Len() > s.maxEntries || s.totalBytes > s.maxBytes {
		s.dropLocked(s.order.Front())
	}
}

func (s *ToolResultStore) Put(callID, text string) {
	if callID == "" || text == "" {
		return
	}
	size := len(text)
	if size > s.maxBytes {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.entries[callID]; ok {
		s.dropLocked(el)
	}
	now := time.Now()
	entry := &toolResultEntry{callID: callID, at: now, text: text, size: size}
	s.entries[callID] = s.order.PushBack(entry)
	s.totalBytes += size
	s.pruneLocked(now)
}

func (s *ToolResultStore) Get(callID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.entries[callID]
	if !ok {
		return "", false
	}
	entry := el.Value.(*toolResultEntry)
	if s.ttl > 0 && entry.at.Before(time.Now().Add(-s.ttl)) {
		s.dropLocked(el)
		return "", false
	}
	s.order.MoveToBack(el)
	return entry.text, true
}

// ReadChunk 按字符偏移读取缓存结果，单块不超过 4000 字符 / 12000 字节。
func (s *ToolResultStore) ReadChunk(callID string, offset, limit int) string {
	text, ok := s.Get(callID)
	if !ok {
		return fmt.Sprintf("没有找到工具调用 %s 的缓存结果（可能已过期或被清理），请重新执行原工具调用获取所需内容。", callID)
	}
	runes := []rune(text)
	total := len(runes)
	if offset < 0 {
		offset = 0
	}
	if offset > total {
		offset = total
	}
	if limit <= 0 {
		limit = ChunkMaxChars
	}
	if limit > ChunkMaxChars {
		limit = ChunkMaxChars
	}
	start := offset
	end := start + limit
	if end > total {
		end = total
	}
	chunk := string(runes[start:end])
	for chunk != "" && len(chunk) > ChunkMaxBytes {
		_, size := utf8.DecodeLastRuneInString(chunk)
		chunk = chunk[:len(chunk)-size]
	}
	got := len([]rune(chunk))
	end = start + got
	header := fmt.Sprintf("[工具结果 %s 全文 %d 字符，本次 offset=%d 返回 %d 字符]\n", callID, total, start, got)
	footer := "\n[已读到结尾]"
	if end < total {
		footer = fmt.Sprintf("\n[还有 %d 字符未读，下一次 offset=%d]", total-end, end)
	}
	return header + chunk + footer
}
