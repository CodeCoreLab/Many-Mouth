import type { ReactNode } from "react";
import { cn } from "../../lib/cn";

/**
 * 统一筛选栏：左侧放搜索/下拉/输入，右侧放统计或分页等元信息。
 * 统一 flex-wrap 与间距，窄屏自动换行。
 */
export function FilterBar({
  children,
  meta,
  className,
}: {
  children?: ReactNode;
  meta?: ReactNode;
  className?: string;
}) {
  return (
    <div className={cn("mb-4 flex flex-wrap items-center gap-3", className)}>
      {children}
      {meta ? (
        <div className="ml-auto flex flex-wrap items-center gap-2 text-13 text-muted">
          {meta}
        </div>
      ) : null}
    </div>
  );
}
