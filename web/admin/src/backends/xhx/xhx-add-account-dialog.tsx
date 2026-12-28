import {
  useEffect,
  useId,
  useRef,
  useState,
  type ChangeEvent,
  type FormEvent,
  type ReactNode,
} from "react";
import {
  FileJson,
  FolderInput,
  FolderOutput,
  KeyRound,
  LoaderCircle,
  MessageSquare,
  QrCode,
} from "lucide-react";
import { toast } from "sonner";
import { ApiError, apiDelete, apiGet, apiPost, errorMessage, queryString } from "../../lib/api";
import type { AccountPool } from "../../lib/types";
import { PoolPicker } from "../../components/patterns";
import {
  ALIYUN_CAPTCHA_PREFIX,
  ALIYUN_CAPTCHA_SCENE,
  loadAliyunCaptcha,
} from "./xhx-captcha";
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
import { Input, Textarea } from "../../components/ui/input";
import { Label } from "../../components/ui/label";
import { Switch } from "../../components/ui/switch";

type Mode = "password" | "sms" | "qr" | "import";

type QrCodeLib = ((typeNumber: number, errorCorrectionLevel: string) => {
  addData(data: string): void;
  make(): void;
  getModuleCount(): number;
  isDark(row: number, col: number): boolean;
}) & {
  stringToBytesFuncs?: Record<string, (data: string) => number[]>;
  stringToBytes?: (data: string) => number[];
};

declare global {
  interface Window {
    qrcode?: QrCodeLib;
  }
}

let qrLibTask: Promise<QrCodeLib | null> | null = null;

function loadQrLib(): Promise<QrCodeLib | null> {
  if (typeof window.qrcode === "function") return Promise.resolve(window.qrcode);
  if (qrLibTask) return qrLibTask;
  const src = `${import.meta.env.BASE_URL}vendor/qrcode.js?v=1`;
  qrLibTask = new Promise((resolve) => {
    const script = document.createElement("script");
    script.src = src;
    script.async = true;
    script.onload = () => {
      const lib = typeof window.qrcode === "function" ? window.qrcode : null;
      if (!lib) qrLibTask = null;
      resolve(lib);
    };
    script.onerror = () => {
      qrLibTask = null;
      resolve(null);
    };
    document.head.appendChild(script);
  });
  return qrLibTask;
}

function buildQrPath(lib: QrCodeLib, url: string): { size: number; d: string } | null {
  try {
    if (lib.stringToBytesFuncs?.["UTF-8"]) {
      lib.stringToBytes = lib.stringToBytesFuncs["UTF-8"];
    }
    const qr = lib(0, "M");
    qr.addData(url);
    qr.make();
    const count = qr.getModuleCount();
    const margin = 4;
    let d = "";
    for (let r = 0; r < count; r += 1) {
      for (let c = 0; c < count; c += 1) {
        if (qr.isDark(r, c)) d += `M${c + margin} ${r + margin}h1v1h-1z`;
      }
    }
    return { size: count + margin * 2, d };
  } catch {
    return null;
  }
}

const MODE_META: Record<Mode, { title: string; description: string }> = {
  password: {
    title: "密码登录",
    description: "使用小浣熊账号手机号与密码登录。",
  },
  sms: {
    title: "短信登录",
    description: "获取短信验证码并登录。",
  },
  qr: {
    title: "微信扫码",
    description: "使用微信扫码登录小浣熊账号。",
  },
  import: {
    title: "导入账号",
    description:
      "粘贴小浣熊账号 JSON / access_token / 授权回跳链接，或选择一个或多个 JSON 文件导入。",
  },
};

