import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import {
  ArrowUp,
  BarChart3,
  Boxes,
  FlaskConical,
  Github,
  KeyRound,
	LayoutDashboard,
	LogOut,
  MessageSquare,
  Monitor,
  Moon,
  RotateCw,
  ScrollText,
  Search,
  Settings,
  Sun,
  Users,
  Wand2,
} from "lucide-react";
import { toast } from "sonner";
import { apiGet, apiPost, errorMessage, queryString } from "../../lib/api";
import { cn } from "../../lib/cn";
import {
  releaseLoginMono,
  startColorTransition,
  startProviderTransition,
} from "../../lib/color-transition";
import type { ApiKey, InstanceInfo, UpdateInfo } from "../../lib/types";
import { applyLocale } from "../../lib/locale";
import { BottomDock } from "./bottom-dock";
import { PageTransition } from "./page-transition";
import { Button } from "../ui/button";
import { ConfirmDialog, ProviderFilter } from "../patterns";
import {
  ProviderFilterProvider,
  useProviderFilter,
  type ProviderFilterValue,
} from "../../lib/provider-context";
import { DEFAULT_PROVIDER, isProviderId, providerInfo, type ProviderId } from "../../lib/providers";
import {
  applyTheme,
  loadThemeMode,
  nextThemeMode,
  saveThemeMode,
  THEME_LABELS,
  type ThemeMode,
} from "../../lib/theme";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "../ui/dialog";
import { Input } from "../ui/input";
import { SegmentedControl } from "../ui/segmented";
import { Tooltip, TooltipContent, TooltipTrigger } from "../ui/tooltip";

const NAV_ITEMS = [
  { path: "/dashboard", label: "仪表盘", icon: LayoutDashboard },
  { path: "/accounts", label: "账号", icon: Users },
  { path: "/models", label: "模型", icon: Boxes },
  { path: "/keys", label: "密钥", icon: KeyRound },
  { path: "/usage", label: "用量", icon: BarChart3 },
  { path: "/logs", label: "日志", icon: ScrollText },
  { path: "/settings", label: "设置", icon: Settings },
  { path: "/features", label: "功能", icon: Wand2 },
  { path: "/playground", label: "测试台", icon: FlaskConical },
] as const;

const REPO_URL = "https://github.com/taylorpelisse/Many-Mouth";
const FEEDBACK_URL = `${REPO_URL}/issues/new`;

type SearchAccountRow = {
  id?: string;
  uid?: string;
  username?: string;
  nickname?: string;
  label?: string;
  user_id?: string;
  plan?: string;
};

type SearchModelRow = {
  id?: string;
  name?: string;
  series?: string;
};

/**
 * 顶部滚动进度条：直接写 DOM transform，不经过 React state，
 * 避免每个滚动事件都重渲染整个 AppShell（顶栏/底栏/页面过渡都在其中）。
 */
function useScrollProgressRef() {
  const barRef = useRef<HTMLDivElement | null>(null);
  useEffect(() => {
    const el = barRef.current;
    if (!el) return undefined;
    let frame = 0;
    const update = () => {
      frame = 0;
      const max = document.documentElement.scrollHeight - window.innerHeight;
      const progress = max > 0 ? Math.min(1, Math.max(0, window.scrollY / max)) : 0;
      el.style.transform = `scaleX(${progress})`;
    };
    const schedule = () => {
      if (!frame) frame = window.requestAnimationFrame(update);
    };
    update();
    window.addEventListener("scroll", schedule, { passive: true });
    window.addEventListener("resize", schedule);
    return () => {
      window.removeEventListener("scroll", schedule);
      window.removeEventListener("resize", schedule);
      if (frame) window.cancelAnimationFrame(frame);
    };
  }, []);
  return barRef;
}

