package adminweb

import "embed"

// FS 内嵌管理后台构建产物（web/admin/dist），由 httpserver 在 /admin 下提供。
//
//go:embed all:dist
var FS embed.FS
