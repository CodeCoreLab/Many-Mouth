import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { cn } from "../../lib/cn";
import type { ProviderFilterValue } from "../../lib/provider-context";
import { PROVIDERS } from "../../lib/providers";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "../ui/select";

export type { ProviderFilterValue };

/**
 * 多后端筛选：顶栏切换全局 ProviderFilterProvider 状态，
 * 各页面按当前 provider 请求接口或本地过滤列表。
 */
export function ProviderFilter({
  value,
  onChange,
  className,
  ariaLabel = "后端筛选",
  variant = "select",
}: {
  value: ProviderFilterValue;
  onChange: (value: ProviderFilterValue) => void;
  className?: string;
  ariaLabel?: string;
  variant?: "select" | "segmented";
}) {
  if (variant === "segmented") {
    return <ProviderSegmented value={value} onChange={onChange} className={className} ariaLabel={ariaLabel} />;
  }
  return (
    <Select
      value={value}
      onValueChange={(next) => onChange(next as ProviderFilterValue)}
    >
      <SelectTrigger className={cn("w-32", className)} aria-label={ariaLabel}>
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        {PROVIDERS.map((provider) => (
          <SelectItem key={provider.id} value={provider.id}>
            <span className="flex items-center gap-2">
              <img
                src={`${import.meta.env.BASE_URL}${provider.logo}`}
                alt=""
                className="h-4 w-4 shrink-0"
              />
              {provider.label}
            </span>
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}

const SLIDE_DURATION = 175;
const SLIDE_EASE = "cubic-bezier(0.22, 1, 0.36, 1)";

type Thumb = { left: number; width: number };

/** 顶栏全局后端切换：描边分段按钮，选中描边随切换滑动。 */
function ProviderSegmented({
  value,
  onChange,
  className,
  ariaLabel,
}: {
  value: ProviderFilterValue;
  onChange: (value: ProviderFilterValue) => void;
  className?: string;
  ariaLabel?: string;
}) {
  const containerRef = useRef<HTMLDivElement>(null);
  const buttonRefs = useRef<(HTMLButtonElement | null)[]>([]);
  const [thumb, setThumb] = useState<Thumb | null>(null);
  // 首次测量完成后才开启补间，避免挂载时从左侧滑进来
  const [ready, setReady] = useState(false);

  const measure = useCallback(() => {
    const index = PROVIDERS.findIndex((provider) => provider.id === value);
    const node = index >= 0 ? buttonRefs.current[index] : null;
    if (!node) {
      setThumb(null);
      return;
    }
    const width = node.offsetWidth;
    if (width < 1) {
      setThumb(null);
      return;
    }
    const left = node.offsetLeft;
    setThumb((prev) =>
      prev && prev.left === left && prev.width === width ? prev : { left, width },
    );
  }, [value]);

  useLayoutEffect(() => {
    measure();
  }, [measure]);

  useEffect(() => {
    if (!thumb || ready) return undefined;
    const frame = requestAnimationFrame(() => setReady(true));
    return () => cancelAnimationFrame(frame);
  }, [thumb, ready]);

  useEffect(() => {
    const container = containerRef.current;
    if (!container || typeof ResizeObserver === "undefined") return undefined;
    const observer = new ResizeObserver(() => measure());
    observer.observe(container);
    return () => observer.disconnect();
  }, [measure]);

  return (
    <div
      ref={containerRef}
      role="group"
      aria-label={ariaLabel}
      className={cn(
        "relative inline-flex h-9 items-center rounded-field border border-border bg-card p-1",
        className,
      )}
    >
      {thumb ? (
        <span
          aria-hidden
          className="pointer-events-none absolute bottom-1 left-0 top-1 z-0 rounded-tile border border-accent"
          style={{
            width: thumb.width,
            transform: `translateX(${thumb.left}px)`,
            transition: ready
              ? `transform ${SLIDE_DURATION}ms ${SLIDE_EASE}, width ${SLIDE_DURATION}ms ${SLIDE_EASE}, border-color 450ms ease`
              : undefined,
          }}
        />
      ) : null}
      {PROVIDERS.map((provider, index) => {
        const active = provider.id === value;
        return (
          <button
            key={provider.id}
            ref={(node) => {
              buttonRefs.current[index] = node;
            }}
            type="button"
            aria-pressed={active}
            onClick={() => onChange(provider.id)}
            className={cn(
              "relative z-10 flex h-full items-center gap-1.5 rounded-tile px-2.5 text-13 font-medium transition-colors",
              active ? "text-ink" : "text-muted hover:text-ink",
            )}
          >
            <img
              src={`${import.meta.env.BASE_URL}${provider.logo}`}
              alt=""
              className="h-4 w-4 shrink-0"
            />
            {provider.label}
          </button>
        );
      })}
    </div>
  );
}
