import { memo, useEffect, useMemo, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Boxes, RefreshCw, Search, SlidersHorizontal } from "lucide-react";
import { toast } from "sonner";
import { apiGet, apiPatch, errorMessage, queryString } from "../lib/api";
import { useProviderFilter, type ProviderFilterValue } from "../lib/provider-context";
import { providerInfo } from "../lib/providers";
import type { AdminModel, MaintenanceStatus, ModelListResponse } from "../lib/types";
import { formatContext, formatMultiplier, formatNumber } from "../lib/format";
import { cn } from "../lib/cn";
import { Badge } from "../components/ui/badge";
import { Button } from "../components/ui/button";
import { CopyButton } from "../components/ui/copy-button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "../components/ui/dialog";
import { EmptyState, PageHeader, StatCard } from "../components/patterns";
import { RollingNumber } from "../components/ui/rolling-number";
import { Switch } from "../components/ui/switch";
import { Hint } from "../components/ui/hint";
import { Input } from "../components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "../components/ui/select";
import { TableSkeleton } from "../components/ui/skeleton";
import { ProviderFilter } from "../components/patterns/provider-filter";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "../components/ui/table";

// 系列就是通道：同一模型会在 ide / solo 各出现一条，ID 带通道前缀
const SERIES_ORDER = ["ide", "solo", "remote", "work"];

// 目录里的 series 字段实际是通道名（ide/web），厂商按模型 ID 前缀归类。
const VENDOR_RULES: [RegExp, string][] = [
  [/deepseek/, "DeepSeek"],
  [/qwen/, "qwen"],
  [/doubao|seed/, "Doubao"],
  [/glm/, "glm"],
  [/kimi/, "kimi"],
  [/mimo/, "mimo"],
  [/minimax/, "minimax"],
  [/hunyuan|^hy[-_.\d]/, "Hunyuan"],
  [/ernie/, "ERNIE"],
  [/claude/, "Claude"],
  [/gemini/, "Gemini"],
  [/gpt|openai/, "GPT"],
  [/^step/, "step"],
];

const VENDOR_ORDER = [
  "DeepSeek",
  "qwen",
  "Doubao",
  "glm",
  "kimi",
  "mimo",
  "minimax",
  "Hunyuan",
  "ERNIE",
  "Claude",
  "Gemini",
  "GPT",
  "step",
  "其他",
];

function seriesOf(model: AdminModel): string {
  return model.series || "其他";
}

function vendorOf(model: AdminModel): string {
  const source = `${model.id} ${model.name} ${model.series}`.toLowerCase();
  return VENDOR_RULES.find(([regex]) => regex.test(source))?.[1] ?? "其他";
}

function contextOf(model: AdminModel): number {
  return Math.max(model.context_window ?? 0, model.max_context ?? 0);
}

const ModelRow = memo(function ModelRow({
  model,
  showNativeTools,
}: {
  model: AdminModel;
  showNativeTools: boolean;
}) {
  const context = contextOf(model);
  return (
    <TableRow>
      <TableCell className="font-mono text-xs">
        <div className="flex items-center gap-1.5">
          <Hint label={model.id}>
            <span className="min-w-0 truncate">
              {model.id}
            </span>
          </Hint>
          <CopyButton
            value={model.id}
            tooltip="复制模型名称"
            successMessage="已复制模型名称"
            className="h-5 w-5 shrink-0"
          />
        </div>
        {model.name && model.name !== model.id ? (
          <p className="mt-0.5 truncate text-[10px] text-muted">{model.name}</p>
        ) : null}
      </TableCell>
      <TableCell className="text-center">
        {context ? formatContext(context) : "—"}
      </TableCell>
      <TableCell className="text-center">
        {model.max_output ? formatContext(model.max_output) : "—"}
      </TableCell>
      <TableCell className="text-center">
        {model.prompt_max_tokens ? formatContext(model.prompt_max_tokens) : "—"}
      </TableCell>
      <TableCell className="text-center">
        {model.reasoning_levels.length ? (
          <>
            {model.reasoning_levels.join(" / ")}
            {model.default_reasoning_level ? (
              <span className="text-muted">（默认 {model.default_reasoning_level}）</span>
            ) : null}
          </>
        ) : (
          "—"
        )}
      </TableCell>
      <TableCell className="text-center">
        {model.multimodal ? <span className="text-accent">✓</span> : "—"}
      </TableCell>
      {showNativeTools ? (
        <TableCell className="text-center">
          {model.tools_supported ? <span className="text-accent">✓</span> : "—"}
        </TableCell>
      ) : null}
      <TableCell className="text-center">
        {model.max_mode ? <Badge variant="accent">1M</Badge> : "—"}
      </TableCell>
      <TableCell className="text-center tabular-nums">
        {model.usage_cost != null ? (
          <span className="inline-flex items-center justify-center gap-1">
            <span className="-translate-y-[1.5px]">x</span>
            <span>{formatMultiplier(model.usage_cost)}</span>
          </span>
        ) : (
          "—"
        )}
      </TableCell>
    </TableRow>
  );
});

