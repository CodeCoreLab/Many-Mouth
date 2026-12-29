---
name: many-mouth-patch
display_name: "Many-Mouth 补丁重放与官方修复核查"
description: "给 Many-Mouth（Go 网关 + Wails/Win32 安装器）打本地补丁并在上游更新后重放：检查上游 Release 日志/commit 与代码探针是否已官方修复，冲突自动回滚，重放后跑测试并编译 Windows/Linux 产物。触发词：many-mouth 更新了、拉上游后补丁丢了、ManyMouth 补丁重打、many-mouth 补丁、many-mouth 编译、many-mouth 安装器、many-mouth 升级、ManyMouth.exe 替换、版本策略补丁、会话亲和补丁、纯 Win32 托盘补丁、tsbx 注入白屏、WebView2 崩溃。不适用：Magpie 插件补丁→magpie-plugin-patch；trae-mouth 账号池导入→trae-mouth-import。"
metadata:
  workbuddy:
    agent_created: "true"
    date: "2026-12-29"
---

# many-mouth-patch — Many-Mouth 补丁重放与官方修复核查

## 何时用

- many-mouth 上游发新版（`origin/main` 变了 / 要 rebase 到新版）→ 先审官方是否已修 → 再重放本地补丁
- 本地补丁在更新后丢失、编译不过、或 `git apply --check --reverse` 不再成立
- 要重新编译 Windows 产物（`ManyMouth.exe` + `ManyMouth-Setup.exe`，Wails/安装器）或 Linux 产物（跳板机容器 `bin/gateway`），并可选部署到安装目录

不适用：Magpie 插件补丁 → `magpie-plugin-patch`；trae-mouth 账号池导入 → `trae-mouth-import`。

## 仓库与来源

| 项 | 值 |
|---|---|
| 上游作者仓库 | `taylorpelisse/Many-Mouth`（非 fork，2026-12-22 创建，Apache-2.0） |
| 原版镜像（作者原始版本，0.2.2 `32ea09d`，含 `v0.1.0`~`v0.2.2` 全部 tags，**不含补丁**） | `CodeCoreLab/Many-Mouth-upstream`（`git clone https://github.com/CodeCoreLab/Many-Mouth-upstream.git`；用于对照、回退、拿干净上游基线） |
| 我们的 fork（上游 + 3 个本地补丁提交 + skill） | `CodeCoreLab/Many-Mouth`（`main`=`5ac81c2`；本 skill 在其 `skills/many-mouth-patch/`） |
| 跳板机复用 | `git clone https://github.com/CodeCoreLab/Many-Mouth.git`（含补丁/已打补丁）；要干净上游用 `Many-Mouth-upstream`。GitHub HTTPS 直连偶发超时，脚本自动回退/重试；无 gh 时用 urllib API 兜底 |

> 本 skill 正文与脚本已脱敏（不含内网 IP/私钥路径/个人目录用户名），可直接公开托管在 fork。Windows 本机路径用 `$HOME` 推导或环境变量覆盖（`MM_REPO` / `MM_INSTALL_DIR` / `MM_GO_BIN` / `MM_GO_IMAGE`）。

## 文件与路径

| 角色 | 路径 |
|---|---|
| 补丁脚本 | `<repo>/skills/many-mouth-patch/scripts/mm_patch.py`（同步装在本机 `~/.workbuddy/skills/many-mouth-patch/`；仅标准库） |
| 补丁文件 | `patches/0001-*.patch`、`patches/0002-*.patch` |
| 源仓库 | 默认取脚本向上查找含 `go.mod` + `internal/backends/xhx` 的目录；可 `--repo` 或 `MM_REPO` 覆盖 |
| 本机安装目录（Windows） | `E:\Apps\ManyMouth`（或 `MM_INSTALL_DIR`） |
| 跳板机（Linux） | `/opt/many-mouth`（容器）+ 源码 `/root/mm-build`；内置 docker 镜像 `golang:1.26-alpine` |

> `audit-upstream` 自动判定上游：仓库 `origin` 是 `taylorpelisse/Many-Mouth` → 用本地 `origin/main`（或 `--ref`）；是 fork → 自动 `git fetch` 上游 `main` 到 `upstream/main` 再本地审计（HTTPS 超时回退 SSH；都失败才用 GitHub API 逐文件读），不会被 fork 自己的补丁骗成「官方已修」。

## 补丁清单（两个自包含 patch，均基于上游 0.2.2 `32ea09d`）

