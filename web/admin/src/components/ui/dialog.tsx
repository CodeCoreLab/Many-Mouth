import * as React from "react";
import * as DialogPrimitive from "@radix-ui/react-dialog";
import { X } from "lucide-react";
import { cn } from "../../lib/cn";

/** 动画事件未触发时的兜底卸载时间（正常情况下由 animationend 精确触发） */
const EXIT_FALLBACK_MS = 360;

type DialogState = {
  closing: boolean;
  finishClose: () => void;
};

const DialogStateContext = React.createContext<DialogState>({
  closing: false,
  finishClose: () => {},
});

/**
 * 全局弹窗开关状态机：
 * - 打开时立刻挂载内容，进场动画交给 CSS（挂载即播放，不额外 setState，避免播完后重排/闪烁）
 * - 关闭时先标记 closing 播放退场动画，收到 animationend（或兜底定时器）才真正卸载
 */
export function Dialog({
  modal = false,
  open,
  defaultOpen,
  onOpenChange,
  ...props
}: React.ComponentProps<typeof DialogPrimitive.Root>) {
  const controlled = open !== undefined;
  const [innerOpen, setInnerOpen] = React.useState(defaultOpen ?? false);
  const [renderedOpen, setRenderedOpen] = React.useState(
    controlled ? Boolean(open) : (defaultOpen ?? false),
  );
  const [closing, setClosing] = React.useState(false);
  const timerRef = React.useRef(0);

  const externalOpen = controlled ? Boolean(open) : innerOpen;

  const [prevExternal, setPrevExternal] = React.useState(externalOpen);
  if (externalOpen !== prevExternal) {
    setPrevExternal(externalOpen);
    if (externalOpen) {
      window.clearTimeout(timerRef.current);
      timerRef.current = 0;
      setClosing(false);
      setRenderedOpen(true);
    } else if (renderedOpen) {
      setClosing(true);
    }
  }

  const finishClose = React.useCallback(() => {
    if (timerRef.current) {
      window.clearTimeout(timerRef.current);
      timerRef.current = 0;
    }
    // 注意：这里不要立刻把 closing 置回 false。Radix Presence 会监听节点上的动画名，
    // 若退场结束瞬间切回进场样式，它会把进场动画当成退场动画继续挂着，导致遮罩/面板再闪一次。
    // closing 留到下次打开时统一复位。
    setRenderedOpen(false);
  }, []);

  React.useEffect(() => {
    if (!closing) return undefined;
    timerRef.current = window.setTimeout(finishClose, EXIT_FALLBACK_MS);
    return () => {
      window.clearTimeout(timerRef.current);
      timerRef.current = 0;
    };
  }, [closing, finishClose]);

  React.useEffect(() => () => window.clearTimeout(timerRef.current), []);

  const handleOpenChange = React.useCallback(
    (next: boolean) => {
      if (!controlled) setInnerOpen(next);
      onOpenChange?.(next);
    },
    [controlled, onOpenChange],
  );

  const context = React.useMemo(
    () => ({ closing, finishClose }),
    [closing, finishClose],
  );

  return (
    <DialogStateContext.Provider value={context}>
      <DialogPrimitive.Root
        modal={modal}
        open={renderedOpen}
        onOpenChange={handleOpenChange}
        {...props}
      />
    </DialogStateContext.Provider>
  );
}

/** 与右上角 × 同一条关闭路径，页脚按钮可以直接用 */
export const DialogClose = DialogPrimitive.Close;

export const DialogContent = React.forwardRef<
  React.ElementRef<typeof DialogPrimitive.Content>,
  React.ComponentPropsWithoutRef<typeof DialogPrimitive.Content>
>(({ className, children, style, onAnimationEnd, ...props }, ref) => {
  const { closing, finishClose } = React.useContext(DialogStateContext);
  // 退场期间冻结内容：父组件关闭时清空选中项会导致弹窗内容瞬间塌陷/重排，这里保持退场画面稳定。
  const lastChildren = React.useRef(children);
  if (!closing) lastChildren.current = children;
  const displayedChildren = closing ? lastChildren.current : children;
  const handleAnimationEnd = (event: React.AnimationEvent<HTMLDivElement>) => {
    onAnimationEnd?.(event);
    if (closing && event.target === event.currentTarget) finishClose();
  };
  return (
    <DialogPrimitive.Portal>
      <div
        aria-hidden
        className="dialog-overlay fixed inset-0 z-50 bg-black/30"
        data-closing={closing ? "" : undefined}
      />
      <div className="pointer-events-none fixed inset-0 z-50 flex items-center justify-center p-4">
        <DialogPrimitive.Content
          ref={ref}
          className={cn(
            "dialog-panel pointer-events-auto relative grid max-h-[85vh] w-full max-w-lg gap-4 overflow-y-auto overflow-x-hidden overscroll-contain rounded-panel border border-border bg-card px-5 py-4 shadow-dock [scrollbar-gutter:stable] focus:outline-none",
            className,
          )}
          data-closing={closing ? "" : undefined}
          style={style}
          onAnimationEnd={handleAnimationEnd}
          {...props}
        >
          {displayedChildren}
          <DialogPrimitive.Close
            className="absolute right-5 top-5 rounded-chip p-1 text-muted opacity-70 transition-opacity hover:opacity-100 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink/15"
            aria-label="关闭"
          >
            <X className="h-4 w-4" />
          </DialogPrimitive.Close>
        </DialogPrimitive.Content>
      </div>
    </DialogPrimitive.Portal>
  );
});
DialogContent.displayName = "DialogContent";

