import type { FormEvent, ReactNode } from "react";
import { cn } from "../../lib/cn";
import { Button, type ButtonProps } from "../ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "../ui/dialog";

/**
 * 统一表单弹窗：基于 ui/dialog 封装。
 * 传入 onSubmit 时自动渲染 form 与「取消 / 提交」页脚；也可以传 footer 完全自定义。
 */
export function FormDialog({
  open,
  onOpenChange,
  title,
  description,
  children,
  footer,
  onSubmit,
  submitLabel = "保存",
  cancelLabel = "取消",
  submitVariant = "default",
  pending = false,
  scrollBody = false,
  className,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: ReactNode;
  description?: ReactNode;
  children: ReactNode;
  footer?: ReactNode;
  onSubmit?: (event: FormEvent<HTMLFormElement>) => void;
  submitLabel?: ReactNode;
  cancelLabel?: ReactNode;
  submitVariant?: ButtonProps["variant"];
  pending?: boolean;
  /** 内容区内部滚动，标题、说明与页脚固定不动。 */
  scrollBody?: boolean;
  className?: string;
}) {
  const builtInFooter = onSubmit ? (
    <>
      <Button
        type="button"
        variant="outline"
        onClick={() => onOpenChange(false)}
        disabled={pending}
      >
        {cancelLabel}
      </Button>
      <Button type="submit" variant={submitVariant} disabled={pending}>
        {pending ? "处理中…" : submitLabel}
      </Button>
    </>
  ) : (
    <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>
      {cancelLabel}
    </Button>
  );

  const body = (
    <>
      <DialogHeader className={scrollBody ? "shrink-0" : undefined}>
        <DialogTitle>{title}</DialogTitle>
        {description ? (
          <DialogDescription>{description}</DialogDescription>
        ) : null}
      </DialogHeader>
      {scrollBody ? (
        <div className="min-h-0 flex-1 overflow-y-auto overscroll-contain pr-1">
          {children}
        </div>
      ) : (
        children
      )}
      <DialogFooter className={scrollBody ? "shrink-0" : undefined}>
        {footer ?? builtInFooter}
      </DialogFooter>
    </>
  );

  return (
    <Dialog open={open} onOpenChange={onOpenChange} modal>
      <DialogContent
        className={cn(
          scrollBody && "flex max-h-[85vh] flex-col overflow-y-hidden",
          className,
        )}
      >
        {onSubmit ? (
          <form
            onSubmit={onSubmit}
            className={cn("flex flex-col gap-4", scrollBody && "min-h-0 flex-1")}
          >
            {body}
          </form>
        ) : (
          body
        )}
      </DialogContent>
    </Dialog>
  );
}