export function XhxAddAccountDialog({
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
  onExport: () => void;
  exportOpen: boolean;
  exportDialog?: ReactNode;
}) {
  const [mode, setMode] = useState<Mode | null>(null);

  useEffect(() => {
    if (!open) setMode(null);
  }, [open]);

  function finish() {
    setMode(null);
    onAdded();
    onOpenChange(false);
  }

  const secondary = mode ? MODE_META[mode] : null;

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        className="max-w-xl"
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
            选择一种方式登录、导入或导出账号。
          </DialogDescription>
        </DialogHeader>
        <div className="flex flex-nowrap gap-1.5 overflow-x-auto">
          <Button className="shrink-0 px-3" variant="outline" onClick={() => setMode("password")}>
            <KeyRound className="h-4 w-4" />
            密码登录
          </Button>
          <Button className="shrink-0 px-3" variant="outline" onClick={() => setMode("sms")}>
            <MessageSquare className="h-4 w-4" />
            短信登录
          </Button>
          <Button className="shrink-0 px-3" variant="outline" onClick={() => setMode("qr")}>
            <QrCode className="h-4 w-4" />
            微信扫码
          </Button>
          <Button className="shrink-0 px-3" variant="outline" onClick={() => setMode("import")}>
            <FileJson className="h-4 w-4" />
            JSON 导入
          </Button>
          <Button className="shrink-0 px-3" variant="outline" onClick={onExport}>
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
        <Dialog
          open={mode !== null}
          onOpenChange={(next) => {
            if (!next) setMode(null);
          }}
        >
          <DialogContent className="max-h-[85vh] max-w-xl overflow-y-auto">
            <DialogHeader>
              <DialogTitle>{secondary?.title ?? ""}</DialogTitle>
              <DialogDescription>{secondary?.description ?? ""}</DialogDescription>
            </DialogHeader>
            {mode === "password" ? (
              <PasswordPanel onDone={finish} poolId={poolId} />
            ) : mode === "sms" ? (
              <SmsPanel onDone={finish} poolId={poolId} />
            ) : mode === "qr" ? (
              <QrPanel onDone={finish} poolId={poolId} />
            ) : mode === "import" ? (
              <ImportPanel onDone={finish} poolId={poolId} />
            ) : null}
          </DialogContent>
        </Dialog>
        {exportDialog}
      </DialogContent>
    </Dialog>
  );
}

function PasswordPanel({ onDone, poolId }: { onDone: () => void; poolId: string }) {
  const [phone, setPhone] = useState("");
  const [password, setPassword] = useState("");
  const [nation, setNation] = useState("86");
  const [remember, setRemember] = useState(false);
  const [pending, setPending] = useState(false);

  async function submit(event: FormEvent) {
    event.preventDefault();
    if (!phone.trim() || !password) {
      toast.error("请填写手机号和密码");
      return;
    }
    setPending(true);
    try {
      await apiPost("/login/password", {
        phone: phone.trim(),
        password,
        nation_code: nation.trim() || "86",
        remember,
        pool_id: poolId || undefined,
      });
      toast.success("已加入号池");
      onDone();
    } catch (error) {
      toast.error(errorMessage(error, "登录失败"));
    } finally {
      setPending(false);
    }
  }

  return (
    <form className="flex flex-col gap-3" onSubmit={submit}>
      <div className="flex flex-col gap-1.5">
        <Label htmlFor="xhx-login-phone">手机号</Label>
        <Input
          id="xhx-login-phone"
          value={phone}
          onChange={(event) => setPhone(event.target.value)}
          placeholder="手机号"
          autoComplete="off"
        />
        <p className="text-xs text-muted">小浣熊账号绑定的手机号</p>
      </div>
      <div className="flex flex-col gap-1.5">
        <Label htmlFor="xhx-login-password">密码</Label>
        <Input
          id="xhx-login-password"
          type="password"
          value={password}
          onChange={(event) => setPassword(event.target.value)}
          placeholder="登录密码"
          autoComplete="new-password"
        />
      </div>
      <div className="flex flex-col gap-1.5">
        <Label htmlFor="xhx-login-nation">国家码</Label>
        <Input
          id="xhx-login-nation"
          value={nation}
          onChange={(event) => setNation(event.target.value)}
          placeholder="86"
          className="w-28"
          autoComplete="off"
        />
      </div>
      <div className="flex items-center justify-between gap-3 rounded-tile border border-border bg-canvas px-3 py-2">
        <div>
          <p className="text-13 text-ink">保存密码</p>
          <p className="text-xs text-muted">仅勾选时保存；票据到期后自动重登。</p>
        </div>
        <Switch
          checked={remember}
          onCheckedChange={setRemember}
          aria-label="保存密码"
        />
      </div>
      <Button type="submit" disabled={pending}>
        {pending ? (
          <>
            <LoaderCircle className="h-4 w-4 animate-spin" />
            登录中…
          </>
        ) : (
          "登录并加入号池"
        )}
      </Button>
    </form>
  );
}

