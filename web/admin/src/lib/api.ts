import { isProviderId, type ProviderId } from "./providers";

export const API_BASE = "/admin/api";
export const APP_BASE = "/admin";

const PROVIDER_STORAGE_KEY = "many-mouth.provider";

/** 系统级接口不归属任何后端，保持 /admin/api/<path> 不变。 */
const SYSTEM_SEGMENTS = new Set([
  "login",
  "setup",
  "status",
  "logout",
  "me",
  "password",
  "update",
  "restart",
  "audit",
  "instance",
	"keys",
	"access-tokens",
	"common",
]);

/** 全局用量接口：用量页固定看全后端，不跟随顶部后端前缀。 */
function isGlobalUsagePath(path: string): boolean {
	return (
		path === "/usage" ||
		path.startsWith("/usage/overview") ||
		path.startsWith("/usage/live") ||
		path.startsWith("/usage/trend")
	);
}

/** 全局功能接口：模型映射 / 网络代理所有后端共用一份，不跟随顶部后端切换。 */
function isGlobalFeaturePath(path: string): boolean {
  return (
    path === "/features/model-aliases" ||
    path === "/features/network-egress" ||
    path.startsWith("/features/network-egress/")
  );
}

export function currentProvider(): ProviderId {
  try {
    const saved = localStorage.getItem(PROVIDER_STORAGE_KEY);
    if (saved && isProviderId(saved)) {
      return saved;
    }
  } catch {
    // 忽略存储不可用
  }
  return "trae";
}