function TopBar({
  onSearch,
  provider,
  onProviderChange,
}: {
  onSearch: () => void;
  provider: ProviderFilterValue;
  onProviderChange: (value: ProviderFilterValue) => void;
}) {
  const navigate = useNavigate();
  const [themeMode, setThemeMode] = useState<ThemeMode>(loadThemeMode);
  useEffect(() => {
    applyTheme(themeMode);
    if (themeMode !== "system") return undefined;
    const media = window.matchMedia?.("(prefers-color-scheme: dark)");
    if (!media) return undefined;
    const onChange = () => {
      startColorTransition();
      applyTheme("system");
    };
    media.addEventListener?.("change", onChange);
    return () => media.removeEventListener?.("change", onChange);
  }, [themeMode]);

  const [locale, setLocale] = useState<"zh-CN" | "zh-TW">(() => {
    try {
      return localStorage.getItem("trae.locale") === "zh-TW" ? "zh-TW" : "zh-CN";
    } catch {
      return "zh-CN";
    }
  });

  useEffect(() => {
    try {
      localStorage.setItem("trae.locale", locale);
    } catch {
      // ignore storage failures
    }
    applyLocale(locale);
  }, [locale]);

  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "k") {
        event.preventDefault();
        onSearch();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onSearch]);

  // 全局更新检查：任何页面加载或浏览器刷新都会走这里。后端对页面触发的
  // 检查有 60 秒最短间隔，同一分钟内多次刷新只会真的问 GitHub 一次。
  const update = useQuery({
    queryKey: ["admin", "update"],
    queryFn: () => apiGet<UpdateInfo>(`/update${queryString({ fresh: 1 })}`),
    staleTime: 0,
    refetchInterval: 3_600_000,
  });

  const [restartOpen, setRestartOpen] = useState(false);
  const [restarting, setRestarting] = useState(false);

  async function restartInstance() {
    setRestartOpen(false);
    if (restarting) return;
    setRestarting(true);
    try {
      const response = await apiPost<{ ok: boolean; boot_id?: string }>("/restart", {});
      const baseline = String(response.boot_id || "");
      toast.info("正在重启服务…");
      const deadline = Date.now() + 120_000;
      while (Date.now() < deadline) {
        await new Promise((resolve) => window.setTimeout(resolve, 1000));
        try {
          const info = await apiGet<InstanceInfo>("/instance", {
            redirectOn401: false,
          });
          if (baseline && info.boot_id && info.boot_id !== baseline) {
            toast.success("服务已重启");
            window.location.reload();
            return;
          }
        } catch {
          // 重启期间服务不可达，继续等待
        }
      }
      setRestarting(false);
      toast.error("重启超时，请检查服务状态");
    } catch (error) {
      setRestarting(false);
      toast.error(errorMessage(error, "重启失败"));
    }
  }

  return (
    <>
      <header className="app-header sticky top-0 z-30 border-b border-border bg-canvas/85 backdrop-blur">
      <div className="mx-auto flex h-14 w-full max-w-content items-center justify-between gap-4 px-6">
        <div className="flex items-center gap-2.5">
          <img
            key={provider}
            src={`${import.meta.env.BASE_URL}${providerInfo(provider).logo}`}
            alt=""
            className="logo-pop h-7 w-7 shrink-0"
          />
          <span className="text-[15px] font-semibold text-ink">Many Mouth</span>
          <div className="ml-1 flex items-center gap-0.5">
            <Tooltip>
              <TooltipTrigger asChild>
                <a
                  href={REPO_URL}
                  target="_blank"
                  rel="noreferrer"
                  aria-label="项目仓库"
                  className="flex h-8 w-8 items-center justify-center rounded-control text-muted transition-colors hover:bg-canvas hover:text-ink"
                >
                  <Github className="h-4 w-4" />
                </a>
              </TooltipTrigger>
              <TooltipContent>项目仓库</TooltipContent>
            </Tooltip>
            <Tooltip>
              <TooltipTrigger asChild>
                <a
                  href={FEEDBACK_URL}
                  target="_blank"
                  rel="noreferrer"
                  aria-label="反馈"
                  className="flex h-8 w-8 items-center justify-center rounded-control text-muted transition-colors hover:bg-canvas hover:text-ink"
                >
                  <MessageSquare className="h-4 w-4" />
                </a>
              </TooltipTrigger>
              <TooltipContent>反馈</TooltipContent>
            </Tooltip>
          </div>
        </div>

        <div className="flex items-center gap-2">
          {update.data?.available ? (
            <Tooltip>
              <TooltipTrigger asChild>
                <Link
                  to="/settings?focus=update#system"
                  aria-label={`发现新版本 ${update.data.latest}`}
                  className="flex h-9 shrink-0 items-center gap-1 rounded-field border border-border bg-accent/10 px-2.5 text-xs font-medium text-accent transition-colors hover:border-accent hover:bg-accent hover:text-white"
                >
                  <ArrowUp className="h-3.5 w-3.5" />
                  {update.data.latest}
                </Link>
              </TooltipTrigger>
              <TooltipContent>
                发现新版本 {update.data.latest}，点击前往更新
              </TooltipContent>
            </Tooltip>
          ) : null}
          <ProviderFilter value={provider} onChange={onProviderChange} variant="segmented" />
          <button
            type="button"
            onClick={onSearch}
            aria-label="全局搜索"
            className="hidden h-9 w-56 select-none items-center gap-2 rounded-field border border-border bg-card px-3 text-13 text-muted transition-colors hover:border-ink/20 md:flex"
          >
            <Search className="h-3.5 w-3.5" />
            <span className="flex-1 text-left">全局搜索…</span>
            <kbd className="flex items-center gap-0.5 rounded-keycap border border-border bg-canvas px-1.5 py-0.5 text-[10px] text-muted">
              Ctrl K
            </kbd>
          </button>
          <Button
            variant="outline"
            size="iconSm"
            aria-label="全局搜索"
            onClick={onSearch}
            className="md:hidden"
          >
            <Search className="h-4 w-4" />
          </Button>
          <SegmentedControl
            ariaLabel="界面语言"
            className="hidden sm:inline-flex"
            size="sm"
            value={locale}
            onChange={setLocale}
            options={[
              { value: "zh-CN", label: "简体" },
              { value: "zh-TW", label: "繁體" },
            ]}
          />
          <Tooltip>
            <TooltipTrigger asChild>
              <Button
                variant="ghost"
                size="iconSm"
                aria-label={`主题：${THEME_LABELS[themeMode]}`}
                onClick={() => {
                  startColorTransition();
                  const next = nextThemeMode(themeMode);
                  setThemeMode(next);
                  saveThemeMode(next);
                }}
              >
                {themeMode === "light" ? (
                  <Sun className="h-4 w-4" />
                ) : themeMode === "dark" ? (
                  <Moon className="h-4 w-4" />
                ) : (
                  <Monitor className="h-4 w-4" />
                )}
              </Button>
            </TooltipTrigger>
            <TooltipContent>主题：{THEME_LABELS[themeMode]}（点击切换）</TooltipContent>
          </Tooltip>
          <Tooltip>
            <TooltipTrigger asChild>
              <Button
                variant="ghost"
                size="iconSm"
                aria-label="重启服务"
                disabled={restarting}
                onClick={() => setRestartOpen(true)}
              >
                <RotateCw className={cn("h-4 w-4", restarting && "animate-spin")} />
              </Button>
            </TooltipTrigger>
            <TooltipContent>{restarting ? "正在重启…" : "重启服务"}</TooltipContent>
          </Tooltip>
          <Tooltip>
            <TooltipTrigger asChild>
              <Button
                variant="ghost"
                size="iconSm"
                aria-label="退出登录"
                onClick={async () => {
                  try {
                    await apiPost("/logout", {});
                  } finally {
                    navigate("/login", { replace: true });
                  }
                }}
              >
                <LogOut className="h-4 w-4" />
              </Button>
            </TooltipTrigger>
            <TooltipContent>退出登录</TooltipContent>
          </Tooltip>
        </div>
      </div>
      </header>
      <ConfirmDialog
        open={restartOpen}
        onOpenChange={setRestartOpen}
        title="重启服务实例"
        description="重启项目实例以加载最新代码与配置；正在处理的请求会中断，通常数秒内恢复。"
        confirmLabel="重启"
        danger
        onConfirm={restartInstance}
      />
    </>
  );
}

