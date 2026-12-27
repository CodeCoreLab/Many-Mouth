// 计费/扣费展示映射：日志页与媒体任务共用一份，避免文案分叉。
export const BILLING_LABELS: Record<string, string> = {
  bill: "真实账单",
  estimated: "估算",
  observed: "观测扣费",
  unmetered: "未计费",
  unknown: "未知",
};

export const CHARGE_LABELS: Record<string, string> = {
  text: "文本扣费",
  image: "图片扣费",
  video: "视频扣费",
};

export function billingLabel(value: string): string {
  return BILLING_LABELS[value] || "未知";
}

export function chargeLabel(value: string): string {
  return CHARGE_LABELS[value] || "文本扣费";
}

export function billingVariant(
  value: string,
): "success" | "warning" | "accent" | "muted" {
  if (value === "bill") return "success";
  if (value === "observed") return "warning";
  if (value === "unmetered") return "accent";
  return "muted";
}
