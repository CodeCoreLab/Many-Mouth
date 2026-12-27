// Package checkinslot 提供三个后端共用的自动签到时间段规则：
// 默认两个时间段，每个时间段只签一半参与账号，另一半留给下一个时间段。
package checkinslot

import (
	"context"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	// DefaultFirstTime、DefaultSecondTime 是每日自动签到的默认两个时间段。
	DefaultFirstTime  = "09:00"
	DefaultSecondTime = "21:00"
	// DefaultText 是默认两个时间段的存储写法（逗号隔开）。
	DefaultText = DefaultFirstTime + "," + DefaultSecondTime
	// MaxSlots 是签到时间段的最大个数。
	MaxSlots = 2
)

// DefaultTimes 返回默认的两个签到时间段。
func DefaultTimes() []string {
	return []string{DefaultFirstTime, DefaultSecondTime}
}

// Clock 把 HH:MM 拆成小时与分钟；格式非法时返回 false。
func Clock(text string) (hour, minute int, ok bool) {
	text = strings.TrimSpace(text)
	if len(text) != 5 || text[2] != ':' {
		return 0, 0, false
	}
	hour = int(text[0]-'0')*10 + int(text[1]-'0')
	minute = int(text[3]-'0')*10 + int(text[4]-'0')
	if text[0] < '0' || text[0] > '9' || text[1] < '0' || text[1] > '9' ||
		text[3] < '0' || text[3] > '9' || text[4] < '0' || text[4] > '9' ||
		hour > 23 || minute > 59 {
		return 0, 0, false
	}
	return hour, minute, true
}

// NormalizeTimes 解析逗号分隔的签到时间段（每项 HH:MM，去重后最多两个）：
// 合法时返回按时间升序排列的两个时间段，只填一个时补上默认的另一段；有空项以外的非法项或超过两个时返回 false。
func NormalizeTimes(text string) ([]string, bool) {
	replacer := strings.NewReplacer(";", ",", "，", ",", "；", ",")
	parts := strings.Split(replacer.Replace(text), ",")
	slots := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if _, _, ok := Clock(part); !ok {
			return nil, false
		}
		if !slices.Contains(slots, part) {
			slots = append(slots, part)
		}
	}
	if len(slots) == 0 || len(slots) > MaxSlots {
		return nil, false
	}
	if len(slots) == 1 {
		extra := DefaultSecondTime
		if slots[0] == DefaultSecondTime {
			extra = DefaultFirstTime
		}
		if !slices.Contains(slots, extra) {
			slots = append(slots, extra)
		}
	}
	sort.Strings(slots)
	return slots, true
}

// ParseTimes 读取已保存的签到时间段：空白或非法时回落到默认两个时间段。
func ParseTimes(text string) []string {
	if slots, ok := NormalizeTimes(text); ok {
		return slots
	}
	return DefaultTimes()
}

// Split 把参与账号 ID 按时间段拆分：按 ID 排序后前一半归第一个时间段，后一半留给第二个时间段；
// 账号数为奇数时第一个时间段多分一个；只有一个时间段时全部归第一个时间段。
func Split(ids []string, slotCount int) [][]string {
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	if slotCount <= 1 {
		return [][]string{sorted}
	}
	groups := make([][]string, slotCount)
	half := (len(sorted) + 1) / 2
	groups[0] = sorted[:half]
	if slotCount > 1 {
		groups[1] = sorted[half:]
	}
	return groups
}

// Select 返回已到达 arrived 个时间段时应该参与签到的账号 ID 集合：
// 第一个时间段到达后只签归属于它的那一半，第二个时间段到达后全部账号都可以签（含之前没签成的补签）。
func Select(ids []string, arrived, slotCount int) map[string]bool {
	out := map[string]bool{}
	if arrived <= 0 {
		return out
	}
	if arrived > slotCount {
		arrived = slotCount
	}
	for i, group := range Split(ids, slotCount) {
		if i >= arrived {
			break
		}
		for _, id := range group {
			out[id] = true
		}
	}
	return out
}

// SlotDelay 为某天某个时刻算一个固定范围内的随机延迟（日期+任务+时刻做种子，重启不改变当天计划）。
func SlotDelay(date, job, slot string, jitterMinutes int) time.Duration {
	if jitterMinutes <= 0 {
		return 0
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(date + "|" + job + "|" + slot))
	return time.Duration(int64(h.Sum32())%int64(jitterMinutes*60)) * time.Second
}

// SlotRunAt 返回某天某个时刻加上抖动延迟后的执行时间。
func SlotRunAt(local time.Time, slot string, delay time.Duration) time.Time {
	var hour, minute int
	if _, err := fmt.Sscanf(slot, "%d:%d", &hour, &minute); err != nil {
		return time.Time{}
	}
	return time.Date(local.Year(), local.Month(), local.Day(), hour, minute, 0, 0, local.Location()).Add(delay)
}

// NextSlotRun 返回本地时区内下一个尚未到的定时执行时刻（带按日固定抖动延迟）；没有可用时刻时返回 nil。
func NextSlotRun(local time.Time, job string, slots []string, jitterMinutes int) any {
	var best int64
	for d := 0; d <= 1; d++ {
		day := local.AddDate(0, 0, d)
		date := day.Format("2006-01-02")
		for _, slot := range slots {
			at := SlotRunAt(day, slot, SlotDelay(date, job, slot, jitterMinutes))
			if at.IsZero() || !at.After(local) {
				continue
			}
			if ts := at.Unix(); best == 0 || ts < best {
				best = ts
			}
		}
	}
	if best == 0 {
		return nil
	}
	return best
}

// NormalizeScheduleTimes 把逗号分隔的 HH:MM 列表规范化（去重排序）；非法项丢弃，空串表示关闭。
func NormalizeScheduleTimes(value string) string {
	parts := strings.Split(value, ",")
	seen := map[string]bool{}
	slots := make([]string, 0, len(parts))
	for _, part := range parts {
		text := strings.TrimSpace(part)
		if text == "" {
			continue
		}
		if _, _, ok := Clock(text); !ok {
			continue
		}
		if seen[text] {
			continue
		}
		seen[text] = true
		slots = append(slots, text)
	}
	if len(slots) > 12 {
		slots = slots[:12]
	}
	sort.Strings(slots)
	return strings.Join(slots, ",")
}

// ScheduleTimeSlots 把规范化后的时刻字符串拆成列表。
func ScheduleTimeSlots(value string) []string {
	value = NormalizeScheduleTimes(value)
	if value == "" {
		return nil
	}
	return strings.Split(value, ",")
}

// WaitStagger 按「基础间隔 + 随机抖动」等待；上下文结束时返回 false。
func WaitStagger(ctx context.Context, base, jitter time.Duration) bool {
	delay := base
	if jitter > 0 {
		delay += time.Duration(rand.Int64N(int64(jitter) + 1))
	}
	if delay <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
