import { useEffect, useRef, useState, type ReactNode } from "react";
import {
  ClipboardCopy,
  ExternalLink,
  FileJson,
  FolderInput,
  FolderOutput,
  LoaderCircle,
  LogIn,
} from "lucide-react";
import { toast } from "sonner";
import { apiGet, apiPost, errorMessage, queryString } from "../../lib/api";
import { copyText, formatTime } from "../../lib/format";
import type { AccountPool } from "../../lib/types";
import { PoolPicker } from "../../components/patterns";
import { Button } from "../../components/ui/button";
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "../../components/ui/dialog";
import { Textarea } from "../../components/ui/input";
import { Label } from "../../components/ui/label";

type BuddyLoginStart = {
  state: string;
  auth_url: string;
  status: string;
  expires_at: number;
};

type BuddyLoginPoll = {
  status: string;
  error: string;
};

type BuddyImportItem = {
  ok: boolean;
  nickname: string;
  uid: string;
  refreshed: boolean;
  error: string;
};

type BuddyImportResult = {
  ok: boolean;
  imported: number;
  failed: number;
  items: BuddyImportItem[];
};

// buddy 官方登录：建态 → 用户在官方页面登录 → 只读轮询本地会话
function BuddyLoginPanel({ onDone, poolId }: { onDone: () => void; poolId: string }) {
  const [session, setSession] = useState<BuddyLoginStart | null>(null);
  const [status, setStatus] = useState("");
  const [error, setError] = useState("");
  const [pending, setPending] = useState(false);
  const startedRef = useRef(false);
  const doneRef = useRef(onDone);
  doneRef.current = onDone;

  useEffect(() => {
    if (startedRef.current) return;
    startedRef.current = true;
    setPending(true);
    apiPost<BuddyLoginStart>("/auth/login/start", {
      pool_id: poolId || undefined,
    })
      .then((data) => {
        setSession(data);
        setStatus(data.status);
      })
      .catch((err: unknown) => {
        setError(errorMessage(err, "申请登录会话失败"));
      })
      .finally(() => setPending(false));
  }, []);

  useEffect(() => {
    const state = session?.state;
    if (!state) return undefined;
    let cancelled = false;
    const timer = window.setInterval(() => {
      void apiGet<BuddyLoginPoll>(
        `/auth/login/poll${queryString({ state })}`,
      )
        .then((data) => {
          if (cancelled) return;
          setStatus(data.status);
          if (data.status === "completed") {
            window.clearInterval(timer);
            toast.success("登录成功");
            doneRef.current();
            return;
          }
          if (data.status === "failed" || data.status === "expired") {
            window.clearInterval(timer);
            setError(data.error || (data.status === "expired" ? "登录已超时" : "登录失败"));
          }
        })
        .catch((err: unknown) => {
          if (cancelled) return;
          window.clearInterval(timer);
          setError(errorMessage(err, "读取登录状态失败"));
        });
    }, 2000);
    return () => {
      cancelled = true;
      window.clearInterval(timer);
    };
  }, [session?.state]);

  return (
    <div className="flex flex-col gap-4">
      <p className="text-xs text-muted">
        在官方页面完成登录；本服务只保存官方签发的令牌，不接触账号密码。
      </p>
      {pending ? (
        <p className="flex items-center gap-2 text-13 text-muted">
          <LoaderCircle className="h-4 w-4 animate-spin" />
          正在向官方申请登录会话…
        </p>
      ) : null}
      {session ? (
        <div className="flex flex-col gap-3">
          <p className="break-all rounded-tile border border-border bg-canvas px-3 py-2 text-xs text-muted">
            {session.auth_url}
          </p>
          <div className="flex items-center gap-2">
            <Button
              type="button"
              variant="outline"
              className="flex-1"
              onClick={() => {
                void copyText(session.auth_url).then(() =>
                  toast.success("已复制登录链接"),
                );
              }}
            >
              <ClipboardCopy className="h-4 w-4" />
              复制链接
            </Button>
            <Button
              type="button"
              className="flex-1"
              onClick={() =>
                window.open(session.auth_url, "_blank", "noopener,noreferrer")
              }
            >
              <ExternalLink className="h-4 w-4" />
              打开官方登录页
            </Button>
          </div>
          <p className="text-xs text-muted">
            状态：{status === "pending" ? "等待登录" : status} · 有效期至{" "}
            {formatTime(session.expires_at)}
          </p>
        </div>
      ) : null}
      {error ? <p className="text-xs text-danger">{error}</p> : null}
    </div>
  );
}