| # | 文件 | 内容 | 关键标记 |
|---|---|---|---|
| 1 | `0001-xhx-version-policy-and-affinity.patch` | xhx 客户端版本策略动态拉取（`/api/web/client/v1/version_policy`，6h TTL / 30m 重试）+ 会话亲和事件补齐（换号 `affinity/switch`、轮换解绑 `affinity/rotate`、会话键回退） | `version_policy.go`、`xhxConversationKeyOf`、`addEvent(ctx,"affinity",...)` |
| 2 | `0002-installer-native-tray.patch` | 安装器 `--tray` 改纯 Win32 托盘宿主（`runTrayNative`），不创建 WebView2 窗口 → 免疫沙箱 `tsbx.dll` 注入导致的白屏/崩溃弹窗 | `installer/tray_native_windows.go`、`main.go` 中 `app.runTrayNative()` |

> 仓库 `main` 另有 3 个提交（`fa92b72` P0/P1 → `6bfb0de` 中间态 `--disable-gpu` → `2d525ae` 纯 Win32 托盘）；patch 只保留最终自包含两枚，重放不会带中间态。

## 标准流程

```bash
# Linux（跳板机）：python3 + docker（自动用 golang 容器编 linux/amd64）
S=skills/many-mouth-patch/scripts/mm_patch.py
python3 "$S" audit-upstream
python3 "$S" apply --base-ref origin/main --branch workbuddy/main   # 重放+测试+构建 linux 产物
python3 "$S" build                                                 # 仅构建

# Windows（本机，装 ~/.workbuddy/skills/many-mouth-patch/）：
PY="$HOME/.workbuddy/binaries/python/envs/default/Scripts/python.exe"
S="$HOME/.workbuddy/skills/many-mouth-patch/scripts/mm_patch.py"
"$PY" "$S" audit-upstream                 # 审官方（退出码 10 全已修 / 11 部分 / 12 未修）
"$PY" "$S" apply --dry-run                # 预检：临时 worktree 看 patch 能否干净打（不改仓库）
"$PY" "$S" apply                          # 幂等打补丁 + 跑 xhx 测试 + 编译 Windows 产物
"$PY" "$S" build                          # 只编译（payload + ManyMouth-Setup.exe）
"$PY" "$S" deploy-local                   # 备份→停进程→替换本机 E:\Apps\ManyMouth
# 重启须走桌面快捷方式（P0CARD 置顶硬线：禁止会话内直接拉起 GUI）：
#   Start-Process explorer.exe "$env:APPDATA\Microsoft\Windows\Start Menu\Programs\ManyMouth.lnk"
```

退出码：`0` 成功｜`2` 参数/环境错｜`3` 补丁冲突已自动回滚（需人工移植）｜`4` 测试/编译失败。

## 官方修复怎么判（audit-upstream 逻辑，解决「更新时看官方是否已修」）

1. **代码探针是权威**（日志说了不算）：在目标 ref 源码做正则 AND-of-OR 组，全满足才判 `fixed_officially`：
   - `version_policy`：xhx 有 `version_policy` 端点 **且** 有 `currentClientVersion/policyVersion(` **且** 有 `refreshVersionPolicy|fetchVersionPolicy|versionPolicyPath`
   - `affinity`：xhx 有 `addEvent(..."affinity"...)` **且** 有 `xhxConversationKeyOf|xhxConversationLabel`
   - `native_tray`：有 `runTrayNative|tray_native_windows.go` **且** `main.go` 的 `wails.Run` 前 `if app.trayMode { ... return }`
2. **日志旁证**：匹配上游 Release notes（`gh api .../releases`，无 gh 时 urllib 自动兜底）与 `origin/main` commit message 关键词（中英文）；命中只提示人工复核。
3. **本机旁证**：读 `<安装目录>/data/gateway.log` 的 `version_policy`/`亲和切换`/`触发轮换` 计数；读 `%APPDATA%\ManyMouth-Setup.exe\EBWebView\Crashpad\reports` 最新 dmp 时间（纯 Win32 托盘后不应新增）。
4. `apply` 默认：`fixed_officially` 的补丁**跳过**（避免覆盖官方实现）；`partially_fixed` 试 `git apply --3way`，冲突立即 `--abort`+`checkout` 回滚；强制打用 `--keep-patched`。

## 判定陷阱（已实测）

