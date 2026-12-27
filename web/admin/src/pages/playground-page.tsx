import { useEffect, useMemo, useRef, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import {
  ListChecks,
  Play,
  Square,
} from "lucide-react";
import { toast } from "sonner";
import { apiFetch, apiGet, apiPost } from "../lib/api";
import { useProviderFilter } from "../lib/provider-context";
import type { Account, AccountListResponse, ModelListResponse } from "../lib/types";
import { accountDisplayName } from "../lib/format";
import { Badge } from "../components/ui/badge";
import { Button } from "../components/ui/button";
import { PageHeader, SectionCard, StatusBadge as PatternStatusBadge, resolveStatus } from "../components/patterns";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "../components/ui/select";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "../components/ui/table";

type TestKey = "chat" | "tool" | "one_m";
type JobStatus = "pending" | "running" | "pass" | "fail";
type TestJob = {
  id: string;
  account: Account;
  test: TestKey;
  status: JobStatus;
  latency_ms: number;
  content: string;
  tool_calls: unknown[];
  error: string;
};

const TESTS: Array<{ key: TestKey; label: string; hint: string }> = [
  { key: "chat", label: "基础对话", hint: "发送固定短消息，检查文本回复" },
  { key: "tool", label: "工具调用", hint: "注入无参测试工具，检查是否产生 tool_call" },
  { key: "one_m", label: "1M 上下文", hint: "检查是否支持 1M 配置" },
];

const TEST_PROMPTS: Record<TestKey, string> = {
  chat: "请只回复 OK。",
  tool: "请调用 get_current_time 工具，然后根据工具结果告诉我当前时间。",
  one_m: "请只回复 OK。",
};

function StatusBadge({ status }: { status: JobStatus }) {
  if (status === "pass") {
    return <PatternStatusBadge label="通过" tone="success" />;
  }
  if (status === "fail") {
    return <PatternStatusBadge label="失败" tone="danger" />;
  }
  if (status === "running") {
    return <PatternStatusBadge label="测试中" tone="warning" busy />;
  }
  return <PatternStatusBadge label="待测试" tone="muted" />;
}

async function runOne(
  account: Account,
  test: TestKey,
  model: string,
  signal: AbortSignal,
  provider: string,
): Promise<{
  content: string;
  tool_calls: unknown[];
  latency_ms: number;
  first_ms: number;
}> {
  // XHX 后端没有流式测试台接口，直接调它自带的账号测试（发一条最多 8 tokens 的 ping）。
  if (provider === "xhx") {
    const started = performance.now();
    const data = await apiPost<{
      ok?: boolean;
      model?: string;
      reply?: string;
      latency_ms?: number;
      error?: string;
    }>(
      `/accounts/${encodeURIComponent(account.id)}/test`,
      { model },
      { signal },
    );
    if (!data?.ok) {
      throw new Error(data?.error || "测试失败");
    }
    return {
      content: data.reply || "",
      tool_calls: [],
      latency_ms: data.latency_ms ?? Math.round(performance.now() - started),
      first_ms: 0,
    };
  }
  const started = performance.now();
  let firstMs = 0;
  const response = await apiFetch("/playground/chat", {
    method: "POST",
    signal,
    headers: {
      "Content-Type": "application/json",
      Accept: "text/event-stream",
    },
    body: JSON.stringify({
      model,
      message: TEST_PROMPTS[test],
      account_id: account.id,
      one_m: test === "one_m",
      reasoning_effort: "",
      stream: true,
      probe: test === "tool",
    }),
  });
  if (!response.ok) {
    const data = await response.json().catch(() => null);
    throw new Error(
      data?.detail ||
        data?.error?.message ||
        `请求失败（HTTP ${response.status}）`,
    );
  }
  if (!response.body) throw new Error("响应无数据流");

  const reader = response.body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";
  let content = "";
  const calls: Record<number, { name?: string; arguments?: string }> = {};
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      buffer += decoder.decode(value, { stream: true });
      const lines = buffer.split("\n");
      buffer = lines.pop() ?? "";
      for (const raw of lines) {
        const line = raw.trim();
        if (!line.startsWith("data:")) continue;
        const payload = line.slice(5).trim();
        if (!payload || payload === "[DONE]") continue;
        let event: unknown;
        try {
          event = JSON.parse(payload);
        } catch {
          continue;
        }
        if (!event || typeof event !== "object") continue;
        const data = event as Record<string, unknown>;
        if (data.type === "text" && typeof data.text === "string") {
          if (!firstMs) firstMs = Math.round(performance.now() - started);
          content += data.text;
        } else if (data.type === "tool_call") {
          if (!firstMs) firstMs = Math.round(performance.now() - started);
          const index = Number(data.index ?? 0);
          const current = calls[index] ?? {};
          if (typeof data.name === "string") current.name = data.name;
          if (typeof data.arguments === "string") {
            current.arguments = data.arguments;
          }
          calls[index] = current;
        } else if (data.type === "error") {
          throw new Error(String(data.message || "上游返回错误"));
        } else if (data.type === "result" && data.result) {
          const result = data.result as Record<string, unknown>;
          if (!content && typeof result.content === "string") {
            content = result.content;
          }
          // 原生通道的汇总结果也带 tool_calls，合并进来避免只依赖增量事件
          if (Array.isArray(result.tool_calls)) {
            result.tool_calls.forEach((item, index) => {
              if (!item || typeof item !== "object") return;
              const call = item as Record<string, unknown>;
              const current = calls[index] ?? {};
              if (typeof call.name === "string" && call.name) current.name = call.name;
              if (typeof call.arguments === "string") {
                current.arguments = call.arguments;
              }
              calls[index] = current;
            });
          }
        }
      }
    }
  } finally {
    reader.releaseLock();
  }
  return {
    content,
    tool_calls: Object.values(calls),
    latency_ms: Math.round(performance.now() - started),
    first_ms: firstMs,
  };
}

