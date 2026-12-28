# 部署说明

Many Mouth 是单进程 Go 网关，管理台前端通过 `embed` 打进二进制，SQLite 数据库和 `master.key` 保存在数据目录。云端推荐 Docker Compose，其次 systemd + Nginx。

## 部署前准备

1. 复制环境变量文件：

```bash
cp .env.example .env
```

2. 至少修改以下项：

| 变量 | 建议值 | 说明 |
|---|---|---|
| `TRAE_MOUTH_HOST` | `0.0.0.0` | Docker Compose 已自动覆盖；裸机部署需要显式设置 |
| `TRAE_MOUTH_PORT` | `18792` | 管理台与 `/v1` 共用端口 |
| `TRAE_MOUTH_DATA_DIR` | `/app/data`（容器）或 `/opt/many-mouth/data` | 数据目录 |
| `TRAE_MOUTH_MASTER_KEY` | 32 字节密钥（`base64:`/`hex:`/64 位 hex） | 留空会自动生成 `data/master.key`，生成后需妥善备份 |
| `TRAE_MOUTH_ADMIN_PASSWORD` | 强密码 | 首次初始化管理员的密码；也可留空在面板首次访问时创建 |
| `TRAE_MOUTH_PUBLIC_BASE_URL` | `https://你的域名` | 对外访问地址 |
| `TRAE_MOUTH_TRUST_PROXY` | `1` | 在 Nginx/Caddy 反向代理后面时开启 |
| `TRAE_MOUTH_COOKIE_SECURE` | `auto` 或 `true` | HTTPS 访问时保持 `auto`/`true` |
| `TRAE_MOUTH_DISABLE_SELF_UPDATE` | `0` | 置 `1` 关闭网页端在线更新；安装器版由安装程序管理，自动关闭 |
| `TRAE_MOUTH_UPDATE_REPO` | `taylorpelisse/Many-Mouth` | 在线更新源；显式留空可关闭在线更新 |

`data/` 目录会在首次启动时自动创建，里面存放账号凭据、`master.key` 与数据库，请按下方「数据与备份」妥善备份。

## 方式一：Docker Compose（推荐）

```bash
cp .env.example .env
# 编辑 .env，至少设置管理员密码、主密钥和对外地址
# 注意：.env 里的 TRAE_MOUTH_HOST 可保留 127.0.0.1，Compose 会覆盖为 0.0.0.0
docker compose up -d --build
```

查看状态和日志：

```bash
docker compose ps
docker compose logs -f many-mouth
curl http://127.0.0.1:${TRAE_MOUTH_PORT:-18792}/healthz
```

数据持久化在命名卷 `many-mouth-data`（容器内 `/app/data`）。停止但保留数据：

```bash
docker compose down
```

清空数据（谨慎）：

```bash
docker compose down -v
```

容器使用非 root 用户 `many-mouth`，内置健康检查 `GET /healthz`；容器内同样支持面板在线更新（新版本写入容器层，`docker restart` 后保留）；需要关闭时设置 `TRAE_MOUTH_DISABLE_SELF_UPDATE=1`，改用新镜像重建容器升级。

## 方式二：Docker 直接运行

```bash
docker build -t many-mouth:latest .
docker run -d \
  --name many-mouth \
  --restart unless-stopped \
  -p 18792:18792 \
  --env-file .env \
  -e TRAE_MOUTH_HOST=0.0.0.0 \
  -e TRAE_MOUTH_DATA_DIR=/app/data \
  -v many-mouth-data:/app/data \
  many-mouth:latest
```

镜像内包含由 Node 构建的管理台静态资源、Linux 二进制以及 `user tool/` 登录助手；无需在宿主机安装 Go/Node。

## 方式三：systemd + Nginx（裸机 Linux）

### 1. 构建二进制

在有 Go 1.26+ 的机器上构建 Linux 二进制（前端需先构建，或直接使用源码里已带的 `web/admin/dist`）：

```bash
cd web/admin && npm ci && npm run build && cd ../..
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o many-mouth-linux-amd64 ./cmd/gateway
```

也可以直接在源码目录中执行 `go build -o many-mouth ./cmd/gateway`（需 Go 1.26+，`web/admin/dist` 已存在时不需要 Node）。

### 2. 安装文件

```bash
sudo useradd --system --home /opt/many-mouth --shell /usr/sbin/nologin many-mouth
sudo mkdir -p /opt/many-mouth/data
sudo cp many-mouth /opt/many-mouth/many-mouth
sudo cp .env.example /opt/many-mouth/.env
sudo cp -r "user tool" /opt/many-mouth/
sudo chown -R many-mouth:many-mouth /opt/many-mouth
sudo chmod 600 /opt/many-mouth/.env
```

编辑 `/opt/many-mouth/.env`，按需修改监听地址、管理员密码、主密钥与对外地址。

