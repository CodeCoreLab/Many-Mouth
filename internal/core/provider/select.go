package provider

import (
	"sort"
	"strings"
)

// SelectionLess 是账号选择的统一排序比较：临期积分优先 → 余额高 → 在途少 → 轮转游标 → 账号 ID。
func SelectionLess(aID, bID string, aInflight, bInflight int, balances map[string]float64, expiring map[string]int64, cursor, total int, positions map[string]int) bool {
	aExp, aHas := expiring[aID]
	bExp, bHas := expiring[bID]
	if aHas != bHas {
		return aHas
	}
	if aHas && bHas && aExp != bExp {
		return aExp < bExp
	}
	aBal := balances[aID]
	bBal := balances[bID]
	if aBal != bBal {
		return aBal > bBal
	}
	if aInflight != bInflight {
		return aInflight < bInflight
	}
	if total > 0 {
		aOff := (positions[aID] - cursor) % total
		if aOff < 0 {
			aOff += total
		}
		bOff := (positions[bID] - cursor) % total
		if bOff < 0 {
			bOff += total
		}
		if aOff != bOff {
			return aOff < bOff
		}
	}
	return aID < bID
}

// ScopeKey 返回一组账号 ID 排序后用逗号拼接的轮转范围键。
func ScopeKey(ids []string) string {
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	return strings.Join(sorted, ",")
}
