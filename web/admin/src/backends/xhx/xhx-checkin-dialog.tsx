import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { LoaderCircle, RefreshCw } from "lucide-react";
import { toast } from "sonner";
import { apiGet, apiPatch, errorMessage } from "../../lib/api";
import { cn } from "../../lib/cn";
import { accountDisplayName, formatClock } from "../../lib/format";
import {
  CHECKIN_TIME_PATTERN,
  formatCheckinTimes,
  halfForCheckinSlot,
  manualCheckinSleep,
  parseCheckinTimes,
} from "../../lib/checkin";
import type { Account, AccountPool, CheckinAutoStatus } from "../../lib/types";
import { Button } from "../../components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "../../components/ui/dialog";
import { Hint } from "../../components/ui/hint";
import { Input } from "../../components/ui/input";
import { Label } from "../../components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "../../components/ui/select";
import { Switch } from "../../components/ui/switch";
import {
  DailyClaimCaptchaModal,
  fetchDailyClaimStatus,
  type ClaimAccountOutcome,
  type DailyClaimStatusItem,
} from "./xhx-daily-claim-modal";
import { XhxPoolScopeDialog } from "./xhx-pool-scope-dialog";

const POOL_ALL = "all";
const POOL_NONE = "none";
const AUTO_FIRE_KEY = "xhx:checkin-auto-fire";

type AutoStatus = CheckinAutoStatus & { ungrouped?: boolean };
type RowRun = { status: string; detail?: string; tone: "ok" | "warn" | "err" | "run" };
type ActiveClaim = { account: Account; index: number; total: number; attempt: number };


function isEnabledAccount(account: Account): boolean {
  return account.disabled !== true;
}

