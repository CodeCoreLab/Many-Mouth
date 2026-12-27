import { memo, useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { useMutation, useQueries, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  ArrowRightLeft,
  Download,
  Film,
  Globe,
  Image as ImageIcon,
  Loader2,
  Plus,
  RefreshCw,
  Save,
  Trash2,
  Users,
  Wand2,
  X,
} from "lucide-react";
import { toast } from "sonner";
import {
  apiDelete,
  apiGet,
  apiPatch,
  apiPost,
  apiUpload,
  errorMessage,
  queryString,
} from "../lib/api";
import { useProviderFilter } from "../lib/provider-context";
import { PROVIDERS, providerInfo } from "../lib/providers";
import type {
  Account,
  AccountListResponse,
  AdminModel,
  ApiKey,
  KeyListResponse,
  MediaJob,
  ModelAlias,
} from "../lib/types";
import {
  accountDisplayName,
  formatBytes,
  formatDuration,
  formatNumber,
  formatRelative,
} from "../lib/format";
import { billingLabel, billingVariant } from "../lib/labels";
import { Badge } from "../components/ui/badge";
import { Button } from "../components/ui/button";
import { Combobox } from "../components/ui/combobox";
import {
  ConfirmDialog,
  EmptyState,
  PageHeader,
  StatusBadge,
} from "../components/patterns";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "../components/ui/dialog";
import { Hint } from "../components/ui/hint";
import { IconAction } from "../components/ui/icon-action";
import { SegmentedControl } from "../components/ui/segmented";
import { Input, Textarea } from "../components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "../components/ui/select";
import { TableSkeleton } from "../components/ui/skeleton";
import { Switch } from "../components/ui/switch";
import { NetworkEgressPanel } from "./network-egress-panel";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "../components/ui/table";

// 通用功能所有后端都有；图片 / 视频生成是 Trae 特色，单独分栏到右侧。
const COMMON_FEATURES = [
  { id: "model-aliases", label: "模型映射", icon: ArrowRightLeft },
  { id: "key-bindings", label: "密钥账号绑定", icon: Users },
  { id: "network-egress", label: "网络代理", icon: Globe },
] as const;

const TRAE_FEATURES = [
  { id: "image-generation", label: "图片生成", icon: ImageIcon },
  { id: "video-generation", label: "视频生成", icon: Film },
] as const;

type AliasRow = ModelAlias & { rowKey: string };

let aliasRowSeq = 0;

function withRowKey(item: ModelAlias): AliasRow {
  aliasRowSeq += 1;
  return { ...item, rowKey: `alias-${aliasRowSeq}` };
}

function aliasError(item: ModelAlias): string {
  const alias = item.alias.trim();
  if (!alias) return "别名不能为空";
  if (/\s/.test(alias)) return "别名不能包含空白";
  if (alias.includes("/")) return "别名不能包含斜杠（与通道前缀冲突）";
  if (!item.target.trim()) return "目标模型不能为空";
  return "";
}

export function FeaturesPage() {
  return <FeaturesPageInner />;
}

function FeaturesPageInner() {
  const queryClient = useQueryClient();
  const { provider } = useProviderFilter();
  const isTrae = provider === "trae";
  const [active, setActive] = useState<string>("model-aliases");
  const [items, setItems] = useState<AliasRow[]>([]);
  const [dirty, setDirty] = useState(false);

  // 切到非 trae 后端时，把停在 trae 特色页的标签落回通用栏目
  useEffect(() => {
    if (!isTrae && (active === "image-generation" || active === "video-generation")) {
      setActive("model-aliases");
    }
  }, [isTrae, active]);

  // 模型映射是全局配置，所有后端共用一份
  const aliasesQuery = useQuery({
    queryKey: ["admin", "feature", "model-aliases"],
    queryFn: () => apiGet<{ items: ModelAlias[] }>("/features/model-aliases"),
    staleTime: 30_000,
  });
  // 目标模型下拉与校验聚合全部后端的模型目录
  const modelQueries = useQueries({
    queries: PROVIDERS.map((item) => ({
      queryKey: ["admin", "models", item.id],
      queryFn: () => apiGet<{ models: AdminModel[] }>(`/${item.id}/models`),
      staleTime: 60_000,
    })),
  });
  const allModels = useMemo(
    () =>
      modelQueries.flatMap((query, index) =>
        (query.data?.models ?? []).map((model) => ({
          ...model,
          provider: model.provider || PROVIDERS[index].id,
        })),
      ),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [modelQueries.map((query) => query.data)],
  );

  useEffect(() => {
    if (aliasesQuery.data && !dirty) {
      setItems((aliasesQuery.data.items ?? []).map(withRowKey));
    }
  }, [aliasesQuery.data, dirty]);

  const targetOptions = useMemo(
    () =>
      allModels.map((model) => ({
        value: model.id,
        label: model.name,
        hint: providerInfo(model.provider).label,
        keywords: [model.name, providerInfo(model.provider).label],
      })),
    [allModels],
  );

  // 目标模型既可写完整 ID（如 buddy-glm-5.3），也可写去掉后端前缀的 ID（glm-5.3）
  const targetIds = useMemo(() => {
    const out = new Set<string>();
    for (const model of allModels) {
      const id = model.id.toLowerCase();
      out.add(id);
      for (const sep of ["-", "/"]) {
        const prefix = `${model.provider}${sep}`;
        if (id.startsWith(prefix) && id.length > prefix.length) {
          out.add(id.slice(prefix.length));
        }
      }
    }
    return out;
  }, [allModels]);

  const save = useMutation({
    mutationFn: () => {
      for (const item of items) {
        const error = aliasError(item);
        if (error) throw new Error(error);
      }
      const seen = new Set<string>();
      for (const item of items) {
        const key = item.alias.trim().toLowerCase();
        if (seen.has(key)) throw new Error(`别名 ${item.alias.trim()} 重复`);
        seen.add(key);
      }
      return apiPost<{ items: ModelAlias[] }>("/features/model-aliases", {
        items: items.map((item) => ({
          alias: item.alias.trim(),
          target: item.target.trim(),
          note: item.note.trim(),
        })),
      });
    },
    onSuccess: (data) => {
      setItems((data.items ?? []).map(withRowKey));
      setDirty(false);
      toast.success("模型映射已保存");
      queryClient.invalidateQueries({ queryKey: ["admin", "feature", "model-aliases"] });
    },
    onError: (error) => toast.error(errorMessage(error)),
  });

  function update(index: number, patch: Partial<ModelAlias>) {
    setItems((current) =>
      current.map((item, position) =>
        position === index ? { ...item, ...patch } : item,
      ),
    );
    setDirty(true);
  }

  const verifiedCount = useMemo(
    () =>
      items.filter((item) =>
        targetIds.has(item.target.trim().toLowerCase()),
      ).length,
    [items, targetIds],
  );

  return (
    <>
      <PageHeader
        title="功能"
        description="网关附加能力配置"
        actions={
          active === "model-aliases" ? (
            <Button
              variant="outline"
              onClick={() =>
                queryClient.invalidateQueries({ queryKey: ["admin", "models"] })
              }
            >
              刷新模型列表
            </Button>
          ) : undefined
        }
      />
      {/* 通用功能在左，Trae 特色功能分栏在右 */}
      <div className="-mt-4 mb-4 flex flex-wrap items-center gap-3">
        <SegmentedControl<string>
          value={active}
          onChange={setActive}
          options={COMMON_FEATURES.map(({ id, label }) => ({ value: id, label }))}
          ariaLabel="通用功能"
        />
        {isTrae ? (
          <div className="flex items-center gap-2">
            <span className="text-xs text-muted">Trae 特色</span>
            <SegmentedControl<string>
              value={active}
              onChange={setActive}
              options={TRAE_FEATURES.map(({ id, label }) => ({ value: id, label }))}
              ariaLabel="Trae 特色功能"
            />
          </div>
        ) : null}
      </div>

      {active === "image-generation" && isTrae ? (
        <ImageGenerationPanel />
      ) : active === "video-generation" && isTrae ? (
        <VideoGenerationPanel />
      ) : active === "model-aliases" ? (
          <section className="overflow-hidden rounded-card border border-border bg-card">
          <div className="flex flex-wrap items-start justify-between gap-3 border-b border-border px-5 py-4">
            <div>
              <h2 className="flex items-center gap-2 text-base font-medium text-ink">
                <Wand2 className="h-4 w-4 text-accent" aria-hidden />
                模型映射
              </h2>
              <p className="mt-1 text-13 text-muted">
                所有后端共用一份映射：客户端可用别名请求任一后端的真实模型。真实模型名优先，别名仅在无同名模型时生效，且不出现在 /v1/models 中。
              </p>
              <p className="mt-1 text-xs text-muted">
                共 {items.length} 条，{verifiedCount} 条目标模型已验证。
              </p>
            </div>
            <div className="flex items-center gap-2">
              <Button
                variant="outline"
                onClick={() => {
                  setItems((current) => [
                    ...current,
                    withRowKey({ alias: "", target: "", note: "" }),
                  ]);
                  setDirty(true);
                }}
              >
                <Plus className="h-4 w-4" />
                新增映射
              </Button>
              <Button onClick={() => save.mutate()} disabled={!dirty || save.isPending}>
                <Save className="h-4 w-4" />
                {save.isPending ? "保存中…" : "保存"}
              </Button>
            </div>
          </div>

          {aliasesQuery.isLoading ? (
            <div className="px-5 py-4">
              <TableSkeleton columns={4} />
            </div>
          ) : items.length === 0 ? (
            <div className="px-5 py-4">
              <EmptyState
                icon={<ArrowRightLeft className="h-5 w-5" />}
                title="暂无模型映射"
                description="新增映射后，客户端即可用别名请求模型，如将 claude-sonnet-4-5 指向真实模型。"
                action={
                  <Button
                    onClick={() => {
                      setItems([withRowKey({ alias: "", target: "", note: "" })]);
                      setDirty(true);
                    }}
                  >
                    <Plus className="h-4 w-4" />
                    新增映射
                  </Button>
                }
              />
            </div>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  {["别名", "目标模型", "备注", "状态", "操作"].map((label) => (
                    <TableHead key={label} className="text-center">
                      {label}
                    </TableHead>
                  ))}
                </TableRow>
              </TableHeader>
              <TableBody>
                {items.map((item, index) => {
                  const target = item.target.trim().toLowerCase();
                  const verified = target ? targetIds.has(target) : false;
                  return (
                    <TableRow key={item.rowKey}>
                      <TableCell className="text-center">
                        <Input
                          value={item.alias}
                          className="text-center"
                          placeholder="例如 claude-sonnet-4-5"
                          onChange={(event) => update(index, { alias: event.target.value })}
                        />
                      </TableCell>
                      <TableCell className="text-center">
                        <Combobox
                          value={item.target}
                          onChange={(next) => update(index, { target: next })}
                          options={targetOptions}
                          placeholder="真实模型 ID，可从列表选择"
                          inputClassName="text-center"
                          ariaLabel={`目标模型 ${item.alias || index + 1}`}
                        />
                      </TableCell>
                      <TableCell className="text-center">
                        <Input
                          value={item.note}
                          className="text-center"
                          placeholder="备注（可选）"
                          onChange={(event) => update(index, { note: event.target.value })}
                        />
                      </TableCell>
                      <TableCell className="text-center">
                        {verified ? (
                          <Badge variant="success">已验证</Badge>
                        ) : (
                          <Badge variant="warning">未验证</Badge>
                        )}
                      </TableCell>
                      <TableCell>
                        <div className="flex items-center justify-center">
                          <IconAction
                            label="删除该映射"
                            onClick={() => {
                              setItems((current) => current.filter((_, position) => position !== index));
                              setDirty(true);
                            }}
                          >
                            <Trash2 className="h-4 w-4" />
                          </IconAction>
                        </div>
                      </TableCell>
                    </TableRow>
                  );
                })}
              </TableBody>
            </Table>
          )}
          </section>
        ) : active === "network-egress" ? (
          <NetworkEgressPanel />
        ) : (
          <KeyBindingsPanel />
        )}
    </>
  );
}

function jobStatusLabel(status: MediaJob["status"]): string {
  if (status === "succeeded") return "已完成";
  if (status === "failed") return "失败";
  if (status === "cancelled") return "已取消";
  if (status === "running") return "生成中";
  return "排队中";
}

function jobStatusVariant(
  status: MediaJob["status"],
): "success" | "danger" | "warning" {
  if (status === "succeeded") return "success";
  if (status === "failed" || status === "cancelled") return "danger";
  return "warning";
}

async function uploadFeatureMedia(file: File, kind: "image" | "video") {
  const result = await apiUpload<{ ok: boolean; id: string }>(
    `/features/media/upload${queryString({ kind })}`,
    file,
    {
      contentType:
        file.type || (kind === "image" ? "image/jpeg" : "video/mp4"),
    },
  );
  return result.id;
}

function FileChips({
  files,
  onRemove,
}: {
  files: File[];
  onRemove: (index: number) => void;
}) {
  if (!files.length) return null;
  return (
    <div className="flex flex-wrap gap-2">
      {files.map((file, index) => (
        <span
          key={`${file.name}-${index}`}
          className="inline-flex max-w-full items-center gap-1 rounded-full border border-border bg-canvas px-2.5 py-1 text-xs text-muted"
        >
          <span className="max-w-48 truncate">{file.name}</span>
          <button
            type="button"
            className="rounded-full p-0.5 hover:bg-border"
            aria-label={`移除 ${file.name}`}
            onClick={() => onRemove(index)}
          >
            <X className="h-3 w-3" />
          </button>
        </span>
      ))}
    </div>
  );
}

// 与后端 media_gen 的尺寸规则保持一致，前端只用来提前提示和算快捷尺寸
const IMAGE_MIN_AREA = 2560 * 1440;
const IMAGE_MAX_SIDE = 4096;
const IMAGE_AUTO_SIZE = "auto";
const IMAGE_CUSTOM_SIZE = "custom";
const IMAGE_RATIOS = ["1:1", "16:9", "9:16", "3:2", "4:3", "21:9"];
const IMAGE_SIZE_PRESETS: Array<[string, string]> = [
  ["1024x1024", "1024×1024（标准，不支持参考图或水印）"],
  ["2048x2048", "2048×2048（2K）"],
  ["2560x1440", "2560×1440（2K 宽屏）"],
  ["3840x2160", "3840×2160（4K）"],
  ["4096x4096", "4096×4096（最高画质）"],
];

/** 统一尺寸写法：去空格、转小写、全角 × 换成 x。 */
function normalizeImageSize(value: string): string {
  return value.replace(/\s+/g, "").toLowerCase().replace(/×/g, "x");
}

/** 解析「宽x高」，非法返回 null。 */
function parseImageSize(value: string): [number, number] | null {
  const parts = normalizeImageSize(value).split("x");
  if (parts.length !== 2) return null;
  if (!/^\d+$/.test(parts[0]) || !/^\d+$/.test(parts[1])) return null;
  const width = Number(parts[0]);
  const height = Number(parts[1]);
  if (width <= 0 || height <= 0) return null;
  return [width, height];
}

/** 校验尺寸：合法返回空串，否则返回提示文案。 */
function imageSizeError(value: string): string {
  const text = normalizeImageSize(value);
  if (!text || text === IMAGE_AUTO_SIZE || text === "1024x1024") return "";
  const parsed = parseImageSize(text);
  if (!parsed) return "尺寸格式应为 宽x高（如 2560x1440），或选择自动";
  const [width, height] = parsed;
  if (width > IMAGE_MAX_SIDE || height > IMAGE_MAX_SIDE) {
    return `单边不能超过 ${IMAGE_MAX_SIDE} 像素，当前 ${width}×${height}`;
  }
  const area = width * height;
  if (area < IMAGE_MIN_AREA) {
    return `面积至少 3,686,400 像素（约 2560×1440），当前 ${width}×${height} 仅 ${area.toLocaleString(
      "en-US",
    )} 像素`;
  }
  return "";
}

/** 向上取整到偶数，奇数边容易被上游裁掉一行或一列。 */
function evenUp(value: number): number {
  const number = Math.ceil(value);
  return number % 2 ? number + 1 : number;
}

/** 按宽高比等比缩放：面积补到下限、单边压到上限，返回偶数宽高。 */
function fitImageSize(width: number, height: number): string {
  if (!Number.isFinite(width) || !Number.isFinite(height)) return "2048x2048";
  if (width <= 0 || height <= 0) return "2048x2048";
  let scale = 1;
  const area = width * height;
  if (area < IMAGE_MIN_AREA) scale = Math.sqrt(IMAGE_MIN_AREA / area);
  const longest = Math.max(width, height) * scale;
  if (longest > IMAGE_MAX_SIDE) scale *= IMAGE_MAX_SIDE / longest;
  const outWidth = Math.min(IMAGE_MAX_SIDE, evenUp(width * scale));
  const outHeight = Math.min(IMAGE_MAX_SIDE, evenUp(height * scale));
  return `${outWidth}x${outHeight}`;
}

/** 按比例算尺寸，比例不认识时回退 2048x2048。 */
function sizeForRatio(ratio: string): string {
  const [rawWidth, rawHeight] = ratio.split(":");
  if (!rawWidth || !rawHeight) return "2048x2048";
  return fitImageSize(Number(rawWidth), Number(rawHeight));
}

/** 按参考图宽高比算尺寸，非法输入回退 2048x2048。 */
function sizeForReference(width: number, height: number): string {
  return fitImageSize(width, height);
}

function ImageGenerationPanel() {
  const queryClient = useQueryClient();
  const [prompt, setPrompt] = useState("");
  const [size, setSize] = useState("1024x1024");
  const [customWidth, setCustomWidth] = useState("2048");
  const [customHeight, setCustomHeight] = useState("2048");
  const [watermark, setWatermark] = useState(false);
  const [refs, setRefs] = useState<File[]>([]);
  const [page, setPage] = useState(1);
  const [search, setSearch] = useState("");
  const [deleteImageId, setDeleteImageId] = useState<string | null>(null);
  const refInput = useRef<HTMLInputElement>(null);

  const historyQuery = useQuery({
    queryKey: ["admin", "feature", "image-generation", page, search],
    queryFn: () =>
      apiGet<{
        ok: boolean;
        items: MediaJob[];
        total: number;
        page: number;
        page_size: number;
      }>(
        `/features/image-generation${queryString({ page, page_size: 12, q: search })}`,
      ),
    refetchInterval: 2500,
  });
  const statsQuery = useQuery({
    queryKey: ["admin", "feature", "media-stats"],
    queryFn: () =>
      apiGet<{
        ok: boolean;
        image: { count: number; bytes: number };
        video: { count: number; bytes: number };
      }>("/features/media/stats"),
    refetchInterval: 30000,
  });
  const items = historyQuery.data?.items ?? [];
  const running = items.some(
    (item) => item.status === "queued" || item.status === "running",
  );

  const customSize = `${customWidth.trim()}x${customHeight.trim()}`;
  // 选自定义时按输入框校验，其余按下拉值校验
  const sizeError = imageSizeError(
    size === IMAGE_CUSTOM_SIZE ? customSize : size,
  );
  const submitSize =
    size === IMAGE_CUSTOM_SIZE ? normalizeImageSize(customSize) : size;
  // 超长图（如长截图）上游偶发 CDN 504，提前提示
  const aspectWarning = (() => {
    const parsed = parseImageSize(submitSize);
    if (!parsed) return "";
    const [width, height] = parsed;
    const ratio = Math.max(width, height) / Math.min(width, height);
    return ratio > 2 ? "参考图比例过长，建议裁切或分段，以免生成超时" : "";
  })();

  // 比例快捷按钮和跟随参考图都切到自定义并回填宽高
  const applySize = (value: string) => {
    const parsed = parseImageSize(value);
    if (!parsed) return;
    setCustomWidth(String(parsed[0]));
    setCustomHeight(String(parsed[1]));
    setSize(IMAGE_CUSTOM_SIZE);
  };

  const applyReferenceSize = async () => {
    const file = refs[0];
    if (!file) return;
    try {
      const bitmap = await createImageBitmap(file);
      const value = sizeForReference(bitmap.width, bitmap.height);
      bitmap.close();
      applySize(value);
    } catch {
      toast.error("读取参考图尺寸失败，请手动填写宽高");
    }
  };

  const startMutation = useMutation({
    mutationFn: async () => {
      const referenceIds = await Promise.all(
        refs.map((file) => uploadFeatureMedia(file, "image")),
      );
      return apiPost<{ ok: boolean; job: MediaJob }>(
        "/features/image-generation",
        {
          prompt: prompt.trim(),
          size: submitSize,
          watermark,
          reference_ids: referenceIds,
        },
      );
    },
    onSuccess: () => {
      toast.success("已开始生成图片");
      setRefs([]);
      queryClient.invalidateQueries({
        queryKey: ["admin", "feature", "image-generation"],
      });
    },
    onError: (error) => toast.error(errorMessage(error)),
  });
  const deleteMutation = useMutation({
    mutationFn: (id: string) => apiDelete(`/features/image-generation/${id}`),
    onSuccess: () => {
      toast.success("已删除图片记录");
      queryClient.invalidateQueries({
        queryKey: ["admin", "feature", "image-generation"],
      });
    },
    onError: (error) => toast.error(errorMessage(error)),
  });
  const cancelMutation = useMutation({
    mutationFn: (id: string) =>
      apiPost(`/features/image-generation/${id}/cancel`),
    onSuccess: () => {
      toast.success("已取消图片生成");
      queryClient.invalidateQueries({
        queryKey: ["admin", "feature", "image-generation"],
      });
    },
    onError: (error) => toast.error(errorMessage(error)),
  });
  const retryMutation = useMutation({
    mutationFn: (id: string) =>
      apiPost(`/features/image-generation/${id}/retry`),
    onSuccess: () => {
      toast.success("已重新提交图片生成");
      queryClient.invalidateQueries({
        queryKey: ["admin", "feature", "image-generation"],
      });
    },
    onError: (error) => toast.error(errorMessage(error)),
  });
  const handleDelete = useCallback((id: string) => setDeleteImageId(id), []);
  const handleCancel = useCallback(
    (id: string) => cancelMutation.mutate(id),
    [cancelMutation.mutate],
  );
  const handleRetry = useCallback(
    (id: string) => retryMutation.mutate(id),
    [retryMutation.mutate],
  );

  return (
    <section className="overflow-hidden rounded-card border border-border bg-card">
      <div className="border-b border-border px-5 py-4">
        <h2 className="flex items-center gap-2 text-base font-medium text-ink">
          <ImageIcon className="h-4 w-4 text-accent" aria-hidden />
          图片生成
        </h2>
        <p className="mt-1 text-13 text-muted">
          调用 Trae 原生生图接口（Seedream），结果默认保存在 data/media，仅手动删除时清理。
        </p>
        <p className="mt-1 text-xs text-muted">
          1024×1024 走标准接口（实测不扣积分）；2K/4K 走高清接口，支持参考图与水印，按实际尺寸扣积分。
          标准档不支持参考图或水印，选择后自动切到 2K。
        </p>
        <p className="mt-1 text-xs text-muted">
          生成属整图重绘，非目标区域可能有轻微变化。自定义尺寸最小 3,686,400 像素（约 2560×1440），单边不超过 4096，宽高取偶数更稳。
        </p>
        {statsQuery.data ? (
          <p className="mt-1 text-xs text-muted">
            历史 {statsQuery.data.image.count} 条 · 占用{" "}
            {formatBytes(statsQuery.data.image.bytes)}
          </p>
        ) : null}
      </div>

      <div className="grid gap-3 border-b border-border px-5 py-4">
        <Textarea
          value={prompt}
          onChange={(event) => setPrompt(event.target.value)}
          placeholder="描述要生成的图片，例如：一只戴帽子的橘猫，扁平插画风格"
          aria-label="图片提示词"
        />
        <FileChips
          files={refs}
          onRemove={(index) =>
            setRefs((current) => current.filter((_, i) => i !== index))
          }
        />
        <div className="flex flex-wrap items-center gap-2">
          <Select value={size} onValueChange={setSize}>
            <SelectTrigger className="w-96 shrink-0" aria-label="图片尺寸">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {IMAGE_SIZE_PRESETS.map(([value, label]) => (
                <SelectItem
                  key={value}
                  value={value}
                  disabled={
                    value === "1024x1024" && (refs.length > 0 || watermark)
                  }
                >
                  {label}
                </SelectItem>
              ))}
              <SelectItem value={IMAGE_AUTO_SIZE}>
                自动（1920×1920 方图）
              </SelectItem>
              <SelectItem value={IMAGE_CUSTOM_SIZE}>自定义…</SelectItem>
            </SelectContent>
          </Select>
          <input
            ref={refInput}
            type="file"
            accept="image/png,image/jpeg,image/webp,image/gif"
            multiple
            className="hidden"
            onChange={(event) => {
              const selected = Array.from(event.target.files ?? []);
              event.target.value = "";
              if (!selected.length) return;
              if (refs.length + selected.length > 2) {
                toast.error("最多上传 2 张参考图");
              }
              setRefs((current) => [...current, ...selected].slice(0, 2));
              if (size === "1024x1024") setSize("2048x2048");
            }}
          />
          <Button
            type="button"
            variant="outline"
            onClick={() => refInput.current?.click()}
          >
            <Plus className="h-4 w-4" />
            参考图
          </Button>
          <label className="inline-flex items-center gap-2 text-13 text-muted">
            <Switch
              checked={watermark}
              aria-label="图片水印"
              onCheckedChange={(checked) => {
                setWatermark(checked);
                if (checked && size === "1024x1024") setSize("2048x2048");
              }}
            />
            水印
          </label>
          <Button
            onClick={() => startMutation.mutate()}
            disabled={
              !prompt.trim() || Boolean(sizeError) || startMutation.isPending
            }
          >
            {startMutation.isPending ? "提交中…" : "生成图片"}
          </Button>
          {running ? (
            <span className="inline-flex items-center gap-1 text-xs text-muted">
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
              生成中…
            </span>
          ) : null}
        </div>
        {size === IMAGE_CUSTOM_SIZE ? (
          <div className="flex flex-wrap items-center gap-2 text-13 text-muted">
            <span>宽度</span>
            <Input
              type="number"
              min={64}
              value={customWidth}
              onChange={(event) => setCustomWidth(event.target.value)}
              aria-label="自定义宽度"
              className="w-28"
            />
            <span>×</span>
            <span>高度</span>
            <Input
              type="number"
              min={64}
              value={customHeight}
              onChange={(event) => setCustomHeight(event.target.value)}
              aria-label="自定义高度"
              className="w-28"
            />
            {sizeError ? null : (
              <span className="text-xs text-muted">提交尺寸 {submitSize}</span>
            )}
          </div>
        ) : null}
        <div className="flex flex-wrap items-center gap-2">
          <span className="text-xs text-muted">比例</span>
          {IMAGE_RATIOS.map((ratio) => (
            <Button
              key={ratio}
              type="button"
              variant="outline"
              size="sm"
              onClick={() => applySize(sizeForRatio(ratio))}
            >
              {ratio}
            </Button>
          ))}
          <Hint label={refs.length === 0 ? "先选一张参考图" : "按参考图比例算尺寸"}>
            <span className="inline-flex">
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={refs.length === 0}
                onClick={() => void applyReferenceSize()}
              >
                跟随参考图
              </Button>
            </span>
          </Hint>
        </div>
        {sizeError ? (
          <p className="text-xs text-danger">{sizeError}</p>
        ) : null}
        {aspectWarning ? (
          <p className="text-xs text-warning">{aspectWarning}</p>
        ) : null}
      </div>

      <MediaHistory
        jobs={items}
        loading={historyQuery.isLoading}
        emptyText="暂无图片生成记录"
        emptyIcon={<ImageIcon className="h-5 w-5" />}
        total={historyQuery.data?.total ?? 0}
        page={historyQuery.data?.page ?? page}
        pageSize={historyQuery.data?.page_size ?? 12}
        search={search}
        onSearch={(value) => {
          setSearch(value);
          setPage(1);
        }}
        onPage={setPage}
        onDelete={handleDelete}
        onCancel={handleCancel}
        onRetry={handleRetry}
      />
      <ConfirmDialog
        open={deleteImageId !== null}
        onOpenChange={(open) => {
          if (!open) setDeleteImageId(null);
        }}
        title="删除图片记录"
        description="删除后图片文件与记录一并移除。"
        confirmLabel="删除"
        danger
        pending={deleteMutation.isPending}
        onConfirm={() => {
          if (!deleteImageId) return;
          deleteMutation.mutate(deleteImageId, {
            onSettled: () => setDeleteImageId(null),
          });
        }}
      />
    </section>
  );
}

function VideoGenerationPanel() {
  const queryClient = useQueryClient();
  const [prompt, setPrompt] = useState("");
  const [resolution, setResolution] = useState("720p");
  const [ratio, setRatio] = useState("adaptive");
  const [duration, setDuration] = useState("5");
  const [watermark, setWatermark] = useState(false);
  const [imageRefs, setImageRefs] = useState<File[]>([]);
  const [videoRef, setVideoRef] = useState<File | null>(null);
  const [page, setPage] = useState(1);
  const [search, setSearch] = useState("");
  const [deleteVideoId, setDeleteVideoId] = useState<string | null>(null);
  const imageInput = useRef<HTMLInputElement>(null);
  const videoInput = useRef<HTMLInputElement>(null);

  const historyQuery = useQuery({
    queryKey: ["admin", "feature", "video-generation", page, search],
    queryFn: () =>
      apiGet<{
        ok: boolean;
        items: MediaJob[];
        total: number;
        page: number;
        page_size: number;
      }>(
        `/features/video-generation${queryString({ page, page_size: 12, q: search })}`,
      ),
    refetchInterval: 2500,
  });
  const statsQuery = useQuery({
    queryKey: ["admin", "feature", "media-stats"],
    queryFn: () =>
      apiGet<{
        ok: boolean;
        image: { count: number; bytes: number };
        video: { count: number; bytes: number };
      }>("/features/media/stats"),
    refetchInterval: 30000,
  });
  const items = historyQuery.data?.items ?? [];
  const running = items.some(
    (item) => item.status === "queued" || item.status === "running",
  );

  const startMutation = useMutation({
    mutationFn: async () => {
      const referenceImageIds = await Promise.all(
        imageRefs.map((file) => uploadFeatureMedia(file, "image")),
      );
      const referenceVideoId = videoRef
        ? await uploadFeatureMedia(videoRef, "video")
        : "";
      return apiPost<{ ok: boolean; job: MediaJob }>(
        "/features/video-generation",
        {
          prompt: prompt.trim(),
          resolution,
          ratio,
          duration: Number(duration),
          watermark,
          reference_image_ids: referenceImageIds,
          reference_video_id: referenceVideoId,
        },
      );
    },
    onSuccess: () => {
      toast.success("已开始生成视频");
      setImageRefs([]);
      setVideoRef(null);
      queryClient.invalidateQueries({
        queryKey: ["admin", "feature", "video-generation"],
      });
    },
    onError: (error) => toast.error(errorMessage(error)),
  });
  const deleteMutation = useMutation({
    mutationFn: (id: string) => apiDelete(`/features/video-generation/${id}`),
    onSuccess: () => {
      toast.success("已删除视频记录");
      queryClient.invalidateQueries({
        queryKey: ["admin", "feature", "video-generation"],
      });
    },
    onError: (error) => toast.error(errorMessage(error)),
  });
  const cancelMutation = useMutation({
    mutationFn: (id: string) =>
      apiPost(`/features/video-generation/${id}/cancel`),
    onSuccess: () => {
      toast.success("已取消视频生成");
      queryClient.invalidateQueries({
        queryKey: ["admin", "feature", "video-generation"],
      });
    },
    onError: (error) => toast.error(errorMessage(error)),
  });
  const retryMutation = useMutation({
    mutationFn: (id: string) =>
      apiPost(`/features/video-generation/${id}/retry`),
    onSuccess: () => {
      toast.success("已重新提交视频生成");
      queryClient.invalidateQueries({
        queryKey: ["admin", "feature", "video-generation"],
      });
    },
    onError: (error) => toast.error(errorMessage(error)),
  });
  const handleDelete = useCallback((id: string) => setDeleteVideoId(id), []);
  const handleCancel = useCallback(
    (id: string) => cancelMutation.mutate(id),
    [cancelMutation.mutate],
  );
  const handleRetry = useCallback(
    (id: string) => retryMutation.mutate(id),
    [retryMutation.mutate],
  );

  return (
    <section className="overflow-hidden rounded-card border border-border bg-card">
      <div className="border-b border-border px-5 py-4">
        <h2 className="flex items-center gap-2 text-base font-medium text-ink">
          <Film className="h-4 w-4 text-accent" aria-hidden />
          视频生成
        </h2>
        <p className="mt-1 text-13 text-muted">
          调用 Trae 原生视频接口（Seedance 2.0 Mini），单条约 1–2 分钟；结果默认保存在 data/media，仅手动删除时清理。
        </p>
        <p className="mt-1 text-xs text-muted">
          5 秒 720p 实测约 161 积分，日志记为「观测扣费」；支持参考图、参考视频与水印，15/20 秒未验证。
        </p>
        {statsQuery.data ? (
          <p className="mt-1 text-xs text-muted">
            历史 {statsQuery.data.video.count} 条 · 占用{" "}
            {formatBytes(statsQuery.data.video.bytes)}
          </p>
        ) : null}
      </div>

      <div className="grid gap-3 border-b border-border px-5 py-4">
        <Textarea
          value={prompt}
          onChange={(event) => setPrompt(event.target.value)}
          placeholder="描述要生成的视频，例如：一只小猫在草地上散步，阳光明媚"
          aria-label="视频提示词"
        />
        <FileChips
          files={imageRefs}
          onRemove={(index) =>
            setImageRefs((current) => current.filter((_, i) => i !== index))
          }
        />
        <FileChips
          files={videoRef ? [videoRef] : []}
          onRemove={() => setVideoRef(null)}
        />
        <div className="flex flex-wrap items-center gap-2">
          <Select value={resolution} onValueChange={setResolution}>
            <SelectTrigger className="w-32" aria-label="视频分辨率">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {["720p", "480p"].map((value) => (
                <SelectItem key={value} value={value}>
                  {value}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Select value={ratio} onValueChange={setRatio}>
            <SelectTrigger className="w-32" aria-label="视频比例">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {["adaptive", "16:9", "9:16", "1:1", "4:3", "3:4", "21:9"].map(
                (value) => (
                  <SelectItem key={value} value={value}>
                    {value === "adaptive" ? "自适应" : value}
                  </SelectItem>
                ),
              )}
            </SelectContent>
          </Select>
          <Select value={duration} onValueChange={setDuration}>
            <SelectTrigger className="w-48 shrink-0" aria-label="视频时长">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {[
                ["5", "5 秒"],
                ["10", "10 秒"],
                ["15", "15 秒（未验证）"],
                ["20", "20 秒（未验证）"],
              ].map(([value, label]) => (
                <SelectItem key={value} value={value}>
                  {label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <input
            ref={imageInput}
            type="file"
            accept="image/png,image/jpeg,image/webp,image/gif"
            multiple
            className="hidden"
            onChange={(event) => {
              const selected = Array.from(event.target.files ?? []);
              event.target.value = "";
              if (!selected.length) return;
              if (imageRefs.length + selected.length > 2) {
                toast.error("最多上传 2 张参考图");
              }
              setImageRefs((current) => [...current, ...selected].slice(0, 2));
            }}
          />
          <Button
            type="button"
            variant="outline"
            onClick={() => imageInput.current?.click()}
          >
            <Plus className="h-4 w-4" />
            参考图
          </Button>
          <input
            ref={videoInput}
            type="file"
            accept="video/mp4"
            className="hidden"
            onChange={(event) => {
              const file = event.target.files?.[0] ?? null;
              event.target.value = "";
              setVideoRef(file);
            }}
          />
          <Button
            type="button"
            variant="outline"
            onClick={() => videoInput.current?.click()}
          >
            <Plus className="h-4 w-4" />
            参考视频
          </Button>
          <label className="inline-flex items-center gap-2 text-13 text-muted">
            <Switch
              checked={watermark}
              aria-label="视频水印"
              onCheckedChange={setWatermark}
            />
            水印
          </label>
          <Button
            onClick={() => startMutation.mutate()}
            disabled={!prompt.trim() || startMutation.isPending}
          >
            {startMutation.isPending ? "提交中…" : "生成视频"}
          </Button>
          {running ? (
            <span className="inline-flex items-center gap-1 text-xs text-muted">
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
              生成中…
            </span>
          ) : null}
        </div>
      </div>

      <MediaHistory
        jobs={items}
        loading={historyQuery.isLoading}
        emptyText="暂无视频生成记录"
        emptyIcon={<Film className="h-5 w-5" />}
        total={historyQuery.data?.total ?? 0}
        page={historyQuery.data?.page ?? page}
        pageSize={historyQuery.data?.page_size ?? 12}
        search={search}
        onSearch={(value) => {
          setSearch(value);
          setPage(1);
        }}
        onPage={setPage}
        onDelete={handleDelete}
        onCancel={handleCancel}
        onRetry={handleRetry}
      />
      <ConfirmDialog
        open={deleteVideoId !== null}
        onOpenChange={(open) => {
          if (!open) setDeleteVideoId(null);
        }}
        title="删除视频记录"
        description="删除后视频文件与记录一并移除。"
        confirmLabel="删除"
        danger
        pending={deleteMutation.isPending}
        onConfirm={() => {
          if (!deleteVideoId) return;
          deleteMutation.mutate(deleteVideoId, {
            onSettled: () => setDeleteVideoId(null),
          });
        }}
      />
    </section>
  );
}

const MediaJobCard = memo(function MediaJobCard({
  job,
  onDelete,
  onCancel,
  onRetry,
}: {
  job: MediaJob;
  onDelete: (id: string) => void;
  onCancel: (id: string) => void;
  onRetry: (id: string) => void;
}) {
  const extras = [
    job.params.watermark ? "水印" : "",
    job.params.ref_count ? `参考图 ${job.params.ref_count}` : "",
    job.params.video_ref ? "参考视频" : "",
  ]
    .filter(Boolean)
    .join(" · ");
  const detail =
    job.kind === "image"
      ? [String(job.params.size || ""), extras]
          .filter(Boolean)
          .join(" · ")
      : [
          String(job.params.resolution || ""),
          String(job.params.ratio || ""),
          `${job.params.duration || ""}s`,
          extras,
        ]
          .filter(Boolean)
          .join(" · ");
  const inactive = job.status === "failed" || job.status === "cancelled";
  return (
    <article className="overflow-hidden rounded-card border border-border bg-card">
      {job.kind === "image" ? (
        job.file_url ? (
          <img
            src={job.file_url}
            alt={job.prompt}
            className="h-44 w-full object-cover"
            loading="lazy"
          />
        ) : (
          <div className="flex h-44 items-center justify-center bg-canvas text-xs text-muted">
            {job.status === "cancelled"
              ? "已取消"
              : job.status === "failed"
                ? "生成失败"
                : "生成中…"}
          </div>
        )
      ) : job.file_url ? (
        <video
          controls
          preload="metadata"
          poster={job.poster_url || undefined}
          className="h-44 w-full bg-black object-contain"
        >
          <source src={job.file_url} type="video/mp4" />
        </video>
      ) : (
        <div className="flex h-44 items-center justify-center bg-canvas text-xs text-muted">
          {job.status === "cancelled"
            ? "已取消"
            : job.status === "failed"
              ? "生成失败"
              : "生成中…"}
        </div>
      )}
      <div className="space-y-3 px-5 py-4">
        <Hint label={job.prompt}>
          <p className="truncate text-13 text-ink">
            {job.prompt}
          </p>
        </Hint>
        <div className="flex flex-wrap items-center gap-1.5">
          <StatusBadge
            label={jobStatusLabel(job.status)}
            tone={jobStatusVariant(job.status)}
            busy={job.status === "running"}
          />
          {job.status === "succeeded" ? (
            <Badge variant={billingVariant(job.billing_type)}>
              {billingLabel(job.billing_type)}
            </Badge>
          ) : null}
          <span className="text-xs text-muted">{detail}</span>
        </div>
        <div className="flex items-center justify-between text-xs text-muted">
          <span>{formatRelative(job.created_at)}</span>
          <span>
            {job.status === "succeeded"
              ? job.credits > 0
                ? `${formatNumber(job.credits)} 积分`
                : "0 积分"
              : job.progress || "—"}
          </span>
        </div>
        {job.status === "succeeded" ? (
          <p className="text-xs text-muted">
            耗时 {formatDuration(job.latency_ms)}
          </p>
        ) : null}
        {job.error ? (
          <p className="break-all rounded-field bg-danger/10 px-2 py-1 text-xs text-danger">
            {job.error}
          </p>
        ) : null}
        <div className="flex items-center justify-between gap-2 pt-1">
          <div className="flex items-center gap-2">
            {job.file_url ? (
              <Button asChild variant="outline" size="sm">
                <a href={job.file_url} download>
                  <Download className="h-3.5 w-3.5" />
                  下载
                </a>
              </Button>
            ) : null}
            {inactive ? (
              <Button
                variant="outline"
                size="sm"
                onClick={() => onRetry(job.id)}
              >
                <RefreshCw className="h-3.5 w-3.5" />
                重试
              </Button>
            ) : null}
          </div>
          {job.status === "queued" || job.status === "running" ? (
            <IconAction
              label="取消任务"
              onClick={() => onCancel(job.id)}
            >
              <X className="h-4 w-4" />
            </IconAction>
          ) : (
            <IconAction
              label="删除该记录"
              onClick={() => onDelete(job.id)}
            >
              <Trash2 className="h-4 w-4" />
            </IconAction>
          )}
        </div>
      </div>
    </article>
  );
});

function MediaHistory({
  jobs,
  loading,
  emptyText,
  emptyIcon,
  total,
  page,
  pageSize,
  search,
  onSearch,
  onPage,
  onDelete,
  onCancel,
  onRetry,
}: {
  jobs: MediaJob[];
  loading: boolean;
  emptyText: string;
  emptyIcon: ReactNode;
  total: number;
  page: number;
  pageSize: number;
  search: string;
  onSearch: (value: string) => void;
  onPage: (page: number) => void;
  onDelete: (id: string) => void;
  onCancel: (id: string) => void;
  onRetry: (id: string) => void;
}) {
  const totalPages = Math.max(1, Math.ceil(total / Math.max(1, pageSize)));
  let content: ReactNode;
  if (loading && jobs.length === 0) {
    content = (
      <div className="px-5 py-4">
        <TableSkeleton columns={3} rows={3} />
      </div>
    );
  } else if (jobs.length === 0) {
    content = (
      <div className="px-5 py-4">
        <EmptyState
          icon={emptyIcon}
          title={emptyText}
          description="生成记录默认保留在 data/media，仅手动删除时清理。"
        />
      </div>
    );
  } else {
    content = (
      <div className="grid grid-cols-1 gap-4 px-5 py-4 md:grid-cols-2 xl:grid-cols-3">
        {jobs.map((job) => (
          <MediaJobCard
            key={job.id}
            job={job}
            onDelete={onDelete}
            onCancel={onCancel}
            onRetry={onRetry}
          />
        ))}
      </div>
    );
  }

  return (
    <div>
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border px-5 py-4">
        <Input
          value={search}
          onChange={(event) => onSearch(event.target.value)}
          placeholder="搜索提示词"
          className="h-8 w-56"
          aria-label="搜索生成记录"
        />
        <div className="flex items-center gap-2 text-xs text-muted">
          <span>共 {total} 条</span>
          <Button
            variant="outline"
            size="sm"
            disabled={page <= 1}
            onClick={() => onPage(page - 1)}
          >
            上一页
          </Button>
          <span>
            {page}/{totalPages}
          </span>
          <Button
            variant="outline"
            size="sm"
            disabled={page >= totalPages}
            onClick={() => onPage(page + 1)}
          >
            下一页
          </Button>
        </div>
      </div>
      {content}
    </div>
  );
}

type BoundAccount = { provider: string; account: Account };

function boundAccountsLabel(key: ApiKey, byId: Map<string, BoundAccount>): string {
  // allowed_accounts 是跨后端的扁平列表，这里按后端标注账号归属
  const bound = key.allowed_accounts
    .map((id) => byId.get(id))
    .filter((item): item is BoundAccount => Boolean(item));
  if (!bound.length) return "全部账号";
  return bound
    .map((item) => `${providerInfo(item.provider).label}·${accountDisplayName(item.account)}`)
    .join("、");
}

const KeyBindingRow = memo(function KeyBindingRow({
  keyRecord,
  byId,
  onSelect,
}: {
  keyRecord: ApiKey;
  byId: Map<string, BoundAccount>;
  onSelect: (key: ApiKey) => void;
}) {
  return (
    <TableRow>
      <TableCell className="text-center font-medium text-ink">
        {keyRecord.name || "未命名"}
      </TableCell>
      <TableCell className="text-center font-mono text-xs text-muted">
        {keyRecord.prefix}…
      </TableCell>
      <TableCell className="max-w-[320px] truncate text-center text-muted">
        {boundAccountsLabel(keyRecord, byId)}
      </TableCell>
      <TableCell>
        <div className="flex items-center justify-center">
          <Button
            variant="outline"
            size="sm"
            onClick={() => onSelect(keyRecord)}
          >
            选择账号
          </Button>
        </div>
      </TableCell>
    </TableRow>
  );
});

function KeyBindingsPanel() {
  const queryClient = useQueryClient();
  const [bindingFor, setBindingFor] = useState<ApiKey | null>(null);

  // 密钥与账号绑定是全局配置，不随后端切换；账号按后端分组展示
  const keysQuery = useQuery({
    queryKey: ["admin", "feature", "keys"],
    queryFn: () => apiGet<KeyListResponse>("/keys"),
    refetchInterval: 30_000,
  });
  const accountQueries = useQueries({
    queries: PROVIDERS.map((item) => ({
      queryKey: ["admin", "feature", "accounts", item.id],
      queryFn: () => apiGet<AccountListResponse>(`/${item.id}/accounts`),
      refetchInterval: 30_000,
    })),
  });
  const accounts = useMemo(
    () =>
      accountQueries.flatMap((query, index) =>
        (query.data?.accounts ?? []).map((account) => ({
          provider: account.provider || PROVIDERS[index].id,
          account,
        })),
      ),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [accountQueries.map((query) => query.data)],
  );
  const keys = keysQuery.data?.keys ?? [];
  const byId = useMemo(
    () => new Map(accounts.map((item) => [item.account.id, item])),
    [accounts],
  );

  return (
    <section className="overflow-hidden rounded-card border border-border bg-card">
      <div className="border-b border-border px-5 py-4">
        <h2 className="flex items-center gap-2 text-base font-medium text-ink">
          <Users className="h-4 w-4 text-accent" aria-hidden />
          密钥账号绑定
        </h2>
        <p className="mt-1 text-13 text-muted">
          限定密钥可用的账号，可跨后端绑定。留空表示全部账号；绑定后选号、模型列表与原生工具续轮仅限这些账号，全部不可用时返回 503，不回落。
        </p>
        <p className="mt-1 text-xs text-muted">共 {keys.length} 个密钥</p>
      </div>

      {keysQuery.isLoading ? (
        <div className="px-5 py-4">
          <TableSkeleton columns={4} />
        </div>
      ) : keys.length === 0 ? (
        <div className="px-5 py-4">
          <EmptyState
            icon={<Users className="h-5 w-5" />}
            title="暂无密钥"
            description="先在「密钥」页创建业务密钥，再在此绑定账号。"
          />
        </div>
      ) : (
        <Table>
          <TableHeader>
            <TableRow>
              {["名称", "密钥", "绑定账号", "操作"].map((label) => (
                <TableHead key={label} className="text-center">
                  {label}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody>
            {keys.map((key) => (
              <KeyBindingRow
                key={key.id}
                keyRecord={key}
                byId={byId}
                onSelect={setBindingFor}
              />
            ))}
          </TableBody>
        </Table>
      )}

      <BindingDialog
        keyRecord={bindingFor}
        accounts={accounts}
        onClose={() => setBindingFor(null)}
        onSaved={() => {
          setBindingFor(null);
          queryClient.invalidateQueries({ queryKey: ["admin", "feature", "keys"] });
        }}
      />
    </section>
  );
}

function BindingDialog({
  keyRecord,
  accounts,
  onClose,
  onSaved,
}: {
  keyRecord: ApiKey | null;
  accounts: BoundAccount[];
  onClose: () => void;
  onSaved: () => void;
}) {
  const [allAccounts, setAllAccounts] = useState(true);
  const [selected, setSelected] = useState<string[]>([]);
  const [pending, setPending] = useState(false);
  // 限定单个后端的密钥只展示该后端的账号；全部后端的密钥按后端分组展示全部账号
  const restricted = (keyRecord?.service_backend || "").toLowerCase();
  const visible = useMemo(
    () => (restricted ? accounts.filter((item) => item.provider === restricted) : accounts),
    [accounts, restricted],
  );
  const currentIds = useMemo(
    () => new Set(visible.map((item) => item.account.id)),
    [visible],
  );

  useEffect(() => {
    const bound = (keyRecord?.allowed_accounts ?? []).filter((id) => currentIds.has(id));
    setAllAccounts(bound.length === 0);
    setSelected(bound);
  }, [keyRecord, currentIds]);

  function toggle(id: string) {
    setSelected((current) =>
      current.includes(id)
        ? current.filter((item) => item !== id)
        : [...current, id],
    );
  }

  async function save() {
    if (!keyRecord) return;
    if (!allAccounts && selected.length === 0) {
      toast.error("至少选择一个账号，或选择全部账号");
      return;
    }
    setPending(true);
    try {
      await apiPatch(`/keys/${keyRecord.id}`, {
        allowed_accounts: allAccounts ? [] : selected,
      });
      toast.success("账号绑定已保存");
      onSaved();
    } catch (error) {
      toast.error(errorMessage(error, "保存失败"));
    } finally {
      setPending(false);
    }
  }

  return (
    <Dialog open={Boolean(keyRecord)} onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-w-xl">
        <DialogHeader>
          <DialogTitle>账号绑定</DialogTitle>
          <DialogDescription>
            绑定「{keyRecord?.name || keyRecord?.prefix || ""}」可使用的账号；全部不可用时返回 503，不回落其他账号。
          </DialogDescription>
        </DialogHeader>
        <div className="flex flex-col gap-3">
          <div className="flex items-start justify-between gap-4 rounded-tile border border-border bg-canvas px-3 py-2.5">
            <div className="min-w-0">
              <p className="text-13 text-ink">全部账号</p>
              <p className="mt-0.5 text-xs text-muted">
                开启后不限制，按原轮转规则挑号。
              </p>
            </div>
            <Switch
              checked={allAccounts}
              onCheckedChange={setAllAccounts}
              aria-label="全部账号"
            />
          </div>
          {allAccounts ? null : (
            <>
              <div className="max-h-72 overflow-auto rounded-tile border border-border">
                {visible.length === 0 ? (
                  <p className="px-3 py-3 text-xs text-muted">暂无账号</p>
                ) : (
                  PROVIDERS.map((info) => {
                    const group = visible.filter((item) => item.provider === info.id);
                    if (!group.length) return null;
                    return (
                      <div key={info.id}>
                        <p className="border-b border-border bg-canvas px-3 py-1.5 text-xs text-muted">
                          {info.label}
                        </p>
                        {group.map(({ account }) => {
                          const checked = selected.includes(account.id);
                          return (
                            <label
                              key={account.id}
                              className="flex cursor-pointer items-center justify-between gap-3 border-b border-border px-3 py-2 last:border-b-0 hover:bg-canvas"
                            >
                              <span className="min-w-0">
                                <span className="block truncate text-13 text-ink">
                                  {accountDisplayName(account)}
                                </span>
                                <span className="block truncate text-xs text-muted">
                                  {account.id}
                                </span>
                              </span>
                              <input
                                type="checkbox"
                                checked={checked}
                                onChange={() => toggle(account.id)}
                                className="h-4 w-4 shrink-0 accent-accent"
                              />
                            </label>
                          );
                        })}
                      </div>
                    );
                  })
                )}
              </div>
              <p className="text-xs text-muted">已选 {selected.length} 个账号</p>
            </>
          )}
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>
            取消
          </Button>
          <Button onClick={save} disabled={pending}>
            {pending ? "保存中…" : "保存"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
