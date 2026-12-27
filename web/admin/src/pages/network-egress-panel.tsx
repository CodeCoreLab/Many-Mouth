import { useEffect, useMemo, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Activity, Globe, Pencil, Plus, Trash2 } from "lucide-react";
import { toast } from "sonner";
import { apiDelete, apiGet, apiPatch, apiPost, errorMessage } from "../lib/api";
import { PROVIDERS, providerInfo } from "../lib/providers";
import { Badge } from "../components/ui/badge";
import { Button } from "../components/ui/button";
import { ConfirmDialog, EmptyState } from "../components/patterns";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "../components/ui/dialog";
import { IconAction } from "../components/ui/icon-action";
import { Input } from "../components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "../components/ui/select";
import { TableSkeleton } from "../components/ui/skeleton";
import { Switch } from "../components/ui/switch";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "../components/ui/table";

type EgressProfile = {
  id: string;
  name: string;
  type: string;
  host: string;
  port: number;
  username: string;
  has_password: boolean;
  enabled: boolean;
};

type EgressBinding = {
  provider: string;
  pool_id: string;
  egress_id: string;
};

type EgressPool = {
  id: string;
  provider: string;
  name: string;
};

type EgressData = {
  ok: boolean;
  profiles: EgressProfile[];
  bindings: EgressBinding[];
  pools: EgressPool[];
  providers: string[];
};

const TYPE_LABELS: Record<string, string> = {
  http: "HTTP 代理",
  socks5: "SOCKS5",
};

function providerLabel(id: string): string {
  return PROVIDERS.some((item) => item.id === id) ? providerInfo(id).label : id;
}

function bindingKey(binding: { provider: string; pool_id: string }): string {
  return `${binding.provider}|${binding.pool_id}`;
}

