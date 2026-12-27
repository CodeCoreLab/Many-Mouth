import type { Account, AccountPool } from "../../lib/types";
import { Button } from "../../components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "../../components/ui/dialog";
import { Switch } from "../../components/ui/switch";

function isEnabled(account: Account): boolean {
  return account.disabled !== true;
}

function countPool(
  accounts: Account[],
  poolId: string | null,
  signedSet: Set<string>,
): { total: number; signed: number } {
  const list = accounts.filter((account) =>
    poolId === null ? !account.pool_id : account.pool_id === poolId,
  );
  return {
    total: list.filter(isEnabled).length,
    signed: list.filter((account) => signedSet.has(account.id)).length,
  };
}

function ScopeRow({
  label,
  total,
  signed,
  checked,
  disabled,
  onChange,
}: {
  label: string;
  total: number;
  signed: number;
  checked: boolean;
  disabled?: boolean;
  onChange: (next: boolean) => void;
}) {
  return (
    <div className="flex items-center justify-between gap-3 rounded-tile border border-border px-3 py-2.5">
      <div className="min-w-0">
        <p className="truncate text-13 text-ink">{label}</p>
        <p className="mt-0.5 text-xs text-muted">
          启用账号 {total} 个 · 今日已领 {signed}
        </p>
      </div>
      <Switch checked={checked} disabled={disabled} onCheckedChange={onChange} aria-label={label} />
    </div>
  );
}

export function XhxPoolScopeDialog({
  open,
  onOpenChange,
  accounts,
  pools,
  signedSet,
  poolEnabled,
  ungroupedEnabled,
  poolBusy,
  onTogglePool,
  onToggleUngrouped,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  accounts: Account[];
  pools: AccountPool[];
  signedSet: Set<string>;
  poolEnabled: Record<string, boolean>;
  ungroupedEnabled: boolean;
  poolBusy: Record<string, boolean>;
  onTogglePool: (poolId: string, next: boolean) => void;
  onToggleUngrouped: (next: boolean) => void;
}) {
  const loose = countPool(accounts, null, signedSet);
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-md">
        <DialogHeader>
          <DialogTitle>参与自动签到的号池</DialogTitle>
          <DialogDescription>
            关闭后该池（或未分组）账号不参与定时自动签到，手动按池签到不受影响。
          </DialogDescription>
        </DialogHeader>
        <div className="space-y-2">
          <ScopeRow
            label="未分组"
            total={loose.total}
            signed={loose.signed}
            checked={ungroupedEnabled}
            disabled={poolBusy.none}
            onChange={onToggleUngrouped}
          />
          {pools.length === 0 ? (
            <p className="px-1 py-2 text-xs text-muted">
              暂无号池，可在左侧「池与分组」新建并分组。
            </p>
          ) : null}
          {pools.map((pool) => {
            const stat = countPool(accounts, pool.id, signedSet);
            return (
              <ScopeRow
                key={pool.id}
                label={pool.name}
                total={stat.total}
                signed={stat.signed}
                checked={poolEnabled[pool.id] ?? pool.checkin_enabled ?? true}
                disabled={poolBusy[pool.id]}
                onChange={(next) => onTogglePool(pool.id, next)}
              />
            );
          })}
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)}>
            完成
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
