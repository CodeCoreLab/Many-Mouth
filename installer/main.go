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
		},
		Bind: []interface{}{
			app,
		},
	})

	if err != nil {
		println("Error:", err.Error())
	}
}