/** 把业务接口路径解析到当前后端的独立接口前缀：/accounts -> /trae/accounts。 */
export function scopedApiPath(path: string): string {
  const trimmed = String(path || "").trim();
  if (!trimmed) return trimmed;
  const cleaned = trimmed.startsWith("/") ? trimmed : `/${trimmed}`;
  const first = cleaned.replace(/^\/+/, "").split(/[/?#]/, 1)[0] || "";
  if (SYSTEM_SEGMENTS.has(first)) {
    // 系统级只有精确的 /login；/login/password、/login/sms、/login/qr、/login/import 是后端登录接口，需要带后端前缀。
    if (first !== "login" || !cleaned.startsWith("/login/")) return cleaned;
  }
	if (isProviderId(first)) return cleaned;
	if (isGlobalUsagePath(cleaned) || isGlobalFeaturePath(cleaned)) return cleaned;
	return `/${currentProvider()}${cleaned}`;
}

export function apiUrl(path: string): string {
  return `${API_BASE}${scopedApiPath(path)}`;
}

export class ApiError extends Error {
  status: number;
  code: string;

  constructor(status: number, message: string, code = "") {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
  }
}

function csrfToken(): string {
  const match = document.cookie.match(/(?:^|; )tm_csrf=([^;]+)/);
  return match ? decodeURIComponent(match[1]) : "";
}

export type RequestOptions = {
  method?: "GET" | "POST" | "PATCH" | "PUT" | "DELETE";
  body?: unknown;
  signal?: AbortSignal;
  redirectOn401?: boolean;
};

/** 从 unknown 错误中提取可展示文案：Error.message 优先，否则回退到 fallback。 */
export function errorMessage(error: unknown, fallback = "请求失败"): string {
  if (typeof error === "string") return error;
  if (error instanceof Error && error.message) return error.message;
  return fallback;
}

export async function apiRequest<T = unknown>(
  path: string,
  options: RequestOptions = {},
): Promise<T> {
  const {
    method = "GET",
    body,
    signal,
    redirectOn401 = true,
  } = options;
  const headers: Record<string, string> = { Accept: "application/json" };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (method !== "GET") headers["X-CSRF-Token"] = csrfToken();

  let response: Response;
  try {
    response = await fetch(apiUrl(path), {
      method,
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
      signal,
      credentials: "same-origin",
      // 管理接口要拿实时数据：不让浏览器或中间层拿缓存顶替
      cache: "no-store",
    });
  } catch (error) {
    if ((error as Error).name === "AbortError") throw error;
    throw new ApiError(0, "网络异常或服务不可达");
  }

  if (response.status === 204) return undefined as T;
  const text = await response.text();
  let payload: unknown = null;
  if (text) {
    try {
      payload = JSON.parse(text);
    } catch {
      payload = null;
    }
  }

  if (!response.ok) {
    let message = `请求失败（HTTP ${response.status}）`;
    let code = "";
    if (payload && typeof payload === "object") {
      const data = payload as Record<string, unknown>;
      const nested = data.error;
      if (nested && typeof nested === "object") {
        const error = nested as Record<string, unknown>;
        if (typeof error.message === "string") message = error.message;
        if (typeof error.code === "string") code = error.code;
      } else if (typeof data.detail === "string") {
        message = data.detail;
      } else if (typeof data.message === "string") {
        message = data.message;
      }
    }
    if (response.status === 401 && redirectOn401) {
      const next = window.location.pathname + window.location.search;
      window.location.assign(
        `${APP_BASE}/login?next=${encodeURIComponent(next)}`,
      );
    }
    throw new ApiError(response.status, message, code);
  }
  return payload as T;
}

/**
 * 上传原始字节（例如安装包 zip）。
 *
 * apiRequest 会把 body 序列化成 JSON，这里单独走一条路径，保持 Content-Type
 * 为二进制并照常带 CSRF 头。
 */
export async function apiUpload<T = unknown>(
  path: string,
  body: Blob | ArrayBuffer,
  options: { contentType?: string } = {},
): Promise<T> {
  let response: Response;
  try {
    response = await fetch(apiUrl(path), {
      method: "POST",
      headers: {
        Accept: "application/json",
        "Content-Type": options.contentType || "application/octet-stream",
        "X-CSRF-Token": csrfToken(),
      },
      body,
      credentials: "same-origin",
    });
  } catch {
    throw new ApiError(0, "网络异常或服务不可达");
  }
  const text = await response.text();
  let payload: unknown = null;
  if (text) {
    try {
      payload = JSON.parse(text);
    } catch {
      payload = null;
    }
  }
  if (!response.ok) {
    let message = `请求失败（HTTP ${response.status}）`;
    if (payload && typeof payload === "object") {
      const data = payload as Record<string, unknown>;
      if (typeof data.detail === "string") message = data.detail;
      else if (typeof data.message === "string") message = data.message;
    }
    throw new ApiError(response.status, message);
  }
  return payload as T;
}

/**
 * 发原始请求并返回 Response（例如 SSE 流）：与 apiRequest 一样带同源凭据与 CSRF 头，
 * 页面不直接调用 fetch。
 */
export async function apiFetch(
  path: string,
  options: {
    method?: RequestOptions["method"];
    headers?: Record<string, string>;
    body?: BodyInit;
    signal?: AbortSignal;
  } = {},
): Promise<Response> {
  const { method = "GET", headers = {}, body, signal } = options;
  const merged: Record<string, string> = { ...headers };
  if (method !== "GET") merged["X-CSRF-Token"] = csrfToken();
  return fetch(apiUrl(path), {
    method,
    headers: merged,
    body,
    signal,
    credentials: "same-origin",
    cache: "no-store",
  });
}

/** 读取服务健康检查（非管理接口，不带 /admin/api 前缀）。 */
export async function fetchHealth(): Promise<{
  ok: boolean;
  version: string;
  accounts: number;
  active: number;
  mode?: string;
}> {
  const response = await fetch("/healthz");
  if (!response.ok) throw new Error("healthz failed");
  return (await response.json()) as {
    ok: boolean;
    version: string;
    accounts: number;
    active: number;
    mode?: string;
  };
}

export function apiGet<T>(path: string, options: Omit<RequestOptions, "method"> = {}) {
  return apiRequest<T>(path, { ...options, method: "GET" });
}

export function apiPost<T>(path: string, body: unknown = {}, options: Omit<RequestOptions, "method" | "body"> = {}) {
  return apiRequest<T>(path, { ...options, method: "POST", body });
}

export function apiPatch<T>(path: string, body: unknown, options: Omit<RequestOptions, "method" | "body"> = {}) {
  return apiRequest<T>(path, { ...options, method: "PATCH", body });
}

export function apiDelete<T>(path: string, options: Omit<RequestOptions, "method"> = {}) {
  return apiRequest<T>(path, { ...options, method: "DELETE" });
}

export function queryString(values: Record<string, string | number | undefined | null>): string {
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(values)) {
    if (value === undefined || value === null || value === "") continue;
    params.set(key, String(value));
  }
  const text = params.toString();
  return text ? `?${text}` : "";
}
