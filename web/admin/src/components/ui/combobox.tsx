import { useEffect, useMemo, useRef, useState, type KeyboardEvent } from "react";
import { createPortal } from "react-dom";
import { ChevronDown } from "lucide-react";
import { cn } from "../../lib/cn";
import { Input } from "./input";

export type ComboboxOption = {
  value: string;
  /** 选项的补充说明，例如模型显示名 */
  label?: string;
  /** 右侧标签，例如所属后端 */
  hint?: string;
  /** 参与搜索的额外关键词 */
  keywords?: string[];
};

/** 带输入过滤的下拉选择框；弹层挂到 body，避免被表格等容器裁剪。 */
export function Combobox({
  value,
  onChange,
  options,
  placeholder,
  className,
  inputClassName,
  emptyText = "没有匹配项",
  maxItems = 100,
  ariaLabel,
}: {
  value: string;
  onChange: (value: string) => void;
  options: ComboboxOption[];
  placeholder?: string;
  className?: string;
  inputClassName?: string;
  emptyText?: string;
  maxItems?: number;
  ariaLabel?: string;
}) {
  const anchorRef = useRef<HTMLDivElement>(null);
  const panelRef = useRef<HTMLDivElement>(null);
  const [open, setOpen] = useState(false);
  const [activeIndex, setActiveIndex] = useState(-1);
  const [position, setPosition] = useState({ top: 0, left: 0, width: 0 });

  const query = value.trim().toLowerCase();
  const filtered = useMemo(() => {
    // 输入与某个选项完全一致时展示全部，方便重新挑选
    const exact =
      query !== "" && options.some((item) => item.value.toLowerCase() === query);
    const list =
      exact || query === ""
        ? options
        : options.filter((item) => {
            const haystack = [
              item.value,
              item.label ?? "",
              item.hint ?? "",
              ...(item.keywords ?? []),
            ]
              .join("\n")
              .toLowerCase();
            return haystack.includes(query);
          });
    return list.slice(0, maxItems);
  }, [options, query, maxItems]);

  useEffect(() => {
    setActiveIndex(-1);
  }, [query, open]);

  useEffect(() => {
    if (!open) return;
    const update = () => {
      const rect = anchorRef.current?.getBoundingClientRect();
      if (!rect) return;
      const width = Math.max(rect.width, 280);
      const height = panelRef.current?.offsetHeight || 280;
      let top = rect.bottom + 6;
      if (top + height > window.innerHeight - 12) {
        const above = rect.top - height - 6;
        top =
          above >= 12
            ? above
            : Math.max(12, window.innerHeight - height - 12);
      }
      setPosition({
        top,
        left: Math.max(12, Math.min(rect.left, window.innerWidth - width - 12)),
        width,
      });
    };
    update();
    window.addEventListener("resize", update);
    window.addEventListener("scroll", update, true);
    return () => {
      window.removeEventListener("resize", update);
      window.removeEventListener("scroll", update, true);
    };
  }, [open, filtered.length]);

  useEffect(() => {
    if (!open) return;
    const onPointer = (event: PointerEvent) => {
      const target = event.target as Node;
      if (anchorRef.current?.contains(target)) return;
      if (panelRef.current?.contains(target)) return;
      setOpen(false);
    };
    document.addEventListener("pointerdown", onPointer);
    return () => document.removeEventListener("pointerdown", onPointer);
  }, [open]);

  useEffect(() => {
    if (!open || activeIndex < 0) return;
    panelRef.current
      ?.querySelector(`[data-index="${activeIndex}"]`)
      ?.scrollIntoView({ block: "nearest" });
  }, [open, activeIndex]);

  function choose(next: string) {
    onChange(next);
    setOpen(false);
    setActiveIndex(-1);
  }

  function onKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (event.key === "Escape" || event.key === "Tab") {
      setOpen(false);
      return;
    }
    if (event.key === "ArrowDown" || event.key === "ArrowUp") {
      event.preventDefault();
      if (!open) {
        setOpen(true);
        return;
      }
      if (filtered.length === 0) return;
      const delta = event.key === "ArrowDown" ? 1 : -1;
      setActiveIndex((current) => {
        if (current < 0) return delta > 0 ? 0 : filtered.length - 1;
        return (current + delta + filtered.length) % filtered.length;
      });
      return;
    }
    if (event.key === "Enter" && open && activeIndex >= 0 && activeIndex < filtered.length) {
      event.preventDefault();
      choose(filtered[activeIndex].value);
    }
  }

  return (
    <div ref={anchorRef} className={cn("relative", className)}>
      <Input
        value={value}
        placeholder={placeholder}
        aria-label={ariaLabel}
        aria-expanded={open}
        role="combobox"
        autoComplete="off"
        onChange={(event) => {
          onChange(event.target.value);
          setOpen(true);
        }}
        onClick={() => setOpen(true)}
        onFocus={() => setOpen(true)}
        onKeyDown={onKeyDown}
        className={cn("pr-8", inputClassName)}
      />
      <ChevronDown
        className={cn(
          "pointer-events-none absolute right-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted transition-transform duration-150",
          open && "rotate-180",
        )}
      />
      {open
        ? createPortal(
            <div
              ref={panelRef}
              className="select-content fixed z-[80] overflow-y-auto rounded-tile border border-border bg-card p-1 text-13 text-ink shadow-dock"
              data-state="open"
              style={{
                top: position.top,
                left: position.left,
                width: position.width,
                maxHeight: 288,
              }}
            >
              <div className="select-viewport">
                {filtered.length === 0 ? (
                  <p className="px-2.5 py-2 text-xs text-muted">{emptyText}</p>
                ) : (
                  filtered.map((option, index) => (
                    <button
                      key={option.value}
                      type="button"
                      data-index={index}
                      onMouseEnter={() => setActiveIndex(index)}
                      onClick={() => choose(option.value)}
                      className={cn(
                        "flex w-full items-center gap-2 rounded-chip px-2.5 py-1.5 text-left",
                        index === activeIndex ? "bg-canvas" : "hover:bg-canvas",
                      )}
                    >
                      <span className="min-w-0 flex-1 truncate text-13 text-ink">
                        {option.value}
                      </span>
                      {option.label ? (
                        <span className="hidden max-w-[38%] shrink-0 truncate text-xs text-muted sm:block">
                          {option.label}
                        </span>
                      ) : null}
                      {option.hint ? (
                        <span className="shrink-0 rounded-chip bg-canvas px-1.5 py-0.5 text-[11px] leading-none text-muted">
                          {option.hint}
                        </span>
                      ) : null}
                    </button>
                  ))
                )}
              </div>
            </div>,
            document.body,
          )
        : null}
    </div>
  );
}