function SmsPanel({ onDone, poolId }: { onDone: () => void; poolId: string }) {
  const [phone, setPhone] = useState("");
  const [nation, setNation] = useState("86");
  const [code, setCode] = useState("");
  const [captcha, setCaptcha] = useState("");
  const [note, setNote] = useState("");
  const [logging, setLogging] = useState(false);
  const [manualOpen, setManualOpen] = useState(false);
  const phoneRef = useRef(phone);
  phoneRef.current = phone;
  const nationRef = useRef(nation);
  nationRef.current = nation;
  const sendRef = useRef<(captchaParam: string) => Promise<boolean>>(async () => false);
  const aliveRef = useRef(true);
  const initedRef = useRef(false);
  const rawId = useId();
  const safeId = rawId.replace(/[^a-zA-Z0-9_-]/g, "");
  const captchaElementId = `${safeId}-captcha`;
  const sendButtonId = `${safeId}-send`;

  async function sendSms(captchaParam: string): Promise<boolean> {
    const targetPhone = phoneRef.current.trim();
    const targetNation = nationRef.current.trim() || "86";
    if (!targetPhone || !captchaParam) {
      toast.error("请填写手机号和 captcha_param");
      return false;
    }
    try {
      const result = await apiPost<{ ok?: boolean; result?: Record<string, unknown> }>(
        "/login/sms/send",
        {
          phone: targetPhone,
          nation_code: targetNation,
          captcha_param: captchaParam,
        },
      );
      if (result?.ok) {
        setNote("验证码已发送，请查收填写。");
        toast.success("验证码已发送");
        return true;
      }
      setNote("发送未成功：" + JSON.stringify(result?.result ?? result ?? {}));
      return false;
    } catch (error) {
      setNote(errorMessage(error, "发送失败"));
      toast.error(errorMessage(error, "发送失败"));
      return false;
    }
  }
  sendRef.current = sendSms;

  useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
    };
  }, []);

  useEffect(() => {
    if (initedRef.current) return;
    initedRef.current = true;
    void loadAliyunCaptcha().then((ok) => {
      if (!aliveRef.current) return;
      if (!ok) {
        setManualOpen(true);
        setNote("滑块加载失败，请展开下方手动填入 captcha_param。");
        return;
      }
      try {
        window.AliyunCaptchaConfig = { region: "cn", prefix: ALIYUN_CAPTCHA_PREFIX };
        window.initAliyunCaptcha?.({
          SceneId: ALIYUN_CAPTCHA_SCENE,
          prefix: ALIYUN_CAPTCHA_PREFIX,
          mode: "popup",
          element: `#${captchaElementId}`,
          button: `#${sendButtonId}`,
          language: "cn",
          slideStyle: { width: 360, height: 40 },
          captchaVerifyCallback: (captchaVerifyParam) => {
            if (!phoneRef.current.trim()) {
              toast.error("请先填写手机号");
              return { captchaResult: true, bizResult: false };
            }
            return sendRef.current(String(captchaVerifyParam || "")).then((sent) => ({
              captchaResult: true,
              bizResult: sent,
            }));
          },
          onBizResultCallback: () => {},
          getInstance: () => {},
        });
      } catch {
        setManualOpen(true);
        setNote("滑块初始化失败，请使用下方手动粘贴。");
      }
    });
  }, [captchaElementId, sendButtonId]);

  async function login(event: FormEvent) {
    event.preventDefault();
    const targetPhone = phone.trim();
    const smsCode = code.trim();
    if (!targetPhone || !smsCode) {
      toast.error("请填写手机号和验证码");
      return;
    }
    setLogging(true);
    try {
      await apiPost("/login/sms", {
        phone: targetPhone,
        nation_code: nation.trim() || "86",
        code: smsCode,
        pool_id: poolId || undefined,
      });
      toast.success("已加入号池");
      onDone();
    } catch (error) {
      toast.error(errorMessage(error, "登录失败"));
    } finally {
      setLogging(false);
    }
  }

  return (
    <form className="flex flex-col gap-3" onSubmit={login}>
      <div className="flex flex-col gap-1.5">
        <Label htmlFor="xhx-sms-phone">手机号</Label>
        <Input
          id="xhx-sms-phone"
          value={phone}
          onChange={(event) => setPhone(event.target.value)}
          placeholder="手机号"
          autoComplete="off"
        />
      </div>
      <div className="flex flex-col gap-1.5">
        <Label htmlFor="xhx-sms-nation">国家码</Label>
        <Input
          id="xhx-sms-nation"
          value={nation}
          onChange={(event) => setNation(event.target.value)}
          placeholder="86"
          className="w-28"
          autoComplete="off"
        />
      </div>
      <div className="flex flex-col gap-1.5">
        <Label htmlFor="xhx-sms-code">短信验证码</Label>
        <Input
          id="xhx-sms-code"
          value={code}
          onChange={(event) => setCode(event.target.value)}
          placeholder="短信验证码"
          autoComplete="one-time-code"
        />
      </div>
      <p className="text-xs text-muted">
        点「发送验证码」会弹出阿里云滑块，滑过后自动发短信；滑块加载失败时展开下方备用入口。
      </p>
      <div className="flex items-center gap-2">
        <Button id={sendButtonId} type="button" variant="outline">
          发送验证码
        </Button>
        {note ? <span className="min-w-0 flex-1 text-xs text-muted">{note}</span> : null}
      </div>
      <details
        open={manualOpen}
        onToggle={(event) => {
          const next = (event.currentTarget as HTMLDetailsElement).open;
          if (next !== manualOpen) setManualOpen(next);
        }}
        className="rounded-tile border border-border bg-canvas px-3 py-2"
      >
        <summary className="cursor-pointer text-13 text-ink">
          滑块加载失败？手动填 captcha_param
        </summary>
        <div className="mt-2 flex flex-col gap-2">
          <p className="text-xs text-muted">
            打开小浣熊网页版登录页，按 F12 → Network，在 send_sms 请求体里复制 captcha_param。
          </p>
          <Textarea
            rows={2}
            value={captcha}
            onChange={(event) => setCaptcha(event.target.value)}
            placeholder="在此粘贴 captcha_param，原文不会显示"
          />
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => void sendSms(captcha.trim())}
          >
            用粘贴的票据发送
          </Button>
        </div>
      </details>
      <Button type="submit" disabled={logging}>
        {logging ? (
          <>
            <LoaderCircle className="h-4 w-4 animate-spin" />
            登录中…
          </>
        ) : (
          "用验证码登录"
        )}
      </Button>
      <div id={captchaElementId} />
    </form>
  );
}

