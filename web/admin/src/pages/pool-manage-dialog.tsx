import { useEffect, useMemo, useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { ArrowDown, ArrowUp, Layers, Pencil, Plus, Trash2 } from "lucide-react";
import { toast } from "sonner";
import { apiDelete, apiPatch, apiPost, errorMessage } from "../lib/api";
import { cn } from "../lib/cn";
import { formatNumber } from "../lib/format";
import type { Account, AccountPool } from "../lib/types";
import { Button } from "../components/ui/button";
import { ConfirmDialog } from "../components/patterns";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "../components/ui/dialog";
import { IconAction } from "../components/ui/icon-action";
import { Input, Textarea } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { Switch } from "../components/ui/switch";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "../components/ui/table";

type PoolCreditRow = {
  account_id: string;
  balance: number | null;
  used_today?: number;
  expiring?: { name: string; remaining: number; expire_at: number }[];
};

type PoolStats = {
  active: number;
  balance: number;
  balanceKnown: boolean;
  usedToday: number;
  expiring7: number;
  expiring3: number;
};

type PoolRow = {
  id: string;
  name: string;
  note: string;
  keyCount: number | null;
  total: number;
  stats: PoolStats | undefined;
  disabled: boolean;
  disableMode: "checkin_only" | "full";
  pseudo: boolean;
  pool: AccountPool | null;
};

function statsFor(members: Account[], credits: PoolCreditRow[]): PoolStats {
  const creditOf = new Map(credits.map((item) => [item.account_id, item]));
  const own = members.map((account) => creditOf.get(account.id));
  const sum = (values: (number | undefined)[]) =>
    values.reduce<number>((total, value) => total + (typeof value === "number" ? value : 0), 0);
  const now = Date.now() / 1000;
  const expiringWithin = (days: number) =>
    sum(
      own.flatMap((item) =>
        (item?.expiring ?? [])
          .filter((pack) => pack.expire_at > now && pack.expire_at <= now + days * 86400)
          .map((pack) => pack.remaining),
      ),
    );
  return {
    active: members.filter((account) => account.status === "active").length,
    balance: sum(own.map((item) => item?.balance ?? undefined)),
    balanceKnown: own.some((item) => typeof item?.balance === "number"),
    usedToday: sum(own.map((item) => item?.used_today)),
    expiring7: expiringWithin(7),
    expiring3: expiringWithin(3),
  };
}

export function PoolManageDialog({
  open,
  onOpenChange,
  accounts,
  pools,
  credits,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  accounts: Account[];
  pools: AccountPool[];
  credits: PoolCreditRow[];
}) {
  const queryClient = useQueryClient();
  const [editor, setEditor] = useState<{ open: boolean; pool: AccountPool | null }>({
    open: false,
    pool: null,
  });
  const [deleteTarget, setDeleteTarget] = useState<AccountPool | null>(null);
  const [disableTarget, setDisableTarget] = useState<AccountPool | null>(null);
  const [modelOnly, setModelOnly] = useState(true);

  const invalidatePoolViews = () => {
    queryClient.invalidateQueries({ queryKey: ["admin", "pools"] });
    queryClient.invalidateQueries({ queryKey: ["admin", "accounts"] });
    queryClient.invalidateQueries({ queryKey: ["admin", "keys"] });
  };

  const togglePool = useMutation({
    mutationFn: ({
      id,
      disabled,
      disableMode,
    }: {
      id: string;
      disabled: boolean;
      disableMode?: "checkin_only" | "full";
    }) =>
      apiPatch(
        `/pools/${id}`,
        disabled ? { disabled: true, disable_mode: disableMode ?? "checkin_only" } : { disabled: false },
      ),
    onSuccess: (_data, vars) => {
      toast.success(
        !vars.disabled
          ? "号池已启用"
          : vars.disableMode === "full"
            ? "号池已完整停用"
            : "号池已停用，池内账号仅签到",
      );
      invalidatePoolViews();
    },
    onError: (error) => toast.error(errorMessage(error)),
  });

  const reorderPools = useMutation({
    mutationFn: (ids: string[]) => apiPost("/pools/order", { ids }),
    onSuccess: () => invalidatePoolViews(),
    onError: (error) => {
      toast.error(errorMessage(error));
      invalidatePoolViews();
    },
  });

  // movePool 把指定号池与相邻号池交换位置后写回后端顺序。
  const movePool = (id: string, delta: number) => {
    const ids = pools.map((pool) => pool.id);
    const from = ids.indexOf(id);
    const to = from + delta;
    if (from < 0 || to < 0 || to >= ids.length) return;
    [ids[from], ids[to]] = [ids[to], ids[from]];
    reorderPools.mutate(ids);
  };

  const deletePool = useMutation({
    mutationFn: (id: string) => apiDelete(`/pools/${id}`),
    onSuccess: () => {
      toast.success("号池已删除");
      invalidatePoolViews();
    },
    onError: (error) => toast.error(errorMessage(error)),
    onSettled: () => setDeleteTarget(null),
  });

  const loose = useMemo(() => accounts.filter((account) => !account.pool_id), [accounts]);
  const totalStats = useMemo(() => statsFor(accounts, credits), [accounts, credits]);
  const looseStats = useMemo(() => statsFor(loose, credits), [loose, credits]);
  const poolStats = useMemo(() => {
    const map = new Map<string, PoolStats>();
    for (const pool of pools) {
      map.set(
        pool.id,
        statsFor(
          accounts.filter((account) => account.pool_id === pool.id),
          credits,
        ),
      );
    }
    return map;
  }, [accounts, credits, pools]);
  // 号池列表：固定的「全部账号」「未分组」置顶，后面是自定义号池
  const rows = useMemo<PoolRow[]>(() => {
    const all: PoolRow = {
      id: "__all",
      name: "全部账号",
      note: "当前后端的全部账号",
      keyCount: null,
      total: accounts.length,
      stats: totalStats,
      disabled: false,
      disableMode: "checkin_only",
      pseudo: true,
      pool: null,
    };
    const ungrouped: PoolRow = {
      id: "__none",
      name: "未分组",
      note: "未归入任何号池的账号",
      keyCount: null,
      total: loose.length,
      stats: looseStats,
      disabled: false,
      disableMode: "checkin_only",
      pseudo: true,
      pool: null,
    };
    const real: PoolRow[] = pools.map((pool) => ({
      id: pool.id,
      name: pool.name,
      note: pool.note,
      keyCount: pool.key_count,
      total: pool.account_count || 0,
      stats: poolStats.get(pool.id),
      disabled: Boolean(pool.disabled),
      disableMode: pool.disable_mode === "full" ? "full" : "checkin_only",
      pseudo: false,
      pool,
    }));
    return [all, ungrouped, ...real];
  }, [accounts.length, loose.length, looseStats, pools, poolStats, totalStats]);

  // 只要有二级弹窗打开着，父弹窗就不响应点到外面/Esc 关闭
  const nestedOpen = editor.open || disableTarget !== null || deleteTarget !== null;

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        className="flex h-[min(620px,84vh)] max-h-none w-[min(1080px,94vw)] max-w-none flex-col gap-4 overflow-hidden"
        onPointerDownOutside={(event) => {
          if (nestedOpen) event.preventDefault();
        }}
        onEscapeKeyDown={(event) => {
          if (nestedOpen) event.preventDefault();
        }}
      >
          <DialogHeader className="shrink-0">
            <DialogTitle className="flex items-center gap-2">
              <Layers className="h-4 w-4 text-accent" aria-hidden />
              号池管理
            </DialogTitle>
            <DialogDescription>
              按号池给账号分组：支持新增、重命名、排序、停用/启用与删除；停用可选「仅签到停用」（池内账号显示为正常·仅签到、继续签到）或「完整停用」（不参与模型请求也不签到）。「全部账号」「未分组」为固定项，不可修改。
            </DialogDescription>
          </DialogHeader>

          <div className="flex shrink-0 flex-wrap items-center justify-between gap-2">
            <p className="text-13 text-muted">
              共 {rows.length} 个号池 · 账号 {accounts.length} 个
            </p>
            <Button onClick={() => setEditor({ open: true, pool: null })}>
              <Plus className="h-4 w-4" />
              新增号池
            </Button>
          </div>

          <div className="min-h-0 flex-1 overflow-auto rounded-card border border-border bg-card [&>div]:overflow-visible">
            <Table className="min-w-[960px]">
              <TableHeader className="sticky top-0 z-10 bg-card">
                <TableRow>
                  {[
                    { label: "号池", width: "11%" },
                    { label: "备注", width: "11%" },
                    { label: "账号（正常/全部）", width: "11%" },
                    { label: "绑定密钥", width: "8%" },
                    { label: "积分合计", width: "12%" },
                    { label: "今日消耗", width: "11%" },
                    { label: "临期积分", width: "14%" },
                    { label: "状态", width: "10%" },
                    { label: "操作", width: "12%" },
                  ].map((column) => (
                    <TableHead
                      key={column.label}
                      className="bg-card text-center"
                      style={{ width: column.width }}
                    >
                      {column.label}
                    </TableHead>
                  ))}
                </TableRow>
              </TableHeader>
              <TableBody>
                {rows.map((row) => {
                  const expiring = expiringSummary(row.stats);
                  const poolIndex = row.pseudo
                    ? -1
                    : pools.findIndex((pool) => pool.id === row.id);
                  return (
                    <TableRow key={row.id}>
                      <TableCell
                        className={cn(
                          "truncate whitespace-nowrap text-center font-medium",
                          row.disabled ? "text-muted" : "text-ink",
                        )}
                      >
                        {row.name}
                      </TableCell>
                      <TableCell className="truncate whitespace-nowrap text-center text-muted">
                        {row.note || "—"}
                      </TableCell>
                      <TableCell className="whitespace-nowrap text-center tabular-nums">
                        {row.stats?.active ?? 0} / {row.total}
                      </TableCell>
                      <TableCell className="whitespace-nowrap text-center tabular-nums">
                        {row.keyCount === null ? "—" : row.keyCount}
                      </TableCell>
                      <TableCell className="whitespace-nowrap text-center tabular-nums">
                        {row.stats?.balanceKnown ? formatNumber(row.stats.balance) : "—"}
                      </TableCell>
                      <TableCell className="whitespace-nowrap text-center tabular-nums">
                        {row.stats?.usedToday ? formatNumber(row.stats.usedToday) : "—"}
                      </TableCell>
                      <TableCell className="text-center">
                        <span
                          className={cn(
                            "block whitespace-nowrap text-13 font-medium tabular-nums",
                            expiring.active ? "text-warning" : "text-muted",
                          )}
                        >
                          {expiring.value}
                        </span>
                        <span className="block whitespace-nowrap text-xs leading-tight text-muted tabular-nums">
                          {expiring.hint}
                        </span>
                      </TableCell>
                      <TableCell className="text-center">
                        {row.pseudo ? (
                          <span className="inline-flex items-center justify-center gap-2">
                            <Switch
                              checked
                              disabled
                              aria-label={`${row.name}固定启用`}
                            />
                            <span className="text-xs text-muted">启用</span>
                          </span>
                        ) : (
                          <span className="inline-flex items-center justify-center gap-2">
                            <Switch
                              checked={!row.disabled}
                              onCheckedChange={(checked) => {
                                if (checked) {
                                  togglePool.mutate({ id: row.id, disabled: false });
                                  return;
                                }
                                if (row.pool) {
                                  setModelOnly(true);
                                  setDisableTarget(row.pool);
                                }
                              }}
                              aria-label={`${row.disabled ? "启用" : "停用"}号池 ${row.name}`}
                            />
                            <span
                              className={cn(
                                "text-xs whitespace-nowrap",
                                row.disabled ? "text-danger" : "text-muted",
                              )}
                            >
                              {row.disabled
                                ? row.disableMode === "full"
                                  ? "完整停用"
                                  : "仅签到停用"
                                : "启用"}
                            </span>
                          </span>
                        )}
                      </TableCell>
                      <TableCell>
                        <div className="flex items-center justify-center gap-1">
                          <IconAction
                            label={row.pseudo ? "固定号池不可排序" : "上移号池"}
                            disabled={
                              row.pseudo || poolIndex <= 0 || reorderPools.isPending
                            }
                            onClick={() => movePool(row.id, -1)}
                          >
                            <ArrowUp className="h-4 w-4" />
                          </IconAction>
                          <IconAction
                            label={row.pseudo ? "固定号池不可排序" : "下移号池"}
                            disabled={
                              row.pseudo ||
                              poolIndex < 0 ||
                              poolIndex >= pools.length - 1 ||
                              reorderPools.isPending
                            }
                            onClick={() => movePool(row.id, 1)}
                          >
                            <ArrowDown className="h-4 w-4" />
                          </IconAction>
                          <IconAction
                            label={row.pseudo ? "固定号池不可重命名" : "重命名号池"}
                            disabled={row.pseudo}
                            onClick={() => {
                              if (row.pool) setEditor({ open: true, pool: row.pool });
                            }}
                          >
                            <Pencil className="h-4 w-4" />
                          </IconAction>
                          <IconAction
                            label={row.pseudo ? "固定号池不可删除" : "删除号池"}
                            disabled={row.pseudo}
                            className={cn(
                              !row.pseudo && "text-danger hover:text-danger",
                            )}
                            onClick={() => {
                              if (row.pool) setDeleteTarget(row.pool);
                            }}
                          >
                            <Trash2 className="h-4 w-4" />
                          </IconAction>
                        </div>
                      </TableCell>
                    </TableRow>
                  );
                })}
              </TableBody>
            </Table>
          </div>

          <DialogFooter className="shrink-0">
            <Button variant="outline" onClick={() => onOpenChange(false)}>
              关闭
            </Button>
          </DialogFooter>
        {/* 嵌套弹窗要渲染在父弹窗内容里面，否则父弹窗会把焦点移动当成点到外面而关闭 */}
        <PoolEditorDialog
        open={editor.open}
        pool={editor.pool}
        onClose={() => setEditor({ open: false, pool: null })}
        onSaved={() => {
          setEditor({ open: false, pool: null });
          invalidatePoolViews();
        }}
      />

      <Dialog
        open={disableTarget !== null}
        onOpenChange={(next) => {
          if (!next) setDisableTarget(null);
        }}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>停用号池</DialogTitle>
            <DialogDescription>
              停用「{disableTarget?.name ?? ""}」后池内账号不再参与模型请求。
            </DialogDescription>
          </DialogHeader>
          <div className="flex items-start justify-between gap-4 rounded-tile border border-border bg-canvas px-3 py-2.5">
            <div className="min-w-0">
              <p className="text-13 text-ink">仅停用账号模型请求</p>
              <p className="mt-0.5 text-xs text-muted">
                开启后仅停模型请求，签到照常（显示为「正常·仅签到」）；关闭则完整停用，账号也不签到。
              </p>
            </div>
            <Switch
              checked={modelOnly}
              onCheckedChange={setModelOnly}
              aria-label="仅停用账号模型请求"
            />
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setDisableTarget(null)}>
              取消
            </Button>
            <Button
              variant="danger"
              disabled={togglePool.isPending}
              onClick={() => {
                if (!disableTarget) return;
                togglePool.mutate({
                  id: disableTarget.id,
                  disabled: true,
                  disableMode: modelOnly ? "checkin_only" : "full",
                });
                setDisableTarget(null);
              }}
            >
              停用
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={deleteTarget !== null}
        onOpenChange={(next) => {
          if (!next) setDeleteTarget(null);
        }}
        title="删除号池"
        description={`删除「${deleteTarget?.name ?? ""}」后，池内账号移至未分组；仍有关联密钥时无法删除。`}
        confirmLabel="删除"
        danger
        pending={deletePool.isPending}
        onConfirm={() => {
          if (deleteTarget) deletePool.mutate(deleteTarget.id);
        }}
      />
      </DialogContent>
    </Dialog>
  );
}