### 3. 安装 systemd 服务

```bash
sudo cp deploy/many-mouth.service /etc/systemd/system/many-mouth.service
# 允许 many-mouth 用户仅对 many-mouth.service 执行启停（面板在线更新自重启需要）
sudo cp deploy/50-many-mouth-self-update.rules /etc/polkit-1/rules.d/
sudo systemctl daemon-reload
sudo systemctl restart polkit
sudo systemctl enable --now many-mouth
sudo systemctl status many-mouth
curl http://127.0.0.1:18792/healthz
```

服务单元已设置 `SIGTERM` 优雅退出、崩溃自动重启、`LimitNOFILE=65536`、`ReadWritePaths=/opt/many-mouth`（整个安装目录可写：更新暂存目录在 `data/update/` 下，若只放行 `data` 会被单独 bind-mount，移动 `user tool/` 时跨挂载点报 `invalid cross-device link`）。此外面板在线更新由独立 `updater` 执行 `systemctl restart`，需要上面的 polkit 规则授权（或在 sudoers 中允许 `many-mouth` 免密执行 `systemctl restart many-mouth.service`）；同时保证服务用户对安装目录与 `VERSION` 有写权限（`chown -R many-mouth:many-mouth /opt/many-mouth`）。不需要在线自更新时可在 `.env` 中设置 `TRAE_MOUTH_DISABLE_SELF_UPDATE=1` 改用人工更新。

### 4. Nginx 反向代理

参考 `deploy/nginx.conf`，修改 `server_name` 和证书配置：

```bash
sudo cp deploy/nginx.conf /etc/nginx/conf.d/many-mouth.conf
# 编辑 server_name / TLS 证书
sudo nginx -t && sudo systemctl reload nginx
```

配置已关闭代理缓冲与缓存并延长读写超时，适配 SSE 流式输出；`client_max_body_size` 需不小于 `TRAE_MOUTH_MAX_REQUEST_BYTES`。HTTPS 可通过 Certbot 等工具签发证书。

## 方式四：直接前台运行

```bash
go build -o many-mouth ./cmd/gateway
./many-mouth -root .
```

默认读取当前目录 `.env`，监听 `127.0.0.1:18792`；仅适合本机调试或配合 systemd/supervisor 手动托管。

## 方式五：Windows 安装器（exe）

从 GitHub Release 下载 `ManyMouth-Setup.exe`，双击运行：

