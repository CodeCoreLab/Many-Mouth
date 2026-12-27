import type { ReactNode } from "react";
import { LoaderCircle } from "lucide-react";
import { Badge } from "../ui/badge";
import type { StatusTone } from "../ui/status-badge";
import { cn } from "../../lib/cn";

export type { StatusTone } from "../ui/status-badge";

/** 状态语义域：同一字符串在不同业务下含义不同（如 disabled 在账号/密钥都是停用）。 */
export type StatusDomain = "account" | "key" | "media" | "job" | "generic";

export type StatusPresentation = {
  label: string;
  tone: StatusTone;
  busy?: boolean;
};

// 账号状态：正常 / 冷却异常 / 失效 / 停用
const ACCOUNT_STATUS: Record<string, StatusPresentation> = {
  active: { label: "正常", tone: "success" },
  cooldown: { label: "异常", tone: "warning" },
  relogin_required: { label: "失效", tone: "danger" },
  invalid: { label: "失效", tone: "danger" },
  disabled: { label: "停用", tone: "pending" },
};

// 密钥状态：启用 / 停用 / 过期 / 配额用尽
const KEY_STATUS: Record<string, StatusPresentation> = {
  active: { label: "启用", tone: "success" },
  enabled: { label: "启用", tone: "success" },
  disabled: { label: "停用", tone: "pending" },
  expired: { label: "已过期", tone: "warning" },
  quota_exhausted: { label: "配额用尽", tone: "warning" },
};

// 媒体生成任务状态
const MEDIA_STATUS: Record<string, StatusPresentation> = {
  queued: { label: "排队中", tone: "muted" },
  running: { label: "生成中", tone: "accent", busy: true },
  succeeded: { label: "已完成", tone: "success" },
  failed: { label: "失败", tone: "danger" },
  cancelled: { label: "已取消", tone: "muted" },
};

// 后台更新任务状态
const JOB_STATUS: Record<string, StatusPresentation> = {
  downloading: { label: "下载中", tone: "accent", busy: true },
  installing: { label: "安装中", tone: "accent", busy: true },
  restarting: { label: "重启中", tone: "accent", busy: true },
  done: { label: "已完成", tone: "success" },
  failed: { label: "失败", tone: "danger" },
};

const GENERIC_STATUS: Record<string, StatusPresentation> = {
  ok: { label: "正常", tone: "success" },
  success: { label: "成功", tone: "success" },
  active: { label: "启用", tone: "success" },
  enabled: { label: "启用", tone: "success" },
  warning: { label: "警告", tone: "warning" },
  pending: { label: "待处理", tone: "pending" },
  error: { label: "失败", tone: "danger" },
  failed: { label: "失败", tone: "danger" },
  invalid: { label: "失效", tone: "danger" },
  disabled: { label: "停用", tone: "pending" },
  cancelled: { label: "已取消", tone: "muted" },
  unknown: { label: "未知", tone: "muted" },
  running: { label: "进行中", tone: "accent", busy: true },
  queued: { label: "排队中", tone: "muted" },
};

const DOMAIN_MAPS: Record<StatusDomain, Record<string, StatusPresentation>> = {
  account: ACCOUNT_STATUS,
  key: KEY_STATUS,
  media: MEDIA_STATUS,
  job: JOB_STATUS,
  generic: GENERIC_STATUS,
};

/** 按语义域把状态字符串映射为统一的文案、色调与忙碌标记。 */
export function resolveStatus(
  status: string | null | undefined,
  domain: StatusDomain = "generic",
): StatusPresentation {
  const key = String(status ?? "").trim().toLowerCase();
  const map = DOMAIN_MAPS[domain] ?? GENERIC_STATUS;
  if (map[key]) return map[key];
  if (GENERIC_STATUS[key]) return GENERIC_STATUS[key];
  return { label: status ? String(status) : "未知", tone: "muted" };
}

/**
 * 统一状态徽标：页面直接传 status + domain，不再各自维护颜色映射。
 * 也可以显式传 label / tone 覆盖（用于临时状态）。
 */
export function StatusBadge({
  status,
  domain = "generic",
  label,
  tone,
  busy,
  className,
}: {
  status?: string | null;
  domain?: StatusDomain;
  label?: ReactNode;
  tone?: StatusTone;
  busy?: boolean;
  className?: string;
}) {
  const resolved =
    status !== undefined
      ? resolveStatus(status, domain)
      : ({ label: "—", tone: "muted" } as StatusPresentation);
  const finalTone = tone ?? resolved.tone;
  const finalLabel = label ?? resolved.label;
  const finalBusy = busy ?? resolved.busy ?? false;
  return (
    <Badge variant={finalTone} className={cn("gap-1", className)}>
      {finalBusy ? <LoaderCircle className="h-3 w-3 animate-spin" /> : null}
      {finalLabel}
    </Badge>
  );
}
