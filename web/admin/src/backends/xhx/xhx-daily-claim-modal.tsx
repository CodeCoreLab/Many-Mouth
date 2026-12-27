import { useEffect, useId, useRef, useState } from "react";
import { LoaderCircle } from "lucide-react";
import { apiGet, apiPost, errorMessage, queryString } from "../../lib/api";
import { Button } from "../../components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "../../components/ui/dialog";
import {
  ALIYUN_CAPTCHA_PREFIX,
  ALIYUN_CAPTCHA_SCENE,
  loadAliyunCaptcha,
  type AliyunCaptchaInstance,
} from "./xhx-captcha";

export type DailyClaimStatusItem = {
  uid: string;
  enabled: boolean;
  status: string;
  points: number;
  error?: string;
};

export async function fetchDailyClaimStatus(uid?: string): Promise<Record<string, DailyClaimStatusItem>> {
  const path = `/daily-claim/status${queryString({ uid })}`;
  const res = await apiGet<{ ok: boolean; items?: DailyClaimStatusItem[] }>(path);
  const out: Record<string, DailyClaimStatusItem> = {};
  for (const item of res?.items ?? []) {
    if (item.uid) out[item.uid] = item;
  }
  return out;
}

export type ClaimAccountOutcome = {
  signed: boolean;
  statusText: string;
  detail?: string;
};

type PrepareResponse = {
  ok?: boolean;
  claim_token?: string;
  points?: number;
  status?: string;
  code?: string | number;
  message?: string;
};

type ClaimResponse = {
  ok?: boolean;
  status?: string;
  action?: string;
  code?: string | number;
  message?: string;
  verified?: boolean;
  result?: {
    granted_points?: number;
    available_points?: number;
  };
};