type QrSession = {
  code: string;
  url: string;
  expiresAt: number;
  pollTimer: number;
  tickTimer: number;
  polling: boolean;
};

function QrPanel({ onDone, poolId }: { onDone: () => void; poolId: string }) {
  const [active, setActive] = useState(false);
  const [busy, setBusy] = useState(false);
  const [status, setStatus] = useState("点击「生成二维码」开始。");
  const [countdown, setCountdown] = useState("");
  const [urlText, setUrlText] = useState("");
  const [qr, setQr] = useState<{ size: number; d: string } | null>(null);
  const sessionRef = useRef<QrSession | null>(null);

  function stopTimers(session: QrSession | null) {
    if (!session) return;
    window.clearInterval(session.pollTimer);
    window.clearInterval(session.tickTimer);
    session.pollTimer = 0;
    session.tickTimer = 0;
  }

  function expireSession(message: string) {
    const session = sessionRef.current;
    stopTimers(session);
    sessionRef.current = null;
    setActive(false);
    setCountdown("");
    setStatus(message);
  }

  function tickQr() {
    const session = sessionRef.current;
    if (!session) return;
    const left = Math.max(0, Math.round((session.expiresAt - Date.now()) / 1000));
    const mm = String(Math.floor(left / 60)).padStart(2, "0");
    const ss = String(left % 60).padStart(2, "0");
    setCountdown(`有效期剩余 ${mm}:${ss}`);
    if (left <= 0) expireSession("二维码已过期，请重新生成。");
  }

  async function pollQr() {
    const session = sessionRef.current;
    if (!session || session.polling) return;
    const code = session.code;
    session.polling = true;
    try {
      const res = await apiGet<{
        status?: string;
        account?: Record<string, unknown>;
        expired_at?: number;
      }>(`/login/qr/${encodeURIComponent(code)}${queryString({ pool_id: poolId })}`);
      if (sessionRef.current !== session) return;
      const expiredAt = Number(res.expired_at);
      if (Number.isFinite(expiredAt) && expiredAt > 0) {
        session.expiresAt = expiredAt * 1000;
        if (Date.now() >= session.expiresAt) {
          expireSession("二维码已过期，请重新生成。");
          return;
        }
      }
      if (res.status === "success" && res.account) {
        stopTimers(session);
        sessionRef.current = null;
        setActive(false);
        setCountdown("");
        toast.success("已加入号池");
        onDone();
        return;
      }
      if (res.status === "expired" || res.status === "canceled") {
        expireSession(
          res.status === "expired"
            ? "二维码已过期，请重新生成。"
            : "二维码已取消，请重新生成。",
        );
        return;
      }
      if (res.status === "logging") setStatus("已扫码，正在登录…");
      else if (!res.status || res.status === "pending") setStatus("等待微信扫码…");
      else setStatus("上游返回状态：" + String(res.status));
    } catch (error) {
      if (error instanceof ApiError && error.status >= 400 && error.status < 500) {
        expireSession(error.message);
      }
    } finally {
      session.polling = false;
    }
  }

  async function cancelSession(notify: boolean) {
    const session = sessionRef.current;
    stopTimers(session);
    sessionRef.current = null;
    setActive(false);
    if (!session) return;
    try {
      await apiDelete(`/login/qr/${encodeURIComponent(session.code)}`);
      if (notify) toast.success("已取消扫码");
    } catch {
      // 取消失败不阻断本地清理
    }
  }

  async function createQr() {
    if (sessionRef.current) await cancelSession(false);
    setBusy(true);
    setStatus("正在生成二维码…");
    setCountdown("");
    setQr(null);
    setUrlText("");
    try {
      const res = await apiPost<{
        status?: string;
        code: string;
        url: string;
        expires_in?: number;
        poll_interval?: number;
      }>(`/login/qr${queryString({ pool_id: poolId })}`);
      const ttl = Number(res.expires_in) > 0 ? Number(res.expires_in) : 300;
      const interval = Math.max(
        2,
        Number(res.poll_interval) > 0 ? Number(res.poll_interval) : 2,
      );
      const session: QrSession = {
        code: res.code,
        url: res.url,
        expiresAt: Date.now() + ttl * 1000,
        pollTimer: 0,
        tickTimer: 0,
        polling: false,
      };
      sessionRef.current = session;
      setActive(true);
      setUrlText(res.url);
      const lib = await loadQrLib();
      if (sessionRef.current !== session) return;
      const built = lib ? buildQrPath(lib, res.url) : null;
      setQr(built);
      setStatus(
        built
          ? "等待微信扫码…"
          : "二维码库加载失败，请将下方链接手动生成二维码。",
      );
      session.tickTimer = window.setInterval(tickQr, 1000);
      session.pollTimer = window.setInterval(() => {
        void pollQr();
      }, interval * 1000);
      tickQr();
    } catch (error) {
      setStatus(errorMessage(error, "生成二维码失败"));
      toast.error(errorMessage(error, "生成二维码失败"));
    } finally {
      setBusy(false);
    }
  }

  async function handleCancel() {
    await cancelSession(true);
    setQr(null);
    setUrlText("");
    setCountdown("");
    setStatus("已取消，点「生成二维码」重新开始。");
  }

  useEffect(
    () => () => {
      const session = sessionRef.current;
      stopTimers(session);
      sessionRef.current = null;
      if (session) {
        void apiDelete(`/login/qr/${encodeURIComponent(session.code)}`).catch(() => {});
      }
    },
    [],
  );

  return (
    <div className="flex flex-col items-center justify-center gap-4 sm:flex-row">
      <div className="flex h-52 w-52 shrink-0 items-center justify-center rounded-tile border border-border bg-card p-2.5">
        {qr ? (
          <svg
            viewBox={`0 0 ${qr.size} ${qr.size}`}
            className="h-full w-full"
            shapeRendering="crispEdges"
            role="img"
            aria-label="微信登录二维码"
          >
            <rect width={qr.size} height={qr.size} fill="#ffffff" />
            <path d={qr.d} fill="#000000" />
          </svg>
        ) : (
          <QrCode className="h-10 w-10 text-muted/50" aria-hidden />
        )}
      </div>
      <div className="flex min-w-0 flex-1 flex-col items-center gap-2 text-center">
        <p className="text-xs text-muted">
          用微信扫描左侧二维码并确认登录；二维码由前端按后端返回链接生成。
        </p>
        <p className="text-13 text-ink">{status}</p>
        {countdown ? (
          <p className="text-xs tabular-nums text-muted">{countdown}</p>
        ) : null}
        {urlText ? (
          <p className="w-full break-all rounded-chip border border-border bg-canvas px-2 py-1 text-[11px] text-muted">
            {urlText}
          </p>
        ) : null}
        <div className="flex flex-wrap justify-center gap-2">
          <Button type="button" onClick={() => void createQr()} disabled={busy}>
            {busy ? (
              <>
                <LoaderCircle className="h-4 w-4 animate-spin" />
                生成中…
              </>
            ) : active ? (
              "重新生成"
            ) : (
              "生成二维码"
            )}
          </Button>
          <Button
            type="button"
            variant="outline"
            disabled={!active}
            onClick={() => void handleCancel()}
          >
            取消
          </Button>
        </div>
      </div>
    </div>
  );
}