export function NetworkEgressPanel() {
  const queryClient = useQueryClient();
  const [dialogOpen, setDialogOpen] = useState(false);
  const [editing, setEditing] = useState<EgressProfile | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<EgressProfile | null>(null);
  const [testingId, setTestingId] = useState<string | null>(null);
  const [bindingDialog, setBindingDialog] = useState<{ open: boolean; binding: EgressBinding | null }>({
    open: false,
    binding: null,
  });
  const [deleteBinding, setDeleteBinding] = useState<EgressBinding | null>(null);

  const query = useQuery({
    queryKey: ["admin", "feature", "network-egress"],
    queryFn: () => apiGet<EgressData>("/features/network-egress"),
    staleTime: 15_000,
  });
  const profiles = query.data?.profiles ?? [];
  const bindings = query.data?.bindings ?? [];
  const pools = query.data?.pools ?? [];

  const providers = useMemo(() => {
    const list = query.data?.providers ?? PROVIDERS.map((item) => item.id);
    return Array.from(
      new Set([...list, ...pools.map((pool) => pool.provider)]),
    );
  }, [query.data, pools]);

  const profileName = (id: string) =>
    profiles.find((profile) => profile.id === id)?.name ?? "（已删除）";
  const poolName = (provider: string, poolId: string) => {
    if (poolId === "all" || poolId === "") return "全部账号";
    if (poolId === "none") return "未分组";
    return pools.find((pool) => pool.id === poolId && pool.provider === provider)?.name ?? poolId;
  };

  const testMutation = useMutation({
    mutationFn: (id: string) =>
      apiPost<{ ok: boolean; ip: string; latency_ms: number }>("/features/network-egress/test", { id }),
    onSuccess: (data) => {
      toast.success(`出口可用：IP ${data.ip}（${data.latency_ms} ms）`);
    },
    onError: (error) => toast.error(errorMessage(error)),
    onSettled: () => setTestingId(null),
  });

  const toggleMutation = useMutation({
    mutationFn: ({ id, enabled }: { id: string; enabled: boolean }) =>
      apiPatch(`/features/network-egress/profiles/${id}`, { enabled }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["admin", "feature", "network-egress"] });
    },
    onError: (error) => toast.error(errorMessage(error)),
  });

  const deleteMutation = useMutation({
    mutationFn: (id: string) => apiDelete(`/features/network-egress/profiles/${id}`),
    onSuccess: () => {
      toast.success("出口已删除");
      queryClient.invalidateQueries({ queryKey: ["admin", "feature", "network-egress"] });
    },
    onError: (error) => toast.error(errorMessage(error)),
    onSettled: () => setDeleteTarget(null),
  });

  const bindingsMutation = useMutation({
    mutationFn: (next: EgressBinding[]) =>
      apiPost("/features/network-egress/bindings", { bindings: next }),
    onSuccess: (_data, _next, context) => {
      void context;
      queryClient.invalidateQueries({ queryKey: ["admin", "feature", "network-egress"] });
    },
    onError: (error) => toast.error(errorMessage(error)),
  });

  function replaceBinding(original: EgressBinding | null, next: EgressBinding) {
    const originalKey = original ? bindingKey(original) : "";
    const rest = bindings.filter((item) => bindingKey(item) !== originalKey);
    if (rest.some((item) => bindingKey(item) === bindingKey(next))) {
      toast.error("该目标已绑定，请编辑或删除原绑定");
      return Promise.reject(new Error("duplicate binding"));
    }
    return bindingsMutation.mutateAsync([...rest, next]).then(() => {
      toast.success("绑定已保存");
    });
  }

  function removeBinding(target: EgressBinding) {
    return bindingsMutation
      .mutateAsync(bindings.filter((item) => bindingKey(item) !== bindingKey(target)))
      .then(() => {
        toast.success("绑定已删除");
      });
  }

  return (
    <div className="flex flex-col gap-4">
      <section className="overflow-hidden rounded-card border border-border bg-card">
        <div className="flex flex-wrap items-start justify-between gap-3 border-b border-border px-5 py-4">
          <div>
            <h2 className="flex items-center gap-2 text-base font-medium text-ink">
              <Globe className="h-4 w-4 text-accent" aria-hidden />
              网络代理
            </h2>
            <p className="mt-1 text-13 text-muted">
              添加网络出口（HTTP / SOCKS5 代理）并绑定到后端或号池。绑定的号池仅经指定出口访问上游；未绑定时保持直连或环境变量代理。
            </p>
            <p className="mt-1 text-xs text-muted">共 {profiles.length} 个出口</p>
          </div>
          <Button
            variant="outline"
            onClick={() => {
              setEditing(null);
              setDialogOpen(true);
            }}
          >
            <Plus className="h-4 w-4" />
            新增出口
          </Button>
        </div>

        {query.isLoading ? (
          <div className="px-5 py-4">
            <TableSkeleton columns={5} />
          </div>
        ) : profiles.length === 0 ? (
          <div className="px-5 py-4">
            <EmptyState
              icon={<Globe className="h-5 w-5" />}
              title="暂无网络出口"
              description="新增出口后可绑定到后端或号池，对应账号仅经该出口访问上游。"
              action={
                <Button
                  onClick={() => {
                    setEditing(null);
                    setDialogOpen(true);
                  }}
                >
                  <Plus className="h-4 w-4" />
                  新增出口
                </Button>
              }
            />
          </div>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                {["名称", "类型", "地址", "认证", "启用", "操作"].map((label) => (
                  <TableHead key={label} className="text-center">
                    {label}
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {profiles.map((profile) => (
                <TableRow key={profile.id}>
                  <TableCell className="text-center font-medium text-ink">{profile.name}</TableCell>
                  <TableCell className="text-center">
                    <Badge variant="accent">{TYPE_LABELS[profile.type] ?? profile.type}</Badge>
                  </TableCell>
                  <TableCell className="text-center font-mono text-13">
                    {profile.host}:{profile.port}
                  </TableCell>
                  <TableCell className="text-center text-13 text-muted">
                    {profile.username ? (
                      <span>
                        {profile.username}
                        {profile.has_password ? " · 已设密码" : ""}
                      </span>
                    ) : (
                      "无"
                    )}
                  </TableCell>
                  <TableCell className="text-center">
                    <div className="flex justify-center">
                      <Switch
                        checked={profile.enabled}
                        onCheckedChange={(checked) =>
                          toggleMutation.mutate({ id: profile.id, enabled: checked })
                        }
                        aria-label={`启用 ${profile.name}`}
                      />
                    </div>
                  </TableCell>
                  <TableCell>
                    <div className="flex items-center justify-center gap-1">
                      <IconAction
                        label="测试出口连通性"
                        disabled={testingId === profile.id}
                        onClick={() => {
                          setTestingId(profile.id);
                          testMutation.mutate(profile.id);
                        }}
                      >
                        <Activity className="h-4 w-4" />
                      </IconAction>
                      <IconAction
                        label="编辑出口"
                        onClick={() => {
                          setEditing(profile);
                          setDialogOpen(true);
                        }}
                      >
                        <Pencil className="h-4 w-4" />
                      </IconAction>
                      <IconAction label="删除出口" onClick={() => setDeleteTarget(profile)}>
                        <Trash2 className="h-4 w-4" />
                      </IconAction>
                    </div>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </section>

      <section className="overflow-hidden rounded-card border border-border bg-card">
        <div className="flex flex-wrap items-start justify-between gap-3 border-b border-border px-5 py-4">
          <div>
            <h2 className="text-base font-medium text-ink">出口绑定</h2>
            <p className="mt-1 text-13 text-muted">
              为后端号池（全部账号、未分组或具体号池）指定出口。优先级：具体号池 &gt; 未分组 &gt; 全部账号；出口停用或不可用时请求直接失败，不回退。
            </p>
            <p className="mt-1 text-xs text-muted">共 {bindings.length} 条绑定</p>
          </div>
          <Button
            variant="outline"
            onClick={() => setBindingDialog({ open: true, binding: null })}
          >
            <Plus className="h-4 w-4" />
            新增绑定
          </Button>
        </div>

        {query.isLoading ? (
          <div className="px-5 py-4">
            <TableSkeleton columns={4} />
          </div>
        ) : bindings.length === 0 ? (
          <div className="px-5 py-4">
            <EmptyState
              icon={<Globe className="h-5 w-5" />}
              title="暂无出口绑定"
              description="新增绑定，选择后端、号池与出口。"
              action={
                <Button onClick={() => setBindingDialog({ open: true, binding: null })}>
                  <Plus className="h-4 w-4" />
                  新增绑定
                </Button>
              }
            />
          </div>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                {["后端", "号池", "网络出口", "操作"].map((label) => (
                  <TableHead key={label} className="text-center">
                    {label}
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {bindings.map((binding) => (
                <TableRow key={bindingKey(binding)}>
                  <TableCell className="text-center font-medium text-ink">
                    {providerLabel(binding.provider)}
                  </TableCell>
                  <TableCell className="text-center">
                    <Badge variant="muted">{poolName(binding.provider, binding.pool_id)}</Badge>
                  </TableCell>
                  <TableCell className="text-center text-13 text-ink">
                    {profileName(binding.egress_id)}
                  </TableCell>
                  <TableCell>
                    <div className="flex items-center justify-center gap-1">
                      <IconAction
                        label="编辑绑定"
                        onClick={() => setBindingDialog({ open: true, binding })}
                      >
                        <Pencil className="h-4 w-4" />
                      </IconAction>
                      <IconAction label="删除绑定" onClick={() => setDeleteBinding(binding)}>
                        <Trash2 className="h-4 w-4" />
                      </IconAction>
                    </div>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </section>

      <ProfileDialog
        open={dialogOpen}
        profile={editing}
        onClose={() => setDialogOpen(false)}
        onSaved={() => {
          setDialogOpen(false);
          queryClient.invalidateQueries({ queryKey: ["admin", "feature", "network-egress"] });
        }}
      />

      <BindingDialog
        open={bindingDialog.open}
        binding={bindingDialog.binding}
        providers={providers}
        pools={pools}
        profiles={profiles}
        onClose={() => setBindingDialog({ open: false, binding: null })}
        onSave={async (original, next) => {
          await replaceBinding(original, next);
          setBindingDialog({ open: false, binding: null });
        }}
      />

      <ConfirmDialog
        open={deleteTarget !== null}
        onOpenChange={(open) => {
          if (!open) setDeleteTarget(null);
        }}
        title="删除网络出口"
        description={`删除「${deleteTarget?.name ?? ""}」后，关联绑定一并移除。`}
        confirmLabel="删除"
        danger
        pending={deleteMutation.isPending}
        onConfirm={() => {
          if (deleteTarget) deleteMutation.mutate(deleteTarget.id);
        }}
      />

      <ConfirmDialog
        open={deleteBinding !== null}
        onOpenChange={(open) => {
          if (!open) setDeleteBinding(null);
        }}
        title="删除出口绑定"
        description="删除后该目标恢复默认网络行为（直连或环境变量代理）。"
        confirmLabel="删除"
        danger
        pending={bindingsMutation.isPending}
        onConfirm={() => {
          if (!deleteBinding) return;
          removeBinding(deleteBinding)
            .catch(() => undefined)
            .finally(() => setDeleteBinding(null));
        }}
      />
    </div>
  );
}

function ProfileDialog({
  open,
  profile,
  onClose,
  onSaved,
}: {
  open: boolean;
  profile: EgressProfile | null;
  onClose: () => void;
  onSaved: () => void;
}) {
  const [name, setName] = useState("");
  const [type, setType] = useState("http");
  const [host, setHost] = useState("");
  const [port, setPort] = useState("");
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [enabled, setEnabled] = useState(true);
  const [pending, setPending] = useState(false);

  useEffect(() => {
    if (!open) return;
    setName(profile?.name ?? "");
    setType(profile?.type ?? "http");
    setHost(profile?.host ?? "");
    setPort(profile ? String(profile.port) : "");
    setUsername(profile?.username ?? "");
    setPassword("");
    setEnabled(profile?.enabled ?? true);
  }, [open, profile]);

  async function save() {
    const portNumber = Number(port);
    if (!name.trim()) {
      toast.error("出口名称不能为空");
      return;
    }
    if (!host.trim()) {
      toast.error("代理主机不能为空");
      return;
    }
    if (!Number.isInteger(portNumber) || portNumber <= 0 || portNumber > 65535) {
      toast.error("端口必须是 1-65535 的整数");
      return;
    }
    const payload: Record<string, unknown> = {
      name: name.trim(),
      type,
      host: host.trim(),
      port: portNumber,
      username: username.trim(),
      enabled,
    };
    // 编辑时留空表示保持原密码不变；新建时留空表示无密码
    if (password !== "" || !profile) payload.password = password;
    setPending(true);
    try {
      if (profile) {
        await apiPatch(`/features/network-egress/profiles/${profile.id}`, payload);
        toast.success("出口已更新");
      } else {
        await apiPost("/features/network-egress/profiles", payload);
        toast.success("出口已创建");
      }
      onSaved();
    } catch (error) {
      toast.error(errorMessage(error, "保存失败"));
    } finally {
      setPending(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={(next) => !next && onClose()}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>{profile ? "编辑网络出口" : "新增网络出口"}</DialogTitle>
          <DialogDescription>
            支持 HTTP / HTTPS 与 SOCKS5 代理；域名由代理端解析，避免本地 DNS 泄露出口。
          </DialogDescription>
        </DialogHeader>
        <div className="flex flex-col gap-3">
          <div className="flex flex-col gap-1">
            <label className="text-xs text-muted">名称</label>
            <Input value={name} placeholder="例如：住宅 IP 1" onChange={(event) => setName(event.target.value)} />
          </div>
          <div className="flex gap-3">
            <div className="flex flex-col gap-1">
              <label className="text-xs text-muted">类型</label>
              <Select value={type} onValueChange={setType}>
                <SelectTrigger className="w-40" aria-label="出口类型">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="http">HTTP 代理</SelectItem>
                  <SelectItem value="socks5">SOCKS5</SelectItem>
                </SelectContent>
              </Select>
            </div>
            <div className="flex flex-1 flex-col gap-1">
              <label className="text-xs text-muted">主机</label>
              <Input value={host} placeholder="host 或 IP" onChange={(event) => setHost(event.target.value)} />
            </div>
            <div className="flex w-28 flex-col gap-1">
              <label className="text-xs text-muted">端口</label>
              <Input
                value={port}
                inputMode="numeric"
                placeholder="8080"
                onChange={(event) => setPort(event.target.value.replace(/[^0-9]/g, ""))}
              />
            </div>
          </div>
          <div className="flex gap-3">
            <div className="flex flex-1 flex-col gap-1">
              <label className="text-xs text-muted">用户名（可选）</label>
              <Input
                value={username}
                placeholder="代理认证用户名"
                onChange={(event) => setUsername(event.target.value)}
              />
            </div>
            <div className="flex flex-1 flex-col gap-1">
              <label className="text-xs text-muted">密码（可选）</label>
              <Input
                type="password"
                value={password}
                placeholder={profile?.has_password ? "留空表示不修改" : "代理认证密码"}
                onChange={(event) => setPassword(event.target.value)}
              />
            </div>
          </div>
          <div className="flex items-center justify-between rounded-tile border border-border bg-canvas px-3 py-2.5">
            <div>
              <p className="text-13 text-ink">启用</p>
              <p className="mt-0.5 text-xs text-muted">停用后绑定它的号池请求直接失败，不回退直连。</p>
            </div>
            <Switch checked={enabled} onCheckedChange={setEnabled} aria-label="启用出口" />
          </div>
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose} disabled={pending}>
            取消
          </Button>
          <Button onClick={() => save()} disabled={pending}>
            {pending ? "保存中…" : "保存"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function BindingDialog({
  open,
  binding,
  providers,
  pools,
  profiles,
  onClose,
  onSave,
}: {
  open: boolean;
  binding: EgressBinding | null;
  providers: string[];
  pools: EgressPool[];
  profiles: EgressProfile[];
  onClose: () => void;
  onSave: (original: EgressBinding | null, next: EgressBinding) => Promise<void>;
}) {
  const [provider, setProvider] = useState("");
  const [poolId, setPoolId] = useState("all");
  const [egressId, setEgressId] = useState("");
  const [pending, setPending] = useState(false);

  useEffect(() => {
    if (!open) return;
    setProvider(binding?.provider ?? providers[0] ?? "trae");
    setPoolId(binding ? (binding.pool_id || "all") : "all");
    setEgressId(binding?.egress_id ?? "");
  }, [open, binding, providers]);

  const providerPools = pools.filter((pool) => pool.provider === provider);

  async function save() {
    if (!provider) {
      toast.error("未选择后端");
      return;
    }
    if (!poolId) {
      toast.error("未选择号池");
      return;
    }
    if (!egressId) {
      toast.error("未选择网络出口");
      return;
    }
    setPending(true);
    try {
      await onSave(binding, {
        provider,
        pool_id: poolId,
        egress_id: egressId,
      });
    } catch {
      // 错误提示已由外部 mutation 处理
    } finally {
      setPending(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={(next) => !next && onClose()}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>{binding ? "编辑出口绑定" : "新增出口绑定"}</DialogTitle>
          <DialogDescription>
            选择后端与号池，绑定后该号池账号的上游请求仅经所选出口。
          </DialogDescription>
        </DialogHeader>
        <div className="flex flex-col gap-3">
          <div className="flex gap-3">
            <div className="flex flex-1 flex-col gap-1">
              <label className="text-xs text-muted">后端</label>
              <Select
                value={provider}
                onValueChange={(value) => {
                  setProvider(value);
                  setPoolId("all");
                }}
              >
                <SelectTrigger aria-label="后端">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {providers.map((id) => (
                    <SelectItem key={id} value={id}>
                      {providerLabel(id)}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <div className="flex flex-1 flex-col gap-1">
              <label className="text-xs text-muted">号池</label>
              <Select value={poolId} onValueChange={setPoolId}>
                <SelectTrigger aria-label="号池">
                  <SelectValue placeholder="选择号池" />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="all">全部账号</SelectItem>
                  <SelectItem value="none">未分组</SelectItem>
                  {providerPools.map((pool) => (
                    <SelectItem key={pool.id} value={pool.id}>
                      {pool.name}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
          </div>
          <p className="text-xs text-muted">
            优先级：具体号池 &gt; 未分组 &gt; 全部账号；具体号池单独绑定后不再套用「全部账号」出口。
          </p>
          <div className="flex flex-col gap-1">
            <label className="text-xs text-muted">网络出口</label>
            <Select value={egressId} onValueChange={setEgressId}>
              <SelectTrigger aria-label="网络出口">
                <SelectValue placeholder="选择网络出口" />
              </SelectTrigger>
              <SelectContent>
                {profiles.length === 0 ? (
                  <SelectItem value="__none__" disabled>
                    请先新增网络出口
                  </SelectItem>
                ) : (
                  profiles.map((profile) => (
                    <SelectItem key={profile.id} value={profile.id}>
                      {profile.name}（{TYPE_LABELS[profile.type] ?? profile.type} {profile.host}:{profile.port}）
                      {profile.enabled ? "" : " · 已停用"}
                    </SelectItem>
                  ))
                )}
              </SelectContent>
            </Select>
          </div>
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose} disabled={pending}>
            取消
          </Button>
          <Button onClick={() => save()} disabled={pending}>
            {pending ? "保存中…" : "保存"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
