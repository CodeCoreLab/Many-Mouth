import {
  memo,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { Link } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import {
  Activity,
  ArrowUp,
  ArrowUpRight,
  Clock3,
  Coins,
  Cpu,
  TriangleAlert,
  Users,
} from "lucide-react";
import {
  Area,
  AreaChart,
  CartesianGrid,
  Line,
  LineChart,
  ResponsiveContainer,
  Tooltip as ChartTooltip,
  XAxis,
  YAxis,
} from "recharts";
import { apiGet, fetchHealth, queryString } from "../lib/api";
import {
  CHART_TICK_STYLE,
  CHART_TOOLTIP_CONTENT_STYLE,
  CHART_TOOLTIP_ITEM_STYLE,
  CHART_TOOLTIP_LABEL_STYLE,
  formatChartNumber,
  formatUsageTooltip,
} from "../lib/chart";
import { useProviderFilter } from "../lib/provider-context";
import { providerInfo, type ProviderId } from "../lib/providers";
import { cn } from "../lib/cn";
import type {
  Account,
  AccountListResponse,
  CreditSummary,
  DashboardMetrics,
  UpdateInfo,
} from "../lib/types";
import {
  formatDuration,
  formatNumber,
  formatTokenCount,
} from "../lib/format";
import { Button } from "../components/ui/button";
import { EmptyState, PageHeader, SectionCard, StatCard } from "../components/patterns";
import { Hint } from "../components/ui/hint";
import { Skeleton } from "../components/ui/skeleton";
import { SegmentedControl } from "../components/ui/segmented";

const RANGE_OPTIONS = [
  { value: "week", label: "本周" },
  { value: "month", label: "本月" },
] as const;

const USAGE_RANGE_OPTIONS = [
  { value: "7d", label: "7 天" },
  { value: "14d", label: "14 天" },
  { value: "30d", label: "30 天" },
] as const;

// 区间变形时的横轴刻度信息：动画网格里代表各新日期的行标签，与显示用的日期一一对应。
type XMorph = {
	progress: number;
	newLabels: string[];
	newValues: string[];
};

/** 监听容器宽度，用于决定横轴最多显示多少个日期刻度。 */
function useMeasuredWidth<T extends HTMLElement>() {
	const ref = useRef<T | null>(null);
	const [width, setWidth] = useState(0);
	useLayoutEffect(() => {
		const node = ref.current;
		if (!node) return undefined;
		let frame = 0;
		const update = () => {
			frame = 0;
			setWidth(node.clientWidth);
		};
		const schedule = () => {
			if (!frame) frame = window.requestAnimationFrame(update);
		};
		update();
		if (typeof ResizeObserver === "undefined") return undefined;
		const observer = new ResizeObserver(schedule);
		observer.observe(node);
		return () => {
			observer.disconnect();
			if (frame) window.cancelAnimationFrame(frame);
		};
	}, []);
	return [ref, width] as const;
}

/**
 * 按像素间距从末尾向前挑日期刻度：保证相邻刻度不重叠，并保留最后一个日期。
 * 相邻日期在轴上的像素间距小于标签宽度时，按整数步长跳着取。
 */
function pickTickLabels(labels: string[], axisWidth: number): string[] {
	const n = labels.length;
	if (n === 0) return [];
	const usableWidth = axisWidth > 0 ? axisWidth : 600;
	const spacing = n > 1 ? usableWidth / (n - 1) : 0;
	// 刻度只显示“月-日”（11px 约 28px 宽、10px 约 26px 宽），间距不足才跳着取
	const minStep = spacing > 0 ? Math.max(1, Math.ceil(28 / spacing)) : 1;
	if (minStep <= 1) return labels.slice();
	const out: string[] = [];
	for (let i = n - 1; i >= 0; i -= minStep) out.push(labels[i]);
	return out.reverse();
}

/**
 * 生成 X 轴刻度配置（需直接传给图表的 XAxis 子元素）：
 * 非动画时均匀显示当前日期刻度；区间变形期间刻度直接取动画网格里对应新日期的行，
 * 位置与新网格完全一致，文本仍显示日期。
 */
function morphXAxisProps(labels: string[], xMorph: XMorph | null, axisWidth: number) {
	const labelSet = new Set(labels);
	let ticks: string[];
	let textOf: (value: string) => string;
	if (xMorph) {
		const labelToValue = new Map<string, string>();
		const valueToLabel = new Map<string, string>();
		xMorph.newLabels.forEach((label, i) => {
			const value = xMorph.newValues[i] ?? label;
			if (!labelToValue.has(label)) labelToValue.set(label, value);
			if (!valueToLabel.has(value)) valueToLabel.set(value, label);
		});
		ticks = pickTickLabels(xMorph.newLabels, axisWidth)
			.map((label) => labelToValue.get(label) ?? label)
			.filter((value) => labelSet.has(value));
		textOf = (value) => valueToLabel.get(value) ?? value;
	} else {
		ticks = pickTickLabels(labels, axisWidth);
		textOf = (value) => value;
	}
	// 刻度只显示“月-日”；日期密集时字号收小一点，避免相邻刻度贴在一起
	const targetCount = xMorph ? xMorph.newLabels.length : labels.length;
	const tickSpacing = axisWidth > 0 && targetCount > 1 ? axisWidth / (targetCount - 1) : 0;
	const tickFontSize = tickSpacing > 0 && tickSpacing < 33 ? 10 : 11;
	const renderTick = (props: {
		x?: number;
		y?: number;
		width?: number;
		textAnchor?: string;
		payload?: { value?: string | number };
	}) => {
		const value = String(props.payload?.value ?? "");
		const x = Number(props.x ?? 0);
		const y = Number(props.y ?? 0);
		const anchor = (props.textAnchor as "start" | "middle" | "end" | "inherit" | undefined) ?? "middle";
		const label = textOf(value);
		const short = label.length >= 10 ? label.slice(5) : label;
		return (
			<text
				x={x}
				y={y}
				textAnchor={anchor}
				fill="rgb(var(--color-muted))"
				fontSize={tickFontSize}
				className="recharts-text recharts-cartesian-axis-tick-value"
			>
				<tspan x={x} dy="0.71em">{short}</tspan>
			</text>
		);
	};
	return { ticks, tick: renderTick as never };
}

// 各图表纵轴用到的数值字段（用于区间变形时稳定纵轴范围）
const TREND_KEYS = ["requests", "errors"] as const;
const USAGE_TREND_KEYS = ["tokens", "credits"] as const;
const CREDIT_KEYS = ["income", "expense"] as const;
const TREND_AXIS_GROUPS = [TREND_KEYS] as const;
const CREDIT_AXIS_GROUPS = [CREDIT_KEYS] as const;

// 稳定的空数组引用，避免无数据时每次渲染都创建新数组触发图表重绘
const EMPTY_ACCOUNTS: Account[] = [];
const EMPTY_TREND: DashboardMetrics["trend"] = [];
const EMPTY_CREDIT_SERIES: { date: string; income: number; expense: number }[] = [];
const EMPTY_USAGE_SERIES: {
  date: string;
  requests: number;
  prompt_tokens: number;
  completion_tokens: number;
  tokens: number;
  credits: number;
}[] = [];

/**
 * 只在首次加载或切换后端（trigger 变化）时从头播放入场动画。
 *
 * Recharts 在 data 变化时会重新定向动画；仪表盘会定时轮询，若动画期间吃到
 * 轮询结果，曲线会中途跳变。这里按后端重播：触发瞬间进入播放态，
 * 图表随之重挂载，动画期间冻结当前数据，结束后再恢复实时数据。
 * 同一后端内的轮询与区间切换不重播入场动画。
 */
function useEntranceChart<T>(
  data: T,
  ready: boolean,
  trigger: string,
  duration = 1200,
): { data: T; active: boolean } {
  const [anim, setAnim] = useState<{ trigger: string | null; snapshot: T | null; playing: boolean }>({
    trigger: null,
    snapshot: null,
    playing: false,
  });

  // trigger 变化后立即进入播放态，且整个动画窗口保持 playing，直到计时结束才释放。
  const active = ready && (anim.playing || anim.trigger !== trigger);
  const shown = anim.trigger === trigger ? (anim.snapshot ?? data) : data;

	useEffect(() => {
		if (!active) return undefined;
		setAnim({ trigger, snapshot: data, playing: true });
		const timer = window.setTimeout(() => {
			// 播放结束：释放快照，回落到实时数据。
			setAnim({ trigger, snapshot: null, playing: false });
		}, duration + 500);
		return () => window.clearTimeout(timer);
		// 冻结本区间数据；轮询更新不参与入场动画。
		// eslint-disable-next-line react-hooks/exhaustive-deps
	}, [active, trigger, duration]);

	// 区间切换导致数据进入占位态时中止入场动画，避免与区间过渡争抢动画。
	useEffect(() => {
		if (!ready) {
			setAnim((prev) => (prev.playing || prev.snapshot !== null ? { trigger: prev.trigger, snapshot: null, playing: false } : prev));
		}
	}, [ready]);

	return { data: shown, active };
}

/**
 * 与 Recharts type="monotone"（d3 curveMonotoneX）一致的单调三次插值切线。
 * 重采样时用它求值，保证采样出的曲线和原图渲染出来的曲线形状一致，换网格时不跳变。
 */
function monotoneTangents(values: number[]): number[] {
	const n = values.length;
	const tangents = new Array<number>(n).fill(0);
	if (n < 2) return tangents;
	if (n === 2) {
		tangents[0] = values[1] - values[0];
		tangents[1] = tangents[0];
		return tangents;
	}
	const sign = (v: number) => (v < 0 ? -1 : 1);
	for (let i = 1; i < n - 1; i++) {
		const s0 = values[i] - values[i - 1];
		const s1 = values[i + 1] - values[i];
		const p = (s0 + s1) / 2;
		tangents[i] =
			(sign(s0) + sign(s1)) * Math.min(Math.abs(s0), Math.abs(s1), 0.5 * Math.abs(p)) || 0;
	}
	tangents[0] = (3 * (values[1] - values[0]) - tangents[1]) / 2;
	tangents[n - 1] = (3 * (values[n - 1] - values[n - 2]) - tangents[n - 2]) / 2;
	return tangents;
}

/** 在索引位置 x（0 ~ n-1）上求单调三次曲线的值。 */
function monotoneValue(values: number[], x: number): number {
	const n = values.length;
	if (n === 0) return 0;
	if (n === 1) return values[0];
	if (x <= 0) return values[0];
	if (x >= n - 1) return values[n - 1];
	const tangents = monotoneTangents(values);
	const i = Math.floor(x);
	const f = x - i;
	const y0 = values[i];
	const y1 = values[i + 1];
	const dx = 1 / 3;
	const g = 1 - f;
	return (
		g * g * g * y0 +
		3 * g * g * f * (y0 + dx * tangents[i]) +
		3 * g * f * f * (y1 - dx * tangents[i + 1]) +
		f * f * f * y1
	);
}

/**
 * 在 grid 的每个 x 位置（按归一化位置）上取 curve 的数值：数值字段按单调曲线精确求值，
 * 日期等非数值字段沿用 grid，得到与 grid 等长、形状与原曲线一致的曲线。
 */
function sampleSeriesOnGrid<T extends object>(curve: T[], grid: T[]): T[] {
	if (curve.length === 0 || grid.length === 0) return grid;
	const g0 = grid[0] as Record<string, unknown>;
	const c0 = curve[0] as Record<string, unknown>;
	const columns = new Map<string, number[]>();
	for (const key of Object.keys(g0)) {
		if (typeof g0[key] !== "number" || typeof c0[key] !== "number") continue;
		columns.set(
			key,
			curve.map((c) => {
				const v = (c as Record<string, unknown>)[key];
				return typeof v === "number" ? v : 0;
			}),
		);
	}
	return grid.map((g, i) => {
		const item: Record<string, unknown> = { ...(g as Record<string, unknown>) };
		const pos = grid.length === 1 ? 0 : (i * (curve.length - 1)) / (grid.length - 1);
		for (const [key, values] of columns) item[key] = monotoneValue(values, pos);
		return item as T;
	});
}

/** 按进度 t（0~1）在 from 与 to（与 grid 等长）之间逐点插值，非数值字段沿用 grid。 */
function lerpSeries<T extends object>(from: T[], to: T[], grid: T[], t: number): T[] {
	const result: T[] = [];
	for (let i = 0; i < grid.length; i++) {
		const item: Record<string, unknown> = { ...(grid[i] as Record<string, unknown>) };
		const a = from[i] as Record<string, unknown> | undefined;
		const b = to[i] as Record<string, unknown> | undefined;
		for (const key of Object.keys(item)) {
			const av = a?.[key];
			const bv = b?.[key];
			if (typeof av === "number" && typeof bv === "number") {
				item[key] = av + (bv - av) * t;
			}
		}
		result.push(item as T);
	}
	return result;
}

/**
 * 按 Recharts（recharts-scale getNiceTickValues）的取整规则，把最大值向上对齐到刻度上限，
 * 使显式 domain 与纵轴自动 domain 的刻度保持一致。
 */
function niceAxisMax(max: number): number {
	if (!(max > 0) || !Number.isFinite(max)) return 0;
	const tickCount = 5;
	let correction = 0;
	for (let i = 0; i < 12; i++) {
		const roughStep = max / (tickCount - 1);
		if (!(roughStep > 0)) return max;
		const digitCount = Math.floor(Math.log10(roughStep)) + 1;
		const digitValue = Math.pow(10, digitCount);
		const stepRatio = roughStep / digitValue;
		const stepRatioScale = digitCount !== 1 ? 0.05 : 0.1;
		const step = (Math.ceil(stepRatio / stepRatioScale) + correction) * stepRatioScale * digitValue;
		if (!(step > 0)) return max;
		const upCount = Math.ceil(max / step);
		if (upCount + 1 > tickCount) {
			correction += 1;
			continue;
		}
		const extra = upCount + 1 < tickCount ? tickCount - (upCount + 1) : 0;
		return Number(((upCount + extra) * step).toPrecision(12));
	}
	return max;
}

/** 根据已对齐的纵轴上限生成等距刻度（默认 5 个刻度），固定刻度避免动画期间刻度重算抖动。 */
function niceTicks(max: number): number[] {
	if (!(max > 0)) return [];
	const step = max / 4;
	return [0, 1, 2, 3, 4].map((i) => Number((step * i).toPrecision(12)));
}

function axisUpperBound(max: number): number {
	return max > 0 ? max : 4;
}

function fixedYAxisProps(max: number): {
	domain: [number, number];
	ticks: number[];
	allowDataOverflow: true;
} {
	return {
		domain: [0, axisUpperBound(max)],
		ticks: max > 0 ? niceTicks(max) : [0, 1, 2, 3, 4],
		allowDataOverflow: true,
	};
}

/** 取若干数值字段在数据里的最大值（已对齐到刻度上限），用作纵轴上限。 */
function seriesLimits<T extends object>(items: T[], keys: readonly string[]): Record<string, number> {
	const out: Record<string, number> = {};
	for (const key of keys) {
		let max = 0;
		for (const item of items) {
			const value = (item as Record<string, unknown>)[key];
			if (typeof value === "number" && value > max) max = value;
		}
		out[key] = niceAxisMax(max);
	}
	return out;
}

function sameLimits(a: Record<string, number>, b: Record<string, number>): boolean {
	const keys = Object.keys(a);
	if (keys.length !== Object.keys(b).length) return false;
	for (const key of keys) {
		if (a[key] !== b[key]) return false;
	}
	return true;
}

function gcd(a: number, b: number): number {
	let x = a;
	let y = b;
	while (y) {
		const t = x % y;
		x = y;
		y = t;
	}
	return x || 1;
}

/**
 * 构造变形动画的公共网格：步数取旧/新网格步数的最小公倍数，使旧点与新点都恰好落在网格上。
 * 这样起点渲染就是旧曲线、终点渲染就是新曲线，动画起止两端都不跳变。
 */
function buildMorphGrid(oldCount: number, newCount: number, labelKey: string, keys: readonly string[]): Record<string, unknown>[] {
	const oldStep = Math.max(1, oldCount - 1);
	const newStep = Math.max(1, newCount - 1);
	let steps = (oldStep / gcd(oldStep, newStep)) * newStep;
	if (!Number.isFinite(steps) || steps <= 0 || steps > 2400) {
		steps = Math.max(oldStep, newStep);
	}
	const rows: Record<string, unknown>[] = [];
	for (let j = 0; j <= steps; j++) {
		const row: Record<string, unknown> = { [labelKey]: `~${j}` };
		for (const key of keys) row[key] = 0;
		rows.push(row);
	}
	return rows;
}

type MorphFrame<T> = { data: T[]; limits: Record<string, number>; xMorph: XMorph | null };

function resolveAxisGroups(
	keys: readonly string[],
	axisGroups?: readonly (readonly string[])[],
): string[][] {
	if (!axisGroups) return keys.map((key) => [key]);
	const groups: string[][] = [];
	for (const group of axisGroups) {
		const present = group.filter((key) => keys.includes(key));
		if (present.length > 0) groups.push(present);
	}
	return groups;
}

function rescaleFromForAxes<T extends object>(
	from: T[],
	fromLimits: Record<string, number>,
	toLimits: Record<string, number>,
	groups: string[][],
): T[] {
	const ratioOf = new Map<string, number>();
	for (const group of groups) {
		let fromMax = 0;
		let toMax = 0;
		for (const key of group) {
			fromMax = Math.max(fromMax, fromLimits[key] ?? 0);
			toMax = Math.max(toMax, toLimits[key] ?? 0);
		}
		const ratio = axisUpperBound(toMax) / axisUpperBound(fromMax);
		for (const key of group) ratioOf.set(key, ratio);
	}
	return from.map((row) => {
		const item: Record<string, unknown> = { ...(row as Record<string, unknown>) };
		for (const [key, ratio] of ratioOf) {
			const value = item[key];
			if (typeof value === "number") item[key] = value * ratio;
		}
		return item as T;
	});
}

/**
 * 区间切换后的曲线过渡：用 rAF 逐帧插值驱动曲线变形（不依赖 Recharts 动画、不重挂载），
 * 因此动画中途再次切换也能从当前画面无缝接续，不会闪断。
 * 纵轴 limits 直接取目标区间上限（刻度数字不做动画），起点曲线先等比换算到目标轴坐标系再插值，避免变小时顶穿固定轴。
 */
function useRangeMorphData<T extends object>(
	target: T[],
	rangeKey: string,
	isPlaceholderData: boolean,
	keys: readonly string[],
	labelKey: string,
	duration = 800,
	axisGroups?: readonly (readonly string[])[],
): MorphFrame<T> {
	const [frame, setFrame] = useState<MorphFrame<T>>(() => ({
		data: target,
		limits: seriesLimits(target, keys),
		xMorph: null,
	}));
	const stateRef = useRef({ range: rangeKey, animating: false, raf: null as number | null });
	const frameRef = useRef(frame);
	frameRef.current = frame;
	const latestRef = useRef({ target, keys });
	latestRef.current = { target, keys };

	useEffect(() => {
		const st = stateRef.current;
		if (st.range === rangeKey) {
			if (!st.animating) {
				const limits = seriesLimits(target, keys);
				setFrame((prev) =>
					prev.data === target && prev.xMorph === null && sameLimits(prev.limits, limits)
						? prev
						: { data: target, limits, xMorph: null },
				);
			}
			return undefined;
		}
		if (isPlaceholderData) return undefined;
		if (st.raf !== null) {
			cancelAnimationFrame(st.raf);
			st.raf = null;
		}
		st.animating = false;
		st.range = rangeKey;
		const fromCurve = frameRef.current.data;
		if (fromCurve.length === 0 || target.length === 0) {
			setFrame({ data: target, limits: seriesLimits(target, keys), xMorph: null });
			return undefined;
		}
		// 公共网格包含旧点与新点：起点是旧曲线、终点是新曲线，两端都不跳变
		const grid = buildMorphGrid(fromCurve.length, target.length, labelKey, keys) as unknown as T[];
		const fromRaw = sampleSeriesOnGrid(fromCurve, grid);
		const to = sampleSeriesOnGrid(target, grid);
		const toLimits = seriesLimits(target, keys);
		const from = rescaleFromForAxes(fromRaw, frameRef.current.limits, toLimits, resolveAxisGroups(keys, axisGroups));
		const labelsOf = (items: T[]) =>
			items.map((item) => String((item as Record<string, unknown>)[labelKey] ?? ""));
		const newLabels = labelsOf(target);
		// 每个新日期在公共网格上的行标签（新点与网格点对齐，取整即可）
		const gridSteps = Math.max(1, grid.length - 1);
		const newSteps = Math.max(1, newLabels.length - 1);
		const newValues = newLabels.map((_, i) => `~${Math.round((i * gridSteps) / newSteps)}`);
		const startedAt = performance.now();
		st.animating = true;
		const step = (now: number) => {
			const elapsed = Math.min(1, (now - startedAt) / duration);
			if (elapsed >= 1) {
				st.raf = null;
				st.animating = false;
				const latest = latestRef.current;
				setFrame({ data: latest.target, limits: seriesLimits(latest.target, latest.keys), xMorph: null });
				return;
			}
			const eased = 1 - Math.pow(1 - elapsed, 3);
			setFrame({
				data: lerpSeries(from, to, grid, eased),
				limits: toLimits,
				xMorph: { progress: eased, newLabels, newValues },
			});
			st.raf = requestAnimationFrame(step);
		};
		st.raf = requestAnimationFrame(step);
		return undefined;
	}, [rangeKey, isPlaceholderData, target, duration]);

	useEffect(
		() => () => {
			const st = stateRef.current;
			if (st.raf !== null) cancelAnimationFrame(st.raf);
			st.raf = null;
		},
		[],
	);

	return frame;
}

/**
 * 区间切换的淡出淡入：先淡出 87ms，到点再应用新区间，随后淡入 87ms，合计约 175ms。
 * 区间延迟应用，旧图在淡出期间原地保持不动，不会先跳数据再淡。
 */
function useFadedValue<T>(value: T, half = 87) {
  const [shown, setShown] = useState(value);
  const [fading, setFading] = useState(false);
  const shownRef = useRef(shown);
  shownRef.current = shown;

  useEffect(() => {
    if (shownRef.current === value) {
      setFading(false);
      return undefined;
    }
    setFading(true);
    const timer = window.setTimeout(() => {
      setShown(value);
      setFading(false);
    }, half);
    return () => window.clearTimeout(timer);
  }, [value, half]);

  return { shown, fading };
}

/** 内容区淡入淡出的类名，单程 87ms，和分段控件滑块的 175ms 对齐 */
function fadeClass(fading: boolean) {
  return `transition-opacity duration-[87ms] ${
    fading ? "pointer-events-none opacity-0" : "opacity-100"
  }`;
}

/**
 * 首屏加载：骨架先停留，数据到达后淡出 87ms 再交棒给内容，
 * 避免浅色占位块突然消失。有缓存时（loading 从 false 开始）直接出内容，不播动画。
 */
function ChartSwap({
  loading,
  skeleton,
  children,
}: {
  loading: boolean;
  skeleton: ReactNode;
  children: ReactNode;
}) {
  const [phase, setPhase] = useState<"load" | "out" | "ready">(
    loading ? "load" : "ready",
  );

  useEffect(() => {
    if (loading) {
      setPhase("load");
      return;
    }
    setPhase((prev) => (prev === "load" ? "out" : prev));
  }, [loading]);

  useEffect(() => {
    if (phase !== "out") return undefined;
    const timer = window.setTimeout(() => setPhase("ready"), 87);
    return () => window.clearTimeout(timer);
  }, [phase]);

  return (
    <div className={fadeClass(phase === "out")}>
      {phase === "ready" ? children : skeleton}
    </div>
  );
}

function healthQuery() {
  return {
    queryKey: ["healthz"],
    queryFn: fetchHealth,
    refetchInterval: 2000,
    staleTime: 0,
  };
}

function FlowDiagram() {
  const { provider } = useProviderFilter();
  return (
    <div className="relative flex h-28 items-center overflow-hidden rounded-tile bg-canvas">
      <style>{`
        @keyframes tm-beam {
          0% { left: 0%; opacity: 0; }
          4% { opacity: 1; }
          46% { left: 100%; opacity: 1; }
          54% { left: 100%; opacity: .55; }
          96% { left: 0%; opacity: 1; }
          100% { left: 0%; opacity: 0; }
        }
      `}</style>
      <div className="relative z-10 grid w-full grid-cols-3 items-center gap-2 px-4 text-center">
        <div>
          <div className="mx-auto flex h-10 w-10 items-center justify-center rounded-control border border-border bg-card text-muted">
            <Cpu className="h-5 w-5" />
          </div>
          <p className="mt-2 text-xs text-muted">客户端</p>
        </div>
        <div>
          <div className="mx-auto flex h-10 w-10 items-center justify-center rounded-control border border-accent/30 bg-card">
            <img src={`${import.meta.env.BASE_URL}${providerInfo(provider).logo}`} alt="" className="h-6 w-6" />
          </div>
          <p className="mt-2 text-xs font-medium text-ink">Many Mouth</p>
        </div>
        <div>
          <div className="mx-auto flex h-10 w-10 items-center justify-center rounded-control border border-border bg-card text-muted">
            <ArrowUpRight className="h-5 w-5" />
          </div>
          <p className="mt-2 text-xs text-muted">上游服务</p>
        </div>
      </div>
      <div
        className="pointer-events-none absolute top-[44px] z-0 h-px bg-border"
        style={{
          left: "calc(16px + (100% - 48px) / 6)",
          right: "calc(16px + (100% - 48px) / 6)",
        }}
      >
        <span
          className="absolute -top-1 h-2 w-2 -translate-x-1/2 rounded-full bg-accent shadow-[0_0_10px_3px_rgb(var(--color-accent)/0.35)] motion-reduce:hidden"
          style={{ animation: "tm-beam 10s cubic-bezier(0.65,0,0.35,1) infinite" }}
        />
      </div>
    </div>
  );
}

const TrendAreaChart = memo(function TrendAreaChart({
  data,
  active,
  chartKey,
  yMax,
  xMorph,
}: {
  data: DashboardMetrics["trend"];
  active: boolean;
  chartKey: string;
  yMax: number;
  xMorph: XMorph | null;
}) {
  const [wrapRef, width] = useMeasuredWidth<HTMLDivElement>();
  const labels = data.map((item) => item.day);
  const axisWidth = Math.max(0, width - 74);
  return (
    <div ref={wrapRef} className="h-64 w-full">
      <ResponsiveContainer width="100%" height="100%">
        <AreaChart key={chartKey} data={data} margin={{ top: 8, right: 22, left: -16, bottom: 0 }}>
          <defs>
            <linearGradient id="tm-success" x1="0" y1="0" x2="0" y2="1">
              <stop offset="0%" stopColor="rgb(var(--color-accent))" stopOpacity={0.28} />
              <stop offset="100%" stopColor="rgb(var(--color-accent))" stopOpacity={0.02} />
            </linearGradient>
            <linearGradient id="tm-error" x1="0" y1="0" x2="0" y2="1">
              <stop offset="0%" stopColor="rgb(var(--color-danger))" stopOpacity={0.3} />
              <stop offset="100%" stopColor="rgb(var(--color-danger))" stopOpacity={0.02} />
            </linearGradient>
          </defs>
          <CartesianGrid strokeDasharray="3 3" stroke="rgb(var(--color-border))" vertical={false} />
          <XAxis dataKey="day" tickLine={false} axisLine={false} interval={0} {...morphXAxisProps(labels, xMorph, axisWidth)} />
          <YAxis
            tick={CHART_TICK_STYLE}
            tickLine={false}
            axisLine={false}
            allowDecimals={false}
            {...fixedYAxisProps(yMax)}
          />
          <ChartTooltip
            contentStyle={CHART_TOOLTIP_CONTENT_STYLE}
            labelStyle={CHART_TOOLTIP_LABEL_STYLE}
            itemStyle={CHART_TOOLTIP_ITEM_STYLE}
            formatter={formatChartNumber}
          />
          <Area
            type="monotone"
            dataKey="requests"
            name="调用"
            stroke="rgb(var(--color-accent))"
            strokeWidth={2}
            fill="url(#tm-success)"
            isAnimationActive={active}
            animationDuration={1200}
          />
          <Area
            type="monotone"
            dataKey="errors"
            name="失败"
            stroke="rgb(var(--color-danger))"
            strokeWidth={2}
            fill="url(#tm-error)"
            isAnimationActive={active}
            animationDuration={1200}
          />
        </AreaChart>
      </ResponsiveContainer>
    </div>
  );
});

const UsageTrendLineChart = memo(function UsageTrendLineChart({
  data,
  active,
  chartKey,
  showDots,
  tokensMax,
  creditsMax,
  xMorph,
}: {
  data: typeof EMPTY_USAGE_SERIES;
  active: boolean;
  chartKey: string;
  showDots: boolean;
  tokensMax: number;
  creditsMax: number;
  xMorph: XMorph | null;
}) {
  const [wrapRef, width] = useMeasuredWidth<HTMLDivElement>();
  const labels = data.map((item) => item.date);
  const axisWidth = Math.max(0, width - 144);
  return (
    <div ref={wrapRef} className="h-56 w-full">
      <ResponsiveContainer width="100%" height="100%">
        <LineChart key={chartKey} data={data} margin={{ top: 8, right: 22, left: -8, bottom: 0 }}>
          <CartesianGrid strokeDasharray="3 3" stroke="rgb(var(--color-border))" vertical={false} />
          <XAxis dataKey="date" tickLine={false} axisLine={false} interval={0} {...morphXAxisProps(labels, xMorph, axisWidth)} />
          <YAxis
            yAxisId="tokens"
            tick={CHART_TICK_STYLE}
            tickLine={false}
            axisLine={false}
            width={56}
            tickFormatter={(value) => formatTokenCount(value)}
            {...fixedYAxisProps(tokensMax)}
          />
          <YAxis
            yAxisId="credits"
            orientation="right"
            tick={CHART_TICK_STYLE}
            tickLine={false}
            axisLine={false}
            width={44}
            {...fixedYAxisProps(creditsMax)}
          />
          <ChartTooltip
            contentStyle={CHART_TOOLTIP_CONTENT_STYLE}
            labelStyle={CHART_TOOLTIP_LABEL_STYLE}
            itemStyle={CHART_TOOLTIP_ITEM_STYLE}
            formatter={formatUsageTooltip}
          />
          <Line
            yAxisId="tokens"
            type="monotone"
            dataKey="tokens"
            name="Token"
            stroke="rgb(var(--color-accent))"
            strokeWidth={2}
            dot={showDots}
            isAnimationActive={active}
            animationDuration={1200}
          />
          <Line
            yAxisId="credits"
            type="monotone"
            dataKey="credits"
            name="积分"
            stroke="rgb(var(--color-warning))"
            strokeWidth={2}
            dot={showDots}
            isAnimationActive={active}
            animationDuration={1200}
          />
        </LineChart>
      </ResponsiveContainer>
    </div>
  );
});

const CreditLineChart = memo(function CreditLineChart({
  data,
  active,
  chartKey,
  showDots,
  yMax,
  xMorph,
}: {
  data: typeof EMPTY_CREDIT_SERIES;
  active: boolean;
  chartKey: string;
  showDots: boolean;
  yMax: number;
  xMorph: XMorph | null;
}) {
  const [wrapRef, width] = useMeasuredWidth<HTMLDivElement>();
  const labels = data.map((item) => item.date);
  const axisWidth = Math.max(0, width - 74);
  return (
    <div ref={wrapRef} className="h-56 w-full">
      <ResponsiveContainer width="100%" height="100%">
        <LineChart key={chartKey} data={data} margin={{ top: 8, right: 22, left: -16, bottom: 0 }}>
          <CartesianGrid strokeDasharray="3 3" stroke="rgb(var(--color-border))" vertical={false} />
          <XAxis dataKey="date" tickLine={false} axisLine={false} interval={0} {...morphXAxisProps(labels, xMorph, axisWidth)} />
          <YAxis tick={CHART_TICK_STYLE} tickLine={false} axisLine={false} {...fixedYAxisProps(yMax)} />
          <ChartTooltip
            contentStyle={CHART_TOOLTIP_CONTENT_STYLE}
            labelStyle={CHART_TOOLTIP_LABEL_STYLE}
            itemStyle={CHART_TOOLTIP_ITEM_STYLE}
            formatter={formatChartNumber}
          />
          <Line
            type="monotone"
            dataKey="income"
            name="收入"
            stroke="rgb(var(--color-accent))"
            strokeWidth={2}
            dot={showDots}
            isAnimationActive={active}
            animationDuration={1200}
          />
          <Line
            type="monotone"
            dataKey="expense"
            name="支出"
            stroke="rgb(var(--color-danger))"
            strokeWidth={2}
            dot={showDots}
            isAnimationActive={active}
            animationDuration={1200}
          />
        </LineChart>
      </ResponsiveContainer>
    </div>
  );
});

export function DashboardPage() {
  return <TraeDashboardPage />;
}

/**
 * 切换区间或后端时沿用上一份数据当占位：卡片不卸载、不塌成骨架，避免重排变形；
 * 新数据到达前保持原高度，配合淡入淡出与入场动画切换。
 */
function keepPrevious<T>(previous: T | undefined): T | undefined {
  return previous;
}

/**
 * 占位期间沿用旧后端的图表键，等新后端真实数据到达后再切键，
 * 让趋势图用新数据重新挂载并重播入场动画。
 */
function useSettledProvider(provider: ProviderId, isPlaceholderData: boolean): ProviderId {
  const [settled, setSettled] = useState(provider);
  useLayoutEffect(() => {
    if (!isPlaceholderData) setSettled(provider);
  }, [isPlaceholderData, provider]);
  return settled;
}

function TraeDashboardPage() {
  const { provider } = useProviderFilter();
  const [creditRange, setCreditRange] = useState<"week" | "month">("week");
  const [usageTrendRange, setUsageTrendRange] = useState<"week" | "month">("week");
  const [usageRange, setUsageRange] = useState<"7d" | "14d" | "30d">("14d");
  // 按钮立刻跟手，图表与汇总数字延后 87ms 再切，中间用淡出淡入遮住跳变
  const usageFade = useFadedValue(usageRange);
  const usageTrendFade = useFadedValue(usageTrendRange);
  const creditFade = useFadedValue(creditRange);

  // 页面可见时每 2 秒刷新；标签页隐藏时暂停，切回来 React Query 自动补一次
  const LIVE = { refetchInterval: 2_000, staleTime: 0 } as const;
  const metrics = useQuery({
    queryKey: ["admin", "metrics", provider, usageFade.shown],
    queryFn: () =>
      apiGet<DashboardMetrics>(`/metrics${queryString({ range: usageFade.shown })}`),
    placeholderData: keepPrevious,
    ...LIVE,
  });
  const accounts = useQuery({
    queryKey: ["admin", "accounts", provider],
    queryFn: () => apiGet<AccountListResponse>("/accounts"),
    placeholderData: keepPrevious,
    ...LIVE,
  });
  const credits = useQuery({
    queryKey: ["admin", "credits", provider],
    queryFn: () => apiGet<CreditSummary>("/credits"),
    placeholderData: keepPrevious,
    ...LIVE,
  });
  const creditHistory = useQuery({
    queryKey: ["admin", "credits", "history", provider, creditFade.shown],
    queryFn: () =>
      apiGet<{ series: { date: string; income: number; expense: number }[]; totals: { income: number; expense: number; net: number } }>(
        `/credits/history${queryString({ range: creditFade.shown })}`,
      ),
    placeholderData: keepPrevious,
    refetchInterval: 60_000,
  });
  const usageHistory = useQuery({
    queryKey: ["admin", "usage", "history", provider, usageTrendFade.shown],
    queryFn: () =>
      apiGet<{
        series: {
          date: string;
          requests: number;
          prompt_tokens: number;
          completion_tokens: number;
          tokens: number;
          credits: number;
        }[];
        totals: {
          requests: number;
          errors: number;
          prompt_tokens: number;
          completion_tokens: number;
          tokens: number;
          credits: number;
          first_token_total: number;
          first_token_count: number;
          billed_cached: number;
          billed_prompt: number;
          billed_count: number;
        };
      }>(`/usage/history${queryString({ range: usageTrendFade.shown })}`),
    placeholderData: keepPrevious,
    refetchInterval: 60_000,
  });
  const health = useQuery(healthQuery());
  const update = useQuery({
    queryKey: ["admin", "update"],
    queryFn: () => apiGet<UpdateInfo>("/update"),
    refetchInterval: 3_600_000,
    staleTime: 3_600_000,
  });

  const rows = accounts.data?.accounts ?? EMPTY_ACCOUNTS;
  const { normal, abnormal, invalid } = useMemo(() => {
    let normalCount = 0;
    let abnormalCount = 0;
    let invalidCount = 0;
    for (const row of rows) {
      if (row.status === "active" && row.model_requests_enabled !== false) {
        normalCount += 1;
      } else if (row.status === "cooldown") {
        abnormalCount += 1;
      } else if (
        row.status === "relogin_required" ||
        row.status === "invalid" ||
        row.status === "risk_blocked"
      ) {
        invalidCount += 1;
      }
    }
    return { normal: normalCount, abnormal: abnormalCount, invalid: invalidCount };
  }, [rows]);
  // 汇总 7 天内到期的临期积分，用于「剩余积分」卡片底部说明
  const expiring7 = useMemo(() => {
    const now = Date.now() / 1000;
    let total = 0;
    for (const item of credits.data?.accounts ?? []) {
      for (const pack of item.expiring ?? []) {
        if (pack.expire_at > now && pack.expire_at <= now + 7 * 86400) {
          total += pack.remaining;
        }
      }
    }
    return total;
  }, [credits.data?.accounts]);
  const today = metrics.data?.today;
  const usage = metrics.data?.usage;
  const creditData = creditHistory.data;
  const historyTotals = creditData?.totals;
  const usageTotals = usageHistory.data?.totals;
  const usageCacheRate = usageTotals?.billed_prompt
    ? Math.round((usageTotals.billed_cached / usageTotals.billed_prompt) * 1000) / 10
    : 0;
  // 后端切换：占位期沿用旧图表键，新数据到达后再换键并重播入场动画
  const trendProvider = useSettledProvider(provider, metrics.isPlaceholderData);
  const creditProvider = useSettledProvider(provider, creditHistory.isPlaceholderData);
  const usageProvider = useSettledProvider(provider, usageHistory.isPlaceholderData);
  // 区间切换：逐帧插值驱动曲线变形，中途再切也能从当前画面接续
  const trendMorph = useRangeMorphData(
    metrics.data?.trend ?? EMPTY_TREND,
    usageFade.shown,
    metrics.isPlaceholderData,
    TREND_KEYS,
    "day",
    800,
    TREND_AXIS_GROUPS,
  );
  const creditMorph = useRangeMorphData(
    creditData?.series ?? EMPTY_CREDIT_SERIES,
    creditFade.shown,
    creditHistory.isPlaceholderData,
    CREDIT_KEYS,
    "date",
    800,
    CREDIT_AXIS_GROUPS,
  );
  const usageMorph = useRangeMorphData(
    usageHistory.data?.series ?? EMPTY_USAGE_SERIES,
    usageTrendFade.shown,
    usageHistory.isPlaceholderData,
    USAGE_TREND_KEYS,
    "date",
  );
  const trend = trendMorph.data;
  const creditSeries = creditMorph.data;
  const usageSeries = usageMorph.data;
  const trendYMax = Math.max(trendMorph.limits.requests ?? 0, trendMorph.limits.errors ?? 0);
  const creditYMax = Math.max(creditMorph.limits.income ?? 0, creditMorph.limits.expense ?? 0);
  // 入场动画只在首次加载与切换后端时播放；区间切换走数据平滑过渡
  const animateTrend = useEntranceChart(
    trend,
    !metrics.isPlaceholderData && trend.length > 0,
    trendProvider,
  );
  const animateCredit = useEntranceChart(
    creditSeries,
    !creditHistory.isPlaceholderData && creditSeries.length > 0,
    creditProvider,
  );
  const animateUsage = useEntranceChart(
    usageSeries,
    !usageHistory.isPlaceholderData && usageSeries.length > 0,
    usageProvider,
  );

  const healthRows = useMemo(
    () => [
      [
        "运行模式",
        provider === "trae" ? health.data?.mode || "IDE / SOLO" : "客户端",
      ],
      ["账号总数", String(rows.length)],
      ["正常账号", String(normal)],
      ["粘性会话", String(metrics.data?.upstream?.sticky_sessions ?? 0)],
      ["服务版本", health.data?.version || metrics.data?.version || "—"],
    ],
    [
      health.data,
      rows.length,
      normal,
      metrics.data?.version,
      metrics.data?.upstream?.sticky_sessions,
      provider,
    ],
  );

  return (
    <>
      <PageHeader
        title="仪表盘"
        description="账号健康与调用概览，每 2 秒自动刷新"
        actions={
          <Button variant="outline" asChild>
            <Link to="/accounts">
              <Users className="h-4 w-4" />
              管理账号
            </Link>
          </Button>
        }
      />

      <div className="mb-4 grid grid-cols-2 gap-3 md:grid-cols-3 lg:grid-cols-6">
        <StatCard
          label="剩余积分"
          loading={credits.isLoading}
          value={
            credits.data?.available === null || credits.data?.available === undefined ? (
              "—"
            ) : (
              formatNumber(credits.data.available)
            )
          }
          hint={
            expiring7 > 0 ? (
              <>
                7 天内到期积分 ·
                <span className="text-warning">{formatNumber(expiring7)}</span>
              </>
            ) : (
              "7 天内到期积分 · 无"
            )
          }
          tone="success"
          icon={<Coins className="h-4 w-4" />}
        />
        <StatCard
          label="今日已用"
          loading={metrics.isLoading}
          value={formatNumber(today?.credits ?? 0)}
          hint="按账单逐请求累计的真实扣费"
          icon={<Activity className="h-4 w-4" />}
        />
        <StatCard
          label="今日 Token"
          loading={metrics.isLoading}
          value={formatTokenCount(today?.tokens ?? 0)}
          hint="prompt + completion"
          icon={<Cpu className="h-4 w-4" />}
        />
        <StatCard
          label="正常账号"
          loading={accounts.isLoading}
          value={formatNumber(normal)}
          hint="状态正常"
          tone="success"
          icon={<Users className="h-4 w-4" />}
        />
        <StatCard
          label="异常账号"
          loading={accounts.isLoading}
          value={formatNumber(abnormal)}
          hint="上游错误 / 风控冷却中"
          tone="warning"
          icon={<Clock3 className="h-4 w-4" />}
        />
        <StatCard
          label="失效账号"
          loading={accounts.isLoading}
          value={formatNumber(invalid)}
          hint="需要重新登录"
          tone="danger"
          icon={<TriangleAlert className="h-4 w-4" />}
        />
      </div>

      <div className="mb-4 grid gap-4 lg:grid-cols-3">
        <SectionCard
          className="flex h-full flex-col lg:col-span-2"
          contentClassName="flex flex-1 flex-col"
          title={`近 ${usageFade.shown.replace("d", "")} 天调用趋势`}
          description="成功与失败调用数"
          actions={
            <SegmentedControl
              ariaLabel="趋势区间"
              size="sm"
              value={usageRange}
              onChange={setUsageRange}
              options={USAGE_RANGE_OPTIONS}
            />
          }
        >
          <ChartSwap
            loading={metrics.isLoading}
            skeleton={<Skeleton className="h-64 w-full rounded-tile" />}
          >
          {trend.length ? (
            <>
              <TrendAreaChart
                data={animateTrend.data}
                active={animateTrend.active}
                chartKey={trendProvider}
                yMax={trendYMax}
                xMorph={trendMorph.xMorph}
              />
              <div className="mt-4 grid grid-cols-2 gap-3 border-t border-border pt-3 text-xs text-muted md:grid-cols-4">
                <div>
                  总调用
                  <p className="mt-1 text-base font-medium tabular-nums text-ink">
                    {formatNumber(usage?.requests ?? 0)}
                  </p>
                </div>
                <div>
                  总错误
                  <p className="mt-1 text-base font-medium tabular-nums text-danger">
                    {formatNumber(usage?.errors ?? 0)}
                  </p>
                </div>
                <div>
                  Token
                  <p className="mt-1 text-base font-medium tabular-nums text-ink">
                    {formatTokenCount(usage?.total_tokens ?? 0)}
                  </p>
                </div>
                <div>
                  平均首字
                  <p className="mt-1 text-base font-medium tabular-nums text-ink">
                    {formatDuration(usage?.avg_first_token_ms ?? 0)}
                  </p>
                </div>
              </div>
            </>
          ) : (
            <EmptyState
              title="暂无统计数据"
              description="近 14 天暂无调用记录"
            />
          )}
          </ChartSwap>
        </SectionCard>

        <SectionCard
          className="flex h-full flex-col"
          contentClassName="flex flex-1 flex-col"
          title="运行状态"
          description="转发链路状态与账号池概况"
        >
          <FlowDiagram />
          <dl className="mt-4 flex flex-1 flex-col divide-y divide-border/70 text-13">
            {healthRows.map(([label, value]) => (
              <div
                key={label}
                className={cn(
                  "flex flex-1 justify-between gap-4 py-2.5",
                  label === "服务版本" ? "items-end pb-1" : "items-center",
                )}
              >
                <dt className="text-muted">{label}</dt>
                <dd className={cn(label === "运行模式" ? "font-medium text-accent" : "text-ink")}>
                  <span className="inline-flex items-center gap-1.5">
                    {value}
                    {label === "服务版本" && update.data?.available ? (
                      <Hint label={`发现新版本 ${update.data.latest}，点击前往更新`}>
                        <Link
                          to="/settings?focus=update#system"
                          aria-label={`发现新版本 ${update.data.latest}`}
                          className="inline-flex h-5 w-5 items-center justify-center rounded-full bg-accent/10 text-accent transition-colors hover:bg-accent hover:text-white"
                        >
                          <ArrowUp className="h-3.5 w-3.5" />
                        </Link>
                      </Hint>
                    ) : null}
                  </span>
                </dd>
              </div>
            ))}
          </dl>
        </SectionCard>
      </div>

      <SectionCard
        className="mb-4"
        title="使用趋势"
        description="本周/本月每日 Token 与积分消耗（Asia/Shanghai）"
        actions={
          <SegmentedControl
            ariaLabel="使用趋势区间"
            size="sm"
            value={usageTrendRange}
            onChange={setUsageTrendRange}
            options={RANGE_OPTIONS}
          />
        }
      >
        <ChartSwap
          loading={usageHistory.isLoading}
          skeleton={<Skeleton className="h-56 w-full rounded-tile" />}
        >
          <>
            <div className="mb-4 grid grid-cols-3 gap-3">
              {[
                ["Token 消耗", formatTokenCount(usageTotals?.tokens ?? 0), "text-ink"],
                ["积分消耗", formatNumber(usageTotals?.credits ?? 0), "text-danger"],
                ["调用次数", formatNumber(usageTotals?.requests ?? 0), "text-ink"],
              ].map(([label, value, tone]) => (
                <div key={String(label)} className="rounded-tile bg-canvas p-3">
                  <p className="text-xs text-muted">{label}</p>
                  <p className={cn("mt-1 text-lg font-medium tabular-nums", tone)}>
                    {value}
                  </p>
                </div>
              ))}
            </div>
            <UsageTrendLineChart
              data={animateUsage.data}
              active={animateUsage.active}
              chartKey={usageProvider}
              showDots={usageSeries.length <= 2}
              tokensMax={usageMorph.limits.tokens ?? 0}
              creditsMax={usageMorph.limits.credits ?? 0}
              xMorph={usageMorph.xMorph}
            />
            <div className="mt-3 flex flex-wrap gap-x-6 gap-y-1 border-t border-border/70 pt-3 text-xs text-muted">
              <span>
                输入 Token{" "}
                <span className="font-medium tabular-nums text-ink">
                  {formatTokenCount(usageTotals?.prompt_tokens ?? 0)}
                </span>
              </span>
              <span>
                输出 Token{" "}
                <span className="font-medium tabular-nums text-ink">
                  {formatTokenCount(usageTotals?.completion_tokens ?? 0)}
                </span>
              </span>
              <Hint label="只统计账单已回查的请求">
                <span>
                  缓存命中{" "}
                  <span
                    className={cn(
                      "font-medium tabular-nums",
                      usageCacheRate < 90 ? "text-warning" : "text-ink",
                    )}
                  >
                    {usageCacheRate.toFixed(1)}%
                  </span>
                </span>
              </Hint>
              <span>
                已结算{" "}
                <span className="font-medium tabular-nums text-ink">
                  {formatNumber(usageTotals?.billed_count ?? 0)}
                </span>{" "}
                / {formatNumber(usageTotals?.requests ?? 0)}
              </span>
            </div>
          </>
        </ChartSwap>
      </SectionCard>

      <SectionCard
        title="积分收支"
        description="收入来自新账号积分、签到与奖励等，支出按每日积分消耗统计（Asia/Shanghai）"
        actions={
          <SegmentedControl
            ariaLabel="统计区间"
            size="sm"
            value={creditRange}
            onChange={setCreditRange}
            options={RANGE_OPTIONS}
          />
        }
      >
        <ChartSwap
          loading={creditHistory.isLoading}
          skeleton={<Skeleton className="h-56 w-full rounded-tile" />}
        >
          {creditSeries.length ? (
          <>
            <div className="mb-4 grid grid-cols-3 gap-3">
              {[
                ["收入", historyTotals?.income ?? 0, "text-success"],
                ["支出", historyTotals?.expense ?? 0, "text-danger"],
                ["净增", historyTotals?.net ?? 0, (historyTotals?.net ?? 0) >= 0 ? "text-success" : "text-danger"],
              ].map(([label, value, tone]) => (
                <div key={String(label)} className="rounded-tile bg-canvas p-3">
                  <p className="text-xs text-muted">{label}</p>
                  <p className={cn("mt-1 text-lg font-medium tabular-nums", tone)}>
                    {Number(value) >= 0 ? "+" : ""}
                    {formatNumber(value)}
                  </p>
                </div>
              ))}
            </div>
            <CreditLineChart
              data={animateCredit.data}
              active={animateCredit.active}
              chartKey={creditProvider}
              showDots={creditSeries.length <= 2}
              yMax={creditYMax}
              xMorph={creditMorph.xMorph}
            />
          </>
        ) : (
          <EmptyState
            title="暂无收支记录"
            description={
              credits.data?.supported
                ? "自本次部署起统计：收入来自签到与充值，支出按逐请求账单回查"
                : "收支接口不可用，请检查服务状态"
            }
          />
        )}
        </ChartSwap>
      </SectionCard>
    </>
  );
}