function ImportPanel({ onDone, poolId }: { onDone: () => void; poolId: string }) {
  const [payload, setPayload] = useState("");
  const [pending, setPending] = useState(false);
  const [accounts, setAccounts] = useState<Record<string, unknown>[] | null>(null);
  const [fileName, setFileName] = useState("");
  const [fileError, setFileError] = useState("");
  const [filePending, setFilePending] = useState(false);
  const fileRef = useRef<HTMLInputElement>(null);

  async function submitPayload(event: FormEvent) {
    event.preventDefault();
    const text = payload.trim();
    if (!text) {
      toast.error("请先粘贴要导入的内容");
      return;
    }
    setPending(true);
    try {
      await apiPost("/login/import", { payload: text, pool_id: poolId || undefined });
      setPayload("");
      toast.success("已加入号池");
      onDone();
    } catch (error) {
      toast.error(errorMessage(error, "导入失败"));
    } finally {
      setPending(false);
    }
  }

  async function pickFile(event: ChangeEvent<HTMLInputElement>) {
    const files = Array.from(event.target.files ?? []);
    event.target.value = "";
    setAccounts(null);
    setFileName("");
    setFileError("");
    if (files.length === 0) return;
    const items: Record<string, unknown>[] = [];
    const names: string[] = [];
    const errors: string[] = [];
    for (const file of files) {
      try {
        const parsed: unknown = JSON.parse(await file.text());
        let list: unknown[] | null = null;
        if (Array.isArray(parsed)) {
          list = parsed;
        } else if (parsed && typeof parsed === "object") {
          const obj = parsed as Record<string, unknown>;
          if (Array.isArray(obj.accounts)) {
            list = obj.accounts;
          } else if (
            typeof obj.access_token === "string" ||
            typeof obj.token === "string" ||
            typeof obj.at === "string" ||
            typeof obj.xhx_token === "string"
          ) {
            list = [obj];
          }
        }
        if (!list) {
          errors.push(`${file.name}：JSON 格式不正确`);
          continue;
        }
        if (list.length === 0) {
          errors.push(`${file.name}：JSON 中没有账号`);
          continue;
        }
        const valid = list.filter(
          (item): item is Record<string, unknown> =>
            Boolean(item) && typeof item === "object" && !Array.isArray(item),
        );
        if (valid.length === 0) {
          errors.push(`${file.name}：JSON 中没有可导入的账号对象`);
          continue;
        }
        items.push(...valid);
        names.push(file.name);
      } catch (error) {
        errors.push(
          `${file.name}：JSON 解析失败（${errorMessage(error, "格式错误")}）`,
        );
      }
    }
    if (items.length === 0) {
      setFileError(errors[0] ?? "JSON 中没有可导入的账号");
      return;
    }
    setAccounts(items);
    setFileName(names.length === 1 ? names[0] : `${names.length} 个文件`);
    if (errors.length > 0) {
      setFileError(`部分文件无法导入：${errors.join("；")}`);
    }
  }

  async function submitFile(event: FormEvent) {
    event.preventDefault();
    if (!accounts) {
      toast.error("请先选择 JSON 文件");
      return;
    }
    setFilePending(true);
    try {
      const data = await apiPost<{
        created: number;
        updated: number;
        failed: { index: number; error: string }[];
      }>("/accounts/import/json", { accounts, pool_id: poolId || undefined });
      const failed = data.failed ?? [];
      if (failed.length) {
        toast.warning(
          `新增 ${data.created} 个，更新 ${data.updated} 个，失败 ${failed.length} 个：第 ${failed[0].index} 条 ${failed[0].error}`,
        );
      } else {
        toast.success(`已导入：新增 ${data.created} 个，更新 ${data.updated} 个`);
      }
      if (data.created + data.updated > 0) {
        onDone();
      } else {
        setFileError(`导入失败：${failed[0]?.error ?? "未知错误"}`);
      }
    } catch (error) {
      toast.error(errorMessage(error, "导入失败"));
    } finally {
      setFilePending(false);
    }
  }

  return (
    <div className="flex flex-col gap-4">
      <form className="flex flex-col gap-3" onSubmit={submitPayload}>
        <div className="flex flex-col gap-1.5">
          <Label htmlFor="xhx-import-payload">粘贴导入</Label>
          <Textarea
            id="xhx-import-payload"
            rows={5}
            value={payload}
            onChange={(event) => setPayload(event.target.value)}
            placeholder="粘贴账号 JSON / 裸 access_token / office-raccoon://auth/callback?code=… 整条回跳链接"
          />
          <p className="text-xs text-muted">
            支持小浣熊账号 JSON（含 access_token / at）、裸 access_token 或授权回跳链接。
          </p>
        </div>
        <Button type="submit" disabled={pending}>
          {pending ? (
            <>
              <LoaderCircle className="h-4 w-4 animate-spin" />
              导入中…
            </>
          ) : (
            "导入并加入号池"
          )}
        </Button>
      </form>
      <div className="border-t border-border pt-3">
        <form className="flex flex-col gap-3" onSubmit={submitFile}>
          <div className="flex flex-col gap-1.5">
            <Label>JSON 文件</Label>
            <input
              ref={fileRef}
              type="file"
              accept=".json,application/json"
              multiple
              className="hidden"
              onChange={pickFile}
            />
            <Button
              type="button"
              variant="outline"
              onClick={() => fileRef.current?.click()}
            >
              <FolderInput className="h-4 w-4" />
              {accounts ? "重新选择 JSON 文件" : "选择 JSON 文件"}
            </Button>
            <p className="text-xs text-muted">
              支持单个账号 JSON、账号数组或 accounts 数组，可多选文件；带 password 的账号会保存密码用于续期。
            </p>
          </div>
          {accounts ? (
            <p className="text-xs text-muted">
              已选择 {fileName}：共 {accounts.length} 个账号
            </p>
          ) : null}
          {fileError ? <p className="text-xs text-danger">{fileError}</p> : null}
          <Button type="submit" variant="outline" disabled={filePending || !accounts}>
            {filePending ? (
              <>
                <LoaderCircle className="h-4 w-4 animate-spin" />
                导入中…
              </>
            ) : (
              "导入 JSON 文件"
            )}
          </Button>
        </form>
      </div>
    </div>
  );
}
