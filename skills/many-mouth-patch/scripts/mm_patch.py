#!/usr/bin/env python3
"""many-mouth 本地补丁重放与官方修复核查工具（仅标准库）。

子命令：
  audit-upstream   抓取上游日志（Release notes + commit log）与代码探针，判断官方是否已修复各补丁点
  check            检查各补丁在当前工作区/指定 ref 是否已应用、关键标记是否在位
  apply            在上游新基线上重放补丁（幂等；官方已修默认跳过；冲突自动 abort 回滚）；可选测试与编译
  build            编译 Windows 网关 payload + 纯 Win32 托盘安装器 exe
  deploy-local     备份并替换本机 E:/Apps/ManyMouth 二进制（不自动重启，重启须走桌面快捷方式/explorer）

退出码：0 成功；2 参数/环境错误；3 补丁冲突或官方已修需人工确认；4 测试/编译失败。
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
from datetime import datetime
from pathlib import Path

SKILL_DIR = Path(__file__).resolve().parent.parent
PATCH_DIR = SKILL_DIR / "patches"
UPSTREAM_REPO = "taylorpelisse/Many-Mouth"


def _detect_repo() -> str:
    """仓库默认路径：MM_REPO 环境变量优先；其次从脚本位置向上找 go.mod + internal/backends/xhx。"""
    env = os.environ.get("MM_REPO")
    if env:
        return env
    for p in Path(__file__).resolve().parents:
        if (p / "go.mod").is_file() and (p / "internal" / "backends" / "xhx").is_dir():
            return str(p)
    return r"E:\WorkBuddy\2026-12-29-16-40-06\many-mouth"


DEFAULT_REPO = _detect_repo()
LOCAL_INSTALL_DIR = os.environ.get("MM_INSTALL_DIR") or (r"E:\Apps\ManyMouth" if os.name == "nt" else "/opt/many-mouth")
PATCH_PREFIX = "workbuddy/"

# 每个补丁点：补丁文件、作用说明、上游日志关键词、代码探针（target ref 下是否已具备等价能力）
PATCH_SPECS = [
    {
        "id": "P0P1-xhx",
        "file": "0001-xhx-version-policy-and-affinity.patch",
        "title": "xhx 客户端版本策略动态拉取 + 会话亲和事件补齐",
        "log_patterns": {
            "version_policy": [
                r"version_policy", r"版本策略", r"客户端版本", r"client[-_ ]version",
                r"X-Client-Version", r"版本头",
            ],
            "affinity": [
                r"会话亲和", r"会话粘性", r"粘性会话", r"换号.{0,8}解绑", r"轮换.{0,8}解绑",
                r"ConversationAffinity", r"ConversationKey", r"session.{0,10}affinity",
            ],
        },
        "probes": [
            {
                "key": "version_policy",
                "label": "xhx 动态拉取 /api/web/client/v1/version_policy 并用于版本头",
                # 同时满足：目录里存在 version_policy 端点字符串 且 不再只用写死版本（currentClientVersion 或 policy 函数被 clientHeaders 调用）
                "any_all": [
                    [r"version_policy"],
                    [r"currentClientVersion|versionPolicy\(|policyVersion\("],
                    [r"refreshVersionPolicy|fetchVersionPolicy|versionPolicyPath"],
                ],
                "paths": ["internal/backends/xhx"],
            },
            {
                "key": "affinity",
                "label": "xhx 粘性会话换号/轮换写 affinity 事件，会话键回退 helper 到位",
                "any_all": [
                    # 任一 xhx Go 文件出现 addEvent(... "affinity" ...)（基线 0 命中）
                    [r'addEvent\([^)\n]*"affinity"'],
                    # 任一 xhx Go 文件出现会话键回退 helper / 标签函数（基线 0 命中）
                    [r"xhxConversationKeyOf|xhxConversationLabel"],
                ],
                "paths": ["internal/backends/xhx"],
            },
        ],
        "tests": [
            "TestVersionPolicyUpdatesClientVersion",
            "TestVersionPolicyInvalidKeepsFallback",
            "TestVersionPolicyFailureKeepsLastSuccess",
            "TestConversationAffinitySwitchAndRotateEvents",
        ],
    },
    {
        "id": "P2-native-tray",
        "file": "0002-installer-native-tray.patch",
        "title": "安装器 --tray 纯 Win32 托盘宿主（不用 WebView2，免疫 tsbx 注入白屏/崩溃）",
        "log_patterns": {
            "native_tray": [
                r"白屏", r"WebView2.{0,20}(崩溃|crash|进程)", r"托盘.{0,12}(崩溃|闪退|卡死)",
                r"GPU process", r"disable-gpu", r"纯 Win32", r"原生托盘",
            ],
        },
        "probes": [
            {
                "key": "native_tray",
                "label": "--tray 模式不创建 WebView2（纯 Win32 原生托盘）",
                "require_files_absent_or": None,
                "any_all": [
                    [r"runTrayNative|tray_native_windows\.go"],
                ],
                "paths": ["installer/main.go", "installer/tray_native_windows.go"],
                # 还要求 main.go 中 --tray 在 wails.Run 之前 return（否则仍会创建 WebView2）
                "extra_check": "tray_returns_before_wails",
            },
        ],
        "tests": [],
    },
]


def run(cmd, cwd=None, check=False, timeout=120, env=None):
    p = subprocess.run(
        [str(x) for x in cmd],
        cwd=str(cwd) if cwd else None,
        capture_output=True,
        text=True,
        encoding="utf-8",
        errors="replace",
        timeout=timeout,
        env=env,
    )
    if check and p.returncode != 0:
        raise RuntimeError(f"命令失败({p.returncode}): {' '.join(map(str, cmd))}\n{p.stdout}\n{p.stderr}")
    return p


def die(msg: str, code: int = 2):
    print(f"[FAIL] {msg}", file=sys.stderr)
    sys.exit(code)


def find_go() -> str | None:
    """返回本机 go 可执行路径；没有则返回 None（Linux 走 docker golang 镜像）。"""
    candidates = [
        os.environ.get("MM_GO_BIN", ""),
        shutil.which("go") or "",
    ]
    # WorkBuddy 本地 Go 安装位置（按 HOME 推导，不写死用户名）
    home = Path.home()
    for p in (home / ".workbuddy" / "binaries" / "go" / "bin" / ("go.exe" if os.name == "nt" else "go"),
              home / "go" / "bin" / ("go.exe" if os.name == "nt" else "go")):
        candidates.append(str(p))
    for c in candidates:
        if c and Path(c).is_file():
            return c
    if os.name != "nt" and shutil.which("docker"):
        return None  # 运行时用容器
    die("未找到 go 可执行文件（设置 MM_GO_BIN，或 Linux 上安装 docker 用 golang 镜像）")
    return None


def _go_image() -> str:
    """Linux 容器构建用的 golang 镜像：MM_GO_IMAGE 优先，其次找本地已有（docker.1panel.live 镜像源）。"""
    if os.environ.get("MM_GO_IMAGE"):
        return os.environ["MM_GO_IMAGE"]
    for img in ("golang:1.26-alpine", "docker.1panel.live/library/golang:1.26-alpine",
                "registry.cn-hangzhou.aliyuncs.com/library/golang:1.26-alpine"):
        if run(["docker", "image", "inspect", img], timeout=15).returncode == 0:
            return img
    return "docker.1panel.live/library/golang:1.26-alpine"


def go_run(repo: Path, sh_args: str, timeout: int = 900, extra_mounts: list[str] | None = None):
    """统一跑 go 命令：本机 go 直接执行；无本机 go（Linux 跳板机）则在 golang 容器里跑 linux/amd64。"""
    go_bin = find_go()
    env = os.environ.copy()
    if go_bin:
        import shlex
        env["PATH"] = str(Path(go_bin).parent) + os.pathsep + env.get("PATH", "")
        env.setdefault("GOTOOLCHAIN", "auto")
        return run([go_bin, *shlex.split(sh_args)], cwd=repo, env=env, timeout=timeout)
    # 容器路径
    img = _go_image()
    cache = Path.home() / ".cache" / "mm-go-build"
    gocache, gomod = cache / "gocache", cache / "gomod"
    gocache.mkdir(parents=True, exist_ok=True)
    gomod.mkdir(parents=True, exist_ok=True)
    vols = ["-v", f"{repo}:/src", "-v", f"{gocache}:/gocache", "-v", f"{gomod}:/gomod"]
    for m in (extra_mounts or []):
        vols += ["-v", m]
    cmd = ["docker", "run", "--rm", *vols, "-w", "/src",
           "-e", "CGO_ENABLED=0", "-e", "GOOS=linux", "-e", "GOARCH=amd64",
           "-e", "GOPROXY=https://goproxy.cn,direct", "-e", "GOSUMDB=sum.golang.org",
           "-e", "GOCACHE=/gocache", "-e", "GOMODCACHE=/gomod", "-e", "HOME=/tmp",
           img, "sh", "-c", f"go {sh_args}"]
    return run(cmd, timeout=timeout)


def git(repo: Path, *args, check=False, timeout=120):
    try:
        return run(["git", "-C", repo, *args], check=check, timeout=timeout)
    except subprocess.TimeoutExpired:
        if check:
            raise RuntimeError(f"git 超时: git -C {repo} {' '.join(map(str, args))}")
        # 非 check 场景：返回一个失败结果，由调用方走回退分支（如 fetch 超时→SSH/remote API）
        class _TimeoutResult:
            returncode = 124
            stdout = ""
            stderr = "timeout"
        return _TimeoutResult()


def git_ref_file(repo: Path, ref: str, rel: str) -> str | None:
    p = git(repo, "show", f"{ref}:{rel}")
    return p.stdout if p.returncode == 0 else None


def git_ref_files_matching(repo: Path, ref: str, rel_paths: list[str], groups: list[list[str]]) -> dict:
    """在 ref 的指定文件/目录中搜索 AND-of-OR 正则组：外层列表为 AND 关系，内层列表为 OR 关系。

    返回 {组索引字符串: [命中的文件:行]}，便于上层判断每组是否至少命中一次。
    """
    flat_pats = sorted({p for g in groups for p in g})
    out = {str(i): [] for i in range(len(groups))}
    tree = git(repo, "ls-tree", "-r", "--name-only", ref, check=True).stdout.splitlines()
    targets = []
    for t in tree:
        for rp in rel_paths:
            if t == rp or t.startswith(rp.rstrip("/") + "/"):
                if t.endswith(".go"):
                    targets.append(t)
                    break
    for t in targets:
        content = git_ref_file(repo, ref, t)
        if not content:
            continue
        for gi, group in enumerate(groups):
            found = []
            for pat in group:
                rx = re.compile(pat)
                m = rx.search(content)
                if m:
                    ln = content.count("\n", 0, m.start()) + 1
                    line = content.splitlines()[ln - 1].strip()
                    found.append(f"{t}:{ln}: [{pat}] {line[:120]}")
            if found:
                out[str(gi)].append(found[0])
    return out


def patch_status(repo: Path, patch_file: Path) -> str:
    """返回 applied / clean_to_apply / conflict（先查 reverse 再查正向，勿用 --3way --check）。"""
    rev = git(repo, "apply", "--check", "--reverse", str(patch_file))
    if rev.returncode == 0:
        return "applied"
    fwd = git(repo, "apply", "--check", str(patch_file))
    if fwd.returncode == 0:
        return "clean_to_apply"
    # 再看 3way 能否自动合并（只检查不写工作区：用临时 index 或先探测 --check --3way 结合非零判断）
    # 注意：--3way --check 对已应用补丁也返回 0，因此只在上面两条都不成立时才看它的报错是否真冲突
    return "conflict_or_dirty"


def probe_check(repo: Path, ref: str, probe: dict) -> dict:
    hits = git_ref_files_matching(repo, ref, probe["paths"], probe["any_all"])
    matched_all = all(len(hits.get(str(i), [])) > 0 for i in range(len(probe["any_all"])))
    extra_ok = True
    extra_msg = ""
    if probe.get("extra_check") == "tray_returns_before_wails":
        main_go = git_ref_file(repo, ref, "installer/main.go") or ""
        # 判定 main() 里 wails.Run 之前存在 trayMode 分支且含 return
        idx_run = main_go.find("wails.Run(")
        head = main_go[:idx_run] if idx_run >= 0 else main_go
        m = re.search(r"if\s+app\.trayMode\s*\{([\s\S]*?)\n\t\}", head)
        extra_ok = bool(m and "return" in m.group(1))
        extra_msg = "main.go 中 --tray 在 wails.Run 前直接 return" if extra_ok else "main.go 中 --tray 未在 wails.Run 前退出（仍可能创建 WebView2）"
    code_fixed = matched_all and extra_ok
    # 部分满足（有些探针命中但未全部满足）
    partial = any(len(v) > 0 for v in hits.values()) and not code_fixed
    return {
        "key": probe["key"],
        "label": probe["label"],
        "code_fixed": code_fixed,
        "partial": partial,
        "extra_msg": extra_msg,
        "hits": {k: v[:3] for k, v in hits.items()},
    }


def _fetch_releases_urllib(limit: int) -> list:
    """无 gh CLI 时（如 Linux 跳板机）用 urllib 读 GitHub Releases API（公开仓库免 token）。"""
    import urllib.request
    url = f"https://api.github.com/repos/{UPSTREAM_REPO}/releases?per_page={limit}"
    req = urllib.request.Request(url, headers={"User-Agent": "many-mouth-patch", "Accept": "application/vnd.github+json"})
    with urllib.request.urlopen(req, timeout=30) as r:
        data = json.loads(r.read().decode("utf-8"))
    return [{"tag_name": x.get("tag_name"), "published_at": x.get("published_at") or "", "body": x.get("body") or ""} for x in data]


def fetch_upstream_logs(repo: Path, limit: int = 8, ref: str = "origin/main") -> dict:
    """获取上游最近 Release notes 与最近 commit messages。"""
    result = {"releases": [], "commits": [], "errors": []}
    # 1) GitHub Releases
    try:
        p = run(["gh", "api", f"repos/{UPSTREAM_REPO}/releases?per_page={limit}",
                 "--jq", ".[] | {tag_name, published_at, body}"], timeout=30)
        if p.returncode == 0 and p.stdout.strip():
            # --jq 输出多个 JSON 对象（非数组），用 decoder 逐个解析
            dec = json.JSONDecoder()
            s = p.stdout.strip()
            idx = 0
            while idx < len(s):
                while idx < len(s) and s[idx].isspace():
                    idx += 1
                if idx >= len(s):
                    break
                obj, end = dec.raw_decode(s, idx)
                result["releases"].append(obj)
                idx = end
        else:
            # gh 不可用/失败 → urllib 兜底
            result["releases"] = _fetch_releases_urllib(limit)
            if not result["releases"]:
                result["errors"].append(f"gh release: {p.stderr.strip()[:200]}")
    except FileNotFoundError:
        try:
            result["releases"] = _fetch_releases_urllib(limit)
        except Exception as e:
            result["errors"].append(f"release urllib: {e}")
    except Exception as e:
        result["errors"].append(f"gh release exc: {e}")

    # 2) 上游 commits（git log origin/main 或 FETCH_HEAD）
    logp = git(repo, "log", "--format=%H%x1f%ad%x1f%s%x1f%b%x1e", "--date=short", "-n", str(limit * 3), ref)
    if logp.returncode == 0:
        for rec in logp.stdout.strip("\x1e\n").split("\x1e"):
            parts = rec.strip("\n").split("\x1f")
            if len(parts) >= 4:
                sha, date, subj, body = parts[0][:10], parts[1], parts[2], parts[3]
                result["commits"].append({"sha": sha, "date": date, "subject": subj, "body": body.strip()})
    return result


def audit_upstream(repo: Path, ref: str, do_fetch: bool, limit: int) -> dict:
    if do_fetch:
        fp = git(repo, "fetch", "origin", "main", timeout=30)
        if fp.returncode != 0:
            # HTTPS 直连超时是常态，回退走 SSH（~/.ssh/config 已配 ssh.github.com:443）
            fp2 = git(repo, "fetch", f"git@github.com:{UPSTREAM_REPO}.git",
                      f"main:refs/remotes/origin/main", timeout=45)
            if fp2.returncode != 0:
                print(f"[WARN] 拉取上游失败（HTTPS 与 SSH 均未通，继续使用本地 origin/main）："
                      f"{fp.stderr.strip()[:150]} | {fp2.stderr.strip()[:150]}", file=sys.stderr)

    ver = git(repo, "rev-parse", "--short", ref, check=True).stdout.strip()
    verfile = git_ref_file(repo, ref, "VERSION")
    logs = fetch_upstream_logs(repo, limit, ref)
    items = []

    for spec in PATCH_SPECS:
        probes_res = [probe_check(repo, ref, pr) for pr in spec["probes"]]
        code_all_fixed = all(r["code_fixed"] for r in probes_res)
        code_any = any(r["code_fixed"] or r["partial"] for r in probes_res)

        # 日志匹配：区分「在补丁基线之后的日志」与全部最近日志（也一并列出，便于看官方历史是否提过）
        matched_logs = {}
        for sub_key, pats in spec["log_patterns"].items():
            mlogs = []
            for r in logs["releases"]:
                body = r.get("body") or ""
                for pat in pats:
                    if re.search(pat, body, re.I):
                        # 提取含关键词的那一行
                        line = next((ln.strip() for ln in body.splitlines() if re.search(pat, ln, re.I)), "")
                        mlogs.append({"source": f"Release {r['tag_name']} ({r['published_at'][:10]})", "pattern": pat, "text": line[:200]})
                        break
            for c in logs["commits"]:
                text = c["subject"] + "\n" + (c.get("body") or "")
                for pat in pats:
                    if re.search(pat, text, re.I):
                        mlogs.append({"source": f"Commit {c['sha']} ({c['date']})", "pattern": pat, "text": c["subject"][:200]})
                        break
            matched_logs[sub_key] = mlogs[:10]

        # 综合判定：
        # fixed_officially = 代码探针全部满足（权威判据：日志说了不算，代码真有才算）
        # log_only_claim = 日志有提及但代码探针未全部满足（需人工复核）
        if code_all_fixed:
            verdict = "fixed_officially"
            advice = "官方代码已具备等价能力：默认跳过重放本地补丁，避免覆盖/破坏官方实现"
        elif code_any:
            verdict = "partially_fixed"
            advice = "官方代码只覆盖了部分点：需人工判断合并或重放（apply 默认尝试 --3way，冲突自动回滚）"
        else:
            verdict = "not_fixed"
            advice = "代码探针未命中官方修复：建议继续重放本地补丁"

        items.append({
            "id": spec["id"],
            "file": spec["file"],
            "title": spec["title"],
            "verdict": verdict,
            "code_all_fixed": code_all_fixed,
            "advice": advice,
            "probes": probes_res,
            "matched_upstream_logs": matched_logs,
        })

    # 本机运行日志旁证（只读，不存在则跳过）
    runtime_evidence = []
    gw_log = Path(LOCAL_INSTALL_DIR) / "data" / "gateway.log"
    if gw_log.is_file():
        try:
            tail = gw_log.read_text(encoding="utf-8", errors="replace")[-200_000:]
            for kw in ("version_policy", "亲和切换", "触发轮换"):
                cnt = tail.count(kw)
                runtime_evidence.append(f"{gw_log.name} 含 '{kw}' 次数: {cnt}")
        except Exception as e:
            runtime_evidence.append(f"读 gateway.log 失败: {e}")
    mm_setup_log = Path(os.environ.get("APPDATA", "")) / "ManyMouth-Setup.exe" / "EBWebView" / "Crashpad" / "reports"
    if mm_setup_log.is_dir():
        dmps = sorted(mm_setup_log.glob("*.dmp"), key=lambda p: p.stat().st_mtime, reverse=True)
        if dmps:
            import datetime
            dt = datetime.datetime.fromtimestamp(dmps[0].stat().st_mtime).strftime("%Y-%m-%d %H:%M:%S")
            runtime_evidence.append(f"安装器 WebView2 崩溃转储共 {len(dmps)} 个，最新时间 {dt}（若启用纯 Win32 托盘后不再新增即为未复现）")

    return {
        "target_ref": ref,
        "target_sha": ver,
        "target_version": (verfile or "").strip(),
        "upstream_errors": logs["errors"],
        "runtime_evidence": runtime_evidence,
        "items": items,
    }


def _http_json(url: str, retries: int = 3):
    """GET JSON：优先 gh api（已登录、走对代理），无 gh 或失败再 urllib（带重试，跳板机 TLS 偶发超时）。"""
    if shutil.which("gh") and url.startswith("https://api.github.com/"):
        p = run(["gh", "api", url[len("https://api.github.com/"):]], timeout=30)
        if p.returncode == 0 and p.stdout.strip():
            try:
                return json.loads(p.stdout)
            except Exception:
                pass
    import urllib.request, time as _t
    last = None
    for i in range(retries):
        try:
            req = urllib.request.Request(url, headers={"User-Agent": "many-mouth-patch", "Accept": "application/vnd.github+json"})
            with urllib.request.urlopen(req, timeout=60) as r:
                return json.loads(r.read().decode("utf-8"))
        except Exception as e:
            last = e
            _t.sleep(1.5 * (i + 1))
    raise last


def _http_text(url: str, retries: int = 3) -> str:
    """GET 文本：raw.githubusercontent.com 优先 gh api contents，无 gh 再 urllib（带重试）。"""
    if shutil.which("gh") and "raw.githubusercontent.com/" in url:
        rest = url.split("raw.githubusercontent.com/", 1)[1]
        parts = rest.split("/", 3)  # owner repo sha path
        if len(parts) == 4:
            p = run(["gh", "api", f"repos/{parts[0]}/{parts[1]}/contents/{parts[3]}?ref={parts[2]}",
                     "-H", "Accept: application/vnd.github.raw"], timeout=30)
            if p.returncode == 0:
                return p.stdout
    import urllib.request, time as _t
    last = None
    for i in range(retries):
        try:
            req = urllib.request.Request(url, headers={"User-Agent": "many-mouth-patch"})
            with urllib.request.urlopen(req, timeout=60) as r:
                return r.read().decode("utf-8", errors="replace")
        except Exception as e:
            last = e
            _t.sleep(1.5 * (i + 1))
    raise last


def _remote_dir_list(sha: str, dirpath: str, cache: dict) -> list[str]:
    """用 contents API 列目录下的 .go 文件（单层，返回 path 列表）；树 API 递归 JSON 太大在弱网易超时。"""
    key = ("ls", dirpath)
    if key in cache:
        return cache[key]
    url = f"https://api.github.com/repos/{UPSTREAM_REPO}/contents/{dirpath}?ref={sha}"
    files: list[str] = []
    try:
        data = _http_json(url)
        if isinstance(data, list):
            files = [x["path"] for x in data if isinstance(x, dict) and x.get("type") == "file" and x.get("path", "").endswith(".go")]
    except Exception:
        files = []
    cache[key] = files
    return files


def _remote_raw(sha: str, path: str, cache: dict) -> str:
    if path not in cache:
        try:
            cache[path] = _http_text(f"https://raw.githubusercontent.com/{UPSTREAM_REPO}/{sha}/{path}")
        except Exception:
            cache[path] = ""  # 404（文件不存在）视为空
    return cache[path]


def _remote_probe_check(sha: str, cache: dict, probe: dict) -> dict:
    """GitHub API/raw 模式下的探针：与 git_ref_files_matching 判定逻辑一致。"""
    groups = probe["any_all"]
    hits = {str(i): [] for i in range(len(groups))}
    # 收集目标 .go 文件：目录按 contents API 列，具体 .go 文件直接取
    targets: list[str] = []
    for rp in probe["paths"]:
        if rp.endswith(".go"):
            targets.append(rp)
        else:
            targets.extend(_remote_dir_list(sha, rp, cache))
    for t in targets:
        content = _remote_raw(sha, t, cache)
        if not content:
            continue
        for gi, group in enumerate(groups):
            for pat in group:
                m = re.compile(pat).search(content)
                if m:
                    ln = content.count("\n", 0, m.start()) + 1
                    line = content.splitlines()[ln - 1].strip()
                    hits[str(gi)].append(f"{t}:{ln}: [{pat}] {line[:120]}")
                    break
    matched_all = all(len(hits.get(str(i), [])) > 0 for i in range(len(groups)))
    extra_ok, extra_msg = True, ""
    if probe.get("extra_check") == "tray_returns_before_wails":
        main_go = _remote_raw(sha, "installer/main.go", cache)
        idx_run = main_go.find("wails.Run(")
        head = main_go[:idx_run] if idx_run >= 0 else main_go
        m = re.search(r"if\s+app\.trayMode\s*\{([\s\S]*?)\n\t\}", head)
        extra_ok = bool(m and "return" in m.group(1))
        extra_msg = "main.go 中 --tray 在 wails.Run 前直接 return" if extra_ok else "main.go 中 --tray 未在 wails.Run 前退出（仍可能创建 WebView2）"
    code_fixed = matched_all and extra_ok
    partial = any(len(v) > 0 for v in hits.values()) and not code_fixed
    return {"key": probe["key"], "label": probe["label"], "code_fixed": code_fixed, "partial": partial,
            "extra_msg": extra_msg, "hits": {k: v[:3] for k, v in hits.items()}}


def _verdict(code_all_fixed: bool, code_any: bool) -> tuple[str, str]:
    if code_all_fixed:
        return "fixed_officially", "官方代码已具备等价能力：默认跳过重放本地补丁，避免覆盖/破坏官方实现"
    if code_any:
        return "partially_fixed", "官方代码只覆盖了部分点：需人工判断合并或重放（apply 默认尝试 --3way，冲突自动回滚）"
    return "not_fixed", "代码探针未命中官方修复：建议继续重放本地补丁"


def audit_upstream_remote(limit: int = 8) -> dict:
    """不经 git：直接读 GitHub 上游（taylorpelisse/Many-Mouth）main 的源码、VERSION、Release 与 commit。"""
    first = _http_json(f"https://api.github.com/repos/{UPSTREAM_REPO}/commits?per_page=1")
    sha = first[0]["sha"]
    cache: dict = {}
    try:
        version = _remote_raw(sha, "VERSION", cache).strip()
    except Exception:
        version = ""
    releases = [{"tag_name": x.get("tag_name"), "published_at": x.get("published_at") or "", "body": x.get("body") or ""}
                for x in _http_json(f"https://api.github.com/repos/{UPSTREAM_REPO}/releases?per_page={limit}")]
    commits = [{"sha": c["sha"][:10], "date": (c["commit"]["author"].get("date") or "")[:10], "subject": (c["commit"]["message"] or "").splitlines()[0], "body": "\n".join((c["commit"]["message"] or "").splitlines()[1:]).strip()}
               for c in _http_json(f"https://api.github.com/repos/{UPSTREAM_REPO}/commits?per_page={limit * 3}")]
    logs = {"releases": releases, "commits": commits, "errors": []}
    items = []
    for spec in PATCH_SPECS:
        probes_res = [_remote_probe_check(sha, cache, pr) for pr in spec["probes"]]
        code_all_fixed = all(r["code_fixed"] for r in probes_res)
        code_any = any(r["code_fixed"] or r["partial"] for r in probes_res)
        matched_logs = {}
        for sub_key, pats in spec["log_patterns"].items():
            mlogs = []
            for r in logs["releases"]:
                body = r.get("body") or ""
                for pat in pats:
                    if re.search(pat, body, re.I):
                        line = next((ln.strip() for ln in body.splitlines() if re.search(pat, ln, re.I)), "")
                        mlogs.append({"source": f"Release {r['tag_name']} ({r['published_at'][:10]})", "pattern": pat, "text": line[:200]})
                        break
            for c in logs["commits"]:
                text = c["subject"] + "\n" + c.get("body", "")
                for pat in pats:
                    if re.search(pat, text, re.I):
                        mlogs.append({"source": f"Commit {c['sha']} ({c['date']})", "pattern": pat, "text": c["subject"][:200]})
                        break
            matched_logs[sub_key] = mlogs[:10]
        verdict, advice = _verdict(code_all_fixed, code_any)
        items.append({"id": spec["id"], "file": spec["file"], "title": spec["title"], "verdict": verdict,
                      "code_all_fixed": code_all_fixed, "advice": advice, "probes": probes_res, "matched_upstream_logs": matched_logs})
    return {"target_ref": f"github:{UPSTREAM_REPO}@main", "target_sha": sha[:7], "target_version": version,
            "upstream_errors": [], "runtime_evidence": _runtime_evidence(), "items": items}


def _runtime_evidence() -> list:
    ev = []
    gw_log = Path(LOCAL_INSTALL_DIR) / "data" / "gateway.log"
    if gw_log.is_file():
        try:
            tail = gw_log.read_text(encoding="utf-8", errors="replace")[-200_000:]
            for kw in ("version_policy", "亲和切换", "触发轮换"):
                ev.append(f"{gw_log.name} 含 '{kw}' 次数: {tail.count(kw)}")
        except Exception as e:
            ev.append(f"读 gateway.log 失败: {e}")
    rep = Path(os.environ.get("APPDATA", "")) / "ManyMouth-Setup.exe" / "EBWebView" / "Crashpad" / "reports"
    if rep.is_dir():
        dmps = sorted(rep.glob("*.dmp"), key=lambda p: p.stat().st_mtime, reverse=True)
        if dmps:
            ev.append(f"安装器 WebView2 崩溃转储共 {len(dmps)} 个，最新 {datetime.fromtimestamp(dmps[0].stat().st_mtime):%Y-%m-%d %H:%M:%S}")
    return ev


def resolve_upstream(repo: Path) -> tuple[str, str]:
    """返回 (kind, target)：kind=git 用本地 git ref，kind=remote 走 GitHub API。fork 克隆自动识别。"""
    origin = git(repo, "remote", "get-url", "origin").stdout.strip()
    if UPSTREAM_REPO in origin:
        return "git", "origin/main"
    up = git(repo, "remote", "get-url", "upstream")
    if up.returncode == 0 and up.stdout.strip():
        # 有 upstream remote：先 fetch 再本地审计（快）
        if git(repo, "rev-parse", "--verify", "upstream/main").returncode == 0:
            return "git", "upstream/main"
        f = git(repo, "fetch", "upstream", "main:refs/remotes/upstream/main", timeout=45)
        if f.returncode == 0:
            return "git", "upstream/main"
    # fork 克隆且未配 upstream：直接 fetch 上游 main 到 upstream/main（比逐文件 API 快且稳）
    # 先 HTTPS（跳板机可达），再 SSH（本机 443 端口走 ssh.github.com 可达）
    for url in (f"https://github.com/{UPSTREAM_REPO}.git", f"git@github.com:{UPSTREAM_REPO}.git"):
        f = git(repo, "fetch", url, "main:refs/remotes/upstream/main", timeout=30)
        if f.returncode == 0 and git(repo, "rev-parse", "--verify", "upstream/main").returncode == 0:
            return "git", "upstream/main"
    return "remote", f"github:{UPSTREAM_REPO}@main"


def upstream_audit(repo: Path, limit: int = 8, do_fetch: bool = True) -> dict:
    kind, target = resolve_upstream(repo)
    if kind == "git":
        # target=upstream/main 时 audit_upstream 里 fetch origin main 不适用：已由 resolve_upstream fetch 过
        if target == "upstream/main":
            return audit_upstream(repo, target, False, limit)
        return audit_upstream(repo, target, do_fetch, limit)
    return audit_upstream_remote(limit)


def print_audit(rep: dict):
    print(f"=== 上游官方修复核查  目标 ref={rep['target_ref']} ({rep['target_sha']}, VERSION={rep['target_version']}) ===")
    for it in rep["items"]:
        tag = {"fixed_officially": "✅ 官方已修（代码确认）", "partially_fixed": "⚠️ 官方部分覆盖", "not_fixed": "❌ 官方未修"}[it["verdict"]]
        print(f"\n[{it['id']}] {it['title']}\n  判定: {tag}  | 建议: {it['advice']}")
        for pr in it["probes"]:
            st = "满足" if pr["code_fixed"] else ("部分命中" if pr["partial"] else "未命中")
            print(f"  代码探针[{pr['key']}] {st} — {pr['label']}")
            if pr["extra_msg"]:
                print(f"    附加检查: {pr['extra_msg']}")
        for sub, lst in it["matched_upstream_logs"].items():
            print(f"  上游日志命中[{sub}] {len(lst)} 条：")
            for m in lst[:5]:
                print(f"    - {m['source']}: {m['text']}")
    if rep["runtime_evidence"]:
        print("\n=== 本机运行/崩溃日志旁证 ===")
        for line in rep["runtime_evidence"]:
            print("  -", line)
    if rep["upstream_errors"]:
        print("\n[WARN] 上游日志获取存在异常：", "; ".join(rep["upstream_errors"]))


def cmd_audit(args):
    repo = Path(args.repo)
    if not (repo / ".git").exists():
        die(f"不是 git 仓库: {repo}")
    if args.ref:
        rep = audit_upstream(repo, args.ref, not args.no_fetch, args.limit)
    else:
        # 自动定位官方上游：origin 是 taylorpelisse → 本地 git；否则（fork 克隆）走 GitHub API
        rep = upstream_audit(repo, args.limit, not args.no_fetch)
    if args.json:
        print(json.dumps(rep, ensure_ascii=False, indent=2))
    else:
        print_audit(rep)
    # 退出码：全部官方已修=10，部分=11，有未修=12（便于自动化分支判断；文档说明）
    if all(i["code_all_fixed"] for i in rep["items"]):
        sys.exit(10)
    if any(i["code_all_fixed"] or i["verdict"] == "partially_fixed" for i in rep["items"]):
        sys.exit(11)
    sys.exit(12)


def cmd_check(args):
    repo = Path(args.repo)
    ok = True
    for spec in PATCH_SPECS:
        pf = PATCH_DIR / spec["file"]
        st = patch_status(repo, pf)
        print(f"[{spec['id']}] 补丁状态: {st} ({pf.name})")
        if st == "conflict_or_dirty":
            ok = False
    # 关键标记直查
    markers = [
        ("version_policy.go 存在", (repo / "internal/backends/xhx/version_policy.go").is_file()),
        ("tray_native_windows.go 存在", (repo / "installer/tray_native_windows.go").is_file()),
    ]
    for label, val in markers:
        print(f"  标记 {label}: {'是' if val else '否'}")
    sys.exit(0 if ok else 1)


def ensure_clean(repo: Path, allow_dirty: bool):
    st = git(repo, "status", "--porcelain", check=True).stdout.strip()
    if st and not allow_dirty:
        # 允许仅存在构建产物忽略项；porcelain 只列非忽略文件
        die(f"工作区有未提交改动，拒绝自动重放（防止污染/丢失）。请先提交或 stash：\n{st[:600]}")


def apply_one_patch(repo: Path, pf: Path, commit_msg: str, no_commit: bool) -> str:
    """返回 applied / already_applied / official_fixed_skip 由调用方判断；此处处理 git 层应用与回滚。"""
    st = patch_status(repo, pf)
    if st == "applied":
        return "already_applied"

    # 先试严格正向 apply --check
    chk = git(repo, "apply", "--check", str(pf))
    if chk.returncode == 0:
        git(repo, "apply", str(pf), check=True)
        mode = "direct"
    else:
        # 尝试 3way（允许部分重叠合并）；失败必须立即 --abort 清理冲突标记
        t3 = git(repo, "apply", "--3way", str(pf), timeout=60)
        if t3.returncode != 0:
            git(repo, "apply", "--abort")
            # 若 abort 后仍有残留冲突（U 状态），重置本次涉及文件不可用（不破坏用户改动，前面已确保 clean 或只动补丁文件）
            diff_unmerged = git(repo, "diff", "--name-only", "--diff-filter=U").stdout.splitlines()
            for f in diff_unmerged:
                if not allow_dirty_flag[0]:
                    git(repo, "checkout", "--", f)
            die(f"补丁 {pf.name} 与上游代码冲突，已自动回滚（git apply --abort）。\n"
                f"3way 输出：\n{t3.stderr.strip()[:1200]}\n"
                f"请人工查看补丁对应逻辑，在代码中手动移植后重新验证，切勿强行打。", code=3)
        mode = "3way"
        # 检查是否留下未解决冲突标记
        unmerged = git(repo, "diff", "--name-only", "--diff-filter=U").stdout.splitlines()
        if unmerged:
            git(repo, "apply", "--abort")
            for f in unmerged:
                if not allow_dirty_flag[0]:
                    git(repo, "checkout", "--", f)
            die(f"补丁 {pf.name} 3way 合并且存在冲突文件 {unmerged}，已回滚。", code=3)

    if not no_commit:
        git(repo, "add", "-A", check=True)
        # 用 -F 传提交信息，避免编码/引号问题
        with tempfile.NamedTemporaryFile("w", suffix=".txt", encoding="utf-8", delete=False) as tf:
            tf.write(commit_msg + "\n")
            msgfile = tf.name
        try:
            c = git(repo, "-c", "user.name=WorkBuddy", "-c", "user.email=workbuddy@example.com",
                    "commit", "-F", msgfile, check=True)
        finally:
            os.unlink(msgfile)
    return f"applied({mode})"


allow_dirty_flag = [False]


def ensure_installer_frontend_dist(repo: Path):
    """go:embed all:frontend/dist 要求目录存在；上游只提交源码，dist 在 .gitignore 中。"""
    idir = repo / "installer"
    dist = idir / "frontend" / "dist"
    idx_src = idir / "frontend" / "index.html"
    dist.mkdir(parents=True, exist_ok=True)
    # 若本机有 npm 且 package.json 存在，不强制跑（上游 CI 走 npm build；本地直接编译用 index.html 亦可，
    # 但 CI 构建会先 npm run build。此处优先复用已有 dist，没有则复制 index.html 作为最小可编译产物并告警）
    if not (dist / "index.html").is_file():
        if idx_src.is_file():
            shutil.copyfile(idx_src, dist / "index.html")
            print(f"[WARN] installer/frontend/dist 不存在，已复制 index.html 兜底（如需完整前端资源请先 npm run build）")
        else:
            die("installer/frontend/index.html 不存在，无法构建安装器")


def ensure_admin_dist(repo: Path, env: dict):
    """web/admin/embed.go 需要 web/admin/dist（gitignore 产物）：缺失时先 npm run build，失败可回退已有产物/报错提示。"""
    dist = repo / "web" / "admin" / "dist"
    if (dist / "index.html").is_file():
        return
    npm = shutil.which("npm")
    if not npm:
        # Git Bash 环境里 npm 可能不在 PATH：尝试 node bin 目录常见位置
        for cand in [Path(os.environ.get("APPDATA", "")) / "npm" / "npm.cmd",
                     Path.home() / ".workbuddy" / "binaries" / "node" / "versions"]:
            if cand.is_file():
                npm = str(cand); break
            if cand.is_dir():
                for v in sorted(cand.iterdir(), reverse=True):
                    n = v / "npm.cmd" if os.name == "nt" else v / "npm"
                    if n.is_file():
                        npm = str(n); break
            if npm:
                break
    if not npm:
        die(f"{dist} 缺失且找不到 npm：请在 {repo / 'web' / 'admin'} 执行 npm ci && npm run build（或从已有工作区复制 web/admin/dist）", code=4)
    admin_dir = repo / "web" / "admin"
    if not (admin_dir / "node_modules").is_dir():
        print("[BUILD] web/admin/node_modules 缺失，执行 npm ci ...")
        cp = run([npm, "ci"], cwd=admin_dir, env=env, timeout=600)
        if cp.returncode != 0:
            die(f"npm ci 失败：\n{cp.stdout[-1000:]}\n{cp.stderr[-1000:]}\n可手动复制已有 web/admin/dist 到本仓库后用 --skip-npm 重试", code=4)
    print("[BUILD] 构建管理前端（npm run build）...")
    bp = run([npm, "run", "build"], cwd=admin_dir, env=env, timeout=600)
    if bp.returncode != 0:
        die(f"npm run build 失败：\n{bp.stdout[-1500:]}\n{bp.stderr[-1500:]}", code=4)
    if not (dist / "index.html").is_file():
        die("npm run build 后仍无 web/admin/dist/index.html", code=4)


def do_build(repo: Path, skip_npm: bool = False) -> dict:
    env = os.environ.copy()
    go_bin = find_go()
    if go_bin:
        env["PATH"] = str(Path(go_bin).parent) + os.pathsep + env.get("PATH", "")
        env.setdefault("GOTOOLCHAIN", "auto")

    # 前端嵌入产物（web/admin/dist 为 gitignore）
    if not skip_npm:
        ensure_admin_dist(repo, env)

    if not go_bin:
        return _build_linux_container(repo)
    return _build_windows(repo, go_bin, env)


def _build_linux_container(repo: Path) -> dict:
    """Linux（跳板机）容器构建：产出 Linux amd64 二进制（与 Dockerfile builder 等价）。"""
    print("[BUILD] 无本机 go，使用 golang 容器（linux/amd64, CGO_ENABLED=0）")
    out_dir = repo / "installer" / "payload"
    out_dir.mkdir(parents=True, exist_ok=True)
    vp = go_run(repo, "vet ./internal/backends/xhx/", timeout=300)
    if vp.returncode != 0:
        die(f"go vet 失败：\n{vp.stdout}\n{vp.stderr}", code=4)
    for name, pkg in (("many-mouth", "./cmd/gateway"), ("updater", "./cmd/updater")):
        bp = go_run(repo, f'build -trimpath -ldflags="-s -w" -o /src/installer/payload/{name}-linux-amd64 {pkg}', timeout=900)
        if bp.returncode != 0:
            die(f"Linux 编译 {name} 失败：\n{bp.stdout[-1500:]}\n{bp.stderr[-1500:]}", code=4)
    res = {
        "platform": "linux/amd64 (docker " + _go_image() + ")",
        "gateway": str(out_dir / "many-mouth-linux-amd64"),
        "gateway_sha256": hashlib.sha256((out_dir / "many-mouth-linux-amd64").read_bytes()).hexdigest(),
        "gateway_size": (out_dir / "many-mouth-linux-amd64").stat().st_size,
        "updater": str(out_dir / "updater-linux-amd64"),
        "updater_sha256": hashlib.sha256((out_dir / "updater-linux-amd64").read_bytes()).hexdigest(),
        "version": (repo / "VERSION").read_text(encoding="utf-8").strip(),
    }
    print(json.dumps(res, ensure_ascii=False, indent=2))
    print("[提示] 跳板机部署：替换 /opt/many-mouth/bin/gateway 或重建 many-mouth 镜像 tag，然后 docker compose up -d（本脚本不自动部署）")
    return res


def _build_windows(repo: Path, go_bin: str, env: dict) -> dict:
    # 0) go vet 快速静态检查
    vp = run([go_bin, "vet", "./internal/backends/xhx/"], cwd=repo, env=env, timeout=300)
    if vp.returncode != 0:
        die(f"go vet 失败：\n{vp.stdout}\n{vp.stderr}", code=4)

    # 1) build-payload.ps1 编译 ManyMouth.exe + updater.exe + VERSION + SHA256
    ps_script = repo / "installer" / "build-payload.ps1"
    if not ps_script.is_file():
        die(f"缺少 {ps_script}")
    ps = run(["powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", str(ps_script)],
             cwd=repo, env=env, timeout=600)
    if ps.returncode != 0:
        die(f"build-payload.ps1 失败：\n{ps.stdout[-2000:]}\n{ps.stderr[-2000:]}", code=4)
    print(ps.stdout.strip())

    # 2) 编译安装器（包含纯 Win32 托盘，若已打补丁）
    ensure_installer_frontend_dist(repo)
    setup_out = repo / "installer" / "build" / "bin" / "ManyMouth-Setup.exe"
    setup_out.parent.mkdir(parents=True, exist_ok=True)
    sp = run([go_bin, "build", "-tags", "desktop,production", "-ldflags", "-s -w -H=windowsgui",
              "-o", str(setup_out), "."], cwd=repo / "installer", env=env, timeout=600)
    if sp.returncode != 0:
        die(f"ManyMouth-Setup.exe 编译失败：\n{sp.stdout[-1500:]}\n{sp.stderr[-1500:]}", code=4)

    payload_exe = repo / "installer" / "payload" / "ManyMouth.exe"
    expected_hash = (repo / "installer" / "payload" / "SHA256").read_text(encoding="ascii").strip().lower()

    def sha(p: Path):
        return hashlib.sha256(p.read_bytes()).hexdigest()

    got_hash = sha(payload_exe)
    if got_hash != expected_hash:
        die(f"payload SHA256 文件与实际不符: {got_hash} != {expected_hash}", code=4)

    res = {
        "payload_manymouth_exe": str(payload_exe),
        "payload_sha256": got_hash,
        "payload_size": payload_exe.stat().st_size,
        "updater_exe": str(repo / "installer" / "payload" / "updater.exe"),
        "setup_exe": str(setup_out),
        "setup_sha256": sha(setup_out),
        "setup_size": setup_out.stat().st_size,
        "version": (repo / "VERSION").read_text(encoding="utf-8").strip() if (repo / "VERSION").exists() else "",
    }
    print(json.dumps(res, ensure_ascii=False, indent=2))
    return res


def cmd_build(args):
    res = do_build(Path(args.repo))
    if args.out_json:
        Path(args.out_json).write_text(json.dumps(res, ensure_ascii=False, indent=2), encoding="utf-8")


def cmd_apply(args):
    repo = Path(args.repo)
    allow_dirty_flag[0] = args.allow_dirty
    if not (repo / ".git").exists():
        die(f"不是 git 仓库: {repo}")

    # 审计永远针对「官方上游」：fork 克隆里 origin/main 是 fork 自己（已含补丁），不能当官方判据；
    # upstream_audit 会自动识别：origin 是 taylorpelisse → 本地 git ref；否则走 GitHub API 读上游。
    if not args.no_audit:
        rep = upstream_audit(repo, args.limit, not args.no_fetch)
        print_audit(rep)
        by_id = {it["id"]: it for it in rep["items"]}
    else:
        by_id = {}

    # dry-run / 重放基线：--base-ref 优先；否则上游克隆用 origin/main，fork 克隆用 upstream/main（无则报错提示）
    if args.dry_run:
        base_ref = args.base_ref
        if not base_ref:
            origin_url = git(repo, "remote", "get-url", "origin").stdout.strip()
            if UPSTREAM_REPO in origin_url and git(repo, "rev-parse", "--verify", "origin/main").returncode == 0:
                base_ref = "origin/main"
            elif git(repo, "rev-parse", "--verify", "upstream/main").returncode == 0:
                base_ref = "upstream/main"
            else:
                die("dry-run 需要上游基线：请先 git remote add upstream https://github.com/taylorpelisse/Many-Mouth.git "
                    "&& git fetch upstream main，或用 --base-ref upstream/main")
        # dry-run：只检查在目标基线上能否干净 apply，不改工作区/分支
        tmp = tempfile.mkdtemp(prefix="mm-dryrun-")
        wt = Path(tmp) / "wt"
        try:
            git(repo, "worktree", "add", "--detach", str(wt), base_ref, check=True, timeout=180)
            for spec in PATCH_SPECS:
                pf = PATCH_DIR / spec["file"]
                st = patch_status(wt, pf)
                verdict = (by_id.get(spec["id"]) or {}).get("verdict", "?")
                print(f"  [{spec['id']}] 在 {base_ref} 上 apply 状态预判: {st} | 官方修复判定: {verdict}")
        finally:
            git(repo, "worktree", "remove", "--force", str(wt))
            shutil.rmtree(tmp, ignore_errors=True)
        return

    ensure_clean(repo, args.allow_dirty)
    if args.base_ref:
        # 将当前分支重置/新建到指定基线（只在 clean 工作树允许）
        branch = args.branch or f"{PATCH_PREFIX}main"
        # 若当前已在该分支且允许覆盖（clean），checkout 后 reset --hard 到 base_ref？reset --hard 属破坏性，改为 checkout -B 新建分支
        git(repo, "checkout", "-B", branch, args.base_ref, check=True)
        print(f"[INFO] 已基于 {args.base_ref} 创建/切换到分支 {branch}")

    applied_summary = []
    for spec in PATCH_SPECS:
        pf = PATCH_DIR / spec["file"]
        st = patch_status(repo, pf)
        info = by_id.get(spec["id"], {})
        if st == "applied":
            print(f"[SKIP] {spec['id']} 已在位")
            applied_summary.append((spec["id"], "already_applied"))
            continue

        if info.get("verdict") == "fixed_officially" and not args.keep_patched:
            print(f"[SKIP-OFFICIAL] {spec['id']} 上游代码探针已确认官方实现等价能力，跳过重放（如需强制保留用 --keep-patched）")
            applied_summary.append((spec["id"], "skipped_official_fixed"))
            continue

        msg = f"[workbuddy-patch] {spec['title']}\n\n由 many-mouth-patch skill 重放 ({spec['file']})。"
        res = apply_one_patch(repo, pf, msg, args.no_commit)
        print(f"[APPLY] {spec['id']}: {res}")
        applied_summary.append((spec["id"], res))

    # 测试（若 P0P1 文件存在且未 skip_official）
    p0_status = dict(applied_summary).get("P0P1-xhx", "")
    if p0_status.startswith("applied") or p0_status == "already_applied":
        test_file = repo / "internal/backends/xhx/version_policy_test.go"
        if test_file.is_file():
            print("[TEST] 运行 xhx 补丁相关测试（可能耗时 2~4 分钟）...")
            names = "TestVersionPolicy|TestExplicitRendererVersionOverridesPolicy|TestRefreshVersionPolicySkipsNonOfficialOrigin|TestConversationAffinitySwitchAndRotateEvents"
            tp = go_run(repo, f'test ./internal/backends/xhx/ -run "{names}" -count=1', timeout=900)
            print(tp.stdout[-1500:])
            if tp.returncode != 0:
                die(f"补丁测试失败，停止后续编译（代码已提交/落盘在工作区，可回滚分支）：\n{tp.stderr[-1000:]}", code=4)
            print("[TEST] 通过")

    if not args.no_build:
        do_build(repo)

    print("\n=== 重放汇总 ===")
    for k, v in applied_summary:
        print(f"  {k}: {v}")
    print("提示：产物已生成。如需部署到本机运行目录，执行 deploy-local（或手动通过桌面快捷方式重启）。")


def cmd_deploy_local(args):
    repo = Path(args.repo)
    inst = Path(args.dir)
    src_payload = repo / "installer" / "payload"
    src_gw = src_payload / "ManyMouth.exe"
    src_upd = src_payload / "updater.exe"
    src_setup = repo / "installer" / "build" / "bin" / "ManyMouth-Setup.exe"
    for p in (src_gw, src_upd, src_setup):
        if not p.is_file():
            die(f"产物不存在: {p}（先运行 build）")

    ts = datetime.now().strftime("%Y%m%d-%H%M%S")
    bdir = inst / "backups"
    bdir.mkdir(parents=True, exist_ok=True)
    now = ts
    for name in ("ManyMouth.exe", "ManyMouth-Setup.exe", "updater.exe", "VERSION"):
        f = inst / name
        if f.exists():
            shutil.copy2(f, bdir / f"{name}.pre-skill-{now}")

    # 停网关（它的纯 Win32 托盘会在网关停止后自行退出；兜底确认）
    run(["taskkill", "/F", "/IM", "ManyMouth.exe"], check=False)
    time.sleep(4)
    run(["taskkill", "/F", "/IM", "ManyMouth-Setup.exe"], check=False)
    time.sleep(1)

    shutil.copyfile(src_gw, inst / "ManyMouth.exe.new")
    shutil.move(str(inst / "ManyMouth.exe.new"), str(inst / "ManyMouth.exe"))
    shutil.copyfile(src_setup, inst / "ManyMouth-Setup.exe")
    if src_upd.is_file():
        shutil.copyfile(src_upd, inst / "updater.exe")
    if (src_payload / "VERSION").exists():
        shutil.copyfile(src_payload / "VERSION", inst / "VERSION")
    (inst / "install_mode").write_text("exe", encoding="ascii")

    print(f"[OK] 已替换 {inst} 下 ManyMouth.exe / ManyMouth-Setup.exe（备份后缀 .pre-skill-{now}）")
    print(f"[OK] 当前进程已停止。请按规则通过桌面快捷方式或开始菜单启动 ManyMouth（禁止从 WorkBuddy 会话直接拉起 GUI）：")
    print(f'     Start-Process explorer.exe "$env:APPDATA\\Microsoft\\Windows\\Start Menu\\Programs\\ManyMouth.lnk"')



def main():
    ap = argparse.ArgumentParser(description="many-mouth 本地补丁重放与官方修复核查")
    sub = ap.add_subparsers(dest="cmd", required=True)

    p_a = sub.add_parser("audit-upstream", help="查上游 Release/commit 日志与代码探针，判断官方是否已修")
    p_a.add_argument("--repo", default=DEFAULT_REPO)
    p_a.add_argument("--ref", default="", help="指定基线 ref；留空=自动（上游克隆用 origin/main，fork 克隆用 GitHub API 读 taylorpelisse/Many-Mouth）")
    p_a.add_argument("--no-fetch", action="store_true", help="不执行 git fetch origin main")
    p_a.add_argument("--limit", type=int, default=8, help="检查的 Release 条数")
    p_a.add_argument("--json", action="store_true")
    p_a.set_defaults(func=cmd_audit)

    p_c = sub.add_parser("check", help="检查补丁在工作区是否已应用")
    p_c.add_argument("--repo", default=DEFAULT_REPO)
    p_c.set_defaults(func=cmd_check)

    p_ap = sub.add_parser("apply", help="重放补丁（先审上游，冲突自动回滚），默认编译产物")
    p_ap.add_argument("--repo", default=DEFAULT_REPO)
    p_ap.add_argument("--base-ref", default="", help="指定上游基线（如 origin/main），基于它创建分支")
    p_ap.add_argument("--branch", default="", help="配合 --base-ref 使用的分支名，默认 workbuddy/main")
    p_ap.add_argument("--keep-patched", action="store_true", help="即使官方代码已修也强制尝试重放")
    p_ap.add_argument("--no-audit", action="store_true")
    p_ap.add_argument("--no-fetch", action="store_true")
    p_ap.add_argument("--no-commit", action="store_true")
    p_ap.add_argument("--no-build", action="store_true")
    p_ap.add_argument("--allow-dirty", action="store_true")
    p_ap.add_argument("--dry-run", action="store_true", help="只在临时 worktree 预检，不改仓库")
    p_ap.add_argument("--limit", type=int, default=8)
    p_ap.set_defaults(func=cmd_apply)

    p_b = sub.add_parser("build", help="编译 Windows payload + 安装器 exe")
    p_b.add_argument("--repo", default=DEFAULT_REPO)
    p_b.add_argument("--out-json", default="")
    p_b.set_defaults(func=cmd_build)

    p_d = sub.add_parser("deploy-local", help="替换本机安装目录二进制（停进程+备份，不自动拉起 GUI）")
    p_d.add_argument("--repo", default=DEFAULT_REPO)
    p_d.add_argument("--dir", default=LOCAL_INSTALL_DIR)
    p_d.set_defaults(func=cmd_deploy_local)

    args = ap.parse_args()
    try:
        args.func(args)
    except subprocess.TimeoutExpired as e:
        die(f"命令超时: {e}", code=2)


if __name__ == "__main__":
    main()
