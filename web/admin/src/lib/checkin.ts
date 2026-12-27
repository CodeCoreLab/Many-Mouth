export const CHECKIN_TIME_PATTERN = /^([01]\d|2[0-3]):[0-5]\d$/;
export const DEFAULT_CHECKIN_TIMES: [string, string] = ["09:00", "21:00"];

/** 解析签到时间段：逗号分隔的 HH:MM，最多两个；只填一个时补上默认的另一段，按时间升序返回两段。 */
export function parseCheckinTimes(raw: string | undefined | null): [string, string] {
  const parts = String(raw ?? "")
    .replace(/[;；，]/g, ",")
    .split(",")
    .map((part) => part.trim())
    .filter((part) => CHECKIN_TIME_PATTERN.test(part));
  const unique = Array.from(new Set(parts)).slice(0, 2);
  if (unique.length === 0) return [...DEFAULT_CHECKIN_TIMES];
  if (unique.length === 1) {
    const extra = unique[0] === DEFAULT_CHECKIN_TIMES[1] ? DEFAULT_CHECKIN_TIMES[0] : DEFAULT_CHECKIN_TIMES[1];
    if (!unique.includes(extra)) unique.push(extra);
  }
  return unique.sort() as [string, string];
}

/** 把两个时间段拼成后端保存的逗号写法（按时间升序）。 */
export function formatCheckinTimes(times: [string, string]): string {
  return [...times].sort().join(",");
}

/** 第一个时间段签一半账号，剩下的留给第二个时间段：按 ID 排序后前一半归第一个时间段。 */
export function halfForCheckinSlot<T extends { id: string }>(accounts: T[], slotIndex: number): T[] {
  const sorted = [...accounts].sort((a, b) => (a.id < b.id ? -1 : a.id > b.id ? 1 : 0));
  const half = Math.ceil(sorted.length / 2);
  return slotIndex <= 0 ? sorted.slice(0, half) : sorted.slice(half);
}

/** 手动签到相邻账号的默认随机抖动：5-10 秒，不读取全局账号间隔/抖动设置。 */
export const MANUAL_CHECKIN_MIN_DELAY_MS = 5_000;
export const MANUAL_CHECKIN_MAX_DELAY_MS = 10_000;

export function manualCheckinDelayMs(): number {
  const span = MANUAL_CHECKIN_MAX_DELAY_MS - MANUAL_CHECKIN_MIN_DELAY_MS + 1;
  return MANUAL_CHECKIN_MIN_DELAY_MS + Math.floor(Math.random() * span);
}

/** 手动签到：等待一段 5-10 秒的随机抖动后再签下一个账号。 */
export function manualCheckinSleep(): Promise<void> {
  return new Promise((resolve) => {
    globalThis.setTimeout(resolve, manualCheckinDelayMs());
  });
}