// expiringSummary 汇总一个号池（或合计）的临期积分：默认只按 7 天内提醒，同时给出 3 天明细。
function expiringSummary(stats: PoolStats | undefined) {
  const d7 = stats?.expiring7 ?? 0;
  const d3 = stats?.expiring3 ?? 0;
  const fmt = (value: number) => (value > 0 ? formatNumber(value) : "0");
  return {
    value: d7 > 0 ? formatNumber(d7) : "—",
    hint: `7 天 ${fmt(d7)} · 3 天 ${fmt(d3)}`,
    active: d7 > 0 || d3 > 0,
  };
}

function PoolEditorDialog({
  open,
  pool,
  onClose,
  onSaved,
}: {
  open: boolean;
  pool: AccountPool | null;
  onClose: () => void;
  onSaved: () => void;
}) {
  const [name, setName] = useState("");
  const [note, setNote] = useState("");
  const [pending, setPending] = useState(false);

  useEffect(() => {
    if (!open) return;
    setName(pool?.name ?? "");
    setNote(pool?.note ?? "");
  }, [open, pool]);

  async function submit(event: React.FormEvent) {
    event.preventDefault();
    if (!name.trim()) {
      toast.error("号池名称不能为空");
      return;
    }
    setPending(true);
    try {
      const payload = { name: name.trim(), note: note.trim() };
      if (pool) {
        await apiPatch(`/pools/${pool.id}`, payload);
        toast.success("号池已更新");
      } else {
        await apiPost("/pools", payload);
        toast.success(`号池「${payload.name}」已创建`);
      }
      onSaved();
    } catch (error) {
      toast.error(errorMessage(error, "保存失败"));
    } finally {
      setPending(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={(next) => !next && onClose()}>
      <DialogContent className="max-w-md">
        <DialogHeader>
          <DialogTitle>{pool ? "重命名号池" : "新增号池"}</DialogTitle>
          <DialogDescription>
            号池是一组账号；密钥选定后仅使用该池账号，各池互不影响。
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={submit} className="flex flex-col gap-3">
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="pool-manage-name">名称</Label>
            <Input
              id="pool-manage-name"
              maxLength={40}
              value={name}
              onChange={(event) => setName(event.target.value)}
              placeholder="如：主力池"
            />
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="pool-manage-note">备注（可选）</Label>
            <Textarea
              id="pool-manage-note"
              maxLength={200}
              value={note}
              onChange={(event) => setNote(event.target.value)}
              placeholder="备注用途"
            />
          </div>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={pending}>
              取消
            </Button>
            <Button type="submit" disabled={pending}>
              {pending ? "保存中…" : pool ? "保存" : "创建"}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
