package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	updateRepo      = "taylorpelisse/Many-Mouth"
	updateAPIURL    = "https://api.github.com/repos/" + updateRepo + "/releases/latest"
	updateUserAgent = "Many-Mouth-Setup"
	updateCheckTTL  = 60 * time.Second
)

const (
	updateIdle      = "idle"
	updateChecking  = "checking"
	updateAvailable = "available"
	updateUpToDate  = "uptodate"
	updateTimeout   = "timeout"
)

type releaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type releaseInfo struct {
	TagName string         `json:"tag_name"`
	Assets  []releaseAsset `json:"assets"`
}

// startUpdateCheck 托盘菜单「检查更新」：异步请求 GitHub 最新 Release，结果供菜单展示。
func (a *App) startUpdateCheck() {
	a.updateMu.Lock()
	if a.updateState == updateChecking {
		a.updateMu.Unlock()
		return
	}
	a.updateState = updateChecking
	a.updateURL = ""
	a.updateMu.Unlock()

	current := a.version
	go func() {
		state, url := fetchLatestInstaller(current)
		a.updateMu.Lock()
		a.updateState = state
		a.updateURL = url
		a.updateMu.Unlock()
	}()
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
	client := &http.Client{Timeout: updateCheckTTL}
	resp, err := client.Do(req)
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
	assetURL := pickInstallerAsset(rel.Assets)
	if assetURL == "" {
		return updateTimeout, ""
	}
	return updateAvailable, assetURL
}

func pickInstallerAsset(assets []releaseAsset) string {
	for _, asset := range assets {
		if strings.EqualFold(asset.Name, setupExeName) && asset.BrowserDownloadURL != "" {
			return asset.BrowserDownloadURL
		}
	}
	for _, asset := range assets {
		if strings.HasSuffix(strings.ToLower(asset.Name), ".exe") && asset.BrowserDownloadURL != "" {
			return asset.BrowserDownloadURL
		}
	}
	return ""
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
