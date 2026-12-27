import { useEffect, useMemo, useState } from "react";
import { useQueries, useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { apiGet, apiPost, errorMessage } from "../../lib/api";
import { cn } from "../../lib/cn";
import { formatNumber } from "../../lib/format";
import { Badge } from "../../components/ui/badge";
import { Button } from "../../components/ui/button";
import { ConfirmDialog } from "../../components/patterns";
import { Hint } from "../../components/ui/hint";
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "../../components/ui/dialog";

type DeviceAccountRow = {
  uid: string;
  label?: string;
  nickname?: string;
  device_bound?: string;
  device_id?: string;
  client_device_id?: string;
  device_name?: string;
  os_version?: string;
  checked_at?: number;
  bound_at?: number;
};

type DeviceResponse = {
  ok: boolean;
  accounts: DeviceAccountRow[];
};

type BindResult = {
  ok?: boolean;
  uid?: string;
  device_id?: string;
  device_bound?: string;
  trusted?: { state?: string; reason?: string };
};

type BindOutcome = { ok: boolean; text: string };

type RewardInfo = {
  ok?: boolean;
  uid?: string;
  tasks?: Record<string, string>;
  mobile_reward?: boolean;
};

type GrantResult = {
  granted?: boolean;
  granted_points?: number;
  points?: number;
  error?: string;
  [key: string]: unknown;
};

type ClaimRewardResponse = {
  ok?: boolean;
  uid?: string;
  result?: {
    missing?: string[];
    skipped?: string[];
    grants?: { desktop?: GrantResult; mobile?: GrantResult; [key: string]: unknown };
    error?: string;
    note?: string;
  };
};

const REWARD_ITEMS = [
  { key: "register_pack", label: "注册礼包" },
  { key: "desktop_login", label: "桌面登录" },
  { key: "mobile_login", label: "手机登录" },
] as const;

type ChipVariant = "success" | "warning" | "muted" | "danger";

function rewardChip(
  key: string,
  status: unknown,
  info?: RewardInfo,
): { text: string; variant: ChipVariant } {
  if (typeof status !== "string" || !status) {
    if (key === "mobile_login" && info?.mobile_reward === false) {
      return { text: "手机未开启", variant: "muted" };
    }
    return { text: "未知", variant: "muted" };
  }
  switch (status) {
    case "completed":
      return { text: "已领", variant: "success" };
    case "unfinished":
      if (key === "register_pack") {
        // 新人注册礼包只在上游注册时自动发放，没有手动补领接口
        return { text: "未到账", variant: "muted" };
      }
      return { text: "待领", variant: "warning" };
    case "in_progress":
      return { text: "进行中", variant: "warning" };
    case "expired":
      return { text: "已过期", variant: "muted" };
    case "not_eligible":
      return { text: "无资格", variant: "muted" };
    case "risk_revoked":
      return { text: "已撤销", variant: "danger" };
    default:
      return { text: status, variant: "muted" };
  }
}

function rewardCompletion(info: RewardInfo | undefined, error?: string) {
  const tasks = info?.tasks ?? {};
  const unknown = Boolean(error) || !info || Object.keys(tasks).length === 0;
  const desktopMissing = unknown || tasks.desktop_login !== "completed";
  const mobileMissing =
    info?.mobile_reward !== false &&
    (unknown || tasks.mobile_login !== "completed");
  const registerPackMissing = !unknown && tasks.register_pack !== "completed";
  return {
    unknown,
    desktopMissing,
    mobileMissing,
    registerPackMissing,
    claimable: desktopMissing || mobileMissing,
  };
}

function boundLabel(state?: string): string {
  if (state === "bound") return "已绑定";
  if (state === "unbound") return "未绑定";
  return "未确认";
}

function boundClass(state?: string): string {
  if (state === "bound") return "text-success";
  if (state === "unbound") return "text-danger";
  return "text-warning";
}

export function XhxDeviceBindDialog({
  open,
  onOpenChange,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
}) {
  const queryClient = useQueryClient();
  const [target, setTarget] = useState<DeviceAccountRow | null>(null);
  const [binding, setBinding] = useState("");
  const [bindingAll, setBindingAll] = useState(false);
  const [confirmBindAll, setConfirmBindAll] = useState(false);
  const [claiming, setClaiming] = useState("");
  const [claimingAll, setClaimingAll] = useState(false);
  const [outcomes, setOutcomes] = useState<Record<string, BindOutcome>>({});
  const deviceQuery = useQuery({
    queryKey: ["admin", "xhx-device"],
    queryFn: () => apiGet<DeviceResponse>("/device"),
    enabled: open,
    refetchOnMount: "always",
  });

  useEffect(() => {
    if (!open) {
      setTarget(null);
      setBinding("");
      setBindingAll(false);
      setConfirmBindAll(false);
      setClaiming("");
      setClaimingAll(false);
      setOutcomes({});
    }
  }, [open]);

  const rows = deviceQuery.data?.accounts ?? [];
  let boundCount = 0;
  let unboundCount = 0;
  let unknownCount = 0;
  for (const row of rows) {
    const state = row.device_bound || "unknown";
    if (state === "bound") boundCount += 1;
    else if (state === "unbound") unboundCount += 1;
    else unknownCount += 1;
  }

  // 奖励状态直接跟随设备列表加载，用于在行内看到哪些新人奖励领了、哪些没领。
  const rewardQueries = useQueries({
    queries: open
      ? rows.map((row) => ({
          queryKey: ["admin", "xhx-rewards", row.uid] as const,
          queryFn: () =>
            apiGet<RewardInfo>(`/accounts/${encodeURIComponent(row.uid)}/rewards`),
          staleTime: 0,
          retry: false,
        }))
      : [],
  });
  const rewardsByUid = useMemo(() => {
    const map = new Map<
      string,
      { info?: RewardInfo; loading: boolean; error?: string }
    >();
    rows.forEach((row, index) => {
      const query = rewardQueries[index];
      map.set(row.uid, {
        info: query?.data,
        loading: Boolean(query?.isLoading),
        error: query?.error ? errorMessage(query.error, "查询失败") : undefined,
      });
    });
    return map;
  }, [rows, rewardQueries]);

  async function confirmBind() {
    const row = target;
    if (!row || binding) return;
    setBinding(row.uid);
    try {
      const res = await apiPost<BindResult>(
        `/accounts/${encodeURIComponent(row.uid)}/bind`,
        {},
      );
      const state = res.device_bound || res.trusted?.state || "bound";
      const suffix = res.trusted?.reason ? `（${res.trusted.reason}）` : "";
      const text = `绑定完成：${state}${suffix}`;
      setOutcomes((current) => ({ ...current, [row.uid]: { ok: true, text } }));
      toast.success(text);
      setTarget(null);
      void queryClient.invalidateQueries({ queryKey: ["admin", "xhx-device"] });
      void queryClient.invalidateQueries({ queryKey: ["admin", "accounts"] });
    } catch (error) {
      const message = errorMessage(error, "绑定失败");
      setOutcomes((current) => ({
        ...current,
        [row.uid]: { ok: false, text: message },
      }));
      toast.error(message);
      setTarget(null);
    } finally {
      setBinding("");
    }
  }

  const unboundRows = useMemo(
    () => rows.filter((row) => (row.device_bound || "unknown") !== "bound"),
    [rows],
  );

  async function bindAll() {
    if (binding || bindingAll || claiming || claimingAll) return;
    const targets = unboundRows;
    setConfirmBindAll(false);
    if (targets.length === 0) {
      toast.info("没有需要绑定的账号");
      return;
    }
    setBindingAll(true);
    let okCount = 0;
    let failCount = 0;
    let firstError = "";
    for (let i = 0; i < targets.length; i += 1) {
      const row = targets[i];
      setBinding(row.uid);
      try {
        const res = await apiPost<BindResult>(
          `/accounts/${encodeURIComponent(row.uid)}/bind`,
          {},
        );
        const state = res.device_bound || res.trusted?.state || "bound";
        const suffix = res.trusted?.reason ? `（${res.trusted.reason}）` : "";
        const text = `绑定完成：${state}${suffix}`;
        setOutcomes((current) => ({ ...current, [row.uid]: { ok: true, text } }));
        okCount += 1;
      } catch (error) {
        const message = errorMessage(error, "绑定失败");
        setOutcomes((current) => ({
          ...current,
          [row.uid]: { ok: false, text: message },
        }));
        failCount += 1;
        if (!firstError) firstError = message;
      }
      if (i < targets.length - 1) {
        await new Promise((resolve) => window.setTimeout(resolve, 250));
      }
    }
    setBinding("");
    setBindingAll(false);
    void queryClient.invalidateQueries({ queryKey: ["admin", "xhx-device"] });
    void queryClient.invalidateQueries({ queryKey: ["admin", "accounts"] });
    const text = `一键绑定完成：成功 ${okCount} 个${
      failCount ? `，失败 ${failCount} 个${firstError ? `：${firstError}` : ""}` : ""
    }`;
    if (failCount) toast.error(text);
    else toast.success(text);
  }

  async function claimOne(row: DeviceAccountRow) {
    const state = rewardsByUid.get(row.uid);
    const info = state?.info;
    const { mobileMissing } = rewardCompletion(info, state?.error);
    const res = await apiPost<ClaimRewardResponse>(
      `/accounts/${encodeURIComponent(row.uid)}/rewards`,
      { mobile: mobileMissing },
    );
    const result = res?.result ?? {};
    const grants = result.grants ?? {};
    const got: string[] = [];
    const errors: string[] = [];
    for (const pair of [
      ["desktop", "桌面端奖励"],
      ["mobile", "手机端奖励"],
    ] as const) {
      const grant = grants[pair[0]];
      if (!grant || typeof grant !== "object") continue;
      if (grant.granted) {
        const points =
          Number(grant.granted_points ?? grant.points ?? 3000) || 3000;
        got.push(`${pair[1]} ${formatNumber(points)}`);
      }
      if (typeof grant.error === "string" && grant.error) {
        errors.push(`${pair[1]}：${grant.error}`);
      }
    }
    if (typeof result.error === "string" && result.error) {
      errors.push(result.error);
    }
    await queryClient.invalidateQueries({
      queryKey: ["admin", "xhx-rewards", row.uid],
    });
    return {
      got,
      errors,
      note: typeof result.note === "string" ? result.note : "",
    };
  }

  async function claimRewards(row: DeviceAccountRow) {
    if (claiming || claimingAll) return;
    setClaiming(row.uid);
    try {
      const { got, errors, note } = await claimOne(row);
      if (errors.length) {
        toast.error(`补领失败：${errors.join("；")}`);
      } else if (got.length) {
        toast.success(`已补领：${got.join("、")}`);
      } else if (note) {
        toast.info(note);
      } else {
        toast.info("没有新到账的奖励（可能已领取或未满足条件）");
      }
      void queryClient.invalidateQueries({ queryKey: ["admin", "accounts"] });
      void queryClient.invalidateQueries({ queryKey: ["admin", "credits"] });
    } catch (error) {
      toast.error(errorMessage(error, "补领奖励失败"));
    } finally {
      setClaiming("");
    }
  }

  const claimableRows = useMemo(
    () =>
      rows.filter((row) => {
        const state = rewardsByUid.get(row.uid);
        if (state?.loading) return false;
        return rewardCompletion(state?.info, state?.error).claimable;
      }),
    [rows, rewardsByUid],
  );
  const anyRewardLoading = useMemo(
    () => rows.some((row) => rewardsByUid.get(row.uid)?.loading),
    [rows, rewardsByUid],
  );

  async function claimAll() {
    if (claiming || claimingAll || binding || bindingAll) return;
    const targets = claimableRows;
    if (targets.length === 0) {
      toast.info("没有可领取的奖励");
      return;
    }
    setClaimingAll(true);
    let okCount = 0;
    let emptyCount = 0;
    let failCount = 0;
    let firstError = "";
    for (let i = 0; i < targets.length; i += 1) {
      const row = targets[i];
      setClaiming(row.uid);
      try {
        const { got, errors } = await claimOne(row);
        if (errors.length) {
          failCount += 1;
          if (!firstError) firstError = errors[0];
        } else if (got.length) {
          okCount += 1;
        } else {
          emptyCount += 1;
        }
      } catch (error) {
        failCount += 1;
        if (!firstError) {
          firstError = errorMessage(error, "领取失败");
        }
      }
      if (i < targets.length - 1) {
        await new Promise((resolve) => window.setTimeout(resolve, 250));
      }
    }
    setClaiming("");
    setClaimingAll(false);
    void queryClient.invalidateQueries({ queryKey: ["admin", "accounts"] });
    void queryClient.invalidateQueries({ queryKey: ["admin", "credits"] });
    const parts = [`已领 ${okCount} 个`];
    if (emptyCount) parts.push(`${emptyCount} 个无新到账`);
    if (failCount) {
      parts.push(`${failCount} 个失败${firstError ? `：${firstError}` : ""}`);
    }
    const text = `一键领取完成：${parts.join("，")}`;
    if (failCount) toast.error(text);
    else toast.success(text);
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-2xl">
        <DialogHeader>
          <DialogTitle>设备绑定</DialogTitle>
          <DialogDescription>
            检查模拟设备绑定状态；点「绑定设备」登记信任设备，点「领取奖励」补领新人礼包与桌面端、移动端登录奖励。
          </DialogDescription>
        </DialogHeader>
        <div className="flex flex-wrap items-center gap-2 text-13">
          {deviceQuery.isLoading ? (
            <span className="text-muted">检查中…</span>
          ) : (
            <>
              <span className="text-muted">共 {rows.length} 个账号</span>
              <Badge variant="success">已绑定 {boundCount}</Badge>
              <Badge variant="danger">未绑定 {unboundCount}</Badge>
              <Badge variant="warning">未确认 {unknownCount}</Badge>
            </>
          )}
          {deviceQuery.error ? (
            <span className="text-danger">
              {errorMessage(deviceQuery.error, "检查失败")}
            </span>
          ) : null}
        </div>
        <div className="max-h-[360px] overflow-y-auto overscroll-contain rounded-tile border border-border bg-canvas/40">
          {rows.length === 0 && !deviceQuery.isLoading ? (
            <p className="p-3 text-xs text-muted">暂无账号</p>
          ) : (
            <div className="divide-y divide-border/70">
              {rows.map((row) => {
                const state = row.device_bound || "unknown";
                const outcome = outcomes[row.uid];
                const busy = binding === row.uid;
                const rewardState = rewardsByUid.get(row.uid);
                const info = rewardState?.info;
                const tasks = info?.tasks ?? {};
                const rewardFailed = Boolean(rewardState?.error);
                const claimingRow = claiming === row.uid;
                const { desktopMissing, mobileMissing, registerPackMissing, claimable } =
                  rewardCompletion(info, rewardState?.error);
                const claimLabel = claimingRow
                  ? "领取中…"
                  : rewardState?.loading
                    ? "查询中"
                    : desktopMissing && mobileMissing
                      ? "领取全部"
                      : desktopMissing || mobileMissing
                        ? "领取部分"
                        : registerPackMissing
                          ? "不可领取"
                          : "全部已领";
                return (
                  <div
                    key={row.uid}
                    className="flex items-center justify-between gap-3 px-3 py-2.5"
                  >
                    <div className="min-w-0">
                      <p className="truncate text-13 text-ink">
                        {row.label || row.nickname || row.uid}
                      </p>
                      <p className="truncate text-xs text-muted">
                        UID {row.uid} · 设备 {row.device_name || "无设备档案"}
                        {row.device_id ? ` · ${row.device_id}` : ""}
                      </p>
                      <div className="mt-1 flex flex-wrap items-center gap-1">
                        {rewardState?.loading ? (
                          <span className="text-[10px] text-muted">奖励查询中…</span>
                        ) : rewardFailed ? (
                          <span className="text-[10px] text-warning">奖励状态未知</span>
                        ) : (
                          REWARD_ITEMS.map((item) => {
                            const chip = rewardChip(item.key, tasks[item.key], info);
                            const badge = (
                              <Badge
                                key={item.key}
                                variant={chip.variant}
                                className="px-1.5 py-0 text-[10px] font-normal"
                              >
                                {item.label} {chip.text}
                              </Badge>
                            );
                            if (item.key === "register_pack") {
                              return (
                                <Hint
                                  key={item.key}
                                  label="新人注册礼包由上游注册时自动发放，没有手动补领接口"
                                >
                                  {badge}
                                </Hint>
                              );
                            }
                            return badge;
                          })
                        )}
                      </div>
                      {outcome ? (
                        <p
                          className={cn(
                            "mt-0.5 truncate text-xs",
                            outcome.ok ? "text-success" : "text-danger",
                          )}
                        >
                          {outcome.text}
                        </p>
                      ) : null}
                    </div>
                    <div className="flex shrink-0 items-center gap-2">
                      <span className={cn("text-13", boundClass(state))}>
                        {boundLabel(state)}
                      </span>
                      <Button
                        variant="outline"
                        size="sm"
                        className="h-7 px-2 text-xs"
                        disabled={Boolean(binding) || bindingAll || Boolean(claiming) || claimingAll}
                        onClick={() => setTarget(row)}
                      >
                        {busy ? "绑定中…" : state === "bound" ? "重新绑定" : "绑定设备"}
                      </Button>
                      <Button
                        variant="outline"
                        size="sm"
                        className="h-7 px-2 text-xs"
                        disabled={
                          Boolean(binding) ||
                          bindingAll ||
                          Boolean(claiming) ||
                          claimingAll ||
                          Boolean(rewardState?.loading) ||
                          !claimable
                        }
                        onClick={() => void claimRewards(row)}
                      >
                        {claimLabel}
                      </Button>
                    </div>
                  </div>
                );
              })}
            </div>
          )}
        </div>
        <DialogFooter>
          <DialogClose asChild>
            <Button variant="outline" disabled={Boolean(claimingAll) || bindingAll}>
              关闭
            </Button>
          </DialogClose>
          <Button
            variant="outline"
            disabled={
              deviceQuery.isFetching ||
              Boolean(binding) ||
              bindingAll ||
              Boolean(claimingAll)
            }
            onClick={() => void deviceQuery.refetch()}
          >
            {deviceQuery.isFetching ? "检查中…" : "重新检查"}
          </Button>
          <Button
            variant="outline"
            disabled={
              deviceQuery.isFetching ||
              Boolean(binding) ||
              bindingAll ||
              Boolean(claiming) ||
              claimingAll ||
              unboundRows.length === 0
            }
            onClick={() => setConfirmBindAll(true)}
          >
            {bindingAll ? "绑定中…" : "一键绑定"}
          </Button>
          <Button
            disabled={
              anyRewardLoading ||
              Boolean(binding) ||
              bindingAll ||
              Boolean(claiming) ||
              claimingAll ||
              claimableRows.length === 0
            }
            onClick={() => void claimAll()}
          >
            {claimingAll ? "领取中…" : "一键领取"}
          </Button>
        </DialogFooter>
        {/* 嵌套弹窗要渲染在父弹窗内容里面，否则父弹窗会把焦点移动当成点到外面而关闭 */}
        <ConfirmDialog
          open={confirmBindAll}
          onOpenChange={(next) => {
            if (!next && !bindingAll) setConfirmBindAll(false);
          }}
          title={`一键绑定 ${unboundRows.length} 个账号`}
          description="将依次把未绑定账号登记为本机信任设备，会真实修改上游设备绑定；不可撤销，只能重新登录换绑。"
          confirmLabel="我确认一键绑定"
          cancelLabel="取消"
          danger
          pending={bindingAll}
          onConfirm={() => void bindAll()}
        />
        <ConfirmDialog
          open={target !== null}
          onOpenChange={(next) => {
            if (!next && !binding) setTarget(null);
          }}
          title={`绑定设备 ${target?.uid ?? ""}`}
          description="将真实修改上游设备绑定，把本机登记为该账号的信任设备；绑定后才能领取每日积分，不可撤销，需重新登录换绑。"
          confirmLabel="我确认绑定"
          cancelLabel="取消"
          danger
          pending={Boolean(binding)}
          onConfirm={() => void confirmBind()}
        />
      </DialogContent>
    </Dialog>
  );
}
