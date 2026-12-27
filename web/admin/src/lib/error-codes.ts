/** 优先提取上游业务码，其次才取 HTTP 状态码。 */
export function extractErrorCode(message: string): string {
  const text = String(message || "").trim();
  if (!text) return "";
  const explicit =
    text.match(/\(code\s*([A-Za-z0-9_-]+)\)/i) ||
    text.match(/native(?:\s+v5)?\s+error(?:\s+code)?\s+([A-Za-z0-9_-]+)/i) ||
    text.match(/\bcode\s*[:=]\s*([A-Za-z0-9_-]+)/i);
  if (explicit?.[1]) return explicit[1].toUpperCase();
  const http =
    text.match(/\bHTTP\s*(\d{3})\b/i) ||
    text.match(/\berror\s+code[:\s]+(\d{3})\b/i);
  return http?.[1] || "";
}

/** 账号状态 tooltip / 详情直接显示后端保存的上游原文，不做中文归因改写。 */
export function describeAccountReason(reason: string): string {
  return String(reason || "").trim();
}
