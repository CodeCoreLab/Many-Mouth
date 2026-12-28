import type { Account } from "./types";

export function asNumber(value: unknown, fallback = 0): number {
  const number = Number(value);
  return Number.isFinite(number) ? number : fallback;
}

const numberFormatter = new Intl.NumberFormat("zh-CN", {
  maximumFractionDigits: 2,
});
const multiplierFormatter = new Intl.NumberFormat("zh-CN", {
  minimumFractionDigits: 2,
  maximumFractionDigits: 2,
});
const plainNumberFormatter = new Intl.NumberFormat("zh-CN");
const dateTimeFormatter = new Intl.DateTimeFormat("zh-CN", {
  hour12: false,
  year: "numeric",
  month: "2-digit",
  day: "2-digit",
  hour: "2-digit",
  minute: "2-digit",
  second: "2-digit",
});

// 积分、请求数这类数量级小的数据完整显示，不做万/亿缩写。
// Token 与模型属性另有 M/K 写法，见 formatTokenCount / formatContext。
// 末尾统一定为最多两位小数：上游账单和估算都会给出更多位。
export function formatNumber(value: unknown): string {
  return numberFormatter.format(asNumber(value));
}

/** 模型倍率固定两位小数：免费模型显示 0.00。 */
export function formatMultiplier(value: unknown): string {
  return multiplierFormatter.format(asNumber(value));
}

/** 字节数展示：KB / MB / GB，与图片视频统计口径一致。 */
export function formatBytes(value: number): string {
  if (!value) return "0 B";
  if (value < 1024 * 1024) return `${Math.round(value / 1024)} KB`;
  if (value < 1024 * 1024 * 1024) {
    return `${(value / (1024 * 1024)).toFixed(1)} MB`;
  }
  return `${(value / (1024 * 1024 * 1024)).toFixed(2)} GB`;
}

function pad2(value: number): string {
  return String(value).padStart(2, "0");
}

export function formatContext(value: unknown): string {
  const number = asNumber(value);
  if (!number) return "0";
  if (number >= 1_000_000) {
    return `${(number / 1_000_000).toFixed(1).replace(/\.0$/, "")}M`;
  }
  if (number >= 1000) {
    return `${Math.round(number / 1000)}K`;
  }
  return plainNumberFormatter.format(number);
}

// Token 达到 100 万用 M（两位小数），其余千分位。
export function formatTokenCount(value: unknown): string {
  const number = asNumber(value);
  if (Math.abs(number) >= 1_000_000) {
    return `${(number / 1_000_000).toFixed(2).replace(/\.?0+$/, "")}M`;
  }
  return plainNumberFormatter.format(number);
}

export function formatDuration(ms: unknown): string {
  const value = asNumber(ms);
  if (!value) return "—";
  if (value < 1000) return `${Math.round(value)}ms`;
  return `${(value / 1000).toFixed(2)}s`;
}

export function formatTime(seconds: unknown): string {
  const value = asNumber(seconds);
  if (!value) return "—";
  const date = new Date(value * 1000);
  return dateTimeFormatter.format(date);
}

/** 紧凑时钟：M/D HH:MM（用于签到/维护任务的下次与上次时间）。 */
export function formatClock(epoch: number): string {
  const date = new Date(epoch * 1000);
  return `${date.getMonth() + 1}/${date.getDate()} ${pad2(date.getHours())}:${pad2(date.getMinutes())}`;
}

/** 账号显示名兜底：用户名 → 标签 → ID。 */
export function accountDisplayName(
  account: Pick<Account, "username" | "label" | "id">,
): string {
  return account.username || account.label || account.id;
}

export function daysUntil(seconds: unknown): number | null {
  const value = asNumber(seconds);
  if (!value) return null;
  return Math.ceil((value * 1000 - Date.now()) / 86_400_000);
}

/** 距到期剩余时间：14天2小时。 */
export function formatRemaining(seconds: unknown): string {
  const value = asNumber(seconds);
  if (!value) return "—";
  const remaining = value * 1000 - Date.now();
  if (remaining <= 0) return "已过期";
  const totalMinutes = Math.floor(remaining / 60_000);
  if (totalMinutes < 1) return "<1分钟";
  const days = Math.floor(totalMinutes / 1440);
  const hours = Math.floor((totalMinutes % 1440) / 60);
  const minutes = totalMinutes % 60;
  if (days) return `${days}天${hours}小时`;
  if (hours) return `${hours}小时${minutes ? `${minutes}分` : ""}`;
  return `${minutes}分钟`;
}

export function formatRelative(seconds: unknown): string {
  const value = asNumber(seconds);
  if (!value) return "—";
  const diff = Date.now() - value * 1000;
  if (diff < 60_000) return "刚刚";
  if (diff < 3_600_000) return `${Math.floor(diff / 60_000)} 分钟前`;
  if (diff < 86_400_000) return `${Math.floor(diff / 3_600_000)} 小时前`;
  return `${Math.floor(diff / 86_400_000)} 天前`;
}

export function formatDateTimeInput(value: unknown): string {
  const number = asNumber(value);
  if (!number) return "";
  const date = new Date(number * 1000);
  return `${date.getFullYear()}-${pad2(date.getMonth() + 1)}-${pad2(
    date.getDate(),
  )}T${pad2(date.getHours())}:${pad2(date.getMinutes())}`;
}

export function fromDateTimeInput(value: string): number | null {
  if (!value) return null;
  const time = new Date(value).getTime();
  return Number.isFinite(time) ? Math.floor(time / 1000) : null;
}

export function copyText(text: string): Promise<void> {
  if (navigator.clipboard?.writeText) return navigator.clipboard.writeText(text);
  const area = document.createElement("textarea");
  area.value = text;
  area.style.position = "fixed";
  area.style.opacity = "0";
  document.body.appendChild(area);
  area.select();
  document.execCommand("copy");
  area.remove();
  return Promise.resolve();
}