// buddy JSON 导入：粘贴或选择凭据 JSON，账号身份以上游返回为准
function BuddyJsonPanel({
  onDone,
  onPartial,
  poolId,
}: {
  onDone: () => void;
  onPartial: () => void;
  poolId?: string;
}) {
  const [text, setText] = useState("");
  const [error, setError] = useState("");
  const [pending, setPending] = useState(false);
  const [items, setItems] = useState<BuddyImportItem[]>([]);
  const fileInputRef = useRef<HTMLInputElement>(null);

  async function pickFile(event: React.ChangeEvent<HTMLInputElement>) {
    const file = event.target.files?.[0];
    event.target.value = "";
    if (!file) return;
    setError("");
    try {
      setText(await file.text());
    } catch (err) {
      setError(errorMessage(err, "读取文件失败"));
    }
  }

  async function submit(event: React.FormEvent) {
    event.preventDefault();
    setError("");
    let payload: unknown;
    try {
      payload = JSON.parse(text);
    } catch {
      setError("内容不是合法的 JSON");
      return;
    }
    setPending(true);
    try {
      const data = await apiPost<BuddyImportResult>(
        `/auth/import${queryString({ pool_id: poolId })}`,
        payload,
      );
      setItems(data.items ?? []);
      if (data.failed > 0) {
        toast.warning(`成功 ${data.imported} 个，失败 ${data.failed} 个`);
        onPartial();
        return;
      }
      toast.success(`已导入 ${data.imported} 个账号`);
      onDone();
    } catch (err) {
      setError(errorMessage(err, "导入失败"));
    } finally {
      setPending(false);
    }
  }

  return (
    <form className="flex flex-col gap-4" onSubmit={submit}>
      <p className="text-xs text-muted">
        粘贴或选择导出的凭据 JSON；账号身份以上游返回为准，文件里的 uid 只用于交叉校验。
      </p>
      <div className="flex flex-col gap-1.5">
        <Label htmlFor="buddy-import-json">凭据 JSON</Label>
        <Textarea
          id="buddy-import-json"
          value={text}
          onChange={(event) => setText(event.target.value)}
          placeholder='{"accounts":[{"access_token":"...","refresh_token":"..."}]}'
          className="min-h-[160px] font-mono text-xs"
        />
      </div>
      <input
        ref={fileInputRef}
        type="file"
        accept=".json,application/json"
        className="hidden"
        onChange={pickFile}
      />
      <Button
        type="button"
        variant="outline"
        onClick={() => fileInputRef.current?.click()}
      >
        <FolderInput className="h-4 w-4" />
        选择 JSON 文件
      </Button>
      {items.length > 0 ? (
        <div className="max-h-[32vh] overflow-y-auto rounded-tile border border-border bg-canvas/40">
          <div className="divide-y divide-border/70">
            {items.map((item, index) => (
              <div
                key={`${item.uid || index}`}
                className="flex flex-col gap-1 px-3 py-2"
              >
                <p className="text-13 text-ink">
                  {item.ok ? "已导入" : "失败"} · {item.nickname || item.uid || "未命名"}
                  {item.refreshed ? " · 已换票" : ""}
                </p>
                {item.error ? (
                  <p className="break-all text-xs text-danger">{item.error}</p>
                ) : null}
              </div>
            ))}
          </div>
        </div>
      ) : null}
      {error ? <p className="text-xs text-danger">{error}</p> : null}
      <Button type="submit" disabled={pending || text.trim() === ""}>
        {pending ? (
          <>
            <LoaderCircle className="h-4 w-4 animate-spin" />
            导入中…
          </>
        ) : (
          "导入 JSON"
        )}
      </Button>
    </form>
  );
}