export function DailyClaimCaptchaModal({
  accountName,
  accountUid,
  points,
  index,
  total,
  onFinish,
  onStopQueue,
}: {
  accountName: string;
  accountUid: string;
  points: number;
  index: number;
  total: number;
  onFinish: (outcome: ClaimAccountOutcome) => void;
  onStopQueue: () => void;
}) {
  const rawId = useId().replace(/[^a-zA-Z0-9_-]/g, "");
  const hostId = `${rawId}-captcha`;
  const actionId = `${rawId}-action`;
  const [status, setStatus] = useState("正在准备领取…");
  const [busy, setBusy] = useState(true);
  const [ready, setReady] = useState(false);
  const actionRef = useRef<HTMLButtonElement | null>(null);
  const instanceRef = useRef<AliyunCaptchaInstance | null>(null);
  const tokenRef = useRef("");
  const retryTicketRef = useRef(0);
  const reprepareRef = useRef(0);
  const doneRef = useRef(false);
  const aliveRef = useRef(true);
  const onFinishRef = useRef(onFinish);
  onFinishRef.current = onFinish;
  const multi = total > 1;

  function finishOnce(outcome: ClaimAccountOutcome) {
    if (doneRef.current) return;
    doneRef.current = true;
    aliveRef.current = false;
    onFinishRef.current(outcome);
  }

  useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
      const inst = instanceRef.current;
      if (inst && typeof inst.destroyCaptcha === "function") {
        try {
          inst.destroyCaptcha();
        } catch {
          // 忽略已销毁实例
        }
      }
    };
  }, []);

  async function doPrepare(): Promise<boolean> {
    try {
      const res = await apiPost<PrepareResponse>(
        `/accounts/${encodeURIComponent(accountUid)}/daily-claim-prepare`,
        {},
      );
      if (res?.ok && res.claim_token) {
        tokenRef.current = res.claim_token;
        return true;
      }
      if (res?.status === "already") {
        finishOnce({ signed: true, statusText: "今日已领", detail: "今日积分已领取" });
        return false;
      }
      finishOnce({
        signed: false,
        statusText: "签到失败",
        detail: res?.message || "准备领取失败",
      });
      return false;
    } catch (error) {
      finishOnce({
        signed: false,
        statusText: "签到失败",
        detail: errorMessage(error, "准备领取失败"),
      });
      return false;
    }
  }

  async function submitTicket(param: string): Promise<{ captchaResult: boolean; bizResult: boolean }> {
    if (doneRef.current) return { captchaResult: true, bizResult: true };
    setBusy(true);
    setStatus("验证票据已获取，正在领取…");
    try {
      const res = await apiPost<ClaimResponse>(
        `/accounts/${encodeURIComponent(accountUid)}/daily-claim`,
        { claim_token: tokenRef.current, captcha_param: String(param || "") },
      );
      if (res?.status === "claimed" || res?.status === "already") {
        const granted = Number(res.result?.granted_points ?? 0);
        const detail =
          res.status === "already"
            ? "今日已领取"
            : granted > 0
              ? `到账 ${granted} 积分，领取后 7 天有效`
              : res.message || "领取成功";
        finishOnce({
          signed: true,
          statusText: res.status === "already" ? "今日已领" : "签到成功",
          detail,
        });
        return { captchaResult: true, bizResult: true };
      }

      if (res?.action === "retry_ticket") {
        retryTicketRef.current += 1;
        if (retryTicketRef.current > 2) {
          finishOnce({
            signed: false,
            statusText: "签到失败",
            detail: res.message || "票据连续未通过，请稍后重试",
          });
          return { captchaResult: true, bizResult: false };
        }
        if (aliveRef.current) {
          setStatus(`票据未通过，自动重新出票（第 ${retryTicketRef.current} 次）…`);
          setBusy(false);
        }
        return { captchaResult: false, bizResult: false };
      }

      if (res?.action === "reprepare") {
        reprepareRef.current += 1;
        if (reprepareRef.current > 1) {
          finishOnce({
            signed: false,
            statusText: "签到失败",
            detail: res.message || "领取凭证多次失效",
          });
          return { captchaResult: true, bizResult: false };
        }
        const ok = await doPrepare();
        if (!ok) return { captchaResult: true, bizResult: false };
        if (aliveRef.current) {
          setStatus("已重新获取凭证，重新验证…");
          setBusy(false);
        }
        return { captchaResult: false, bizResult: false };
      }

      finishOnce({
        signed: false,
        statusText: "签到失败",
        detail: res?.message || "领取失败",
      });
      return {
        captchaResult: String(res?.code || "") === "1000206",
        bizResult: false,
      };
    } catch (error) {
      finishOnce({
        signed: false,
        statusText: "签到失败",
        detail: errorMessage(error, "领取请求失败"),
      });
      return { captchaResult: false, bizResult: false };
    }
  }
  const submitRef = useRef(submitTicket);
  submitRef.current = submitTicket;

  useEffect(() => {
    let cancelled = false;
    void (async () => {
      const ok = await doPrepare();
      if (!ok || cancelled || !aliveRef.current) return;
      const sdkOk = await loadAliyunCaptcha();
      if (cancelled || !aliveRef.current) return;
      if (!sdkOk) {
        finishOnce({
          signed: false,
          statusText: "签到失败",
          detail: "人机验证组件加载失败，请检查网络",
        });
        return;
      }
      try {
        window.AliyunCaptchaConfig = { region: "cn", prefix: ALIYUN_CAPTCHA_PREFIX };
        window.initAliyunCaptcha?.({
          SceneId: ALIYUN_CAPTCHA_SCENE,
          prefix: ALIYUN_CAPTCHA_PREFIX,
          mode: "popup",
          element: `#${hostId}`,
          button: `#${actionId}`,
          language: "cn",
          slideStyle: { width: 320, height: 40 },
          rem: 1,
          getInstance: (instance) => {
            instanceRef.current = instance;
            if (cancelled || !aliveRef.current) return;
            setReady(true);
            setBusy(false);
            setStatus("环境预热中，稍后自动验证（低风险无感通过）…");
            window.setTimeout(() => {
              if (!cancelled && aliveRef.current && !doneRef.current) {
                setStatus("正在自动验证，通过后自动领取…");
                actionRef.current?.click();
              }
            }, 2600);
          },
          captchaVerifyCallback: (param) => submitRef.current(String(param || "")),
          onBizResultCallback: () => {},
          onError: (error) => {
            if (!aliveRef.current) return;
            setStatus("验证组件出错：" + errorMessage(error, String(error)));
            setBusy(false);
          },
        });
      } catch (error) {
        finishOnce({
          signed: false,
          statusText: "签到失败",
          detail: errorMessage(error, "验证初始化失败"),
        });
      }
    })();
    return () => {
      cancelled = true;
    };
    // 每个账号由父组件 key 重新挂载一次
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [accountUid]);

  function cancelAll() {
    onStopQueue();
    finishOnce({ signed: false, statusText: "已取消", detail: "已手动停止" });
  }

  return (
    <Dialog open onOpenChange={(next) => { if (!next) cancelAll(); }}>
      <DialogContent
        className="max-w-md"
        onPointerDownOutside={(event) => event.preventDefault()}
        onFocusOutside={(event) => event.preventDefault()}
        onEscapeKeyDown={(event) => event.preventDefault()}
      >
        <DialogHeader>
          <DialogTitle>
            领取每日 {points} 积分 · {accountName}
          </DialogTitle>
          <DialogDescription>
            已先获取领取凭证，随后触发官方验证；无感验证自动完成并进入下一个，弹出滑块时手动拖动即可。
          </DialogDescription>
        </DialogHeader>
        <div className="flex items-center gap-2">
          {busy ? <LoaderCircle className="h-4 w-4 animate-spin text-accent" /> : null}
          <p className="text-13 text-muted">{status}</p>
        </div>
        <div id={hostId} />
        <DialogFooter>
          {multi ? (
            <span className="mr-auto self-center text-13 text-muted">
              （{index} / {total}）
            </span>
          ) : null}
          <Button type="button" variant="outline" onClick={cancelAll}>
            {multi ? "停止队列" : "取消"}
          </Button>
          <Button
            ref={actionRef}
            id={actionId}
            type="button"
            disabled={!ready || busy}
          >
            手动验证
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
