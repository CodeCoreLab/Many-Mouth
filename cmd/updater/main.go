// updater 是独立的在线更新安装程序。
// 它由网关主进程按需拉起，独立于主服务的进程生命周期，避免 systemd 等
// 服务管理器在主进程退出时把安装辅助进程一并终止。
package main

import (
	"log"
	"os"

	"github.com/many-mouth/many-mouth/internal/core/update"
)

func main() {
	code, ok := update.RunApplyFromEnv()
	if !ok {
		log.Print("updater: run as an update helper only")
		os.Exit(2)
	}
	os.Exit(code)
}
