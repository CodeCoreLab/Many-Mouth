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
	if app.trayMode {
		// 托盘宿主（--tray）：纯 Win32 实现，不创建 Wails/WebView2 窗口。
		// 外部注入（如沙箱 tsbx.dll）只会影响 WebView2 渲染进程，这里完全绕开。
		if !acquireTrayMutex() {
			// 已有安装器实例在运行，由它负责托盘，本宿主直接退出。
			return
		}
		app.runTrayNative()
		return
	}

	err := wails.Run(&options.App{
		Title:         "Many Mouth Install",
		Width:         620,
		Height:        400,
		Frameless:     true,
		DisableResize: true,
		AssetServer: &assetserver.Options{
			Assets: assets,
		},
		BackgroundColour: &options.RGBA{R: 246, G: 245, B: 253, A: 1},
		OnStartup:        app.startup,
		Windows: &windows.Options{
			Theme: windows.Light,
		},
		Bind: []interface{}{
			app,
		},
	})

	if err != nil {
		println("Error:", err.Error())
	}
}
