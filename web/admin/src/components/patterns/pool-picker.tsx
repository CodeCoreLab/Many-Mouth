import type { AccountPool } from "../../lib/types";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "../ui/select";

const POOL_NONE = "none";

/**
 * 账号出入弹窗底部的新账号号池选择器（放在「关闭」左边）。
 * value 为空字符串表示未分组；选中的号池决定新账号的归属，也决定登录请求走哪个出口。
 */
export function PoolPicker({
  pools,
  value,
  onChange,
  className = "w-44",
}: {
  pools: AccountPool[];
  value: string;
  onChange: (poolId: string) => void;
  className?: string;
}) {
  return (
    <Select
      value={value || POOL_NONE}
      onValueChange={(next) => onChange(next === POOL_NONE ? "" : next)}
    >
      <SelectTrigger className={className} aria-label="新账号加入号池">
        <SelectValue placeholder="加入号池" />
      </SelectTrigger>
      <SelectContent>
        <SelectItem value={POOL_NONE}>未分组</SelectItem>
        {pools.map((pool) => (
          <SelectItem key={pool.id} value={pool.id}>
            {pool.name}
            {pool.disabled ? "（已停用）" : ""}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}