export function XhxCheckinDialog({
  open,
  onOpenChange,
  accounts,
  pools,
  onRunningChange,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  accounts: Account[];
  pools: AccountPool[];
  onRunningChange?: (running: boolean) => void;
}) {
  const queryClient = useQueryClient();
  const [localPools, setLocalPools] = useState<AccountPool[]>(pools);
  const [scope, setScope] = useState(POOL_ALL);
  const [statusMap, setStatusMap] = useState<Record<string, DailyClaimStatusItem>>({});
  const [todaySigned, setTodaySigned] = useState<string[]>([]);
  const [rowRuns, setRowRuns] = useState<Record<string, RowRun>>({});
  const [qualityLoading, setQualityLoading] = useState(false);

  const [autoEnabled, setAutoEnabled] = useState(false);
  // 每日自动签到的两个时间段：每个时间段只签一半参与账号，剩下的留给下一个时间段
  const [autoTimes, setAutoTimes] = useState<[string, string]>(["09:00", "21:00"]);
  const [savedAutoTimes, setSavedAutoTimes] = useState<[string, string]>(["09:00", "21:00"]);
  const [ungroupedEnabled, setUngroupedEnabled] = useState(true);
  const [poolBusy, setPoolBusy] = useState<Record<string, boolean>>({});
  const [poolDialogOpen, setPoolDialogOpen] = useState(false);
  const [autoStatus, setAutoStatus] = useState<AutoStatus | null>(null);
  const [autoMessage, setAutoMessage] = useState("");


  const [running, setRunning] = useState(false);
  const [active, setActive] = useState<ActiveClaim | null>(null);
  const [progress, setProgress] = useState<{ current: number; total: number; name: string } | null>(null);
  const [summary, setSummary] = useState("");
  const stopRef = useRef(false);
  const runningRef = useRef(false);
  runningRef.current = running;
  const resolverRef = useRef<((outcome: ClaimAccountOutcome) => void) | null>(null);
  const attemptRef = useRef(0);

  useEffect(() => {
    onRunningChange?.(running);
  }, [running, onRunningChange]);

  useEffect(() => () => onRunningChange?.(false), [onRunningChange]);

  const poolEnabled = useMemo(
    () => Object.fromEntries(localPools.map((p) => [p.id, p.checkin_enabled ?? true])),
    [localPools],
  );

  useEffect(() => {
    setLocalPools(pools);
  }, [pools]);

  const refreshPools = useCallback(async () => {
    try {
      const res = await apiGet<{ ok: boolean; pools?: AccountPool[] }>("/pools");
      if (res.pools) setLocalPools(res.pools);
    } catch {
      // 静默失败，下次操作重试
    }
  }, []);

  const refreshQualities = useCallback(async (silent = true) => {
    if (!silent) setQualityLoading(true);
    try {
      const map = await fetchDailyClaimStatus();
      setStatusMap(map);
    } catch (error) {
      if (!silent) toast.error(errorMessage(error, "资格查询失败"));
    } finally {
      if (!silent) setQualityLoading(false);
    }
  }, []);

  // 后台记录里的今日已签账号（含自动签到），不请求上游。
  const refreshTodaySigned = useCallback(async () => {
    try {
      const data = await apiGet<{ ok: boolean; signed?: string[] }>("/checkin/today");
      setTodaySigned(Array.isArray(data.signed) ? data.signed : []);
    } catch {
      // 静默
    }
  }, []);

  const refreshAuto = useCallback(async (loadForm: boolean) => {
    try {
      const data = await apiGet<AutoStatus>("/checkin/auto");
      setAutoStatus(data);
      if (loadForm) {
        // 自动签到设置统一从 /settings 的 checkin_* 键读取，与 Trae / Buddy 一致。
        const settingsData = await apiGet<{ settings?: Record<string, unknown> }>("/settings");
        const settings = settingsData.settings ?? {};
        setAutoEnabled(Boolean(settings.checkin_auto));
        const times = parseCheckinTimes(String(settings.checkin_auto_time ?? ""));
        setAutoTimes(times);
        setSavedAutoTimes(times);
        setUngroupedEnabled(settings.checkin_ungrouped !== false);
      }
    } catch {
      // 静默
    }
  }, []);

  useEffect(() => {
    if (!open) return;
    setPoolDialogOpen(false);
    setSummary("");
    setAutoMessage("");
    setRowRuns({});
    void refreshAuto(true);
    void refreshPools();
    void refreshQualities(false);
    void refreshTodaySigned();
  }, [open, refreshAuto, refreshPools, refreshQualities, refreshTodaySigned]);

  // 弹窗打开时定时刷新自动签到状态与今日已签账号（本地后台接口，不请求上游），
  // 后台自动签到完成后左上角计数、列表状态与右侧状态实时更新。
  useEffect(() => {
    if (!open) return undefined;
    const timer = window.setInterval(() => {
      void refreshAuto(false);
      void refreshTodaySigned();
    }, 15_000);
    return () => window.clearInterval(timer);
  }, [open, refreshAuto, refreshTodaySigned]);

  // 后台自动签到产生新一轮结果后，再刷新一次上游资格与今日已签，列表里的每日积分状态保持一致。
  const lastAutoAtRef = useRef<number | null>(null);
  useEffect(() => {
    const at = autoStatus?.last?.at ?? null;
    if (at == null) return;
    const previous = lastAutoAtRef.current;
    lastAutoAtRef.current = at;
    if (previous == null || previous === at || autoStatus?.running) return;
    void refreshQualities(true);
    void refreshTodaySigned();
  }, [autoStatus?.last?.at, autoStatus?.running, refreshQualities, refreshTodaySigned]);

  const claimedSet = useMemo(() => {
    const s = new Set<string>();
    for (const [uid, item] of Object.entries(statusMap)) {
      if (item.status === "claimed") s.add(uid);
    }
    return s;
  }, [statusMap]);

  // 今日已签包含每日积分已领取与后台自动签到（活动签到/登录延期等）的结果。
  const signedSet = useMemo(() => {
    const s = new Set(claimedSet);
    for (const uid of todaySigned) s.add(uid);
    return s;
  }, [claimedSet, todaySigned]);

  const scopedAccounts = useMemo(
    () =>
      scope === POOL_ALL
        ? accounts
        : scope === POOL_NONE
          ? accounts.filter((a) => !a.pool_id)
          : accounts.filter((a) => a.pool_id === scope),
    [accounts, scope],
  );
  const scopedEnabled = useMemo(() => scopedAccounts.filter(isEnabledAccount), [scopedAccounts]);
  const pendingScoped = useMemo(
    () => scopedEnabled.filter((a) => !signedSet.has(a.id)),
    [scopedEnabled, signedSet],
  );
  const signedHere = scopedEnabled.length - pendingScoped.length;

  const isAutoPoolAllowed = useCallback(
    (account: Account) => {
      if (!account.pool_id) return ungroupedEnabled;
      return poolEnabled[account.pool_id] ?? true;
    },
    [ungroupedEnabled, poolEnabled],
  );

  function beginClaim(account: Account, index: number, total: number): Promise<ClaimAccountOutcome> {
    attemptRef.current += 1;
    return new Promise((resolve) => {
      resolverRef.current = resolve;
      setActive({ account, index, total, attempt: attemptRef.current });
    });
  }

  function handleModalFinish(outcome: ClaimAccountOutcome) {
    const resolve = resolverRef.current;
    resolverRef.current = null;
    setActive(null);
    resolve?.(outcome);
  }

  function stopQueueOnly() {
    stopRef.current = true;
  }

  const startBatch = useCallback(
    async (candidates: Account[]) => {
      if (runningRef.current) return;
      const list = candidates.filter((a) => isEnabledAccount(a) && !signedSet.has(a.id));
      if (list.length === 0) {
        toast.info("当前范围今日积分均已领取");
        return;
      }
      stopRef.current = false;
      setRunning(true);
      runningRef.current = true;
      setSummary("");
      let okCount = 0;
      let failCount = 0;
      let cancelled = false;

      for (let i = 0; i < list.length; i += 1) {
        if (stopRef.current) break;
        const account = list[i];
        setProgress({ current: i + 1, total: list.length, name: accountDisplayName(account) });
        setRowRuns((prev) => ({
          ...prev,
          [account.id]: { status: "签到中…", detail: "准备领取凭证…", tone: "run" },
        }));
        const outcome = await beginClaim(account, i + 1, list.length);
        setRowRuns((prev) => ({
          ...prev,
          [account.id]: {
            status: outcome.statusText,
            detail: outcome.detail,
            tone: outcome.signed ? "ok" : outcome.statusText === "已取消" ? "run" : "err",
          },
        }));
        if (outcome.signed) {
          okCount += 1;
          setStatusMap((prev) => ({
            ...prev,
            [account.id]: { uid: account.id, enabled: true, status: "claimed", points: prev[account.id]?.points ?? 300 },
          }));
        } else {
          failCount += 1;
        }
        if (outcome.statusText === "已取消") {
          cancelled = true;
          break;
        }
        // 手动签到相邻账号之间默认 5-10 秒随机抖动，避免连续请求触发上游风控。
        if (i < list.length - 1) await manualCheckinSleep();
      }

      setRunning(false);
      runningRef.current = false;
      setProgress(null);
      setSummary(
        `本轮结果：成功 ${okCount} 个 · 未完成 ${failCount} 个${stopRef.current || cancelled ? "（已停止）" : ""}`,
      );
      window.setTimeout(() => {
        void refreshQualities(true);
        void queryClient.invalidateQueries({ queryKey: ["admin", "credits"] });
        void queryClient.invalidateQueries({ queryKey: ["admin", "accounts"] });
      }, 800);
    },
    [queryClient, refreshQualities, signedSet],
  );
  const startBatchRef = useRef(startBatch);
  startBatchRef.current = startBatch;

  // 弹窗开着时，开启自动签到且到达某个时间段后，自动给这个时间段分到的那一半账号发起批量领取
  useEffect(() => {
    if (!open || !autoEnabled) return undefined;
    const check = () => {
      if (runningRef.current || qualityLoading) return;
      const now = new Date();
      const pad = (n: number) => String(n).padStart(2, "0");
      const hhmm = `${pad(now.getHours())}:${pad(now.getMinutes())}`;
      if (hhmm > "23:30") return;
      const sorted = [...autoTimes].sort();
      let slotIndex = -1;
      sorted.forEach((slot, index) => {
        if (hhmm >= slot) slotIndex = index;
      });
      if (slotIndex < 0) return;
      const key = `${now.getFullYear()}-${pad(now.getMonth() + 1)}-${pad(now.getDate())} ${sorted[slotIndex]}`;
      try {
        if (window.localStorage.getItem(AUTO_FIRE_KEY) === key) return;
        window.localStorage.setItem(AUTO_FIRE_KEY, key);
      } catch {
        return;
      }
      // 第一个时间段只签按 ID 排序的前一半账号；第二个时间段起全部参与账号都可签（含补签）。
      const eligible = accounts.filter(
        (account) => isEnabledAccount(account) && isAutoPoolAllowed(account),
      );
      const due = slotIndex <= 0 ? halfForCheckinSlot(eligible, slotIndex) : eligible;
      const autoTargets = due.filter((account) => !signedSet.has(account.id));
      if (autoTargets.length === 0) return;
      void startBatchRef.current(autoTargets);
    };
    const timer = window.setInterval(check, 20_000);
    return () => window.clearInterval(timer);
  }, [open, autoEnabled, autoTimes, accounts, signedSet, isAutoPoolAllowed, qualityLoading]);

  async function toggleAuto(next: boolean) {
    setAutoEnabled(next);
    try {
      await apiPatch("/settings", { values: { checkin_auto: next } });
      setAutoMessage("");
      await refreshAuto(false);
    } catch (error) {
      setAutoEnabled(!next);
      setAutoMessage(errorMessage(error, "保存失败"));
    }
  }

  // 两个时间段都填完整了才保存；只改其中一格时另一格用当前值
  async function changeAutoTime(index: 0 | 1, value: string) {
    const next: [string, string] = index === 0 ? [value, autoTimes[1]] : [autoTimes[0], value];
    setAutoTimes(next);
    if (!CHECKIN_TIME_PATTERN.test(next[0]) || !CHECKIN_TIME_PATTERN.test(next[1])) return;
    try {
      await apiPatch("/settings", { values: { checkin_auto_time: formatCheckinTimes(next) } });
      setSavedAutoTimes(next);
      setAutoMessage("");
      await refreshAuto(false);
    } catch (error) {
      setAutoMessage(errorMessage(error, "保存失败"));
    }
  }

  async function toggleUngrouped(next: boolean) {
    setUngroupedEnabled(next);
    setPoolBusy((p) => ({ ...p, none: true }));
    try {
      await apiPatch("/settings", { values: { checkin_ungrouped: next } });
      await refreshAuto(false);
    } catch (error) {
      setUngroupedEnabled(!next);
      setAutoMessage(errorMessage(error, "保存失败"));
    } finally {
      setPoolBusy((p) => ({ ...p, none: false }));
    }
  }

  async function togglePool(poolId: string, next: boolean) {
    setLocalPools((list) => list.map((p) => (p.id === poolId ? { ...p, checkin_enabled: next } : p)));
    setPoolBusy((p) => ({ ...p, [poolId]: true }));
    try {
      await apiPatch(`/pools/${encodeURIComponent(poolId)}`, { checkin_enabled: next });
      await refreshPools();
      await refreshAuto(false);
    } catch (error) {
      setLocalPools((list) => list.map((p) => (p.id === poolId ? { ...p, checkin_enabled: !next } : p)));
      setAutoMessage(errorMessage(error, "保存失败"));
    } finally {
      setPoolBusy((p) => ({ ...p, [poolId]: false }));
    }
  }

  const excludedPoolNames = [
    ...(ungroupedEnabled ? [] : ["未分组"]),
    ...localPools.filter((p) => !(poolEnabled[p.id] ?? true)).map((p) => p.name),
  ];

  return (
    <>
      <Dialog
        open={open}
        onOpenChange={(next) => {
          if (!next && (running || active)) return;
          onOpenChange(next);
        }}
      >
        <DialogContent className="flex h-[min(88vh,720px)] max-w-5xl flex-col overflow-y-hidden">
          <DialogHeader>
            <DialogTitle>
              每日签到
              <span className="ml-2 text-13 font-normal text-ink">
                （<span className="text-accent">{signedHere}</span>/{scopedEnabled.length}）
                {signedHere > 0 ? "已领" : "未领"}
              </span>
            </DialogTitle>
            <DialogDescription>
              领取上游「每日积分」（daily-claim，面额 300，领后 7 天有效）：先取凭证再出票；无感验证自动通过，弹出滑块时手动拖动。
            </DialogDescription>
          </DialogHeader>
          <div className="grid min-h-0 flex-1 gap-4 max-md:overflow-y-auto md:grid-cols-[minmax(0,1fr)_330px]">
            <section className="flex min-h-0 min-w-0 flex-col gap-3 rounded-tile border border-border bg-canvas/40 p-3">
              <div className="flex items-center justify-between gap-2">
                <p className="text-13 font-medium text-ink">手动签到（按号池）</p>
                <div className="flex items-center gap-2">
                  <Select value={scope} onValueChange={setScope}>
                    <SelectTrigger className="w-32 shrink-0" aria-label="签到号池">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value={POOL_ALL}>全部账号</SelectItem>
                      <SelectItem value={POOL_NONE}>未分组</SelectItem>
                      {localPools.map((pool) => (
                        <SelectItem key={pool.id} value={pool.id}>
                          {pool.name}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  <Button
                    size="icon"
                    variant="outline"
                    aria-label="刷新资格"
                    disabled={qualityLoading}
                    onClick={() => void refreshQualities(false)}
                  >
                    <RefreshCw className={cn("h-3.5 w-3.5", qualityLoading && "animate-spin")} />
                  </Button>
                </div>
              </div>

              <div className="thin-scroll min-h-0 flex-1 overflow-y-auto overscroll-contain rounded-tile border border-border bg-card">
                {scopedAccounts.length === 0 ? (
                  <p className="px-3 py-6 text-center text-13 text-muted">该号池下没有账号</p>
                ) : null}
                <div className="divide-y divide-border/70">
                  {scopedAccounts.map((account) => {
                    const run = rowRuns[account.id];
                    const qual = statusMap[account.id];
                    const claimed = claimedSet.has(account.id);
                    const signed = signedSet.has(account.id);
                    const enabled = isEnabledAccount(account);
                    const label = run
                      ? run.status
                      : claimed
                        ? "今日已领"
                        : signed
                          ? "今日已签"
                          : !qual
                            ? "读取中…"
                            : qual.status === "claimable"
                              ? `可领 ${qual.points || 300}`
                              : !qual.enabled
                                ? "未开放"
                                : "待确认";
                    const detail = run?.detail
                      ? run.detail
                      : qual?.error
                        ? qual.error
                        : claimed
                          ? "今日积分已领取"
                          : signed
                            ? "今日签到已完成"
                            : qual?.status === "claimable"
                              ? "今日待领取，领后 7 天有效"
                              : !qual?.enabled
                                ? "该账号未开放每日积分资格"
                                : "正在读取资格状态";
                    const toneClass = run
                      ? run.tone === "ok"
                        ? "text-accent"
                        : run.tone === "err"
                          ? "text-red-600"
                          : run.tone === "run"
                            ? "text-accent"
                            : "text-amber-600"
                      : signed
                        ? "text-accent"
                        : label.startsWith("可领")
                          ? "text-ink"
                          : "text-muted";
                    const rowBusy = active?.account.id === account.id || (running && run?.tone === "run");
                    return (
                      <div
                        key={account.id}
                        className={cn(
                          "flex items-center justify-between gap-3 px-3 py-2.5",
                          active?.account.id === account.id && "bg-accent/5",
                        )}
                      >
                        <div className="min-w-0">
                          <p className="truncate text-13 text-ink">{accountDisplayName(account)}</p>
                          <Hint label={detail}>
                            <p className="mt-0.5 truncate text-xs text-muted">{detail}</p>
                          </Hint>
                        </div>
                        <div className="flex shrink-0 items-center gap-2">
                          {!signed && enabled && !running ? (
                            <Button
                              size="sm"
                              variant="outline"
                              onClick={() => void startBatch([account])}
                            >
                              签到
                            </Button>
                          ) : null}
                          <span className={cn("text-13", toneClass)}>
                            {rowBusy && run ? (
                              <span className="inline-flex items-center gap-1">
                                <LoaderCircle className="h-3 w-3 animate-spin" />
                                {run.status}
                              </span>
                            ) : (
                              label
                            )}
                          </span>
                        </div>
                      </div>
                    );
                  })}
                </div>
              </div>
            </section>

            <section className="flex min-h-0 min-w-0 flex-col gap-3 overflow-y-auto overscroll-contain rounded-tile border border-border bg-canvas/40 p-3">
              <div>
                <p className="text-13 font-medium text-ink">自动签到</p>
                <p className="mt-0.5 text-xs text-muted">
                  后台到点检查资格并保活；签到窗口开启且到点时，自动为该时段分配的一半账号发起领取，其余留给下一时段。
                </p>
              </div>
              <div className="flex items-center justify-between gap-3 rounded-tile border border-border bg-card px-3 py-2.5">
                <div>
                  <p className="text-13 text-ink">每日自动签到</p>
                  <p className="mt-0.5 text-xs text-muted">按右侧号池范围参与</p>
                </div>
                <Switch checked={autoEnabled} onCheckedChange={(next) => void toggleAuto(next)} />
              </div>
              <div className="flex flex-col gap-1.5">
                <Label htmlFor="xhx-checkin-auto-time-1">每日签到时间段（每个时间段只签一半账号）</Label>
                <div className="grid grid-cols-2 gap-2">
                  {([0, 1] as const).map((index) => (
                    <div key={index} className="flex flex-col gap-1">
                      <span className="text-xs text-muted">时间段 {index + 1}</span>
                      <Input
                        id={`xhx-checkin-auto-time-${index + 1}`}
                        type="time"
                        value={autoTimes[index]}
                        onChange={(event) => void changeAutoTime(index, event.target.value)}
                        onBlur={() => {
                          if (!CHECKIN_TIME_PATTERN.test(autoTimes[index])) {
                            setAutoTimes((current) =>
                              index === 0 ? [savedAutoTimes[0], current[1]] : [current[0], savedAutoTimes[1]],
                            );
                          }
                        }}
                      />
                    </div>
                  ))}
                </div>
              </div>
              <div className="flex flex-col gap-1.5">
                <Button
                  variant="outline"
                  className="w-full justify-between"
                  onClick={() => setPoolDialogOpen(true)}
                >
                  <span>参与自动签到的号池</span>
                  <span className="text-xs text-muted">
                    {localPools.length + 1 - excludedPoolNames.length}/{localPools.length + 1} 已启用
                  </span>
                </Button>
                {excludedPoolNames.length === 0 ? (
                  <p className="text-xs text-muted">未分组与全部账号均参与自动签到。</p>
                ) : null}
              </div>
              {autoMessage ? <p className="text-xs text-danger">{autoMessage}</p> : null}
              <div className="space-y-1 text-xs text-muted">
                {autoStatus ? (
                  <>
                    {!autoStatus.time_valid ? (
                      <p className="text-danger">签到时间段格式无效，请改成 HH:MM。</p>
                    ) : null}
                    {autoStatus.enabled && autoStatus.next_run ? (
                      <p>
                        {autoStatus.running ? "后台正在检查…" : `下次自动签到：${formatClock(autoStatus.next_run)}`}
                      </p>
                    ) : (
                      <p>自动签到未开启。</p>
                    )}
                    <p>参与账号 {autoStatus.eligible ?? 0} 个 · 待领 {autoStatus.pending.length} 个</p>
                  </>
                ) : (
                  <p>正在读取自动签到状态…</p>
                )}
              </div>
            </section>
          </div>
          <DialogFooter>
            {progress ? (
              <p className="mr-auto self-center text-13 font-medium text-ink">
                正在签到 {progress.current}/{progress.total}：{progress.name}
              </p>
            ) : summary ? (
              <p className="mr-auto self-center text-13 text-muted">{summary}</p>
            ) : null}
            <Button variant="outline" disabled={running} onClick={() => onOpenChange(false)}>
              关闭
            </Button>
            {running ? (
              <Button
                variant="outline"
                onClick={() => {
                  stopRef.current = true;
                }}
              >
                停止剩余队列
              </Button>
            ) : (
              <Button
                onClick={() => void startBatch(pendingScoped)}
                disabled={pendingScoped.length === 0}
              >
                {pendingScoped.length === 0 ? "当前范围已领完" : `开始签到（${pendingScoped.length} 个）`}
              </Button>
            )}
          </DialogFooter>
          {active ? (
            <DailyClaimCaptchaModal
              key={active.attempt}
              accountName={accountDisplayName(active.account)}
              accountUid={active.account.id}
              points={statusMap[active.account.id]?.points || 300}
              index={active.index}
              total={active.total}
              onFinish={handleModalFinish}
              onStopQueue={stopQueueOnly}
            />
          ) : null}
          <XhxPoolScopeDialog
            open={poolDialogOpen}
            onOpenChange={setPoolDialogOpen}
            accounts={accounts}
            pools={localPools}
            signedSet={signedSet}
            poolEnabled={poolEnabled}
            ungroupedEnabled={ungroupedEnabled}
            poolBusy={poolBusy}
            onTogglePool={(id, next) => void togglePool(id, next)}
            onToggleUngrouped={(next) => void toggleUngrouped(next)}
          />
        </DialogContent>
      </Dialog>
    </>
  );
}
