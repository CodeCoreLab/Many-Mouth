package main

import (
	"embed"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
)

//go:embed all:frontend/dist
var assets embed.FS

func main() {
	app := NewApp()
	if app.trayMode && !acquireTrayMutex() {
		// 已有安装器实例在运行，由它负责托盘，本宿主直接退出。
		return
	}

	err := wails.Run(&options.App{
		Title:         "Many Mouth Install",
		Width:         620,
		Height:        400,
		Frameless:     true,
		DisableResize: true,
		StartHidden:   app.trayMode,
		AssetServer: &assetserver.Options{
			Assets: assets,
		},
		BackgroundColour: &options.RGBA{R: 246, G: 245, B: 253, A: 1},
		OnStartup:        app.startup,
		Windows: &windows.Options{
			Theme: windows.Light,
			// 托盘宿主（--tray）只有隐藏窗口与原生托盘菜单，不显示页面。
			// 禁用 WebView2 GPU 子进程（追加 --disable-gpu）：在受限/被注入环境下
			// GPU 进程可能无法启动，触发 "GPU process isn't usable" 而导致渲染进程
			// 崩溃并弹出 WebView2 报错框；托盘模式不需要 GPU 加速，直接走软件路径。
			WebviewGpuIsDisabled: app.trayMode,
		},
		Bind: []interface{}{
			app,
		},
	})

	if err != nil {
		println("Error:", err.Error())
	}
}