function SearchDialog({
  open,
  onOpenChange,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
}) {
  const navigate = useNavigate();
  const { provider } = useProviderFilter();
  const [term, setTerm] = useState("");
  const accountsQuery = useQuery({
    queryKey: ["admin", "accounts"],
    queryFn: () => apiGet<{ accounts: SearchAccountRow[] }>("/accounts"),
    enabled: open,
    staleTime: 60_000,
  });
  const modelsQuery = useQuery({
    queryKey: ["admin", "models", provider],
    queryFn: () => apiGet<{ models: SearchModelRow[] }>("/models"),
    enabled: open,
    staleTime: 60_000,
  });
  const keysQuery = useQuery({
    queryKey: ["admin", "keys"],
    queryFn: () => apiGet<{ keys: ApiKey[] }>("/keys"),
    enabled: open,
    staleTime: 60_000,
  });
  const query = term.trim().toLowerCase();
  const settings =
    provider === "trae"
      ? [
          { label: "设置 / 行为开关", path: "/settings", keywords: "设置 行为开关 全局 ide 原生工具" },
          { label: "设置 / 并发与限流", path: "/settings", keywords: "并发 冷却 限流" },
          { label: "功能 / 模型映射", path: "/features", keywords: "功能 模型映射 别名 alias" },
          { label: "测试台", path: "/playground", keywords: "测试 调试 playground" },
        ]
      : provider === "xhx"
        ? [
            { label: "设置 / 上游与模型", path: "/settings", keywords: "设置 上游 模型 配置 origin" },
            { label: "设置 / 账号与刷新", path: "/settings", keywords: "设置 刷新 冷却 并发 超时 max_inflight" },
            { label: "设置 / 续期与风控", path: "/settings", keywords: "设置 续期 风控 自动续期 auto_renew" },
            { label: "功能 / 模型映射", path: "/features", keywords: "功能 模型映射 别名 alias" },
            { label: "测试台", path: "/playground", keywords: "测试 探测 ping playground" },
          ]
        : [
            { label: "设置 / 上游配置", path: "/settings", keywords: "设置 上游 配置 接口地址 平台 版本 调用间隔 估算系数" },
            { label: "功能 / 模型映射", path: "/features", keywords: "功能 模型映射 别名 alias" },
            { label: "测试台", path: "/playground", keywords: "测试 调试 playground" },
          ];
  const groups = [
    {
      title: "账号",
      items: (accountsQuery.data?.accounts ?? [])
        .filter((item) =>
          [item.username, item.nickname, item.label, item.user_id, item.id, item.uid]
            .join(" ")
            .toLowerCase()
            .includes(query),
        )
        .slice(0, 5)
        .map((item) => ({
          id: item.uid || item.id || item.username || item.nickname || "",
          label:
            item.nickname || item.username || item.label || item.uid || item.id || "",
          hint: provider === "xhx" ? item.uid : item.plan || item.user_id,
          path: "/accounts",
        })),
    },
    {
      title: "模型",
      items: (modelsQuery.data?.models ?? [])
        .filter((item) =>
          [item.id || "", item.name || "", item.series || ""]
            .join(" ")
            .toLowerCase()
            .includes(query),
        )
        .slice(0, 5)
        .map((item) => ({
          id: item.id || item.name || "",
          label: item.id || item.name || "",
          hint: item.id && item.name && item.id !== item.name ? item.name : item.series || "",
          path: "/models",
        })),
    },
    {
      title: "密钥",
      items: (keysQuery.data?.keys ?? [])
        .filter((item) =>
          [item.name, item.note, item.prefix].join(" ").toLowerCase().includes(query),
        )
        .slice(0, 5)
        .map((item) => ({
          id: item.id,
          label: item.name || item.prefix,
          hint: item.prefix,
          path: "/keys",
        })),
    },
    {
      title: "设置项",
      items: settings
        .filter((item) => item.keywords.toLowerCase().includes(query))
        .map((item) => ({
          id: item.path + item.label,
          label: item.label,
          hint: "打开设置",
          path: item.path,
        })),
    },
  ].filter((group) => group.items.length > 0);
  const loading =
    accountsQuery.isLoading || modelsQuery.isLoading || keysQuery.isLoading;

  function openResult(path: string) {
    onOpenChange(false);
    setTerm("");
    navigate(path);
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-h-[75vh] max-w-lg overflow-y-auto">
        <DialogHeader>
          <DialogTitle>全局搜索</DialogTitle>
          <DialogDescription>搜索账号、模型、密钥与设置项</DialogDescription>
        </DialogHeader>
        <div className="relative">
          <Search className="absolute left-3 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted" />
          <Input
            autoFocus
            value={term}
            onChange={(event) => setTerm(event.target.value)}
            placeholder="输入关键词…"
            aria-label="全局搜索关键词"
            className="pl-9"
          />
        </div>
        {!query ? (
          <p className="rounded-tile bg-canvas px-3 py-2.5 text-xs text-muted">
            输入账号名称、UID、模型 ID、密钥名称或设置项
          </p>
        ) : loading ? (
          <p className="rounded-tile bg-canvas px-3 py-2.5 text-xs text-muted">
            正在搜索…
          </p>
        ) : groups.length === 0 ? (
          <p className="rounded-tile bg-canvas px-3 py-2.5 text-xs text-muted">
            没有匹配结果
          </p>
        ) : (
          <div className="flex flex-col gap-3">
            {groups.map((group) => (
              <div key={group.title}>
                <p className="mb-1 text-xs text-muted">{group.title}</p>
                <div className="flex flex-col">
                  {group.items.map((item) => (
                    <button
                      key={item.id}
                      type="button"
                      onClick={() => openResult(item.path)}
                      className="flex items-center justify-between gap-3 rounded-chip px-2 py-1.5 text-left text-13 text-ink hover:bg-canvas"
                    >
                      <span className="min-w-0 truncate">{item.label}</span>
                      <span className="shrink-0 truncate text-xs text-muted">
                        {item.hint}
                      </span>
                    </button>
                  ))}
                </div>
              </div>
            ))}
          </div>
        )}
      </DialogContent>
    </Dialog>
  );
}