export function PlaygroundPage() {
  return <TraePlaygroundPage />;
}

function TraePlaygroundPage() {
  const { provider } = useProviderFilter();
  const isXhx = provider === "xhx";
  // Xhx 测试台只做账号 ping 探测；Trae 与 Buddy 支持对话、工具与 1M。
  const chatOnly = isXhx;
  const availableTests = useMemo(
    () => (chatOnly ? TESTS.filter((item) => item.key === "chat") : TESTS),
    [chatOnly],
  );
  const [selectedIds, setSelectedIds] = useState<string[]>([]);
  const [model, setModel] = useState("");
  const [tests, setTests] = useState<Record<TestKey, boolean>>({
    chat: true,
    tool: true,
    one_m: true,
  });
  const [accountSearch, setAccountSearch] = useState("");
  const [jobs, setJobs] = useState<TestJob[]>([]);
  const [running, setRunning] = useState(false);
  const abortRef = useRef<AbortController | null>(null);
  const initializedProvider = useRef("");

  const accountsQuery = useQuery({
    queryKey: ["admin", "accounts"],
    queryFn: () => apiGet<AccountListResponse>("/accounts"),
    refetchInterval: 30_000,
  });
  const modelsQuery = useQuery({
    queryKey: ["admin", "models"],
    queryFn: () => apiGet<ModelListResponse>("/models"),
  });
  const accounts = accountsQuery.data?.accounts ?? [];
  const models = modelsQuery.data?.models ?? [];

  useEffect(() => {
    if (accounts.length === 0) return;
    if (initializedProvider.current === provider) return;
    initializedProvider.current = provider;
    setSelectedIds(accounts.map((account) => account.id));
    setJobs([]);
  }, [accounts, provider]);

  useEffect(() => {
    if (models.length === 0) return;
    if (model && models.some((item) => item.id === model)) return;
    setModel(models[0].id);
  }, [model, models]);

  // 卸载时中止正在进行的流式请求，避免后台继续读流
  useEffect(() => () => abortRef.current?.abort(), []);

  const visibleAccounts = useMemo(() => {
    const query = accountSearch.trim().toLowerCase();
    if (!query) return accounts;
    return accounts.filter((account) =>
      `${accountDisplayName(account)} ${account.id} ${account.status}`
        .toLowerCase()
        .includes(query),
    );
  }, [accounts, accountSearch]);

  const selectedAccountIds = useMemo(() => new Set(selectedIds), [selectedIds]);
  const selectedAccounts = useMemo(
    () => accounts.filter((account) => selectedAccountIds.has(account.id)),
    [accounts, selectedAccountIds],
  );
  const selectedTests = useMemo(
    () => availableTests.filter((item) => tests[item.key]).map((item) => item.key),
    [availableTests, tests],
  );
  const summary = useMemo(() => {
    const passed = jobs.filter((job) => job.status === "pass").length;
    const failed = jobs.filter((job) => job.status === "fail").length;
    return { total: jobs.length, passed, failed };
  }, [jobs]);

  function toggleAccount(id: string) {
    setSelectedIds((current) =>
      current.includes(id)
        ? current.filter((item) => item !== id)
        : [...current, id],
    );
  }

  function toggleAll() {
    setSelectedIds((current) =>
      current.length === accounts.length
        ? []
        : accounts.map((account) => account.id),
    );
  }

  async function start() {
    if (!model) {
      toast.error("未选择模型");
      return;
    }
    if (!selectedAccounts.length) {
      toast.error("未选择账号");
      return;
    }
    if (!selectedTests.length) {
      toast.error("未选择测试项");
      return;
    }
    const initial: TestJob[] = [];
    for (const account of selectedAccounts) {
      for (const test of selectedTests) {
        initial.push({
          id: `${account.id}:${test}`,
          account,
          test,
          status: "pending",
          latency_ms: 0,
          content: "",
          tool_calls: [],
          error: "",
        });
      }
    }
    setJobs(initial);
    setRunning(true);
    const controller = new AbortController();
    abortRef.current = controller;
    let cursor = 0;
    const worker = async () => {
      while (cursor < initial.length) {
        const index = cursor++;
        const job = initial[index];
        if (controller.signal.aborted) return;
        setJobs((current) =>
          current.map((item) =>
            item.id === job.id ? { ...item, status: "running" } : item,
          ),
        );
        try {
          const result = await runOne(
            job.account,
            job.test,
            model,
            controller.signal,
            provider,
          );
          const passed =
            job.test === "tool"
              ? result.tool_calls.length > 0
              : result.content.trim().length > 0;
          const error = passed
            ? ""
            : job.test === "tool"
              ? "未触发 tool_call"
              : "没有返回文本内容";
          setJobs((current) =>
            current.map((item) =>
              item.id === job.id
                ? {
                    ...item,
                    status: passed ? "pass" : "fail",
                    latency_ms: result.latency_ms,
                    content: result.content,
                    tool_calls: result.tool_calls,
                    error,
                  }
                : item,
            ),
          );
        } catch (error) {
          const message =
            error instanceof Error && error.name === "AbortError"
              ? "已停止"
              : error instanceof Error
                ? error.message
                : "请求失败";
          // 失败原因直接显示上游原文，不做中文归因改写
          setJobs((current) =>
            current.map((item) =>
              item.id === job.id
                ? {
                    ...item,
                    status: "fail",
                    error: message,
                  }
                : item,
            ),
          );
        }
      }
    };
    try {
      await Promise.all(
        Array.from({ length: Math.min(3, initial.length) }, () => worker()),
      );
    } finally {
      setRunning(false);
      abortRef.current = null;
    }
  }

  function stop() {
    abortRef.current?.abort();
    setJobs((current) =>
      current.map((item) =>
        item.status === "pending" || item.status === "running"
          ? { ...item, status: "fail", error: "已停止" }
          : item,
      ),
    );
  }

  return (
    <>
      <PageHeader
        title="测试台"
        description={
          isXhx
            ? "Xhx 测试台仅做连通性探测（ping）：用所选账号向 Xhx 上游发送极短测试消息（最多 8 tokens），验证可用性；不经网关，不换号"
            : "用所选账号直接请求上游，验证对话、工具与 1M 可用性；不经网关，不换号"
        }
        actions={
          running ? (
            <Button variant="outline" onClick={stop}>
              <Square className="h-4 w-4" />
              停止
            </Button>
          ) : (
            <Button onClick={start} disabled={!model || !selectedAccounts.length}>
              <Play className="h-4 w-4" />
              开始测试
            </Button>
          )
        }
      />

      {isXhx ? (
        <div className="mb-4 rounded-tile border border-border bg-canvas px-3 py-2.5 text-xs text-muted">
          Xhx 测试台仅做连通性探测（ping），不提供流式对话、工具调用或 1M 上下文测试。
        </div>
      ) : null}

      {/* 两栏都固定 600px 的内容高度，超出在各自卡片内滚动，页面不会被撑长 */}
      <div className="grid items-start gap-4 lg:grid-cols-[420px_minmax(0,1fr)]">
        <SectionCard
          contentClassName="thin-scroll lg:h-[600px] lg:overflow-y-auto"
          title="测试范围"
          description="选择账号、模型和测试项"
        >
          <div className="flex flex-col gap-4">
            <div className="grid gap-3">
              <div className="flex flex-col gap-1.5">
                <Label>模型</Label>
                <Select value={model} onValueChange={setModel}>
                  <SelectTrigger>
                    <SelectValue placeholder="选择模型" />
                  </SelectTrigger>
                  <SelectContent>
                    {models.map((item) => (
                      <SelectItem key={item.id} value={item.id}>
                        {item.id}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
            </div>

            <div className="flex flex-col gap-2">
              <div className="flex items-center justify-between">
                <Label>测试项</Label>
                <span className="text-xs text-muted">
                  已选 {selectedTests.length} 项
                </span>
              </div>
              {availableTests.map((item) => (
                <label
                  key={item.key}
                  className="flex cursor-pointer items-start gap-2 rounded-tile border border-border bg-canvas px-3 py-2"
                >
                  <input
                    type="checkbox"
                    className="mt-0.5 accent-accent"
                    checked={tests[item.key]}
                    onChange={(event) =>
                      setTests((current) => ({
                        ...current,
                        [item.key]: event.target.checked,
                      }))
                    }
                  />
                  <span>
                    <span className="block text-13 text-ink">{item.label}</span>
                    <span className="block text-xs text-muted">{item.hint}</span>
                  </span>
                </label>
              ))}
            </div>

            <div className="flex flex-col gap-2">
              <div className="flex items-center justify-between">
                <Label>账号</Label>
                <div className="flex items-center gap-2 text-xs text-muted">
                  <span>
                    已选 {selectedIds.length}/{accounts.length}
                  </span>
                  <button
                    type="button"
                    className="underline-offset-2 hover:underline"
                    onClick={toggleAll}
                  >
                    {selectedIds.length === accounts.length ? "清空" : "全选"}
                  </button>
                </div>
              </div>
              <Input
                value={accountSearch}
                onChange={(event) => setAccountSearch(event.target.value)}
                placeholder="搜索账号名称或 UID"
                aria-label="搜索账号"
              />
              <div className="thin-scroll min-h-[180px] max-h-72 overflow-y-auto rounded-tile border border-border lg:min-h-0 lg:max-h-none lg:flex-1">
                {visibleAccounts.map((account) => (
                  <label
                    key={account.id}
                    className="flex cursor-pointer items-center gap-2 border-b border-border px-3 py-2 last:border-b-0 hover:bg-canvas"
                  >
                    <input
                      type="checkbox"
                      className="accent-accent"
                      checked={selectedAccountIds.has(account.id)}
                      onChange={() => toggleAccount(account.id)}
                    />
                    <span className="min-w-0 flex-1 truncate text-13 text-ink">
                      {accountDisplayName(account)}
                    </span>
                    <Badge
                      variant={account.status === "active" ? "success" : "muted"}
                    >
                      {resolveStatus(account.status, "account").label}
                    </Badge>
                  </label>
                ))}
                {visibleAccounts.length === 0 ? (
                  <p className="p-3 text-xs text-muted">没有匹配的账号</p>
                ) : null}
              </div>
            </div>
          </div>
        </SectionCard>

        <SectionCard
          contentClassName="flex flex-col lg:h-[600px]"
          title="测试结果"
          description={
            jobs.length
              ? `共 ${summary.total} 项 · 通过 ${summary.passed} · 失败 ${summary.failed}`
              : "选择账号与测试项后开始测试"
          }
        >
          {jobs.length === 0 ? (
            <div className="flex h-full min-h-[160px] flex-1 flex-col items-center justify-center gap-2 rounded-tile border border-dashed border-border text-13 text-muted">
              <ListChecks className="h-6 w-6" />
              暂无测试结果
            </div>
          ) : (
            /* 与左栏同为 600px 固定高度，结果在框内滚动；
               高度交给 Table 自带的滚动容器，表头才能粘在框顶 */
            <div className="thin-scroll min-h-0 flex-1 overflow-hidden rounded-tile border border-border [&>div]:h-full [&>div]:overflow-auto">
              <Table className="table-sticky">
                <TableHeader>
                  <TableRow>
                    <TableHead className="text-center">账号</TableHead>
                    <TableHead className="text-center">测试项</TableHead>
                    <TableHead className="text-center">状态</TableHead>
                    <TableHead className="text-center">耗时</TableHead>
                    <TableHead className="text-center">结果</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {jobs.map((job) => (
                    <TableRow key={job.id}>
                      <TableCell className="max-w-40 truncate text-center">
                        {accountDisplayName(job.account)}
                      </TableCell>
                      <TableCell className="text-center">
                        {TESTS.find((item) => item.key === job.test)?.label}
                      </TableCell>
                      <TableCell className="text-center">
                        <StatusBadge status={job.status} />
                      </TableCell>
                      <TableCell className="text-center font-mono text-xs text-muted">
                        {job.latency_ms ? `${job.latency_ms} ms` : "—"}
                      </TableCell>
                      <TableCell className="max-w-[360px] text-center">
                        {job.error ? (
                          <span className="break-all text-xs text-danger">
                            {job.error}
                          </span>
                        ) : job.test === "tool" && job.tool_calls.length ? (
                          <span className="text-xs text-muted">
                            {job.tool_calls.length} 个 tool_call
                          </span>
                        ) : job.content ? (
                          <span className="line-clamp-2 break-all text-xs text-muted">
                            {job.content}
                          </span>
                        ) : (
                          <span className="text-xs text-muted">—</span>
                        )}
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </div>
          )}
        </SectionCard>
      </div>
    </>
  );
}
