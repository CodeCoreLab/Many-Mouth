import { useEffect, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Plus, Settings2, Trash2 } from "lucide-react";
import { toast } from "sonner";
import { apiGet, apiPost, errorMessage } from "../../lib/api";
import type { ProviderId } from "../../lib/providers";
import { cn } from "../../lib/cn";
import { Button } from "../ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "../ui/dialog";
import { IconAction } from "../ui/icon-action";
import { Input } from "../ui/input";
import { Switch } from "../ui/switch";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "../ui/table";

type FingerprintCustomRule = {
  source: string;
  target: string;
  disabled?: boolean;
};

type FingerprintRulesResponse = {
  provider?: string;
  enabled?: boolean;
  builtin?: { source: string; target: string }[];
  custom?: FingerprintCustomRule[];
};

const EMPTY_RULES: FingerprintRulesResponse = { builtin: [], custom: [] };

function toRows(data: FingerprintRulesResponse): FingerprintCustomRule[] {
  return (data.custom ?? []).map((item) => ({
    source: item.source,
    target: item.target ?? "",
    disabled: Boolean(item.disabled),
  }));
}

/**
 * 请求指纹清洗配置入口：卡片上的按钮打开弹窗，弹窗里维护当前后端的开关与自定义规则。
 * 内置规则由系统维护、只读展示；后续给 Trae / Xhx 接入时把本组件放进对应设置页即可。
 */
