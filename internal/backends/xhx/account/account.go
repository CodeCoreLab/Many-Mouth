// Package account 预留 xhx 原生账号池实现。
//
// 当前 xhx 后端以 OpenAI 兼容中转方式运行，仅使用虚拟中转账号；
// 后续接入原生账号池时，在此实现账号导入、登录态维护、选号与冷却等逻辑。
package account

// ProviderID 是账号池所属的后端标识。
const ProviderID = "xhx"
