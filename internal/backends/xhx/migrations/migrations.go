// Package migrations 预留 xhx 原生账号池的数据库迁移。
//
// 当前中转模式不持久化账号数据，无需建表；
// 后续原生账号池在此提供建表与升级 SQL。
package migrations

// ProviderID 是迁移所属的后端标识。
const ProviderID = "xhx"
