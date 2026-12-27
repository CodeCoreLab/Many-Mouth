import type { ReactNode } from "react";

/**
 * 统一页面头部：标题、说明与右侧操作区。
 * 所有业务页面通过它保证标题字号、间距与操作按钮排列一致。
 */
export function PageHeader({
  title,
  description,
  actions,
}: {
  title: ReactNode;
  description?: ReactNode;
  actions?: ReactNode;
}) {
  return (
    <div className="mb-8 flex flex-wrap items-start justify-between gap-4">
      <div>
        <h1 className="text-28 font-semibold leading-8 text-ink">{title}</h1>
        {description ? (
          <p className="mt-1 text-13 text-muted">{description}</p>
        ) : null}
      </div>
      {actions ? (
        <div className="flex flex-wrap items-center gap-2">{actions}</div>
      ) : null}
    </div>
  );
}
