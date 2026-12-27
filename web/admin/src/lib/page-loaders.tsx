import { lazy, type ComponentType } from "react";

type PageComponent = ComponentType;

/**
 * 懒加载页面组件：chunk 已加载后直接同步渲染，不再触发 Suspense 空白。
 */
function createLazyPage(loader: () => Promise<PageComponent>) {
  let loaded: PageComponent | null = null;
  let promise: Promise<void> | null = null;

  const load = () => {
    if (!promise) {
      promise = loader().then((component) => {
        loaded = component;
      });
    }
    return promise;
  };

  const Lazy = lazy(() =>
    load().then(() => ({ default: loaded as PageComponent })),
  );

  function Page() {
    const Component = loaded;
    if (Component) return <Component />;
    return <Lazy />;
  }

  return { Page, load };
}

export const pageLoaders = {
  login: createLazyPage(() =>
    import("../pages/login-page").then((module) => module.LoginPage),
  ),
  dashboard: createLazyPage(() =>
    import("../pages/dashboard-page").then((module) => module.DashboardPage),
  ),
  accounts: createLazyPage(() =>
    import("../pages/accounts-page").then((module) => module.AccountsPage),
  ),
  models: createLazyPage(() =>
    import("../pages/models-page").then((module) => module.ModelsPage),
  ),
  keys: createLazyPage(() =>
    import("../pages/keys-page").then((module) => module.KeysPage),
  ),
  logs: createLazyPage(() =>
    import("../pages/logs-page").then((module) => module.LogsPage),
  ),
  settings: createLazyPage(() =>
    import("../pages/settings-page").then((module) => module.SettingsPage),
  ),
  features: createLazyPage(() =>
    import("../pages/features-page").then((module) => module.FeaturesPage),
  ),
  playground: createLazyPage(() =>
    import("../pages/playground-page").then((module) => module.PlaygroundPage),
  ),
  usage: createLazyPage(() =>
    import("../pages/usage-page").then((module) => module.UsagePage),
  ),
} as const;

const pathLoaders: Record<string, () => Promise<void>> = {
  "/login": pageLoaders.login.load,
  "/dashboard": pageLoaders.dashboard.load,
  "/accounts": pageLoaders.accounts.load,
  "/models": pageLoaders.models.load,
  "/keys": pageLoaders.keys.load,
  "/logs": pageLoaders.logs.load,
  "/settings": pageLoaders.settings.load,
  "/features": pageLoaders.features.load,
  "/playground": pageLoaders.playground.load,
  "/usage": pageLoaders.usage.load,
};

export function preloadPageForPath(path: string) {
  const load = pathLoaders[path];
  if (load) void load().catch(() => undefined);
}

function scheduleIdle(callback: () => void): void {
  if (typeof window === "undefined") return;
  const ric = (window as Window & {
    requestIdleCallback?: (cb: () => void, options?: { timeout?: number }) => number;
  }).requestIdleCallback;
  if (ric) {
    ric(callback, { timeout: 2000 });
    return;
  }
  window.setTimeout(callback, 200);
}

/** 首屏渲染后利用空闲时间逐个预取页面，避免挂载瞬间和首屏资源抢带宽。 */
export function preloadAllPages() {
  const loaders = Object.values(pageLoaders).map((page) => page.load);
  let index = 0;
  const next = () => {
    const load = loaders[index];
    index += 1;
    if (!load) return;
    void load()
      .catch(() => undefined)
      .finally(() => scheduleIdle(next));
  };
  scheduleIdle(next);
}
