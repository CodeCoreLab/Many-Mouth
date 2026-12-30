import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from "react";

// 区间变形时的横轴刻度信息：动画网格里代表各新日期的行标签，与显示用的日期一一对应。
export type XMorph = {
  progress: number;
  newLabels: string[];
  newValues: string[];
};

/** 监听容器宽度，用于决定横轴最多显示多少个日期刻度。 */
export function useMeasuredWidth<T extends HTMLElement>() {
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
export function morphXAxisProps(labels: string[], xMorph: XMorph | null, axisWidth: number) {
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

/**
 * 只在首次加载或切换后端（trigger 变化）时从头播放入场动画。
 *
 * Recharts 在 data 变化时会重新定向动画；仪表盘会定时轮询，若动画期间吃到
 * 轮询结果，曲线会中途跳变。这里按后端重播：触发瞬间进入播放态，
 * 图表随之重挂载，动画期间冻结当前数据，结束后再恢复实时数据。
 * 同一后端内的轮询与区间切换不重播入场动画。
 */
export function useEntranceChart<T>(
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
      setAnim((prev) =>
        prev.playing || prev.snapshot !== null
          ? { trigger: prev.trigger, snapshot: null, playing: false }
          : prev,
      );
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
export function niceTicks(max: number): number[] {
  if (!(max > 0)) return [];
  const step = max / 4;
  return [0, 1, 2, 3, 4].map((i) => Number((step * i).toPrecision(12)));
}

/** 纵轴实际显示上限：有数据时取对齐上限，全 0 时取 4（与 Recharts 默认零值刻度 [0,1,2,3,4] 一致）。 */
function axisUpperBound(max: number): number {
  return max > 0 ? max : 4;
}

/**
 * 固定纵轴配置：刻度与网格全程钉在目标区间位置，不随动画移动。
 * 必须开 allowDataOverflow，否则 Recharts 在曲线值高于目标上限（数值变小）时会按当前数据峰值撑大 domain，
 * 导致按目标上限生成的 ticks 全挤在底部再逐帧跳开。
 */
export function fixedYAxisProps(max: number): {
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
function buildMorphGrid(
  oldCount: number,
  newCount: number,
  labelKey: string,
  keys: readonly string[],
): Record<string, unknown>[] {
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

export type MorphFrame<T> = { data: T[]; limits: Record<string, number>; xMorph: XMorph | null };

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

/**
 * 纵轴上限直接切到目标值时，把起点曲线按「当前轴上限 → 目标轴上限」等比换算到目标坐标系。
 * 换算后第一帧曲线像素位置与切换前完全重合（不顶出图表、不突然压低），随后在目标轴内插值到真实目标值，
 * 且起止两端都落在 [0, 目标轴上限] 内，插值全程不越界。
 */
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
 * - 缩小范围（点数变少）：网格取旧曲线（保留旧日期轴），把新曲线采样到旧网格上变形，结束后换成新网格；
 * - 扩大范围（点数变多）：网格取新曲线（新日期轴），把旧曲线采样到新网格上作为起点。
 * 纵轴 limits 直接取目标区间上限（刻度数字不做动画），起点曲线先等比换算到该上限对应的坐标系再插值。
 * axisGroups 用于声明共用同一根固定纵轴的字段（如 requests + errors 共用一个 Y 轴）；
 * 不传则每个字段各自对应一根纵轴；传入后未列出的字段（如隐藏自动轴）不做换算。
 * 同时返回横轴标签过渡 xMorph（让底部日期刻度跟着动画渐进变化）。
 */
export function useRangeMorphData<T extends object>(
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
export function useFadedValue<T>(value: T, half = 87) {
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
export function fadeClass(fading: boolean) {
  return `transition-opacity duration-[87ms] ${
    fading ? "pointer-events-none opacity-0" : "opacity-100"
  }`;
}

/**
 * 首屏加载：骨架先停留，数据到达后淡出 87ms 再交棒给内容，
 * 避免浅色占位块突然消失。有缓存时（loading 从 false 开始）直接出内容，不播动画。
 */
export function ChartSwap({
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