const PROVIDER_STORAGE_KEY = "many-mouth.provider";

// 与后端无关的全局查询：切换后端时保留缓存，不重复请求。
const GLOBAL_QUERY_NAMES = new Set([
  "me",
  "update",
  "instance",
  "keys",
  "access-tokens",
  "audit",
  "status",
]);

function isBackendScopedQuery(query: { queryKey: readonly unknown[] }): boolean {
  const [scope, name, ...rest] = query.queryKey;
  if (scope === "healthz") return false;
  if (scope === "admin" && typeof name === "string" && GLOBAL_QUERY_NAMES.has(name)) {
    return false;
  }
  // 查询键里已带后端标识的，会随切换自动换键请求，无需再失效重拉
  if (rest.some(isProviderId)) return false;
  return true;
}

function loadSavedProvider(): ProviderId {
  try {
    const raw = localStorage.getItem(PROVIDER_STORAGE_KEY);
    if (isProviderId(raw)) return raw;
  } catch {
    // 忽略存储不可用
  }
  return DEFAULT_PROVIDER;
}

export function AppShell() {
  const queryClient = useQueryClient();
	const [searchOpen, setSearchOpen] = useState(false);
	const [provider, setProviderState] = useState<ProviderId>(loadSavedProvider);
	useEffect(() => {
		releaseLoginMono();
	}, []);
	useEffect(() => {
		document.documentElement.dataset.provider = provider;
		const icon = document.querySelector<HTMLLinkElement>('link[rel="icon"]');
		if (icon) {
			icon.href = `${import.meta.env.BASE_URL}${providerInfo(provider).logo}`;
		}
		return () => {
			delete document.documentElement.dataset.provider;
			if (icon) icon.href = `${import.meta.env.BASE_URL}logo.svg`;
		};
	}, [provider]);
const setProvider = useCallback(
			(value: ProviderFilterValue) => {
				if (value === provider) return;
				startProviderTransition();
				setProviderState(value);
				try {
					localStorage.setItem(PROVIDER_STORAGE_KEY, value);
				} catch {
					// 忽略存储不可用
				}
				// 后端切换：保留现有数据原地刷新，不卸载页面组件；
				// 先取消旧后端在途请求，再按新后端重新拉取当前页接口，全局查询保持缓存。
				void (async () => {
					await queryClient.cancelQueries({ predicate: isBackendScopedQuery });
					await queryClient.invalidateQueries({ predicate: isBackendScopedQuery });
				})();
			},
			[provider, queryClient],
		);
	const progressRef = useScrollProgressRef();
  const openSearch = useMemo(() => () => setSearchOpen(true), []);
  const providerContext = useMemo(
    () => ({ provider, setProvider }),
    [provider, setProvider],
  );
  // 功能页已支持全部后端，底栏对每个后端都展示完整导航（含「功能」）。
  const dockItems = NAV_ITEMS;

  return (
    <ProviderFilterProvider value={providerContext}>
      <div className="flex min-h-screen flex-col">
        <TopBar
          onSearch={openSearch}
          provider={provider}
          onProviderChange={setProvider}
        />
        <div
          ref={progressRef}
          aria-hidden
          className="pointer-events-none fixed inset-x-0 top-14 z-30 h-0.5 origin-left bg-accent"
          style={{ transform: "scaleX(0)", transition: "transform 80ms linear" }}
        />
        <main className="app-main mx-auto w-full max-w-content flex-1 px-6 pb-32 pt-10">
          <PageTransition />
        </main>
		<BottomDock items={dockItems} />
		<SearchDialog open={searchOpen} onOpenChange={setSearchOpen} />
		</div>
    </ProviderFilterProvider>
  );
}
