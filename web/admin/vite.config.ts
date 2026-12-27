import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

export default defineConfig({
  base: "/admin/",
  plugins: [react()],
  server: {
    port: 5173,
    proxy: {
      "/admin/api": {
        target: "http://127.0.0.1:18792",
        changeOrigin: true,
      },
      "/healthz": {
        target: "http://127.0.0.1:18792",
        changeOrigin: true,
      },
      "/v1": {
        target: "http://127.0.0.1:18792",
        changeOrigin: true,
      },
    },
  },
  build: {
    outDir: "dist",
    assetsDir: "assets",
    sourcemap: false,
    rollupOptions: {
      output: {
        manualChunks(id) {
          if (!id.includes("node_modules")) return undefined;
          if (
            /node_modules[\\/](recharts|recharts-scale|react-smooth|victory-vendor|d3-[^\\/]+|decimal\.js-light|fast-equals)[\\/]/.test(
              id,
            )
          ) {
            return "vendor-charts";
          }
          if (/node_modules[\\/]@tanstack[\\/]/.test(id)) return "vendor-query";
          // 全站 cn() 依赖的工具库必须留在入口依赖块里，否则会被并进 vendor-charts，
          // 让非图表页也静态加载整包 recharts。
          if (/node_modules[\\/](clsx|tailwind-merge)[\\/]/.test(id)) {
            return "vendor-react";
          }
          if (/node_modules[\\/]@radix-ui[\\/]/.test(id)) return "vendor-radix";
          if (/node_modules[\\/]lucide-react[\\/]/.test(id)) return "vendor-icons";
          if (
            /node_modules[\\/](react|react-dom|scheduler|react-router|react-router-dom|@remix-run)[\\/]/.test(
              id,
            )
          ) {
            return "vendor-react";
          }
          return undefined;
        },
      },
    },
  },
});
