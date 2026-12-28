# Many Mouth 安装器

Windows 安装器（Wails v2 + WebView2），负责安装、更新、卸载 Many Mouth 网关，并提供托盘菜单。

## 构建

在仓库根目录执行：

```powershell
# 1. 构建 admin 前端（在 web/admin 下 npm ci && npm run build）
# 2. 同步安装器前端
Copy-Item installer/frontend/index.html installer/frontend/dist/index.html -Force
# 3. 构建网关载荷与 SHA256
powershell -NoProfile -ExecutionPolicy Bypass -File installer/build-payload.ps1
# 4. 构建安装器
cd installer
wails build -s -skipbindings -trimpath -o ManyMouth-Setup.exe
```

产物位于 `installer/build/bin/ManyMouth-Setup.exe`。

## 模式

- **Install**：未安装过时的默认模式；写入网关、版本、安装标记、卸载项、开机自启与快捷方式，启动网关。
- **Update**：检测到已安装（卸载注册表项或默认目录里的 `ManyMouth.exe`）自动进入；固定沿用原安装目录，不动 `data/`。
- **Uninstall**：运行 `ManyMouth-Setup.exe --uninstall`（或 `/uninstall`）；停网关、可选把三端账号导出为桌面 zip（无账号时不生成文件）、删除注册表项、快捷方式与安装目录，运行中的安装器自身由延迟命令清理。

界面为 620×400 无边框自绘窗口（Wails v2 + WebView2）：标题 `Many Mouth Install / Update / Uninstall`，主按钮 `Install / Update / Uninstall`，完成后显示打勾。底部选项：安装位置（更新模式下不可改）、桌面图标、开机启动；卸载模式只显示「备份账号数据」。

## 运行时文件

- `payload/`：`build-payload.ps1` 生成的网关 `ManyMouth.exe`、`VERSION`、`SHA256`；网关版本取仓库根目录 `VERSION`，不存在时默认 `0.1`。安装时先校验 `SHA256` 再写入安装目录。
- 安装目录（默认 `%LOCALAPPDATA%\Programs\ManyMouth`）：`ManyMouth.exe`、`VERSION`、`install_mode`（内容 `exe`，网关据此禁用网页端自更新）、`ManyMouth.ico`、`ManyMouth-Setup.exe`、`data/`。
- 注册表：`HKCU\Software\Microsoft\Windows\CurrentVersion\Run` 的值 `ManyMouth`（开机自启）、`HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\ManyMouth`（卸载项）。
- 快捷方式：桌面 `Many Mouth.lnk`（可在界面关掉）、开始菜单 `ManyMouth.lnk`，目标均为 `ManyMouth.exe -root <安装目录> -open`。
- 托盘宿主：网关启动时拉起 `ManyMouth-Setup.exe --tray`（单实例互斥，已有安装器实例时直接退出）；托盘图标只在网关运行时显示，网关退出后宿主退出。右键菜单是自绘卡片（黑白风格、左侧 lucide 图标，支持悬停 / 键盘 / 右键或点击外部关闭）：启动网关 / 检查更新 / 开机启动（开关状态用绿色、红色对勾图标表示）/ 重启网关 / 关闭网关；托盘图标固定位置，网关重启或更新后不变。
- 检查更新：请求 GitHub `taylorpelisse/Many-Mouth` 的 `releases/latest`（60 秒超时）比较版本；有新版本时点「下载更新」用默认浏览器打开 Release 页面。托盘宿主启动时会注册 Windows 通知发送方（应用名与图标），并自动检查一次，之后每小时检查一次，发现新版本时弹 Windows 系统通知（点击通知打开 Release 页面，每次检查到新版本都会提醒）。

## 注意

- 安装版的更新由安装器（托盘菜单「检查更新」）负责，不要依赖网页端自更新。
- 每次修改 `frontend/index.html` 后需要重新复制到 `frontend/dist/index.html` 再执行 `wails build`。
- 需要 Windows + WebView2 运行时；构建需安装 Wails CLI 并在 `PATH` 中。
