// Package upstream 预留 buddy 原生上游协议客户端。
//
// 当前中转实现直接请求 OpenAI 兼容的 /chat/completions；
// 后续原生账号池模式在此实现签名、设备身份、SSE 解析等上游细节。
package upstream

// ProviderID 是上游客户端所属的后端标识。
const ProviderID = "buddy"