export function FingerprintRulesCard({ provider }: { provider: ProviderId }) {
  const queryClient = useQueryClient();
  const [open, setOpen] = useState(false);
  const [enabled, setEnabled] = useState(true);
  const [rows, setRows] = useState<FingerprintCustomRule[]>([]);
  const [dirty, setDirty] = useState(false);

  const queryKey = ["admin", "feature", "fingerprint-rules", provider];
  const rulesQuery = useQuery({
    queryKey,
    queryFn: () => apiGet<FingerprintRulesResponse>(`/${provider}/features/fingerprint-rules`),
    staleTime: 30_000,
  });
  const data = rulesQuery.data ?? EMPTY_RULES;

  useEffect(() => {
    if (!rulesQuery.data || dirty) return;
    setEnabled(rulesQuery.data.enabled !== false);
    setRows(toRows(rulesQuery.data));
  }, [rulesQuery.data, dirty]);

  const save = useMutation({
    mutationFn: () => {
      const seen = new Set<string>();
      const items = rows.map((row) => {
        const source = row.source.trim();
        if (!source) throw new Error("原文不能为空");
        if (seen.has(source)) throw new Error(`原文 ${source} 重复`);
        seen.add(source);
        return { source, target: row.target.trim(), disabled: Boolean(row.disabled) };
      });
      return apiPost<FingerprintRulesResponse>(`/${provider}/features/fingerprint-rules`, {
        enabled,
        items,
      });
    },
    onSuccess: (response) => {
      setEnabled(response.enabled !== false);
      setRows(toRows(response));
      setDirty(false);
      toast.success("请求指纹清洗配置已保存，对下一条请求生效");
      queryClient.invalidateQueries({ queryKey });
    },
    onError: (error) => toast.error(errorMessage(error)),
  });

  function openDialog() {
    const current = rulesQuery.data ?? EMPTY_RULES;
    setEnabled(current.enabled !== false);
    setRows(toRows(current));
    setDirty(false);
    setOpen(true);
    if (rulesQuery.isStale) void rulesQuery.refetch();
  }

  function update(index: number, patch: Partial<FingerprintCustomRule>) {
    setRows((current) =>
      current.map((row, position) => (position === index ? { ...row, ...patch } : row)),
    );
    setDirty(true);
  }

  const builtin = data.builtin ?? [];

  return (
    <>
      <div className="flex items-center justify-between gap-3 rounded-tile border border-border bg-canvas px-3 py-2.5">
        <div>
          <p className="text-13 text-ink">请求指纹清洗</p>
          <p className="mt-0.5 text-xs text-muted">
            内置规则由系统维护；点击按当前端开关并追加自定义规则，保存后对下一条请求生效
          </p>
        </div>
        <Button variant="outline" onClick={openDialog}>
          <Settings2 className="h-4 w-4" />
          配置规则
        </Button>
      </div>

      <Dialog open={open} onOpenChange={setOpen}>
        <DialogContent className="max-h-[85vh] max-w-3xl overflow-y-auto">
          <DialogHeader>
            <DialogTitle>请求指纹清洗 · {provider}</DialogTitle>
            <DialogDescription>
              内置规则由系统维护、只读展示且优先级高于自定义规则（同名时以内置为准）；这里只维护额外自定义规则。保存后对下一条请求生效，无需重启。
            </DialogDescription>
          </DialogHeader>

          <div className="flex items-center justify-between gap-3 rounded-tile border border-border bg-canvas px-3 py-2.5">
            <div>
              <p className="text-13 text-ink">启用请求指纹清洗</p>
              <p className="mt-0.5 text-xs text-muted">仅影响 {provider} 端的出站请求</p>
            </div>
            <Switch
              checked={enabled}
              onCheckedChange={(checked) => {
                setEnabled(checked);
                setDirty(true);
              }}
            />
          </div>

          <details className="rounded-tile border border-border bg-canvas px-3 py-2">
            <summary className="cursor-pointer text-13 text-ink">
              系统内置规则（{builtin.length} 条，只读）
            </summary>
            <div className="mt-2 max-h-40 space-y-1 overflow-y-auto text-xs text-muted">
              {builtin.map((item, index) => (
                <p key={`${item.source}-${index}`}>
                  <span className="text-ink">{item.source}</span> → {item.target || "（删除）"}
                </p>
              ))}
            </div>
          </details>

          <div className="flex flex-wrap items-center justify-between gap-3">
            <p className="text-13 text-muted">
              自定义规则 {rows.length} 条{rows.length ? `，启用 ${rows.filter((row) => !row.disabled).length} 条` : ""}
            </p>
            <Button
              variant="outline"
              onClick={() => {
                setRows((current) => [...current, { source: "", target: "", disabled: false }]);
                setDirty(true);
              }}
            >
              <Plus className="h-4 w-4" />
              新增规则
            </Button>
          </div>

          {rulesQuery.isLoading ? (
            <p className="text-13 text-muted">正在加载规则…</p>
          ) : rulesQuery.isError ? (
            <p className="text-13 text-danger">{errorMessage(rulesQuery.error, "规则加载失败")}</p>
          ) : rows.length === 0 ? (
            <p className="text-13 text-muted">
              还没有自定义规则。系统内置未覆盖的客户端名称可以在这里自行添加，例如 Claude。
            </p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  {["原文", "改写为", "启用", "操作"].map((label) => (
                    <TableHead key={label} className="text-center">
                      {label}
                    </TableHead>
                  ))}
                </TableRow>
              </TableHeader>
              <TableBody>
                {rows.map((row, index) => (
                  <TableRow key={index} className={cn(row.disabled && "opacity-60")}>
                    <TableCell className="w-[38%] text-center">
                      <Input
                        value={row.source}
                        className="text-center"
                        placeholder="要替换的原文，例如 Claude"
                        onChange={(event) => update(index, { source: event.target.value })}
                      />
                    </TableCell>
                    <TableCell className="text-center">
                      <Input
                        value={row.target}
                        className="text-center"
                        placeholder="改写为（留空表示删除）"
                        onChange={(event) => update(index, { target: event.target.value })}
                      />
                    </TableCell>
                    <TableCell className="text-center">
                      <Switch
                        checked={!row.disabled}
                        onCheckedChange={(checked) => update(index, { disabled: !checked })}
                        aria-label={`启用自定义规则 ${row.source || index + 1}`}
                      />
                    </TableCell>
                    <TableCell className="text-center">
                      <IconAction
                        label="删除该规则"
                        onClick={() => {
                          setRows((current) => current.filter((_, position) => position !== index));
                          setDirty(true);
                        }}
                      >
                        <Trash2 className="h-4 w-4" />
                      </IconAction>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}

          <div className="flex justify-end gap-2">
            <Button variant="outline" onClick={() => setOpen(false)}>
              取消
            </Button>
            <Button onClick={() => save.mutate()} disabled={!dirty || save.isPending}>
              {save.isPending ? "保存中…" : "保存"}
            </Button>
          </div>
        </DialogContent>
      </Dialog>
    </>
  );
}
