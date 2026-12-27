import type { Key, ReactNode } from "react";
import { AlertTriangle, RefreshCw } from "lucide-react";
import { errorMessage } from "../../lib/api";
import { cn } from "../../lib/cn";
import { Button } from "../ui/button";
import { EmptyState } from "../ui/feedback";
import { TableSkeleton } from "../ui/skeleton";
import {
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "../ui/table";

export type DataTableColumn<T> = {
  key: string;
  header: ReactNode;
  align?: "left" | "center" | "right";
  width?: string | number;
  headClassName?: string;
  cellClassName?: string;
  render: (row: T, index: number) => ReactNode;
};

export type DataTableProps<T> = {
  columns: DataTableColumn<T>[];
  rows: T[];
  rowKey: (row: T, index: number) => Key;
  /** 首次加载中：显示统一表格骨架 */
  loading?: boolean;
  /** 加载失败：显示错误态与重试按钮 */
  error?: unknown;
  onRetry?: () => void;
  emptyTitle?: ReactNode;
  emptyDescription?: ReactNode;
  emptyAction?: ReactNode;
  emptyIcon?: ReactNode;
  skeletonRows?: number;
  className?: string;
  tableClassName?: string;
  /** 统一滚动容器最大高度；超出后表头吸顶、表体滚动 */
  maxHeight?: number | string;
  rowClassName?: (row: T, index: number) => string | undefined;
  onRowClick?: (row: T, index: number) => void;
  /** 表格下方附加区域（分页、汇总等） */
  footer?: ReactNode;
};

function alignClass(align: DataTableColumn<unknown>["align"]) {
  if (align === "center") return "text-center";
  if (align === "right") return "text-right";
  return "text-left";
}

/**
 * 统一数据表格：封装表格容器、加载骨架、空态、错误态与滚动容器。
 * 页面只需声明列与行，不再手写卡片边框、空态和表格骨架。
 */
export function DataTable<T>({
  columns,
  rows,
  rowKey,
  loading = false,
  error,
  onRetry,
  emptyTitle = "暂无数据",
  emptyDescription,
  emptyAction,
  emptyIcon,
  skeletonRows = 6,
  className,
  tableClassName,
  maxHeight,
  rowClassName,
  onRowClick,
  footer,
}: DataTableProps<T>) {
  if (loading) {
    return <TableSkeleton columns={Math.max(columns.length, 2)} rows={skeletonRows} />;
  }

  if (error) {
    return (
      <EmptyState
        icon={<AlertTriangle className="h-5 w-5 text-danger" />}
        title="加载失败"
        description={errorMessage(error)}
        action={
          onRetry ? (
            <Button variant="outline" onClick={onRetry}>
              <RefreshCw className="h-4 w-4" />
              重试
            </Button>
          ) : undefined
        }
      />
    );
  }

  if (rows.length === 0) {
    return (
      <EmptyState
        icon={emptyIcon}
        title={emptyTitle}
        description={emptyDescription}
        action={emptyAction}
      />
    );
  }

  return (
    <div
      className={cn(
        "overflow-hidden rounded-card border border-border bg-card shadow-soft",
        className,
      )}
    >
      <div
        className="thin-scroll w-full overflow-auto"
        style={maxHeight ? { maxHeight } : undefined}
      >
        <table className={cn("table-sticky w-full caption-bottom text-13", tableClassName)}>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              {columns.map((column) => (
                <TableHead
                  key={column.key}
                  className={cn(
                    alignClass(column.align),
                    column.headClassName,
                  )}
                  style={
                    column.width ? { width: column.width } : undefined
                  }
                >
                  {column.header}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody>
            {rows.map((row, index) => (
              <TableRow
                key={rowKey(row, index)}
                className={cn(
                  onRowClick ? "cursor-pointer" : undefined,
                  rowClassName?.(row, index),
                )}
                onClick={onRowClick ? () => onRowClick(row, index) : undefined}
              >
                {columns.map((column) => (
                  <TableCell
                    key={column.key}
                    className={cn(
                      alignClass(column.align),
                      column.cellClassName,
                    )}
                  >
                    {column.render(row, index)}
                  </TableCell>
                ))}
              </TableRow>
            ))}
          </TableBody>
        </table>
      </div>
      {footer ? (
        <div className="border-t border-border px-4 py-3">{footer}</div>
      ) : null}
    </div>
  );
}
