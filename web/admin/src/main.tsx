import React from "react";
import ReactDOM from "react-dom/client";
import { BrowserRouter } from "react-router-dom";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Toaster } from "sonner";
import { TooltipProvider } from "./components/ui/tooltip";
import { App } from "./App";
import { applyTheme, loadThemeMode } from "./lib/theme";
import { providerInfo } from "./lib/providers";
import "./styles.css";

// 首屏渲染前先应用主题，避免深色模式闪白。
applyTheme(loadThemeMode());
try {
  const savedProvider = localStorage.getItem("many-mouth.provider");
  if (savedProvider) {
    document.documentElement.dataset.provider = savedProvider;
    const icon = document.querySelector<HTMLLinkElement>('link[rel="icon"]');
    if (icon) icon.href = `${import.meta.env.BASE_URL}${providerInfo(savedProvider).logo}`;
  }
} catch {
  // 忽略存储不可用
}

const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      retry: 1,
      // 切回标签页立刻补一次，不等下一轮定时刷新
      refetchOnWindowFocus: true,
      staleTime: 10_000,
      // 未观察的查询保留 5 分钟，避免切换页面后立刻重复请求
      gcTime: 5 * 60_000,
    },
  },
});

ReactDOM.createRoot(document.getElementById("root")!).render(
  <React.StrictMode>
    <QueryClientProvider client={queryClient}>
      <TooltipProvider delayDuration={200} disableHoverableContent>
        <BrowserRouter basename="/admin">
          <App />
        </BrowserRouter>
        <Toaster
          position="top-center"
          toastOptions={{
            style: {
              borderRadius: "var(--radius-card)",
              border: "1px solid rgb(var(--color-border))",
              background: "rgb(var(--color-card))",
              color: "rgb(var(--color-ink))",
              fontSize: 13,
            },
          }}
        />
      </TooltipProvider>
    </QueryClientProvider>
  </React.StrictMode>,
);
