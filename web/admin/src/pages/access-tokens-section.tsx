import { useEffect, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Pencil, Plus, Power, Trash2 } from "lucide-react";
import { toast } from "sonner";
import { apiDelete, apiGet, apiPatch, apiPost, errorMessage } from "../lib/api";
import { PROVIDERS } from "../lib/providers";
import {
  formatDateTimeInput,
  formatTime,
  fromDateTimeInput,
} from "../lib/format";
import { Badge } from "../components/ui/badge";
import { Button } from "../components/ui/button";
import { ConfirmDialog, FormDialog, SectionCard } from "../components/patterns";
import { CopyButton } from "../components/ui/copy-button";
import { DateTimePicker } from "../components/ui/date-time-picker";
import { FormField, SelectField } from "../components/ui/form-field";
import { Input } from "../components/ui/input";

type AccessToken = {
  id: number;
  name: string;
  prefix: string;
  scope: "readonly" | "admin";
  service_backend?: string;
  enabled: boolean;
  expires_at: number | null;
  created_at: number;
  last_used_at: number | null;
  last_used_ip: string;
};

const EXPIRY_OPTIONS = [
  ["0", "永不过期"],
  ["7", "7 天"],
  ["30", "30 天"],
  ["90", "90 天"],
] as const;

const BACKEND_OPTIONS = [
  { value: "default", label: "默认（全部后端）" },
  ...PROVIDERS.map((provider) => ({ value: provider.id, label: provider.label })),
];

const SCOPE_OPTIONS = [
  { value: "readonly", label: "只读" },
  { value: "admin", label: "管理员（可写）" },
];

function expiryValue(days: string): number | null {
  const value = Number(days);
  if (!value) return null;
  return Math.floor(Date.now() / 1000) + value * 86400;
}

function backendToApi(value: string): string {
  return value === "default" ? "" : value;
}

function backendFromApi(value?: string): string {
  return value || "default";
}

