import { useEffect, useMemo, useState } from "react";
import { LoaderCircle } from "lucide-react";
import { toast } from "sonner";
import { apiPost, errorMessage } from "../../lib/api";
import { downloadJsonFile } from "../../lib/download";
import { accountDisplayName } from "../../lib/format";
import type { Account, AccountPool } from "../../lib/types";
import { Button } from "../ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "../ui/dialog";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "../ui/select";
import { Switch } from "../ui/switch";

const POOL_ALL = "all";
const POOL_NONE = "none";

export type ExportAccountsResult = {
  ok: boolean;
  filename?: string;
  accounts: unknown[];
  exported: number;
  disabled: number;
};

/**
 * 账号导出弹窗：按号池筛选并勾选账号导出 JSON，可选导出后停用。
 * 需要作为「账号出入」弹窗的嵌套二级弹窗渲染在父 DialogContent 内，
 * 否则打开时会把父弹窗当成点到外面而关掉。
 */
export function ExportAccountsDialog({
  open,
  onOpenChange,
  accounts,
  pools,
  onExported,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  accounts: Account[];
  pools: AccountPool[];
  onExported: (result: ExportAccountsResult) => void;
}) {
  const [poolFilter, setPoolFilter] = useState(POOL_ALL);
  const [selected, setSelected] = useState<Set<string>>(() => new Set());
  const [disableAfter, setDisableAfter] = useState(false);
  const [pending, setPending] = useState(false);

  useEffect(() => {
    if (!open) return;
    setPoolFilter(POOL_ALL);
    setSelected(new Set());
    setDisableAfter(false);
  }, [open]);

  const poolNames = useMemo(
    () => new Map(pools.map((pool) => [pool.id, pool.name])),
    [pools],
  );
  const visible = useMemo(
    () =>
      accounts.filter((account) => {
        if (poolFilter === POOL_ALL) return true;
        if (poolFilter === POOL_NONE) return !account.pool_id;
        return account.pool_id === poolFilter;
      }),
    [accounts, poolFilter],
  );
  const allSelected =
    visible.length > 0 && visible.every((account) => selected.has(account.id));

  function toggleAccount(accountId: string) {
    setSelected((current) => {
      const next = new Set(current);
      if (next.has(accountId)) next.delete(accountId);
      else next.add(accountId);
      return next;
    });
  }

  function toggleAll() {
    setSelected((current) => {
      const next = new Set(current);
      for (const account of visible) {
        if (allSelected) next.delete(account.id);
        else next.add(account.id);
      }
      return next;
    });
  }

  async function submit() {
    const accountIds = Array.from(selected);
    if (accountIds.length === 0) {
      toast.error("请先选择要导出的账号");
      return;
    }
    setPending(true);
    try {
      const data = await apiPost<ExportAccountsResult>("/accounts/export", {
        account_ids: accountIds,
        disable: disableAfter,
      });
      downloadJsonFile(
        data.filename || "many-mouth-accounts.json",
        JSON.stringify({ accounts: data.accounts }, null, 2),
      );
      toast.success(
        data.disabled > 0
          ? `已导出 ${data.exported} 个账号，并停用 ${data.disabled} 个`
          : `已导出 ${data.exported} 个账号`,
      );
      onExported(data);
      onOpenChange(false);
    } catch (error) {
      toast.error(errorMessage(error, "导出失败"));
    } finally {
      setPending(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-2xl">
        <DialogHeader>
          <DialogTitle>账号导出</DialogTitle>
          <DialogDescription>
            选择要导出的账号；导出文件与 JSON 导入格式一致，可直接重新导入。
          </DialogDescription>
        </DialogHeader>
        <div className="flex flex-wrap items-center gap-2">
          <Select value={poolFilter} onValueChange={setPoolFilter}>
            <SelectTrigger className="w-40" aria-label="按号池筛选">
              <SelectValue placeholder="号池" />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={POOL_ALL}>全部账号</SelectItem>
              <SelectItem value={POOL_NONE}>未分组</SelectItem>
              {pools.map((pool) => (
                <SelectItem key={pool.id} value={pool.id}>
                  {pool.name}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Button
            type="button"
            variant="outline"
            disabled={visible.length === 0}
            onClick={toggleAll}
          >
            {allSelected ? "取消全选" : "全选"}
          </Button>
          <span className="ml-auto text-13 text-muted">
            已选 {selected.size} 个
          </span>
        </div>
        <div className="max-h-72 overflow-y-auto rounded-card border border-border">
          {visible.length ? (
            visible.map((account) => {
              const checked = selected.has(account.id);
              return (
                <label
                  key={account.id}
                  className="flex cursor-pointer items-center gap-3 border-b border-border px-3 py-2 text-13 last:border-b-0 hover:bg-canvas"
                >
                  <input
                    type="checkbox"
                    className="h-4 w-4 shrink-0 accent-accent"
                    checked={checked}
                    onChange={() => toggleAccount(account.id)}
                  />
                  <span className="min-w-0 flex-1 truncate text-ink">
                    {accountDisplayName(account)}
                  </span>
                  <span className="hidden shrink-0 text-xs text-muted sm:inline">
                    {account.user_id}
                  </span>
                  <span className="shrink-0 rounded-chip border border-border px-1.5 py-0.5 text-[10px] text-muted">
                    {account.pool_id
                      ? poolNames.get(account.pool_id) ?? account.pool_id
                      : "未分组"}
                  </span>
                </label>
              );
            })
          ) : (
            <p className="p-4 text-center text-13 text-muted">该号池下没有账号</p>
          )}
        </div>
        <div className="flex items-center justify-between gap-3 rounded-tile border border-border bg-canvas px-3 py-2">
          <div>
            <p className="text-13 text-ink">导出后停用所选账号</p>
            <p className="text-xs text-muted">
              开启后导出完成会完全停用这些账号：不再接收模型请求，签到、令牌刷新与积分任务也会停止。
            </p>
          </div>
          <Switch
            checked={disableAfter}
            onCheckedChange={setDisableAfter}
            aria-label="导出后停用所选账号"
          />
        </div>
        <DialogFooter>
          <Button
            type="button"
            variant="outline"
            onClick={() => onOpenChange(false)}
          >
            取消
          </Button>
          <Button
            type="button"
            onClick={submit}
            disabled={pending || selected.size === 0}
          >
            {pending ? (
              <>
                <LoaderCircle className="h-4 w-4 animate-spin" />
                导出中…
              </>
            ) : disableAfter ? (
              "导出并停用"
            ) : (
              "导出"
            )}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
