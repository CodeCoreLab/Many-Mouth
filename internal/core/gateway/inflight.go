package gateway

import "sync"

type inflightEntry struct {
	provider string
	model    string
}

// InflightProviderSnapshot 是单个后端的在途请求与模型统计。
type InflightProviderSnapshot struct {
	Active int
	Models int
}

var activeInflightModels sync.Map

func trackInflightModel(requestID, providerID, model string) func() {
	if requestID == "" {
		return func() {}
	}
	activeInflightModels.Store(requestID, inflightEntry{provider: providerID, model: model})
	return func() {
		activeInflightModels.Delete(requestID)
	}
}

// InflightSnapshot 返回全局在途请求数、去重模型数以及按后端拆分。
func InflightSnapshot() (int, int, map[string]InflightProviderSnapshot) {
	active := 0
	seenModels := map[string]bool{}
	byProvider := map[string]InflightProviderSnapshot{}
	providerModels := map[string]map[string]bool{}
	activeInflightModels.Range(func(_, value any) bool {
		entry, ok := value.(inflightEntry)
		if !ok {
			return true
		}
		active++
		if entry.model != "" {
			seenModels[entry.model] = true
		}
		if entry.provider != "" {
			ps := byProvider[entry.provider]
			ps.Active++
			byProvider[entry.provider] = ps
			if entry.model != "" {
				if providerModels[entry.provider] == nil {
					providerModels[entry.provider] = map[string]bool{}
				}
				providerModels[entry.provider][entry.model] = true
			}
		}
		return true
	})
	for pid, models := range providerModels {
		ps := byProvider[pid]
		ps.Models = len(models)
		byProvider[pid] = ps
	}
	return active, len(seenModels), byProvider
}

func InflightModelCount() int {
	_, models, _ := InflightSnapshot()
	return models
}