- **不能用 `git apply --3way --check` 判「已打」**：已打补丁它也返回 0。判状态先 `git apply --check --reverse`（0=在位），再正向 `git apply --check`（0=可打），都非 0 = 冲突/脏。
- Git Bash `/tmp` 是 MSYS 虚拟路径，Windows 原生 python 读不到；临时 JSON 写工作区 `.workbuddy/tmp/`。
- `git fetch origin main` 走 HTTPS 常超时；脚本自动回退 SSH `git@github.com:taylorpelisse/Many-Mouth.git`（需 `~/.ssh/config` 配 `ssh.github.com:443`）。
- **构建前必须有 `web/admin/dist`**（`web/admin/embed.go` 的 `go:embed all:dist`，gitignore 产物）：缺失时 `ensure_admin_dist` 先 `npm ci && npm run build`（在 `web/admin`）；npm 不可用/失败则报错提示复制。`installer/frontend/dist` 缺失用 `installer/frontend/index.html` 兜底（CI 同样只拷 index.html）。
- **Go 版本**：`go.mod` 要 `go 1.26.0`。Windows 本机 Go 是 1.23.4 但 `GOTOOLCHAIN=auto` 自动切 1.26.0；Linux 跳板机无宿主机 Go，`go_run` 自动用 docker 镜像 `golang:1.26-alpine`（`MM_GO_IMAGE` 可覆盖，镜像源 `docker.1panel.live/library/golang:1.26-alpine`）。
- **补丁冲突不要硬打**：`apply` 常冲突自动 abort；人工参照 patch 把 2~4 处逻辑移植进新代码后 `check`。
- **部署后必须验收**（见下），且 **不要从 WorkBuddy 会话直接拉起 GUI**（`P0CARD.md` 置顶硬线）：改用 `Start-Process explorer.exe <快捷方式>`。

## 重放后验收

**Windows（本机）**

| 项 | 判据 |
|---|---|
| 版本与健康 | `curl -s http://127.0.0.1:18792/healthz` → `ok:true, version:<VERSION>, accounts>0` |
| 进程树 | `ManyMouth.exe` 父进程为 explorer（无 `tsbx` 模块）；`ManyMouth-Setup.exe --tray` 为其子进程且无 `tsbx` |
| WebView2 | ManyMouth 相关 `msedgewebview2.exe` 进程数 = **0**（纯 Win32 托盘） |
| 托盘窗口 | Win32 类 `ManyMouthTrayHost` 存在（`IsWindowVisible=False`），托盘图标 `IsPromoted=1` |
| 产物哈希 | `E:\Apps\ManyMouth\ManyMouth.exe` = `installer/payload/SHA256`；`ManyMouth-Setup.exe` = `installer/build/bin/ManyMouth-Setup.exe` |

**Linux（跳板机）**

| 项 | 判据 |
|---|---|
| 二进制 | `installer/payload/many-mouth-linux-amd64`（+ `updater-linux-amd64`）sha256/size 与构建输出一致 |
| 部署 | 替换 `/opt/many-mouth/bin/gateway` 并重建镜像 tag（如 `many-mouth:<VERSION>`）→ `docker compose up -d` 后 `curl 127.0.0.1:18792/healthz` 版本号一致（脚本不自动部署，需人工/另步） |

## 升级上游的标准动作

1. 拉上游：`git fetch origin main`（或让脚本 SSH 回退）
2. `audit-upstream` → 看哪个 patch `fixed_officially`
3. 未修 → `apply --base-ref origin/main --branch workbuddy/main` → 推 fork `workbuddy/main` 或合并回 `main`
4. 已修 → 不再重放该 patch；读官方实现确认行为一致后把本地相关测试/改动删除或合并
5. 本机部署：`deploy-local` → explorer 快捷方式重启 → 按上表验收
6. 发布：推 fork `CodeCoreLab/Many-Mouth` 或 GitHub Actions `Release Installer`（`gh workflow run "Release Installer" -R CodeCoreLab/Many-Mouth --ref main -f version=<x.y.z>`）

## 相关文件

- 网关自更新开关：`<安装目录>\.env` 的 `TRAE_MOUTH_DISABLE_SELF_UPDATE=1`（安装器托管 `install_mode=exe` 也会自动禁用自更新）
- 卸载/自启注册表：`HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\ManyMouth`、`HKCU\Software\Microsoft\Windows\CurrentVersion\Run\ManyMouth`
- 探针失配时：改 `mm_patch.py` 的 `PATCH_SPECS[*]["probes"]`，在「已打补丁 HEAD」与「未打补丁 origin/main」两侧各跑 `audit-upstream --ref ... --no-fetch` 验证一侧 `fixed_officially`(10) 另一侧 `not_fixed`(12)
