import { memo, useEffect, useRef, useState, type MouseEvent as ReactMouseEvent, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { Activity, Boxes, Gauge, KeyRound, Users } from "lucide-react";
import {
  CartesianGrid,
  Line,
  LineChart,
  ResponsiveContainer,
  Tooltip as ChartTooltip,
  XAxis,
  YAxis,
} from "recharts";
import { apiGet, errorMessage, queryString } from "../lib/api";
import {
  CHART_TICK_STYLE,
  CHART_TOOLTIP_CONTENT_STYLE,
  CHART_TOOLTIP_ITEM_STYLE,
  CHART_TOOLTIP_LABEL_STYLE,
  formatChartTokens,
  formatUsageTooltip,
} from "../lib/chart";
import { PROVIDERS, providerInfo } from "../lib/providers";
import { cn } from "../lib/cn";
import { formatNumber, formatTokenCount } from "../lib/format";
import { PageHeader, SectionCard, StatCard } from "../components/patterns";
import { Hint } from "../components/ui/hint";
import { RollingNumber } from "../components/ui/rolling-number";
import { SegmentedControl } from "../components/ui/segmented";
import { Skeleton } from "../components/ui/skeleton";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "../components/ui/select";

type Period = "day" | "month" | "year";
type TrendRange = "month" | "year";
type RankRange = "day" | "week" | "month" | "all";

type TrendPoint = {
  label: string;
  tokens: number;
  credits: number;
  requests: number;
  prompt_tokens: number;
  completion_tokens: number;
  cached_tokens: number;
};

type UsageTrend = {
  ok: boolean;
  range: TrendRange;
  series: TrendPoint[];
  totals: {
    tokens: number;
    credits: number;
    requests: number;
    prompt_tokens: number;
    completion_tokens: number;
    cached_tokens: number;
    cache_hit_rate: number;
    billed_count: number;
  };
};

type UsageRow = {
  id: string;
  name: string;
  requests: number;
  tokens: number;
  credits: number;
  token_share: number;
  credit_share: number;
};

type LiveProvider = {
  active: number;
  limit: number;
  accounts: number;
  models: number;
  avg_tokens_per_second: number;
};

type UsageOverview = {
  ok: boolean;
  period: Period;
  range: { start: number; end: number; start_day: string; end_day: string };
  live: {
    concurrency: { active: number; limit: number; accounts: number; models: number };
    avg_tokens_per_second: number;
    by_provider?: Record<string, LiveProvider>;
    request_rate: {
      per_minute: number[];
      today_avg: number;
      today_peak: number;
      max_peak: number;
      min_peak: number;
    };
  };
  month: { tokens: number; credits: number; models: number };
  summary: {
    requests: number;
    errors: number;
    prompt_tokens: number;
    completion_tokens: number;
    tokens: number;
    credits: number;
    models: number;
  };
  breakdown_range?: RankRange;
  breakdown_totals?: {
    tokens: number;
    credits: number;
    requests: number;
  };
  by_key: UsageRow[];
  by_model: UsageRow[];
};

const RANK_RANGE_OPTIONS = [
  { value: "day", label: "今日" },
  { value: "week", label: "本周" },
  { value: "month", label: "本月" },
  { value: "all", label: "全部" },
] as const;

const PERIOD_LABEL: Record<Period, string> = {
  day: "今日",
  month: "本月",
  year: "本年",
};

const TREND_RANGE_OPTIONS = [
  { value: "month", label: "本月" },
  { value: "year", label: "本年" },
] as const;

function BackendSelect({
  value,
  onChange,
  allowAll = true,
}: {
  value: string;
  onChange: (value: string) => void;
  allowAll?: boolean;
}) {
  return (
    <Select value={value} onValueChange={onChange}>
      <SelectTrigger className="w-28" aria-label="后端筛选">
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        {allowAll ? <SelectItem value="all">全部</SelectItem> : null}
        {PROVIDERS.map((provider) => (
          <SelectItem key={provider.id} value={provider.id}>
            {provider.label}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}

const EMPTY_TREND_POINTS: TrendPoint[] = [];
const EMPTY_USAGE_ROWS: UsageRow[] = [];
const EMPTY_PER_MINUTE: number[] = [];

/** 与仪表盘一致：每次切换区间都重播一次入场动画，动画期间冻结该区间数据。 */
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
  const active = ready && (anim.playing || anim.trigger !== trigger);
  const shown = anim.trigger === trigger ? (anim.snapshot ?? data) : data;

  useEffect(() => {
    if (!active) return undefined;
    setAnim({ trigger, snapshot: data, playing: true });
    const timer = window.setTimeout(() => {
      setAnim({ trigger, snapshot: null, playing: false });
    }, duration + 500);
    return () => window.clearTimeout(timer);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [active, trigger, duration]);

  return { data: shown, active };
}

/** 区间切换淡出淡入：先淡出 87ms，应用新区间后再淡入 87ms。 */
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

function fadeClass(fading: boolean) {
  return `transition-opacity duration-[87ms] ${
    fading ? "pointer-events-none opacity-0" : "opacity-100"
  }`;
}

/** 首屏加载：骨架淡出 87ms 后交棒给内容，与仪表盘一致。 */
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

const RequestRateCard = memo(function RequestRateCard({
  perMinute,
  todayAvg,
  todayPeak,
  maxPeak,
  minPeak,
}: {
  perMinute: number[];
  todayAvg: number;
  todayPeak: number;
  maxPeak: number;
  minPeak: number;
}) {
  const max = Math.max(1, ...perMinute);
  const current = perMinute[perMinute.length - 1] ?? 0;
  const chartRef = useRef<HTMLDivElement>(null);
  const [hover, setHover] = useState<{ index: number; x: number; y: number } | null>(null);

  function handleChartMove(event: ReactMouseEvent<HTMLDivElement>) {
    const el = chartRef.current;
    if (!el || perMinute.length === 0) return;
    const rect = el.getBoundingClientRect();
    const x = Math.min(Math.max(event.clientX - rect.left, 0), rect.width);
    const y = event.clientY - rect.top;
    const index = Math.min(
      perMinute.length - 1,
      Math.max(0, Math.floor((x / Math.max(1, rect.width)) * perMinute.length)),
    );
    const clampedX = Math.min(Math.max(x, 84), Math.max(84, rect.width - 84));
    setHover({ index, x: clampedX, y });
  }

  return (
    <div className="flex h-full flex-col rounded-card border border-border bg-card px-5 py-4 shadow-soft">
      <div className="flex items-start justify-between gap-3">
        <div>
          <p className="text-13 font-medium text-ink">请求速率</p>
          <p className="mt-1 text-xs text-muted">近 24 分钟每分钟请求数</p>
        </div>
        <p className="text-28 font-medium tabular-nums leading-8 text-ink">
          <RollingNumber value={current} format={formatNumber} />
          <span className="ml-1 text-13 font-normal text-muted">/ min</span>
        </p>
      </div>
      <div
        ref={chartRef}
        onMouseMove={handleChartMove}
        onMouseLeave={() => setHover(null)}
        className="relative mt-5 flex min-h-24 flex-1 items-end gap-1"
      >
        {perMinute.map((value, index) => (
          <div key={index} className="flex h-full flex-1 items-end">
            <div
              className={
                index === perMinute.length - 1
                  ? "w-full rounded-t-[4px] bg-accent"
                  : "w-full rounded-t-[4px] bg-accent/35"
              }
              style={{
                height: `${value > 0 ? Math.max(8, (value / max) * 100) : 3}%`,
                minHeight: value > 0 ? 4 : 2,
              }}
            />
          </div>
        ))}
        {hover ? (
          <div
            className="pointer-events-none absolute z-10 -translate-x-1/2 whitespace-nowrap rounded-card border border-border bg-card px-3.5 py-2.5 text-xs text-ink shadow-dock"
            style={{
              left: hover.x,
              top: hover.y,
              transform:
                hover.y < 52
                  ? "translate(-50%, 10px)"
                  : "translate(-50%, calc(-100% - 10px))",
            }}
          >
            {perMinute.length - hover.index} 分钟前：{perMinute[hover.index]} 次
          </div>
        ) : null}
      </div>
      <div className="mt-4 grid grid-cols-4 gap-2 border-t border-border/70 pt-3">
        <div className="text-left">
          <p className="text-xs text-muted">今日均值</p>
          <p className="mt-0.5 text-13 font-medium tabular-nums text-ink">
            <RollingNumber value={todayAvg} format={formatNumber} />
            <span className="ml-0.5 text-xs font-normal text-muted">/min</span>
          </p>
        </div>
        <div className="text-center">
          <p className="text-xs text-muted">今日峰值</p>
          <p className="mt-0.5 text-13 font-medium tabular-nums text-ink">
            <RollingNumber value={todayPeak} format={formatNumber} />
            <span className="ml-0.5 text-xs font-normal text-muted">/min</span>
          </p>
        </div>
        <div className="text-center">
          <p className="text-xs text-muted">最大峰值</p>
          <p className="mt-0.5 text-13 font-medium tabular-nums text-ink">
            <RollingNumber value={maxPeak} format={formatNumber} />
            <span className="ml-0.5 text-xs font-normal text-muted">/min</span>
          </p>
        </div>
        <div className="text-right">
          <p className="text-xs text-muted">最小峰值</p>
          <p className="mt-0.5 text-13 font-medium tabular-nums text-ink">
            <RollingNumber value={minPeak} format={formatNumber} />
            <span className="ml-0.5 text-xs font-normal text-muted">/min</span>
          </p>
        </div>
      </div>
    </div>
  );
});

const BackendTrendSection = memo(function BackendTrendSection({
  backend,
  range,
}: {
  backend: string;
  range: TrendRange;
}) {
  const info = providerInfo(backend);
  const query = useQuery({
    queryKey: ["admin", "usage", "trend", range, backend],
    queryFn: () =>
      apiGet<UsageTrend>(
        `/usage/trend${queryString({ range, provider: backend })}`,
      ),
    refetchInterval: 15_000,
    staleTime: 0,
  });
  const series = query.data?.series ?? EMPTY_TREND_POINTS;
  const totals = query.data?.totals;
  const animateTrend = useEntranceChart(series, series.length > 0, `${range}:${backend}`);
  return (
    <div className="flex flex-col gap-3">
      <div className="flex items-center gap-2">
        <img
          src={`${import.meta.env.BASE_URL}${info.logo}`}
          alt=""
          className="h-4 w-4 shrink-0"
        />
        <p className="text-13 font-medium text-ink">{info.label}</p>
      </div>
      <ChartSwap
        loading={query.isLoading}
        skeleton={<Skeleton className="h-56 w-full rounded-tile" />}
      >
        <>
          <div className="mb-4 grid grid-cols-3 gap-3">
            {[
              ["Token 消耗", formatTokenCount(totals?.tokens ?? 0), "text-ink"],
              ["积分消耗", formatNumber(totals?.credits ?? 0), "text-danger"],
              ["调用次数", formatNumber(totals?.requests ?? 0), "text-ink"],
            ].map(([label, value, tone]) => (
              <div key={String(label)} className="rounded-tile bg-canvas p-3">
                <p className="text-xs text-muted">{label}</p>
                <p className={cn("mt-1 text-lg font-medium tabular-nums", tone)}>{value}</p>
              </div>
            ))}
          </div>
          <div className="h-56 w-full">
            <ResponsiveContainer width="100%" height="100%">
              <LineChart
                key={`${range}-${backend}`}
                data={animateTrend.data}
                margin={{ top: 8, right: 8, left: -8, bottom: 0 }}
              >
                <CartesianGrid strokeDasharray="3 3" stroke="rgb(var(--color-border))" vertical={false} />
                <XAxis
                  dataKey="label"
                  tick={CHART_TICK_STYLE}
                  tickLine={false}
                  axisLine={false}
                />
                <YAxis
                  yAxisId="tokens"
                  tick={CHART_TICK_STYLE}
                  tickLine={false}
                  axisLine={false}
                  tickFormatter={formatChartTokens}
                  width={56}
                />
                <YAxis
                  yAxisId="credits"
                  orientation="right"
                  tick={CHART_TICK_STYLE}
                  tickLine={false}
                  axisLine={false}
                  width={44}
                />
                <YAxis yAxisId="requests" orientation="right" hide />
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
                  stroke="rgb(var(--color-warning))"
                  strokeWidth={2}
                  dot={series.length <= 2}
                  isAnimationActive={animateTrend.active}
                  animationDuration={1200}
                />
                <Line
                  yAxisId="credits"
                  type="monotone"
                  dataKey="credits"
                  name="积分"
                  stroke={info.themeColor}
                  strokeWidth={2}
                  dot={series.length <= 2}
                  isAnimationActive={animateTrend.active}
                  animationDuration={1200}
                />
                <Line
                  yAxisId="requests"
                  type="monotone"
                  dataKey="requests"
                  name="调用次数"
                  stroke="rgb(var(--color-ink))"
                  strokeWidth={2}
                  dot={series.length <= 2}
                  isAnimationActive={animateTrend.active}
                  animationDuration={1200}
                />
              </LineChart>
            </ResponsiveContainer>
          </div>
          <div className="mt-3 flex flex-wrap gap-x-6 gap-y-1 border-t border-border/70 pt-3 text-xs text-muted">
            <span>
              输入 Token{" "}
              <span className="font-medium tabular-nums text-ink">
                {formatTokenCount(totals?.prompt_tokens ?? 0)}
              </span>
            </span>
            <span>
              输出 Token{" "}
              <span className="font-medium tabular-nums text-ink">
                {formatTokenCount(totals?.completion_tokens ?? 0)}
              </span>
            </span>
            <span>
              缓存命中{" "}
              <span className="font-medium tabular-nums text-warning">
                {formatNumber(totals?.cache_hit_rate ?? 0)}%
              </span>
            </span>
            <span>
              已结算{" "}
              <span className="font-medium tabular-nums text-ink">
                {formatNumber(totals?.billed_count ?? 0)}
              </span>{" "}
              / {formatNumber(totals?.requests ?? 0)}
            </span>
          </div>
        </>
      </ChartSwap>
    </div>
  );
});

const TrendCard = memo(function TrendCard({
  range,
  onRangeChange,
}: {
  range: TrendRange;
  onRangeChange: (value: TrendRange) => void;
}) {
  const trendFade = useFadedValue(range);
  return (
    <SectionCard
      title="使用趋势"
      description={
        trendFade.shown === "month"
          ? "本月每日 Token、积分与调用次数（Asia/Shanghai）"
          : "本年每月 Token、积分与调用次数（Asia/Shanghai）"
      }
      actions={
        <SegmentedControl
          ariaLabel="趋势范围"
          size="sm"
          value={range}
          onChange={onRangeChange}
          options={TREND_RANGE_OPTIONS}
        />
      }
      contentClassName={fadeClass(trendFade.fading)}
    >
      <div className="flex flex-col gap-6">
        {PROVIDERS.map((item) => (
          <BackendTrendSection key={item.id} backend={item.id} range={trendFade.shown} />
        ))}
      </div>
    </SectionCard>
  );
});

const RANK_COLORS = [
  "#f97316",
  "#0d9488",
  "#1e3a8a",
  "#eab308",
  "#dc2626",
  "#0891b2",
  "#7c3aed",
  "#16a34a",
];

const UsageRankSection = memo(function UsageRankSection({
  title,
  icon,
  rows,
  emptyText,
}: {
  title: string;
  icon: ReactNode;
  rows: UsageRow[];
  emptyText: string;
}) {
  return (
    <div className="flex min-h-0 flex-col">
      <div className="mb-2 flex items-center gap-1.5 text-13 font-medium text-ink">
        {icon}
        {title}
      </div>
      <div className="flex h-[200px] min-h-0 flex-col overflow-hidden rounded-card border border-border">
        {/* 表头与行放进同一个滚动容器：滚动条占宽时两者列宽一致，表头与数值不会左右错开 */}
        <div className="thin-scroll min-h-0 flex-1 overflow-y-auto">
          <div className="sticky top-0 z-10 grid grid-cols-[minmax(0,1fr)_72px_72px_72px] items-center gap-2 border-b border-border bg-card px-4 py-2.5 text-left text-xs text-muted">
            <span>名称</span>
            <span>使用 Token</span>
            <span>使用积分</span>
            <span>调用次数</span>
          </div>
          {rows.length === 0 ? (
            <p className="py-10 text-center text-xs text-muted">{emptyText}</p>
          ) : (
            rows.map((row, index) => {
              const color = RANK_COLORS[index % RANK_COLORS.length];
              return (
                <div
                  key={row.id || row.name}
                  className="grid grid-cols-[minmax(0,1fr)_72px_72px_72px] items-center gap-2 border-b border-border/70 px-4 py-3 text-left last:border-b-0"
                >
                  <div className="flex min-w-0 items-center justify-start gap-2">
                    <span
                      className="h-2 w-2 shrink-0 rounded-full"
                      style={{ background: color }}
                    />
                    <Hint label={row.name}>
                      <span className="truncate text-13 font-medium text-ink">
                        {row.name}
                      </span>
                    </Hint>
                  </div>
                  <span className="text-left text-13 tabular-nums text-ink">
                    {formatTokenCount(row.tokens)}
                  </span>
                  <span className="text-left text-13 tabular-nums text-ink">
                    {formatNumber(row.credits)}
                  </span>
                  <span className="text-left text-13 tabular-nums text-ink">
                    {formatNumber(row.requests)}
                  </span>
                </div>
              );
            })
          )}
        </div>
      </div>
    </div>
  );
});

export function UsagePage() {
  return <TraeUsagePage />;
}

function TraeUsagePage() {
  const period: Period = "day";
  const [trendRange, setTrendRange] = useState<TrendRange>("month");
  const [rankRange, setRankRange] = useState<RankRange>("day");
  const [rankProvider, setRankProvider] = useState("all");
  const query = useQuery({
    queryKey: ["admin", "usage", "overview", period, rankRange, rankProvider],
    queryFn: () =>
      apiGet<UsageOverview>(
        `/usage/overview${queryString({ period, range: rankRange, provider: rankProvider })}`,
      ),
    refetchInterval: 10_000,
    staleTime: 0,
  });
  const data = query.data;
  const loading = query.isLoading;
  const liveOf = (id: string): LiveProvider =>
    data?.live.by_provider?.[id] ?? { active: 0, limit: 0, accounts: 0, models: 0, avg_tokens_per_second: 0 };
  const liveLine = (metric: (item: LiveProvider) => string) =>
    PROVIDERS.map((item) => `${item.label} ${metric(liveOf(item.id))}`).join(" · ");

  return (
    <div className="pb-6">
      <PageHeader
        title="用量"
        description="查看并发占用、Token 速率及按密钥、模型的用量分布。"
      />

      {query.isError ? (
        <div className="mb-4 rounded-card border border-danger/30 bg-danger/10 px-4 py-3 text-13 text-danger">
          {errorMessage(query.error, "用量数据读取失败")}
        </div>
      ) : null}

      <div className="grid gap-4 lg:h-[280px] lg:grid-cols-2">
        <div className="grid h-full grid-cols-2 grid-rows-2 gap-4">
          <StatCard
            label="并发占用"
            value={
              loading ? (
                "—"
              ) : (
                <>
                  <RollingNumber value={data?.live.concurrency.active ?? 0} format={formatNumber} />
                  {" / "}
                  <RollingNumber value={data?.live.concurrency.limit ?? 0} format={formatNumber} />
                </>
              )
            }
            hint={
              <span className="block leading-4">
                <span className="block">当前在途 / 可用并发</span>
                <span className="mt-0.5 block text-[10px]">
                  {liveLine((item) => `${item.active}/${item.limit}`)}
                </span>
              </span>
            }
            icon={<Activity className="h-4 w-4" />}
            loading={loading}
            tone="accent"
          />
          <StatCard
            label="平均 Token/s"
            value={
              loading ? (
                "—"
              ) : (
                <RollingNumber
                  value={data?.live.avg_tokens_per_second ?? 0}
                  format={formatNumber}
                />
              )
            }
            hint={
              <span className="block leading-4">
                <span className="block">{PERIOD_LABEL[period]}平均输出速率</span>
                <span className="mt-0.5 block text-[10px]">
                  {liveLine((item) => formatNumber(item.avg_tokens_per_second))}
                </span>
              </span>
            }
            icon={<Gauge className="h-4 w-4" />}
            loading={loading}
            tone="success"
          />
          <StatCard
            label="在途账号数"
            value={
              loading ? (
                "—"
              ) : (
                <RollingNumber value={data?.live.concurrency.accounts ?? 0} format={formatNumber} />
              )
            }
            hint={
              <span className="block leading-4">
                <span className="block">处理请求中的账号</span>
                <span className="mt-0.5 block text-[10px]">
                  {liveLine((item) => formatNumber(item.accounts))}
                </span>
              </span>
            }
            icon={<Users className="h-4 w-4" />}
            loading={loading}
            tone="accent"
          />
          <StatCard
            label="在途模型数"
            value={
              loading ? (
                "—"
              ) : (
                <RollingNumber value={data?.live.concurrency.models ?? 0} format={formatNumber} />
              )
            }
            hint={
              <span className="block leading-4">
                <span className="block">调用中的模型</span>
                <span className="mt-0.5 block text-[10px]">
                  {liveLine((item) => formatNumber(item.models))}
                </span>
              </span>
            }
            icon={<Boxes className="h-4 w-4" />}
            loading={loading}
            tone="success"
          />
        </div>
        {loading || !data ? (
          <div className="flex h-full min-h-[220px] flex-col justify-center rounded-card border border-border bg-card px-5 py-4 shadow-soft">
            <Skeleton className="h-4 w-24" />
            <Skeleton className="mt-3 h-3 w-40" />
            <Skeleton className="mt-8 h-24 w-full" />
          </div>
        ) : (
          <RequestRateCard
            perMinute={data.live.request_rate.per_minute ?? EMPTY_PER_MINUTE}
            todayAvg={data.live.request_rate.today_avg ?? 0}
            todayPeak={data.live.request_rate.today_peak ?? 0}
            maxPeak={data.live.request_rate.max_peak ?? 0}
            minPeak={data.live.request_rate.min_peak ?? 0}
          />
        )}
      </div>

      <div className="mt-6">
        <TrendCard range={trendRange} onRangeChange={setTrendRange} />
      </div>

      <SectionCard
        className="mt-4 flex flex-col"
        contentClassName="flex min-h-0 flex-col overflow-hidden pt-3"
        title="模型与密钥用量"
        description="按所选时间范围统计各模型与密钥的 Token、积分与调用次数。"
        actions={
          <div className="flex items-center gap-2">
            <BackendSelect value={rankProvider} onChange={setRankProvider} />
            <SegmentedControl
              ariaLabel="统计范围"
              size="sm"
              value={rankRange}
              onChange={setRankRange}
              options={RANK_RANGE_OPTIONS}
            />
          </div>
        }
      >
        <div className="grid min-h-0 gap-4 lg:grid-cols-2">
          <UsageRankSection
            title="按模型"
            icon={<Boxes className="h-4 w-4" />}
            rows={data?.by_model ?? EMPTY_USAGE_ROWS}
            emptyText="暂无模型用量"
          />
          <UsageRankSection
            title="按密钥"
            icon={<KeyRound className="h-4 w-4" />}
            rows={data?.by_key ?? EMPTY_USAGE_ROWS}
            emptyText="暂无密钥用量"
          />
        </div>
        <div className="mt-3 flex shrink-0 flex-wrap items-center gap-x-6 gap-y-1 border-t border-border/70 pt-3 text-xs text-muted">
          <span>
            使用 Token{" "}
            <span className="font-medium tabular-nums text-ink">
              {formatTokenCount(data?.breakdown_totals?.tokens ?? 0)}
            </span>
          </span>
          <span>
            使用积分{" "}
            <span className="font-medium tabular-nums text-ink">
              {formatNumber(data?.breakdown_totals?.credits ?? 0)}
            </span>
          </span>
          <span>
            调用次数{" "}
            <span className="font-medium tabular-nums text-ink">
              {formatNumber(data?.breakdown_totals?.requests ?? 0)}
            </span>
          </span>
        </div>
      </SectionCard>
    </div>
  );
}
