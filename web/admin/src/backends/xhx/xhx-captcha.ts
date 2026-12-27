export type AliyunCaptchaInstance = {
  destroyCaptcha?: () => void;
  hide?: () => void;
};

export type AliyunCaptchaOptions = {
  SceneId: string;
  prefix?: string;
  mode: string;
  element: string;
  button: string;
  language: string;
  slideStyle?: { width: number; height: number };
  rem?: number;
  captchaVerifyCallback: (
    captchaVerifyParam: string,
  ) =>
    | { captchaResult: boolean; bizResult: boolean }
    | Promise<{ captchaResult: boolean; bizResult: boolean }>;
  onBizResultCallback?: (result: { bizResult: boolean }) => void;
  getInstance?: (instance: AliyunCaptchaInstance) => void;
  onError?: (error: unknown) => void;
  onClose?: () => void;
};

declare global {
  interface Window {
    initAliyunCaptcha?: (options: AliyunCaptchaOptions) => void;
    AliyunCaptchaConfig?: { region: string; prefix: string };
  }
}

// 官方客户端内置的阿里云验证码场景（与 raccoon2api 前端同源常量）。
export const ALIYUN_CAPTCHA_SCENE = "1pkmy0x3";
export const ALIYUN_CAPTCHA_PREFIX = "hk1r5l";
const CAPTCHA_SCRIPT =
  "https://o.alicdn.com/captcha-frontend/aliyunCaptcha/AliyunCaptcha.js";

let captchaScriptTask: Promise<boolean> | null = null;

/** 加载阿里云滑块验证码 SDK（同一页面只注入一次脚本）。 */
export function loadAliyunCaptcha(): Promise<boolean> {
  if (typeof window.initAliyunCaptcha === "function") return Promise.resolve(true);
  if (captchaScriptTask) return captchaScriptTask;
  captchaScriptTask = new Promise((resolve) => {
    const script = document.createElement("script");
    script.src = CAPTCHA_SCRIPT;
    script.async = true;
    const timer = window.setTimeout(() => resolve(false), 8000);
    script.onload = () => {
      window.clearTimeout(timer);
      resolve(typeof window.initAliyunCaptcha === "function");
    };
    script.onerror = () => {
      window.clearTimeout(timer);
      captchaScriptTask = null;
      resolve(false);
    };
    document.head.appendChild(script);
  });
  return captchaScriptTask;
}