- 未安装过走 Install；检测到已安装（卸载注册表项或默认目录里的 `ManyMouth.exe`）自动走 Update；运行 `ManyMouth-Setup.exe --uninstall`（或 `/uninstall`）走 Uninstall。界面标题与按钮为 Install / Update / Uninstall。
- 默认安装到 `%LOCALAPPDATA%\Programs\ManyMouth`，写入 `ManyMouth.exe`（内嵌管理台前端）、`VERSION`、`install_mode`、`ManyMouth.ico`、`ManyMouth-Setup.exe` 与 `data/`；按选项写开机自启（`HKCU\Software\Microsoft\Windows\CurrentVersion\Run` 的 `ManyMouth` 值）、桌面与开始菜单快捷方式（带 `-root <目录> -open`），并注册卸载项 `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\ManyMouth`。
- 安装完成后启动网关（默认 `127.0.0.1:18792`），托盘图标只在网关运行时显示；网关启动时会拉起 `ManyMouth-Setup.exe --tray` 作为纯托盘宿主。托盘右键是自绘卡片菜单（开机启动用绿色/红色对勾图标表示开关状态）：启动网关 / 检查更新 / 开机启动 / 重启网关 / 关闭网关。
- 安装版网关启动时识别 `install_mode`，管理台「设置 → 版本更新」会提示由安装程序管理并禁用网页端的自动/在线更新；更新走托盘：启动 5 秒后自动检查一次、之后每小时一次，发现新版本弹 Windows 系统通知；点通知或托盘「检查更新 / 下载更新」都会打开 GitHub Release 页面，下载新版 `ManyMouth-Setup.exe` 后运行安装包走 Update 模式，沿用原安装目录且保留 `data/`。
- 卸载会停网关、按选项把三端账号导出成桌面 zip（调用内嵌网关 `-export-accounts`，没有账号时不生成文件）、删除注册表项、快捷方式与安装目录。
- 配置文件与数据都在安装目录：可放 `<安装目录>\.env` 或在面板设置里调整监听地址、主密钥等；数据默认在 `<安装目录>\data\`，升级不覆盖。

安装器的构建与细节见 `installer/README.md`。

## 外置更新工具（Linux / Windows / macOS 直接部署）

随 Release 一起提供单文件 `external_update.py`，只依赖 Python 3.8+ 标准库，不经过管理台站内更新。它**内嵌了对应版本的完整安装包**，运行时离线部署，不访问 GitHub，不受 Release 下载限流影响。适用于 zip / systemd / 直接前台运行等非安装器部署；Windows 安装器（exe）自带托盘更新，不需要它。

```bash
python3 external_update.py                    # 用内嵌包升级当前安装
python3 external_update.py -root /opt/many-mouth
python3 external_update.py -check             # 只显示内嵌版本与当前版本
python3 external_update.py -force             # 版本已相同也重装覆盖（修复用）
python3 external_update.py -local ManyMouth.zip  # 改用本地安装包
```

Release 里的 `external_update.py` 已内嵌该 Release 的版本；仓库里的 `external_update.py` 是模板，发布构建时由 `scripts/build_external_update.py --zip ManyMouth.zip --output external_update.py` 注入安装包。

工具会自动探测安装目录：Linux 读 systemd 单元的 `ExecStart` / `WorkingDirectory` / `-root`，Windows 读卸载注册表 `InstallLocation` 与默认安装目录，macOS 读常见路径，再回退到脚本所在目录和当前目录；自动找不到时会提示手动输入目录地址（也可用 `-root` 直接指定）。

更新过程会修复 systemd 的 `Restart=always` / `KillMode=process` / `ReadWritePaths=<安装目录>`、写入仅允许本服务启停的 polkit 规则（`/etc/polkit-1/rules.d/49-<服务名>-self-update.rules`）、恢复程序文件属主为服务运行用户、清理上次更新失败的 `data/update/` 残留、停止服务、覆盖程序文件（保留 `data/`、`.env`、`master.key` 等运行数据与凭据）并重启服务。当前版本已不低于内嵌版本时（例如已装 0.2.1 的用户运行重打包后的 0.2.1 工具）不会覆盖文件，但同样会修复上述 systemd / polkit / 文件属主配置、清理失败的更新残留并重启一次服务使其生效，之后可直接在面板在线更新；需要覆盖程序文件本身时加 `-force`。Linux 上修复配置需要 root 权限，请用 `sudo` 运行本工具。

## 首次访问

- 管理台：`http://服务器地址:18792/admin`（或通过反向代理域名 `/admin`）
- 健康检查：`GET /healthz`
- 首次打开管理台创建管理员（或使用 `.env` 中 `TRAE_MOUTH_ADMIN_PASSWORD` 对应的账号），随后在面板内添加模型上游/账号与业务 API Key。
- API 基础地址：`http://服务器地址:18792/v1`。

## 数据与备份

运行数据在 `<TRAE_MOUTH_DATA_DIR>`，包含：

- `trae_mouth.db` 及 WAL 文件（账号、Key、用量、设置等）
- `master.key`（若未通过环境变量提供主密钥）
- `media/` 生成文件等

备份建议（先停服务，避免复制到不一致的 WAL）：

```bash
# Docker Compose 命名卷备份
docker compose stop many-mouth
docker run --rm \
  -v many-mouth-data:/data \
  -v "$PWD":/backup \
  alpine tar czf /backup/many-mouth-data-$(date +%Y%m%d-%H%M%S).tar.gz -C /data .
docker compose start many-mouth
```

裸机可停止服务后打包 `/opt/many-mouth/data`；如果安装了 `sqlite3`，也可用 `sqlite3 data/trae_mouth.db ".backup backup.db"` 做在线备份。不要只备份 `.db` 而遗漏 `master.key`，否则账号密钥与本地上游密钥将无法解密。

## 镜像

多架构镜像（`linux/amd64`、`linux/arm64`）发布在 GHCR：

```
ghcr.io/taylorpelisse/many-mouth
```

## 常见问题

- **外部访问不到**：确认 `TRAE_MOUTH_HOST=0.0.0.0`、端口映射/防火墙及反向代理已放行。
- **登录后接口返回 403 CSRF**：反向代理需要保留 Cookie，并正确透传 `Host`、`X-Forwarded-Proto`。
- **流式响应卡住或一次性返回**：Nginx 需关闭 `proxy_buffering` 并延长读写超时（见 `deploy/nginx.conf`）。
- **容器重启后数据丢失**：确认挂载了 `/app/data` 卷，且 `TRAE_MOUTH_DATA_DIR=/app/data`。
- **容器重建后回到镜像版本**：容器内在线更新写入容器层，`docker restart` 保留；重新 `docker compose up --pull` 重建容器会回到镜像版本（镜像已发布新版本时同样完成升级）。
- **Windows 安装版面板里不能自动更新**：安装器写入 `install_mode` 后网页端自更新会被禁用，请用托盘菜单「检查更新」打开 Release 页面下载新版安装包，再运行安装包走 Update 模式覆盖安装，数据目录保持不变。
- **登录助手下载 404**：确认根目录存在 `user tool/login_helper.py`（Docker 镜像已内置）。
