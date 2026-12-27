import { Badge } from "../ui/badge";
import { cn } from "../../lib/cn";
import { providerInfo } from "../../lib/providers";

/**
 * 多后端徽标：展示 trae / xhx / buddy。
 * 数据未带 provider 字段时按默认后端 trae 展示，便于后续平滑接入。
 */
export function ProviderBadge({
  provider,
  showDot = true,
  className,
}: {
  provider?: string | null;
  showDot?: boolean;
  className?: string;
}) {
  const info = providerInfo(provider);
  return (
    <Badge
      variant="default"
      className={cn("gap-1 border border-transparent", info.badgeClassName, className)}
    >
      {showDot ? (
        <span
          aria-hidden
          className="h-1.5 w-1.5 shrink-0 rounded-full bg-current"
        />
      ) : null}
      {info.label}
    </Badge>
  );
}
