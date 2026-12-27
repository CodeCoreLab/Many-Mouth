package upstream

import (
	"sync"
	"time"
)

const (
	v5PromptDropMinBaseline = 20000
	v5PromptTrackTTL        = 2 * time.Hour
	v5PromptTrackMax        = 10000
)

type v5PromptTrackEntry struct {
	prompt  int
	updated time.Time
}

var v5PromptTrack = struct {
	sync.Mutex
	items map[string]v5PromptTrackEntry
}{items: make(map[string]v5PromptTrackEntry)}

func v5PromptTrackLoad(key string) int {
	if key == "" {
		return 0
	}
	now := time.Now()
	v5PromptTrack.Lock()
	defer v5PromptTrack.Unlock()
	entry, ok := v5PromptTrack.items[key]
	if !ok {
		return 0
	}
	if now.Sub(entry.updated) > v5PromptTrackTTL {
		delete(v5PromptTrack.items, key)
		return 0
	}
	return entry.prompt
}

func v5PromptTrackSave(key string, prompt int) {
	if key == "" || prompt <= 0 {
		return
	}
	now := time.Now()
	v5PromptTrack.Lock()
	defer v5PromptTrack.Unlock()
	for k, e := range v5PromptTrack.items {
		if now.Sub(e.updated) > v5PromptTrackTTL {
			delete(v5PromptTrack.items, k)
		}
	}
	if _, exists := v5PromptTrack.items[key]; !exists && len(v5PromptTrack.items) >= v5PromptTrackMax {
		for k := range v5PromptTrack.items {
			delete(v5PromptTrack.items, k)
			break
		}
	}
	v5PromptTrack.items[key] = v5PromptTrackEntry{prompt: prompt, updated: now}
}

func v5PromptDropped(prev, cur int) bool {
	return prev >= v5PromptDropMinBaseline && cur > 0 && cur*2 < prev
}