export const DialogHeader = ({
  className,
  ...props
}: React.HTMLAttributes<HTMLDivElement>) => (
  <div className={cn("flex flex-col gap-1.5 text-left", className)} {...props} />
);

export const DialogTitle = React.forwardRef<
  React.ElementRef<typeof DialogPrimitive.Title>,
  React.ComponentPropsWithoutRef<typeof DialogPrimitive.Title>
>(({ className, ...props }, ref) => (
  <DialogPrimitive.Title
    ref={ref}
    className={cn("text-lg font-semibold leading-7 text-ink", className)}
    {...props}
  />
));
DialogTitle.displayName = "DialogTitle";

export const DialogDescription = React.forwardRef<
  React.ElementRef<typeof DialogPrimitive.Description>,
  React.ComponentPropsWithoutRef<typeof DialogPrimitive.Description>
>(({ className, ...props }, ref) => (
  <DialogPrimitive.Description
    ref={ref}
    className={cn("text-13 text-muted", className)}
    {...props}
  />
));
DialogDescription.displayName = "DialogDescription";

export const DialogFooter = ({
  className,
  ...props
}: React.HTMLAttributes<HTMLDivElement>) => (
  <div
    className={cn("flex flex-wrap items-center justify-end gap-2", className)}
    {...props}
  />
);

export const SheetContent = React.forwardRef<
  React.ElementRef<typeof DialogPrimitive.Content>,
  React.ComponentPropsWithoutRef<typeof DialogPrimitive.Content>
>(({ className, children, style, onAnimationEnd, ...props }, ref) => {
  const { closing, finishClose } = React.useContext(DialogStateContext);
  const lastChildren = React.useRef(children);
  if (!closing) lastChildren.current = children;
  const displayedChildren = closing ? lastChildren.current : children;
  const outerRef = React.useRef(ref);
  outerRef.current = ref;

  const setRef = React.useCallback((node: HTMLDivElement | null) => {
    if (node) {
      document.body.style.setProperty("--sheet-width", `${node.offsetWidth}px`);
    } else {
      document.body.style.removeProperty("--sheet-width");
      delete document.body.dataset.sheet;
    }
    const target = outerRef.current;
    if (typeof target === "function") target(node);
    else if (target)
      (target as React.MutableRefObject<HTMLDivElement | null>).current = node;
  }, []);

  // 打开时等首帧绘制后再推页面，确保 transform transition 会触发；关闭时立刻撤回，与面板退场同步。
  React.useLayoutEffect(() => {
    if (closing) {
      delete document.body.dataset.sheet;
      return undefined;
    }
    const raf = requestAnimationFrame(() => {
      document.body.dataset.sheet = "open";
    });
    return () => {
      cancelAnimationFrame(raf);
      delete document.body.dataset.sheet;
    };
  }, [closing]);

  const handleAnimationEnd = (event: React.AnimationEvent<HTMLDivElement>) => {
    onAnimationEnd?.(event);
    if (closing && event.target === event.currentTarget) finishClose();
  };

  return (
    <DialogPrimitive.Portal>
      <DialogPrimitive.Content
        ref={setRef}
        className={cn(
          "sheet-panel fixed inset-y-0 right-0 z-50 w-full max-w-md overflow-y-auto overscroll-contain border-l border-border bg-card p-6 focus:outline-none",
          className,
        )}
        data-closing={closing ? "" : undefined}
        style={style}
        onAnimationEnd={handleAnimationEnd}
        {...props}
      >
        {displayedChildren}
        <DialogPrimitive.Close
          className="absolute right-5 top-5 rounded-chip p-1 text-muted opacity-70 transition-opacity hover:opacity-100 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink/15"
          aria-label="关闭"
        >
          <X className="h-4 w-4" />
        </DialogPrimitive.Close>
      </DialogPrimitive.Content>
    </DialogPrimitive.Portal>
  );
});
SheetContent.displayName = "SheetContent";