export function AccessTokensSection() {
  const queryClient = useQueryClient();
  const [name, setName] = useState("");
  const [scope, setScope] = useState("readonly");
  const [backend, setBackend] = useState("default");
  const [expiry, setExpiry] = useState("0");
  const [created, setCreated] = useState<string>("");
  const [deleteTarget, setDeleteTarget] = useState<AccessToken | null>(null);
  const [editTarget, setEditTarget] = useState<AccessToken | null>(null);
  const [editName, setEditName] = useState("");
  const [editScope, setEditScope] = useState("readonly");
  const [editBackend, setEditBackend] = useState("default");
  const [editExpiresAt, setEditExpiresAt] = useState<number | null>(null);

  useEffect(() => {
    if (!editTarget) return;
    setEditName(editTarget.name);
    setEditScope(editTarget.scope);
    setEditBackend(backendFromApi(editTarget.service_backend));
    setEditExpiresAt(editTarget.expires_at);
  }, [editTarget]);

  const query = useQuery({
    queryKey: ["admin", "access-tokens"],
    queryFn: () =>
      apiGet<{ ok: boolean; items: AccessToken[] }>("/access-tokens"),
  });
  const items = query.data?.items ?? [];

  const createMutation = useMutation({
    mutationFn: () =>
      apiPost<{ ok: boolean; token: string }>("/access-tokens", {
        name: name.trim(),
        scope,
        service_backend: backendToApi(backend),
        expires_at: expiryValue(expiry),
      }),
    onSuccess: (data) => {
      setCreated(data.token);
      setName("");
      setBackend("default");
      toast.success("访问令牌已创建");
      queryClient.invalidateQueries({ queryKey: ["admin", "access-tokens"] });
    },
    onError: (error) => toast.error(errorMessage(error)),
  });
  const updateMutation = useMutation({
    mutationFn: ({ id, enabled }: { id: number; enabled: boolean }) =>
      apiPatch(`/access-tokens/${id}`, { enabled }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["admin", "access-tokens"] });
    },
    onError: (error) => toast.error(errorMessage(error)),
  });
  const editMutation = useMutation({
    mutationFn: (payload: {
      id: number;
      name: string;
      scope: string;
      service_backend: string;
      expires_at: number | null;
    }) =>
      apiPatch(`/access-tokens/${payload.id}`, {
        name: payload.name,
        scope: payload.scope,
        service_backend: payload.service_backend,
        expires_at: payload.expires_at,
      }),
    onSuccess: () => {
      toast.success("访问令牌已更新");
      setEditTarget(null);
      queryClient.invalidateQueries({ queryKey: ["admin", "access-tokens"] });
    },
    onError: (error) => toast.error(errorMessage(error)),
  });
  const deleteMutation = useMutation({
    mutationFn: (id: number) => apiDelete(`/access-tokens/${id}`),
    onSuccess: () => {
      toast.success("访问令牌已删除");
      queryClient.invalidateQueries({ queryKey: ["admin", "access-tokens"] });
    },
    onError: (error) => toast.error(errorMessage(error)),
  });

  function saveEdit() {
    if (!editTarget) return;
    editMutation.mutate({
      id: editTarget.id,
      name: editName.trim(),
      scope: editScope,
      service_backend: backendToApi(editBackend),
      expires_at: editExpiresAt,
    });
  }

  return (
    <>
      <SectionCard
        title="访问令牌"
        description="供脚本、CI 或外部面板调用管理接口；明文仅创建时显示一次，令牌管理仅限浏览器会话操作"
      >
        <div className="grid gap-3">
          <div className="grid gap-3 md:grid-cols-[minmax(0,1fr)_160px_160px_140px_auto] md:items-end">
            <FormField label="名称" htmlFor="token-name">
              <Input
                id="token-name"
                value={name}
                onChange={(event) => setName(event.target.value)}
                placeholder="例如：CI 部署令牌"
              />
            </FormField>
            <SelectField
              label="权限"
              value={scope}
              onValueChange={setScope}
              ariaLabel="令牌权限"
              options={SCOPE_OPTIONS}
            />
            <SelectField
              label="服务后端"
              value={backend}
              onValueChange={setBackend}
              ariaLabel="令牌服务后端"
              options={BACKEND_OPTIONS}
            />
            <SelectField
              label="有效期"
              value={expiry}
              onValueChange={setExpiry}
              ariaLabel="令牌有效期"
              options={EXPIRY_OPTIONS.map(([value, label]) => ({
                value,
                label,
              }))}
            />
            <Button
              onClick={() => createMutation.mutate()}
              disabled={!name.trim() || createMutation.isPending}
            >
              <Plus className="h-4 w-4" />
              创建
            </Button>
          </div>

          {created ? (
            <div className="rounded-tile border border-success/30 bg-success/10 p-3">
              <p className="text-xs text-muted">
                明文仅显示一次，请立即保存：
              </p>
              <div className="mt-2 flex items-center gap-2">
                <code className="min-w-0 flex-1 break-all rounded-field border border-border bg-canvas px-3 py-2 font-mono text-xs">
                  {created}
                </code>
                <CopyButton
                  value={created}
                  tooltip="复制访问令牌"
                  successMessage="已复制访问令牌"
                  className="h-8 w-8"
                />
              </div>
              <Button
                variant="ghost"
                size="sm"
                className="mt-2"
                onClick={() => setCreated("")}
              >
                关闭
              </Button>
            </div>
          ) : null}

          {items.length === 0 ? (
            <p className="rounded-tile border border-dashed border-border p-4 text-xs text-muted">
              暂无访问令牌，创建后可用于脚本或外部面板调用管理接口。
            </p>
          ) : (
            <div className="overflow-x-auto rounded-tile border border-border">
              <table className="w-full text-center text-xs">
                <thead className="bg-canvas text-muted">
                  <tr>
                    <th className="px-3 py-2 font-medium">名称</th>
                    <th className="px-3 py-2 font-medium">前缀</th>
                    <th className="px-3 py-2 font-medium">权限</th>
                    <th className="px-3 py-2 font-medium">服务后端</th>
                    <th className="px-3 py-2 font-medium">状态</th>
                    <th className="px-3 py-2 font-medium">有效期</th>
                    <th className="px-3 py-2 font-medium">最后使用</th>
                    <th className="px-3 py-2 font-medium">操作</th>
                  </tr>
                </thead>
                <tbody>
                  {items.map((item) => (
                    <tr key={item.id} className="border-t border-border">
                      <td className="px-3 py-2 text-center text-ink">{item.name}</td>
                      <td className="px-3 py-2 text-center font-mono text-muted">
                        {item.prefix}…
                      </td>
                      <td className="px-3 py-2 text-center">
                        <Badge variant={item.scope === "admin" ? "accent" : "muted"}>
                          {item.scope === "admin" ? "管理员" : "只读"}
                        </Badge>
                      </td>
                      <td className="px-3 py-2 text-center text-muted">
                        {item.service_backend || "默认"}
                      </td>
                      <td className="px-3 py-2 text-center">
                        <Badge variant={item.enabled ? "accent" : "muted"}>
                          {item.enabled ? "启用" : "停用"}
                        </Badge>
                      </td>
                      <td className="px-3 py-2 text-center text-muted">
                        {item.expires_at ? formatTime(item.expires_at) : "永不过期"}
                      </td>
                      <td className="px-3 py-2 text-center text-muted">
                        {item.last_used_at
                          ? `${formatTime(item.last_used_at)}${
                              item.last_used_ip
                                ? ` · ${item.last_used_ip}`
                                : ""
                            }`
                          : "从未"}
                      </td>
                      <td className="px-3 py-2 text-center">
                        <div className="flex items-center justify-center gap-1">
                          <Button
                            variant="ghost"
                            size="sm"
                            onClick={() => setEditTarget(item)}
                          >
                            <Pencil className="h-3.5 w-3.5" />
                          </Button>
                          <Button
                            variant="ghost"
                            size="sm"
                            onClick={() =>
                              updateMutation.mutate({
                                id: item.id,
                                enabled: !item.enabled,
                              })
                            }
                          >
                            <Power className="h-3.5 w-3.5" />
                            {item.enabled ? "停用" : "启用"}
                          </Button>
                          <Button
                            variant="ghost"
                            size="sm"
                            onClick={() => setDeleteTarget(item)}
                          >
                            <Trash2 className="h-3.5 w-3.5" />
                          </Button>
                        </div>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      </SectionCard>
      <FormDialog
        open={Boolean(editTarget)}
        onOpenChange={(open) => {
          if (!open) setEditTarget(null);
        }}
        title="编辑访问令牌"
        description="修改令牌名称、权限、服务后端与有效期。"
        footer={
          <>
            <Button
              variant="outline"
              onClick={() => setEditTarget(null)}
              disabled={editMutation.isPending}
            >
              取消
            </Button>
            <Button
              disabled={editMutation.isPending || !editName.trim()}
              onClick={saveEdit}
            >
              {editMutation.isPending ? "保存中…" : "保存"}
            </Button>
          </>
        }
      >
        <div className="grid gap-3">
          <FormField label="名称" htmlFor="edit-token-name">
            <Input
              id="edit-token-name"
              value={editName}
              onChange={(event) => setEditName(event.target.value)}
            />
          </FormField>
          <div className="grid gap-3 md:grid-cols-2">
            <SelectField
              label="权限"
              value={editScope}
              onValueChange={setEditScope}
              ariaLabel="令牌权限"
              options={SCOPE_OPTIONS}
            />
            <SelectField
              label="服务后端"
              value={editBackend}
              onValueChange={setEditBackend}
              ariaLabel="令牌服务后端"
              options={BACKEND_OPTIONS}
            />
          </div>
          <FormField label="有效期" htmlFor="edit-token-expiry">
            <div className="flex items-center gap-2">
              <div className="min-w-0 flex-1">
                <DateTimePicker
                  id="edit-token-expiry"
                  value={formatDateTimeInput(editExpiresAt)}
                  onChange={(value) => setEditExpiresAt(fromDateTimeInput(value))}
                />
              </div>
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={editExpiresAt === null}
                onClick={() => setEditExpiresAt(null)}
              >
                设为永久
              </Button>
            </div>
          </FormField>
        </div>
      </FormDialog>
      <ConfirmDialog
        open={deleteTarget !== null}
        onOpenChange={(open) => {
          if (!open) setDeleteTarget(null);
        }}
        title="删除访问令牌"
        description={`删除「${deleteTarget?.name || ""}」后令牌立即失效。`}
        confirmLabel="删除"
        danger
        pending={deleteMutation.isPending}
        onConfirm={() => {
          if (!deleteTarget) return;
          deleteMutation.mutate(deleteTarget.id, {
            onSettled: () => setDeleteTarget(null),
          });
        }}
      />
    </>
  );
}
