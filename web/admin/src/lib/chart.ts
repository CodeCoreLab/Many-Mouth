import type { CSSProperties } from "react";
import { formatNumber, formatTokenCount } from "./format";

// 图表共用同一套提示框样式：内边距、圆角、边框、字号一致，
// 日期与数值之间也统一留出间距，避免有的紧凑有的松散。
export const CHART_TOOLTIP_CONTENT_STYLE: CSSProperties = {
  borderRadius: "var(--radius-tile)",
  border: "1px solid rgb(var(--color-border))",
  background: "rgb(var(--color-card))",
  color: "rgb(var(--color-ink))",
  fontSize: 12,
  padding: "10px 14px",
};

export const CHART_TOOLTIP_LABEL_STYLE: CSSProperties = {
  color: "rgb(var(--color-muted))",
  marginBottom: 6,
};

export const CHART_TOOLTIP_ITEM_STYLE: CSSProperties = { padding: 0 };
export const CHART_TICK_STYLE = { fontSize: 11, fill: "rgb(var(--color-muted))" };
export const formatChartNumber = (value: unknown) => formatNumber(value as number);
export const formatChartTokens = (value: unknown) => formatTokenCount(value as number);
// Token 达到 100 万后改用 M，积分等其他数值保持原样
export const formatUsageTooltip = (value: unknown, name?: unknown) =>
  name === "Token" ? formatTokenCount(value) : formatNumber(value);
