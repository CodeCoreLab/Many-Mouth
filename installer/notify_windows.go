package main

import (
	"log"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"git.sr.ht/~jackmordaunt/go-toast/v2"
	"golang.org/x/sys/windows/registry"
)

// Windows 系统通知（Toast）：自动检查更新发现新版本时弹出，点击用默认浏览器打开 Release 页面。

const (
	updateToastAppID          = "Many Mouth"
	toastSettingsRegistryPath = `Software\Microsoft\Windows\CurrentVersion\Notifications\Settings\` + updateToastAppID
	updateDownloadPageURL     = "https://github.com/" + updateRepo + "/releases/latest"
)

var toastAppOnce sync.Once

// toastIconPath 返回通知注册与通知使用的图标文件路径。
func toastIconPath() string {
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), iconFileName)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	// 直接运行安装包时安装目录里还没有图标，把内嵌图标写到缓存目录。
	cache, err := os.UserCacheDir()
	if err != nil || cache == "" {
		cache = os.TempDir()
	}
	dir := filepath.Join(cache, "ManyMouth")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	p := filepath.Join(dir, "ManyMouth.ico")
	if st, err := os.Stat(p); err == nil && st.Size() == int64(len(trayIcon)) {
		return p
	}
	if err := os.WriteFile(p, trayIcon, 0o644); err != nil {
		return ""
	}
	return p
}

func toastFileURI(path string) string {
	if path == "" {
		return ""
	}
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	u := url.URL{Scheme: "file", Path: p}
	return u.String()
}

// ensureToastSettingsEntry 建立「设置 - 通知」里的发送方设置项，
// 让应用在第一次通知之前就能出现在列表里；用户关掉后不覆盖其选择。
func ensureToastSettingsEntry() {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, toastSettingsRegistryPath, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		log.Printf("toast settings key: %v", err)
		return
	}
	defer k.Close()
	if _, _, err := k.GetIntegerValue("Enabled"); err == registry.ErrNotExist {
		_ = k.SetDWordValue("Enabled", 1)
	}
}

// initToastAppData 把应用注册进 Windows 通知系统：
// 写 AppUserModelId（显示名、图标），并预建通知设置项。
func initToastAppData() {
	toastAppOnce.Do(func() {
		data := toast.AppData{
			AppID:    updateToastAppID,
			IconPath: toastFileURI(toastIconPath()),
		}
		if err := toast.SetAppData(data); err != nil {
			log.Printf("toast set app data: %v", err)
		}
		ensureToastSettingsEntry()
	})
}

var (
	toastQueueOnce sync.Once
	toastQueue     = make(chan toast.Notification, 4)
)

// startToastWorker 用固定系统线程发送通知：WinRT/COM 按线程初始化，
// 定时检查每次可能落在不同线程上，固定一个线程才能稳定发送。
func startToastWorker() {
	toastQueueOnce.Do(func() {
		go func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			initToastAppData()
			for n := range toastQueue {
				if err := n.Push(); err != nil {
					log.Printf("toast push failed: %v", err)
				}
			}
		}()
	})
}

// notifyUpdateAvailable 弹出一条 Windows 通知，点击后打开 GitHub Release 页面。
func notifyUpdateAvailable() {
	startToastWorker()
	n := toast.Notification{
		AppID:               updateToastAppID,
		Title:               "Many Mouth 有新版本",
		Body:                "点击打开 Release 页面查看更新。",
		ActivationType:      toast.Protocol,
		ActivationArguments: updateDownloadPageURL,
		Audio:               toast.Default,
		Duration:            toast.Long,
	}
	select {
	case toastQueue <- n:
	default:
		// 队列满时丢弃，避免阻塞更新检查。
	}
}