const MODE_META = {
  login: {
    title: "官方登录",
    description: "在官方页面完成登录，本服务只保存官方签发的令牌。",
  },
  json: {
    title: "JSON 导入",
    description: "粘贴或选择凭据 JSON；账号身份以上游返回为准。",
  },
} as const;

// buddy 账号出入：官方登录、JSON 导入与勾选导出（复用账号导出弹窗）。
export function BuddyAddAccountDialog({
  open,
  onOpenChange,
  onAdded,
  pools,
  poolId,
  onPoolChange,
  onExport,
  exportOpen,
  exportDialog,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onAdded: () => void;
  pools: AccountPool[];
  /** 新账号加入的号池；空字符串表示未分组 */
  poolId: string;
  onPoolChange: (poolId: string) => void;
  onExport?: () => void;
  exportOpen?: boolean;
  exportDialog?: ReactNode;
}) {
  const [mode, setMode] = useState<"login" | "json" | null>(null);

  // 外层弹窗关闭时回到模式选择
  useEffect(() => {
    if (!open) setMode(null);
  }, [open]);

  function finish() {
    setMode(null);
    onAdded();
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        className="max-h-[85vh] max-w-xl overflow-y-auto"
        onPointerDownOutside={(event) => {
          if (exportOpen) event.preventDefault();
        }}
        onEscapeKeyDown={(event) => {
          if (exportOpen) event.preventDefault();
        }}
      >
        <DialogHeader>
          <DialogTitle>账号出入</DialogTitle>
          <DialogDescription>
            支持官方登录、JSON 导入与账号导出。
          </DialogDescription>
        </DialogHeader>
        <div className="flex flex-nowrap gap-1.5 overflow-x-auto">
          <Button className="shrink-0 px-3" onClick={() => setMode("login")}>
            <LogIn className="h-4 w-4" />
            官方登录
          </Button>
          <Button
            className="shrink-0 px-3"
            variant="outline"
            onClick={() => setMode("json")}
          >
            <FileJson className="h-4 w-4" />
            JSON 导入
          </Button>
          <Button
            className="shrink-0 px-3"
            variant="outline"
            onClick={onExport}
          >
            <FolderOutput className="h-4 w-4" />
            账号导出
          </Button>
        </div>
        <DialogFooter>
          <span className="mr-auto text-xs text-muted">新账号加入</span>
          <PoolPicker pools={pools} value={poolId} onChange={onPoolChange} />
          <DialogClose asChild>
            <Button variant="outline">关闭</Button>
          </DialogClose>
        </DialogFooter>
        {/* 嵌套弹窗要渲染在父弹窗内容里面，否则父弹窗会把焦点移动当成点到外面而关闭 */}
        <Dialog open={mode !== null} onOpenChange={(next) => !next && setMode(null)}>
          <DialogContent className="max-h-[85vh] max-w-xl overflow-y-auto">
            <DialogHeader>
              <DialogTitle>{mode ? MODE_META[mode].title : ""}</DialogTitle>
              <DialogDescription>
                {mode ? MODE_META[mode].description : ""}
              </DialogDescription>
            </DialogHeader>
            {mode === "login" ? (
              <BuddyLoginPanel onDone={finish} poolId={poolId} />
            ) : mode === "json" ? (
              <BuddyJsonPanel onDone={finish} onPartial={onAdded} poolId={poolId} />
            ) : null}
          </DialogContent>
        </Dialog>
        {exportDialog}
      </DialogContent>
    </Dialog>
  );
}