export function ModelsPage() {
  return <GenericModelsPage />;
}

function GenericModelsPage() {
  const queryClient = useQueryClient();
  const { provider } = useProviderFilter();
  // 模型列表默认跟随顶部后端，也允许在本页单独切换而不影响全局。
  const [modelProvider, setModelProvider] = useState<ProviderFilterValue>(provider);
  useEffect(() => {
    setModelProvider(provider);
  }, [provider]);
  const [search, setSearch] = useState("");
  const [vendor, setVendor] = useState("all");
  // 默认只看 IDE；SOLO 很多且与 IDE 重叠，放在下拉里手动切换
  const [series, setSeries] = useState("ide");
  const [capability, setCapability] = useState("all");
  const [sort, setSort] = useState("name");
  const [refreshing, setRefreshing] = useState(false);
  const [progress, setProgress] = useState("");
  const [mappingOpen, setMappingOpen] = useState(false);
  const [mappingDraft, setMappingDraft] = useState(false);
  const [mappingPending, setMappingPending] = useState(false);

  const modelsPath = `/${modelProvider}/models`;
  // series 是 Trae 目录的通道概念；仅在选中 Trae 时按 series 过滤。
  const filterBySeries = modelProvider === "trae";
  // XHX 是标准 OpenAI 接口，不存在原生工具适配概念。
  const showNativeTools = modelProvider !== "xhx";
  const capabilityFilter = !showNativeTools && capability === "tools" ? "all" : capability;
  const modelsQuery = useQuery({
    queryKey: ["admin", "models", modelProvider],
    queryFn: () => apiGet<ModelListResponse>(modelsPath),
    staleTime: 0,
    refetchOnMount: "always",
    // 目录在后台按错峰间隔加载，定时重新读取直到齐全
    refetchInterval: (query) => (query.state.data?.loading ? 5_000 : 30_000),
  });
  const models = modelsQuery.data?.models ?? [];
  const mappingQuery = useQuery({
    queryKey: ["admin", "reasoning-mapping"],
    queryFn: () => apiGet<{ settings?: Record<string, unknown> }>("/common/settings"),
    staleTime: 0,
  });
  const mappingEnabled = Boolean(mappingQuery.data?.settings?.reasoning_mapping);

  async function saveReasoningMapping(next: boolean) {
    setMappingPending(true);
    try {
      const data = await apiPatch<{ settings?: Record<string, unknown> }>("/common/settings", {
        values: { reasoning_mapping: next },
      });
      queryClient.setQueryData(["admin", "reasoning-mapping"], data);
      await queryClient.invalidateQueries({ queryKey: ["admin", "models"] });
      await queryClient.invalidateQueries({ queryKey: ["admin", "settings"] });
      toast.success(next ? "已开启思考映射" : "已关闭思考映射");
      setMappingOpen(false);
    } catch (error) {
      toast.error(errorMessage(error, "保存失败"));
    } finally {
      setMappingPending(false);
    }
  }

  const vendorOptions = useMemo(() => {
    const found = new Set(models.map(vendorOf));
    return [...found].sort((left, right) => {
      const li = VENDOR_ORDER.indexOf(left);
      const ri = VENDOR_ORDER.indexOf(right);
      return (li < 0 ? 99 : li) - (ri < 0 ? 99 : ri);
    });
  }, [models]);

  const seriesOptions = useMemo(() => {
    const found = new Set(models.map(seriesOf));
    return [...found].sort((left, right) => {
      const li = SERIES_ORDER.indexOf(left);
      const ri = SERIES_ORDER.indexOf(right);
      return (li < 0 ? 99 : li) - (ri < 0 ? 99 : ri);
    });
  }, [models]);

  const filtered = useMemo(() => {
    const term = search.trim().toLowerCase();
    const rows = models.filter((model) => {
      if (term && !`${model.id} ${model.name}`.toLowerCase().includes(term)) {
        return false;
      }
      if (vendor !== "all" && vendorOf(model) !== vendor) return false;
      if (filterBySeries && series !== "all" && seriesOf(model) !== series) return false;
      if (capabilityFilter === "reasoning" && model.reasoning_levels.length === 0) return false;
      if (capabilityFilter === "vision" && !model.multimodal) return false;
      if (capabilityFilter === "tools" && !model.tools_supported) return false;
      if (capabilityFilter === "1m" && !model.max_mode) return false;
      return true;
    });
    return rows.sort((left, right) => {
      if (sort === "context") return contextOf(right) - contextOf(left);
      if (sort === "output") return (right.max_output ?? 0) - (left.max_output ?? 0);
      return left.id.localeCompare(right.id);
    });
  }, [models, search, vendor, series, capabilityFilter, sort, filterBySeries]);

  const stats = useMemo(() => {
    let reasoning = 0;
    let multimodal = 0;
    let maxMode = 0;
    let maxContext = 0;
    for (const model of models) {
      if (model.reasoning_levels.length > 0) reasoning += 1;
      if (model.multimodal) multimodal += 1;
      if (model.max_mode) maxMode += 1;
      const context = contextOf(model);
      if (context > maxContext) maxContext = context;
    }
    return { reasoning, multimodal, maxMode, maxContext };
  }, [models]);

  async function refresh() {
    setRefreshing(true);
    setProgress("");
    try {
      if (modelProvider === "trae") {
        // 刷新在后台按错峰间隔逐个账号进行，这里等它完成后再取最新目录
        await apiGet<ModelListResponse>(`${modelsPath}${queryString({ refresh: 1 })}`);
        for (let round = 0; round < 900; round += 1) {
          const status = await apiGet<MaintenanceStatus>("/maintenance");
          const job = status.jobs.catalogs;
          if (!job.running) break;
          setProgress(
            job.progress ? ` ${job.progress.done}/${job.progress.total}` : "",
          );
          await new Promise((resolve) => window.setTimeout(resolve, 2000));
        }
        const data = await apiGet<ModelListResponse>(modelsPath);
        queryClient.setQueryData(["admin", "models", modelProvider], data);
      } else if (modelProvider === "xhx") {
        // XHX 目录刷新是异步的：触发后轮询目录接口直到 loading 结束
        await apiGet<ModelListResponse>(`${modelsPath}${queryString({ refresh: 1 })}`);
        for (let round = 0; round < 60; round += 1) {
          await new Promise((resolve) => window.setTimeout(resolve, 500));
          const data = await apiGet<ModelListResponse>(modelsPath);
          if (!data.loading) {
            queryClient.setQueryData(["admin", "models", modelProvider], data);
            break;
          }
        }
      } else {
        const data = await apiGet<ModelListResponse>(modelsPath);
        queryClient.setQueryData(["admin", "models", modelProvider], data);
        toast.success("已重新读取模型列表");
        return;
      }
      toast.success("模型目录已刷新");
    } catch (error) {
      toast.error(errorMessage(error, "刷新失败"));
    } finally {
      setRefreshing(false);
      setProgress("");
    }
  }

  return (
    <>
      <PageHeader
        title="模型"
        description={
          modelProvider === "trae"
            ? "模型目录与能力标记，数据来自 Many Mouth 模型接口"
            : `模型目录与能力标记，数据来自${providerInfo(modelProvider).label}后端`
        }
        actions={
          <div className="flex items-center gap-2">
            <Button
              variant="outline"
              onClick={() => {
                setMappingDraft(mappingEnabled);
                setMappingOpen(true);
              }}
            >
              <SlidersHorizontal className="h-4 w-4" />
              思考映射
            </Button>
            <Button variant="outline" onClick={refresh} disabled={refreshing}>
              <RefreshCw className={cn("h-4 w-4", refreshing && "animate-spin")} />
              {refreshing
                ? `${modelProvider === "buddy" ? "读取中" : "刷新中"}${progress}`
                : modelProvider === "buddy"
                  ? "重新读取"
                  : "刷新模型"}
            </Button>
          </div>
        }
      />

      <div className="mb-4 grid grid-cols-2 gap-3 md:grid-cols-3 lg:grid-cols-5">
        <StatCard
          label="模型数"
          value={<RollingNumber value={models.length} format={formatNumber} />}
          loading={modelsQuery.isLoading}
          icon={<Boxes className="h-4 w-4" />}
        />
        <StatCard
          label="支持推理"
          value={<RollingNumber value={stats.reasoning} format={formatNumber} />}
          loading={modelsQuery.isLoading}
        />
        <StatCard
          label="多模态"
          value={<RollingNumber value={stats.multimodal} format={formatNumber} />}
          loading={modelsQuery.isLoading}
        />
        <StatCard
          label="1M 上下文"
          value={<RollingNumber value={stats.maxMode} format={formatNumber} />}
          loading={modelsQuery.isLoading}
        />
        <StatCard
          label="最大上下文"
          value={
            stats.maxContext ? (
              <RollingNumber value={stats.maxContext} format={formatContext} />
            ) : (
              "—"
            )
          }
          loading={modelsQuery.isLoading}
        />
      </div>

      <div className="mb-4 flex flex-wrap items-center gap-3">
        <ProviderFilter value={modelProvider} onChange={setModelProvider} ariaLabel="模型列表后端" />
        <div className="relative w-64">
          <Search className="absolute left-3 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted" />
          <Input
            value={search}
            onChange={(event) => setSearch(event.target.value)}
            placeholder="搜索模型 ID"
            className="pl-9"
          />
        </div>
        <Select value={vendor} onValueChange={setVendor}>
          <SelectTrigger className="w-40" aria-label="厂商筛选">
            <SelectValue placeholder="全部厂商" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">全部厂商</SelectItem>
            {vendorOptions.map((item) => (
              <SelectItem key={item} value={item}>
                {item}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        {filterBySeries ? (
          <Select value={series} onValueChange={setSeries}>
            <SelectTrigger className="w-44" aria-label="系列筛选">
              <SelectValue placeholder="选择系列" />
            </SelectTrigger>
            <SelectContent>
              {seriesOptions.map((item) => (
                <SelectItem key={item} value={item}>
                  {item}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        ) : null}
        <Select value={capabilityFilter} onValueChange={setCapability}>
          <SelectTrigger className="w-36" aria-label="能力筛选">
            <SelectValue placeholder="全部能力" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">全部能力</SelectItem>
            <SelectItem value="reasoning">推理</SelectItem>
            <SelectItem value="vision">视觉</SelectItem>
            {showNativeTools ? <SelectItem value="tools">原生工具</SelectItem> : null}
            <SelectItem value="1m">1M</SelectItem>
          </SelectContent>
        </Select>
        <Select value={sort} onValueChange={setSort}>
          <SelectTrigger className="w-32" aria-label="排序">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="name">按名称</SelectItem>
            <SelectItem value="context">按上下文</SelectItem>
            <SelectItem value="output">按最大输出</SelectItem>
          </SelectContent>
        </Select>
        <p className="ml-auto text-13 text-muted">共 {filtered.length} 个模型</p>
      </div>

      {modelsQuery.isLoading ? (
        <TableSkeleton columns={showNativeTools ? 9 : 8} />
      ) : filtered.length === 0 ? (
        <EmptyState
          title="暂无模型数据"
          description={
            modelProvider === "buddy"
              ? "当前平台未内置模型目录，请在设置页手填模型或切换平台；或当前筛选无匹配项。"
              : modelProvider === "xhx"
                ? "模型目录尚未拉取，点击「刷新模型」；或当前筛选无匹配项。"
                : "模型目录为空或当前筛选无匹配项。"
          }
        />
      ) : (
        <div className="overflow-hidden rounded-card border border-border bg-card">
          <Table className="table-fixed">
            <colgroup>
              {(showNativeTools
                ? ["31%", "7%", "8%", "8%", "19%", "6%", "7%", "7%", "7%"]
                : ["31%", "7%", "8%", "8%", "26%", "6%", "7%", "7%"]
              ).map((width, index) => (
                <col key={index} style={{ width }} />
              ))}
            </colgroup>
            <TableHeader>
              <TableRow>
                {(showNativeTools
                  ? ["模型 ID", "上下文", "最大输出", "prompt 上限", "思考等级", "视觉", "原生工具", "1M", "倍率"]
                  : ["模型 ID", "上下文", "最大输出", "prompt 上限", "思考等级", "视觉", "1M", "倍率"]
                ).map((label) => (
                  <TableHead key={label} className="text-center">
                    {label}
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {filtered.map((model) => (
                <ModelRow
                  key={model.id}
                  model={model}
                  showNativeTools={showNativeTools}
                />
              ))}
            </TableBody>
          </Table>
        </div>
      )}

      <Dialog open={mappingOpen} onOpenChange={setMappingOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>思考映射</DialogTitle>
            <DialogDescription>统一各网关的思考档位命名为 OpenAI 标准写法。</DialogDescription>
          </DialogHeader>
          <div className="flex items-start justify-between gap-4 rounded-tile border border-border bg-canvas px-3 py-2.5">
            <div className="min-w-0">
              <p className="text-13 text-ink">开启思考映射</p>
              <p className="mt-0.5 text-xs text-muted">
                开启后按内置规则输出标准思考等级（如 Trae：light → low、high → high、extra_high → max），规则不可修改。
              </p>
            </div>
            <Switch
              checked={mappingDraft}
              disabled={mappingPending || mappingQuery.isLoading}
              onCheckedChange={setMappingDraft}
              aria-label="开启思考映射"
            />
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setMappingOpen(false)}>
              取消
            </Button>
            <Button disabled={mappingPending} onClick={() => saveReasoningMapping(mappingDraft)}>
              保存
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  );
}
