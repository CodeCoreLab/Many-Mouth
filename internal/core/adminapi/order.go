package adminapi

// PoolDisabledEnableMessage 是账号因所在号池停用而被停用时的提示文案（三端后端与管理台共用）。
const PoolDisabledEnableMessage = "该账号停用由号池管理"

// OrderIDs 把请求里的 id 顺序套到现有 id 列表上：只认现有 id、重复忽略，
// 请求里没提到的 id 按原顺序接在后面。用于账号池排序。
func OrderIDs(existing, requested []string) []string {
	known := make(map[string]bool, len(existing))
	for _, id := range existing {
		known[id] = true
	}
	seen := make(map[string]bool, len(existing))
	ordered := make([]string, 0, len(existing))
	for _, id := range requested {
		if known[id] && !seen[id] {
			ordered = append(ordered, id)
			seen[id] = true
		}
	}
	for _, id := range existing {
		if !seen[id] {
			ordered = append(ordered, id)
			seen[id] = true
		}
	}
	return ordered
}
