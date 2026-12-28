package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	neturl "net/url"
	"strings"
	"sync"
	"time"
)

const (
	updateRepo      = "taylorpelisse/Many-Mouth"
	updateAPIURL    = "https://api.github.com/repos/" + updateRepo + "/releases/latest"
	updateUserAgent = "Many-Mouth-Setup"
	updateCheckTTL  = 60 * time.Second
	// 自动检查更新固定每小时请求一次 GitHub。
	updateAutoCheckInterval = time.Hour
	updateAutoCheckDelay    = 5 * time.Second
)

const (
	updateIdle      = "idle"
	updateChecking  = "checking"
	updateAvailable = "available"
	updateUpToDate  = "uptodate"
	updateTimeout   = "timeout"
)

type releaseInfo struct {
	TagName string `json:"tag_name"`
}

// updateHTTPClient 复用同一连接池请求 GitHub Release API。
var updateHTTPClient = &http.Client{Timeout: updateCheckTTL}

// startUpdateCheck 托盘菜单「检查更新」：异步请求 GitHub 最新 Release，结果供菜单展示。
func (a *App) startUpdateCheck() {
	go a.runUpdateCheck(false)
}

var updateAutoOnce sync.Once

// startAutoUpdateCheck 启动每小时自动检查更新：发现新版本时弹 Windows 系统通知。
// 托盘宿主随网关启动后调用一次。
func (a *App) startAutoUpdateCheck() {
	updateAutoOnce.Do(func() {
		go func() {
			// 启动后稍等再查，避开启动流程。
			time.Sleep(updateAutoCheckDelay)
			a.runUpdateCheck(true)
			ticker := time.NewTicker(updateAutoCheckInterval)
			defer ticker.Stop()
			for range ticker.C {
				a.runUpdateCheck(true)
			}
		}()
	})
}

// runUpdateCheck 请求 GitHub 最新 Release 并更新菜单状态；auto 为 true 且发现新版本时
// 每次都会弹 Windows 通知。
func (a *App) runUpdateCheck(auto bool) {
	a.updateMu.Lock()
	if a.updateState == updateChecking {
		a.updateMu.Unlock()
		return
	}
	a.updateState = updateChecking
	a.updateURL = ""
	a.updateMu.Unlock()

	state, url := fetchLatestInstaller(a.version)

	a.updateMu.Lock()
	a.updateState = state
	a.updateURL = url
	a.updateMu.Unlock()
	if auto && state == updateAvailable && url != "" {
		notifyUpdateAvailable()
	}
}

func fetchLatestInstaller(current string) (state, url string) {
	ctx, cancel := context.WithTimeout(context.Background(), updateCheckTTL)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, updateAPIURL, nil)
	if err != nil {
		return updateTimeout, ""
	}
	req.Header.Set("User-Agent", updateUserAgent)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := updateHTTPClient.Do(req)
	if err != nil {
		return updateTimeout, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return updateUpToDate, ""
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return updateTimeout, ""
	}
	var rel releaseInfo
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil {
		return updateTimeout, ""
	}
	tag := strings.TrimSpace(rel.TagName)
	if tag == "" || !versionNewer(tag, current) {
		return updateUpToDate, ""
	}
	// 所有更新跳转统一打开 Release 页面（具体版本页）。
	return updateAvailable, "https://github.com/" + updateRepo + "/releases/tag/" + neturl.PathEscape(tag)
}

func parseVersionParts(v string) []int {
	text := strings.TrimLeft(strings.TrimSpace(v), "vV")
	var parts []int
	num := 0
	hasDigit := false
	for _, r := range text {
		if r >= '0' && r <= '9' {
			num = num*10 + int(r-'0')
			hasDigit = true
			continue
		}
		if r == '.' && hasDigit {
			parts = append(parts, num)
			num = 0
			hasDigit = false
			continue
		}
		break
	}
	if hasDigit {
		parts = append(parts, num)
	}
	return parts
}

func versionNewer(remote, local string) bool {
	rp := parseVersionParts(remote)
	lp := parseVersionParts(local)
	if len(rp) == 0 {
		return false
	}
	n := max(len(rp), len(lp))
	for i := 0; i < n; i++ {
		rv, lv := 0, 0
		if i < len(rp) {
			rv = rp[i]
		}
		if i < len(lp) {
			lv = lp[i]
		}
		if rv != lv {
			return rv > lv
		}
	}
	return false
}
