import type { FormEvent, ReactNode } from "react";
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
      <DialogHeader>
        <DialogTitle>{title}</DialogTitle>
        {description ? (
          <DialogDescription>{description}</DialogDescription>
        ) : null}
      </DialogHeader>
      {children}
      <DialogFooter>{footer ?? builtInFooter}</DialogFooter>
    </>
  );

  return (
    <Dialog open={open} onOpenChange={onOpenChange} modal>
      <DialogContent className={className}>
        {onSubmit ? <form onSubmit={onSubmit} className="flex flex-col gap-4">{body}</form> : body}
      </DialogContent>
    </Dialog>
  );
}
