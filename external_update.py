#!/usr/bin/env python3
"""Many Mouth 外置更新工具（单文件，Windows / Linux / macOS 通用）。

用于不走管理台站内更新的部署方式（zip / systemd / 直接运行）。默认使用
内嵌的完整安装包离线部署，不访问 GitHub；内嵌版本与脚本生成时的发行版本一致。
运行后自动探测安装目录、修复 systemd 服务配置（Restart/KillMode/ReadWritePaths
及本服务的 polkit 启停授权）、恢复程序文件属主、清理失败的更新残留、覆盖程序
文件并重启服务。当前版本已不低于内嵌版本时也会修复上述配置并重启服务使其生效，
方便旧部署补齐后续面板在线更新所需的环境。

只依赖 Python 标准库，Python 3.8+：

    python3 external_update.py                      # 用内嵌包升级当前安装
    python3 external_update.py -root /opt/many-mouth
    python3 external_update.py -check               # 仅显示内嵌版本与当前版本
    python3 external_update.py -force               # 同版本也重装覆盖（修复用）
    python3 external_update.py -local ManyMouth.zip # 改用本地安装包

Release 提供的 external_update.py 已内嵌对应版本；仓库里的这份是模板，
由 scripts/build_external_update.py 在发布时注入安装包。
"""

import argparse
import base64
import os
import platform
import re
import shutil
import subprocess
import sys
import tempfile
import zipfile

DEFAULT_LINUX_ROOT = "/opt/many-mouth"
DEFAULT_MAC_ROOTS = [
    "/usr/local/many-mouth",
    "/opt/many-mouth",
]
MAX_EXTRACT_BYTES = 300 * 1024 * 1024
VERSION_RE = re.compile(r"^v?(\d+)\.(\d+)\.(\d+)")

# 发布构建时由 scripts/build_external_update.py 注入；模板保持占位符。
EMBEDDED_VERSION = "__EMBEDDED_VERSION__"
EMBEDDED_PAYLOAD_B64 = """__EMBEDDED_PAYLOAD__"""

# 更新时跳过的顶层目录与文件，避免覆盖运行数据与密钥。
SKIP_TOP = {
    "data", ".git", "cache", "auths", "bin", ".idea", ".vscode",
    "node_modules", "__pycache__",
    ".env", ".env.bak", "master.key", "admin-password.txt",
    "trae_mouth.db", "trae_mouth.db-wal", "trae_mouth.db-shm",
}
SKIP_SUFFIX = (
    ".db", ".db-wal", ".db-shm", ".sqlite", ".sqlite3",
    ".log", ".tmp", ".pem", ".key", ".p12", ".crt",
    ".tsbuildinfo", ".pyc", ".pprof", ".dmp", ".dump",
)
# 需要保留可执行权限的文件名。
EXEC_NAMES = {
    "many-mouth", "gateway", "updater", "external_update.py",
    "gateway.exe", "updater.exe", "ManyMouth.exe",
}


def log(message):
    print(message, flush=True)


def fail(message):
    print("更新失败: " + message, file=sys.stderr, flush=True)
    sys.exit(1)


def version_tuple(value):
    m = VERSION_RE.match(str(value or "").strip())
    if not m:
        return (0, 0, 0)
    return (int(m.group(1)), int(m.group(2)), int(m.group(3)))


def read_version(root):
    path = os.path.join(root, "VERSION")
    try:
        with open(path, "r", encoding="utf-8-sig") as f:
            return f.read().strip()
    except OSError:
        return ""


def looks_like_install_dir(d):
    if not d or not os.path.isdir(d):
        return False
    for name in ("VERSION", "many-mouth", "gateway", "ManyMouth.exe", "gateway.exe"):
        if os.path.isfile(os.path.join(d, name)):
            return True
    return False


def embedded_ready():
    payload = EMBEDDED_PAYLOAD_B64.strip()
    version = EMBEDDED_VERSION.strip()
    return (
        bool(payload)
        and not payload.startswith("__EMBEDDED")
        and bool(version)
        and not version.startswith("__")
    )


def detect_from_systemd(service):
    """从 systemd 单元的 ExecStart / WorkingDirectory / -root 解析安装目录。"""
    if platform.system() == "Windows":
        return []
    unit = "/etc/systemd/system/%s.service" % service
    if not os.path.isfile(unit):
        return []
    try:
        with open(unit, "r", encoding="utf-8") as f:
            text = f.read()
    except OSError:
        return []
    found = []
    for match in re.finditer(r"^(ExecStart|WorkingDirectory)\s*=\s*(.+)$", text, re.M):
        line = match.group(2).strip()
        if line.startswith("-"):
            line = line[1:].strip()
        first = line.split()[0] if line.split() else ""
        if first:
            found.append(first)
        for arg in line.split()[1:]:
            if arg == "-root" or arg == "--root":
                continue
            if arg.startswith("-root="):
                found.append(arg.split("=", 1)[1])
            elif arg.startswith("--root="):
                found.append(arg.split("=", 1)[1])
    candidates = []
    for path in found:
        if os.path.isdir(path):
            candidates.append(os.path.abspath(path))
        elif os.path.isfile(path):
            candidates.append(os.path.dirname(os.path.abspath(path)))
    return candidates


def detect_from_windows_registry():
    """从安装器写入的卸载注册表项读取 InstallLocation。"""
    if platform.system() != "Windows":
        return []
    import winreg
    keys = [
        (winreg.HKEY_CURRENT_USER, r"Software\Microsoft\Windows\CurrentVersion\Uninstall\ManyMouth"),
        (winreg.HKEY_LOCAL_MACHINE, r"Software\Microsoft\Windows\CurrentVersion\Uninstall\ManyMouth"),
    ]
    found = []
    for hive, sub in keys:
        try:
            with winreg.OpenKey(hive, sub) as key:
                value, _ = winreg.QueryValueEx(key, "InstallLocation")
                if value:
                    found.append(os.path.abspath(str(value)))
        except OSError:
            pass
    return found


def detect_root(explicit, service="many-mouth"):
    if explicit:
        root = os.path.abspath(os.path.expanduser(explicit))
        if not os.path.isdir(root):
            fail("安装目录不存在: " + root)
        return root
    system = platform.system()
    script_dir = os.path.dirname(os.path.abspath(sys.argv[0]))
    candidates = []
    if system == "Windows":
        candidates += detect_from_windows_registry()
        local = os.environ.get("LOCALAPPDATA", "")
        candidates += [
            os.path.join(local, "Programs", "ManyMouth"),
            os.path.join(local, "Programs", "Many Mouth"),
            os.path.join(os.environ.get("ProgramFiles", ""), "ManyMouth"),
            os.path.join(os.environ.get("ProgramFiles", ""), "Many Mouth"),
        ]
    elif system == "Linux":
        candidates += detect_from_systemd(service)
        candidates += [DEFAULT_LINUX_ROOT]
    elif system == "Darwin":
        candidates += detect_from_systemd(service)
        candidates += DEFAULT_MAC_ROOTS
    candidates += [script_dir, os.getcwd()]

    seen = set()
    for d in candidates:
        if not d:
            continue
        d = os.path.abspath(os.path.expanduser(d))
        if d in seen:
            continue
        seen.add(d)
        if looks_like_install_dir(d):
            log("自动发现安装目录: %s" % d)
            return d
    if not sys.stdin.isatty():
        fail("未找到网关安装目录，请用 -root 指定（例如 -root /opt/many-mouth）")
    log("未自动找到网关安装目录。")
    while True:
        try:
            raw = input("请输入 Many Mouth 安装目录（直接回车取消）: ").strip()
        except (EOFError, KeyboardInterrupt):
            fail("已取消")
        if not raw:
            fail("已取消，未改动任何文件")
        d = os.path.abspath(os.path.expanduser(raw.strip('"\' ')))
        if looks_like_install_dir(d):
            log("使用安装目录: %s" % d)
            return d
        log("该目录里没找到网关程序（VERSION / many-mouth / gateway / ManyMouth.exe），请重新输入。")


def zip_version(path):
    try:
        with zipfile.ZipFile(path) as zf:
            for name in zf.namelist():
                if name == "VERSION" or name.endswith("/VERSION"):
                    return zf.read(name).decode("utf-8", errors="replace").strip()
    except (zipfile.BadZipFile, OSError) as e:
        fail("安装包损坏: %s" % e)
    return ""


def safe_extract(zf, dest):
    base = os.path.abspath(dest)
    total = 0
    for info in zf.infolist():
        name = info.filename.replace("\\", "/")
        parts = [p for p in name.split("/") if p not in ("", ".", "..")]
        if not parts:
            continue
        target = os.path.abspath(os.path.join(base, *parts))
        if target != base and not target.startswith(base + os.sep):
            fail("安装包包含非法路径: " + name)
        if info.is_dir():
            os.makedirs(target, exist_ok=True)
            continue
        total += info.file_size
        if total > MAX_EXTRACT_BYTES:
            fail("安装包解压后超过大小限制")
        os.makedirs(os.path.dirname(target), exist_ok=True)
        with zf.open(info) as src, open(target, "wb") as out:
            shutil.copyfileobj(src, out)
        if os.path.basename(target) in EXEC_NAMES and platform.system() != "Windows":
            os.chmod(target, 0o755)


def read_unit_user(unit):
    try:
        with open(unit, "r", encoding="utf-8") as f:
            for line in f:
                s = line.strip()
                if s.startswith("User=") and s[len("User="):].strip():
                    return s[len("User="):].strip()
    except OSError:
        pass
    return "many-mouth"


def fix_polkit_rule(service, unit):
    if not os.path.isdir("/etc/polkit-1"):
        log("未检测到 polkit，跳过自重启授权；若面板更新提示无权重启，请手动配置 sudoers 允许启停 %s.service" % service)
        return
    user = read_unit_user(unit)
    if user == "root":
        return
    rule_path = "/etc/polkit-1/rules.d/49-%s-self-update.rules" % service
    content = (
        "polkit.addRule(function(action, subject) {\n"
        "    if (action.id === \"org.freedesktop.systemd1.manage-units\" &&\n"
        "        subject.user === \"%s\" &&\n"
        "        action.lookup(\"unit\") === \"%s.service\") {\n"
        "        var verb = action.lookup(\"verb\");\n"
        "        if (verb === \"restart\" || verb === \"start\" || verb === \"stop\") {\n"
        "            return polkit.Result.YES;\n"
        "        }\n"
        "    }\n"
        "});\n"
    ) % (user, service)
    try:
        old = None
        if os.path.isfile(rule_path):
            with open(rule_path, "r", encoding="utf-8") as f:
                old = f.read()
        if old != content:
            os.makedirs(os.path.dirname(rule_path), exist_ok=True)
            with open(rule_path, "w", encoding="utf-8") as f:
                f.write(content)
            os.chmod(rule_path, 0o644)
            log("已配置 polkit 授权：允许 %s 启停 %s.service" % (user, service))
            run(["systemctl", "restart", "polkit"], check=False)
    except OSError as e:
        log("写入 polkit 规则失败（请手动配置）：%s" % e)


def fix_systemd_unit(service, root=None):
    if platform.system() != "Linux":
        return
    unit = "/etc/systemd/system/%s.service" % service
    if not os.path.isfile(unit):
        return
    try:
        with open(unit, "r", encoding="utf-8") as f:
            text = f.read()
    except OSError as e:
        fail("读取 systemd 配置失败: %s" % e)
    if os.geteuid() != 0:
        fail("检查/修复 systemd 配置需要 root 权限，请用 sudo 运行本工具")

    changed_notes = []
    lines = text.splitlines()
    if not any(line.strip() == "Restart=always" for line in lines):
        lines = ["Restart=always" if line.strip().startswith("Restart=") else line for line in lines]
        if not any(line.strip() == "Restart=always" for line in lines):
            lines.append("Restart=always")
        changed_notes.append("Restart=always")
    if not any(line.strip() == "KillMode=process" for line in lines):
        if any(line.strip().startswith("KillMode=") for line in lines):
            lines = ["KillMode=process" if line.strip().startswith("KillMode=") else line for line in lines]
        else:
            out = []
            for line in lines:
                out.append(line)
                if line.strip().startswith("KillSignal="):
                    out.append("KillMode=process")
            lines = out
        changed_notes.append("KillMode=process")

    if root:
        want_rw = "ReadWritePaths=%s" % root
        rw_label = "ReadWritePaths=" + root
        filtered = []
        rw_seen = False
        rw_anchor = None
        for line in lines:
            if line.strip().startswith("ReadWritePaths="):
                if not rw_seen:
                    filtered.append(want_rw)
                    if line.strip() != want_rw:
                        changed_notes.append(rw_label)
                    rw_seen = True
                elif line.strip() != want_rw:
                    changed_notes.append(rw_label)
                continue
            filtered.append(line)
            if line.strip().startswith(("ProtectSystem=", "KillSignal=", "Restart=")):
                rw_anchor = len(filtered)
        lines = filtered
        if not rw_seen:
            insert_at = len(lines)
            for i, line in enumerate(lines):
                if line.strip() == "[Install]":
                    insert_at = i
                    break
            if rw_anchor is not None and rw_anchor < insert_at:
                insert_at = rw_anchor
            lines[insert_at:insert_at] = [want_rw]
            changed_notes.append(rw_label)

    if changed_notes:
        try:
            with open(unit, "w", encoding="utf-8") as f:
                f.write("\n".join(lines) + "\n")
        except OSError as e:
            fail("写入 systemd 配置失败: %s" % e)
        notes = list(dict.fromkeys(changed_notes))
        log("已修复 systemd unit：" + ", ".join(notes))
    run(["systemctl", "daemon-reload"], check=False)
    fix_polkit_rule(service, unit)


def fix_service_ownership(root, service):
    if platform.system() != "Linux" or os.geteuid() != 0:
        return
    try:
        import pwd
        user = read_unit_user("/etc/systemd/system/%s.service" % service)
        pw = pwd.getpwnam(user)
    except Exception:
        return
    uid, gid = pw.pw_uid, pw.pw_gid
    targets = [root]
    for name in ("VERSION", ".env", "master.key", "admin-password.txt",
                 "many-mouth", "gateway", "updater", "gateway.exe", "updater.exe",
                 "ManyMouth.exe", "external_update.py", "user tool"):
        p = os.path.join(root, name)
        if os.path.exists(p):
            targets.append(p)
    changed = 0
    seen = set()
    while targets:
        p = targets.pop()
        if p in seen:
            continue
        seen.add(p)
        try:
            st = os.lstat(p)
            if (st.st_uid, st.st_gid) != (uid, gid):
                os.chown(p, uid, gid)
                changed += 1
            if os.path.isdir(p) and not os.path.islink(p):
                for child in os.listdir(p):
                    targets.append(os.path.join(p, child))
        except OSError:
            pass
    if changed:
        log("已恢复 %d 项程序文件属主为 %s:%s" % (changed, user, user))


def run(cmd, check=True):
    try:
        proc = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    except OSError:
        if check:
            fail("无法执行: " + " ".join(cmd))
        return False
    if check and proc.returncode != 0:
        fail("命令失败: %s: %s" % (" ".join(cmd), (proc.stderr or proc.stdout).strip()))
    return proc.returncode == 0


def service_exists(service):
    if platform.system() == "Windows":
        return False
    return os.path.isfile("/etc/systemd/system/%s.service" % service)


def stop_server(root, service):
    if service_exists(service):
        run(["systemctl", "stop", service], check=False)
        return
    if platform.system() == "Windows":
        for name in ("ManyMouth.exe", "gateway.exe"):
            subprocess.run(["taskkill", "/F", "/IM", name], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    else:
        for name in ("many-mouth", "gateway"):
            subprocess.run(["pkill", "-f", os.path.join(root, name)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


def start_server(service):
    if service_exists(service):
        run(["systemctl", "restart", service])
        log("服务已重启: " + service)
    else:
        log("未检测到 systemd 服务，请按原方式手动启动网关。")


def clear_failed_update(root):
    update_dir = os.path.join(root, "data", "update")
    if not os.path.isdir(update_dir):
        return
    for name in os.listdir(update_dir):
        if (name.startswith("staging-") or name.startswith("release-")
                or name.startswith("import-") or name.startswith("backup-")
                or name in ("pending.json", "state.json", "update.log", "pending.json.tmp")):
            path = os.path.join(update_dir, name)
            try:
                if os.path.isdir(path):
                    shutil.rmtree(path)
                else:
                    os.remove(path)
            except OSError:
                pass


# 发布包顶层可能出现的各平台可执行文件，按当前安装目录里的实际名称替换。
TOP_EXES = (
    "many-mouth", "gateway", "ManyMouth.exe", "gateway.exe",
    "updater", "updater.exe",
)


def detect_installed_exe(root):
    for name in ("many-mouth", "gateway", "ManyMouth.exe", "gateway.exe"):
        if os.path.isfile(os.path.join(root, name)):
            return name
    return "gateway.exe" if platform.system() == "Windows" else "many-mouth"


def pick_exe_source(staged, target):
    if os.path.isfile(os.path.join(staged, target)):
        return target
    if target.lower().endswith(".exe"):
        candidates = ("ManyMouth.exe", "gateway.exe")
    else:
        candidates = ("gateway", "many-mouth")
    for name in candidates:
        if os.path.isfile(os.path.join(staged, name)):
            return name
    return ""


def copy_atomic(src, dst, executable=False):
    os.makedirs(os.path.dirname(dst), exist_ok=True)
    tmp = dst + ".upgrade-tmp"
    shutil.copy2(src, tmp)
    if executable and platform.system() != "Windows":
        os.chmod(tmp, 0o755)
    try:
        os.replace(tmp, dst)
    except OSError:
        # Windows 上目标可能短暂被占用：删除后重试一次。
        try:
            os.remove(dst)
        except OSError:
            pass
        try:
            os.replace(tmp, dst)
        except OSError:
            try:
                os.remove(tmp)
            except OSError:
                pass
            raise


def install_executables(staged, root):
    """按当前安装目录的可执行文件名替换主程序与 updater，并移除包里其它平台的二进制。"""
    target = detect_installed_exe(root)
    source_name = pick_exe_source(staged, target)
    if source_name:
        copy_atomic(os.path.join(staged, source_name), os.path.join(root, target), executable=True)
        log("替换主程序: %s" % target)
    updater_name = "updater.exe" if platform.system() == "Windows" else "updater"
    if os.path.isfile(os.path.join(staged, updater_name)):
        copy_atomic(os.path.join(staged, updater_name), os.path.join(root, updater_name), executable=True)
        log("替换更新器: %s" % updater_name)
    for name in TOP_EXES:
        path = os.path.join(staged, name)
        if os.path.isfile(path):
            os.remove(path)


def apply_release(archive, root, service=None):
    """覆盖安装目录里的程序文件，保留 data/ 与本机凭据及原文件属主。"""
    default_owner = None
    if platform.system() == "Linux" and os.geteuid() == 0:
        for probe in (os.path.join(root, "data"), os.path.join(root, ".env"), root):
            try:
                st = os.stat(probe)
                default_owner = (st.st_uid, st.st_gid)
                if st.st_uid != 0:
                    break
            except OSError:
                continue
    with zipfile.ZipFile(archive) as zf:
        bad = zf.testzip()
        if bad:
            fail("安装包校验失败: " + bad)
        staged = tempfile.mkdtemp(prefix="mm-upgrade-")
        try:
            safe_extract(zf, staged)
            install_executables(staged, root)
            for name in sorted(os.listdir(staged)):
                if name.lower() in SKIP_TOP or name.lower().endswith(SKIP_SUFFIX):
                    continue
                src = os.path.join(staged, name)
                dst = os.path.join(root, name)
                if os.path.isdir(src):
                    if os.path.isdir(dst):
                        merge_tree(src, dst)
                    else:
                        shutil.move(src, dst)
                else:
                    copy_atomic(src, dst, executable=name.lower() in EXEC_NAMES)
        finally:
            shutil.rmtree(staged, ignore_errors=True)
    if platform.system() == "Linux" and os.geteuid() == 0:
        if service and service_exists(service):
            fix_service_ownership(root, service)
        elif default_owner:
            for base, dirs, files in os.walk(root):
                rel_base = os.path.relpath(base, root)
                if rel_base == ".":
                    dirs[:] = [d for d in dirs if d != "data"]
                for name in dirs + files:
                    p = os.path.join(base, name)
                    try:
                        os.chown(p, default_owner[0], default_owner[1])
                    except OSError:
                        pass


def merge_tree(src, dst):
    for name in sorted(os.listdir(src)):
        if name.lower() in SKIP_TOP or name.lower().endswith(SKIP_SUFFIX):
            continue
        s = os.path.join(src, name)
        d = os.path.join(dst, name)
        if os.path.isdir(s):
            os.makedirs(d, exist_ok=True)
            merge_tree(s, d)
        else:
            os.makedirs(os.path.dirname(d), exist_ok=True)
            tmp = d + ".upgrade-tmp"
            shutil.copy2(s, tmp)
            if name.lower() in EXEC_NAMES and platform.system() != "Windows":
                os.chmod(tmp, 0o755)
            os.replace(tmp, d)


def extract_embedded_archive():
    """把内嵌安装包解码写入临时文件并返回路径；调用方负责删除。"""
    try:
        raw = base64.b64decode(EMBEDDED_PAYLOAD_B64)
    except ValueError as e:
        fail("内嵌安装包解码失败: %s" % e)
    fd, path = tempfile.mkstemp(suffix=".zip", prefix="many-mouth-")
    try:
        with os.fdopen(fd, "wb") as f:
            f.write(raw)
    except OSError as e:
        try:
            os.remove(path)
        except OSError:
            pass
        fail("写入临时安装包失败: %s" % e)
    return path


def main():
    parser = argparse.ArgumentParser(description="Many Mouth 外置更新工具（跨平台，内嵌版本安装包）")
    parser.add_argument("-root", help="安装目录（默认自动探测）")
    parser.add_argument("-service", default="many-mouth", help="systemd 服务名（默认 many-mouth）")
    parser.add_argument("-local", help="使用本地 zip 安装包替代内嵌包")
    parser.add_argument("-check", action="store_true", help="只显示内嵌版本与当前版本，不执行更新")
    parser.add_argument("-force", action="store_true", help="当前版本不低于目标版本时仍重新覆盖安装")
    args = parser.parse_args()

    temp_archive = None
    try:
        root = detect_root(args.root, args.service)
        current = read_version(root)
        log("平台: %s" % platform.system())
        log("安装目录: %s" % root)
        log("当前版本: %s" % (current or "未知"))

        if args.local:
            archive = os.path.abspath(os.path.expanduser(args.local))
            if not os.path.isfile(archive):
                fail("本地安装包不存在: " + archive)
            target = zip_version(archive) or "本地包"
            log("安装包来源: 本地文件 %s" % archive)
        else:
            if not embedded_ready():
                fail("此脚本未内嵌安装包（源码模板），请使用 Release 提供的 external_update.py，或加 -local 指定 ManyMouth.zip")
            target = EMBEDDED_VERSION.strip()
            log("安装包来源: 内嵌版本 %s" % target)
            temp_archive = extract_embedded_archive()
            archive = temp_archive
            packaged = zip_version(archive)
            if packaged and version_tuple(packaged) != version_tuple(target):
                fail("内嵌安装包版本 %s 与脚本版本 %s 不一致，已取消，未改动任何文件" % (packaged, target))

        if args.check:
            if version_tuple(target) > version_tuple(current):
                log("可更新到 %s。" % target)
            else:
                log("当前版本已不低于目标版本 %s。" % target)
            return
        if not args.force and version_tuple(target) <= version_tuple(current):
            log("当前版本 %s 已不低于目标版本 %s，无需覆盖安装文件。" % (current or "未知", target))
            if platform.system() == "Linux" and service_exists(args.service):
                fix_systemd_unit(args.service, root)
                fix_service_ownership(root, args.service)
                clear_failed_update(root)
                start_server(args.service)
                log("已修复 systemd 自更新配置并重启服务生效，后续可在面板直接在线更新。")
                log("如需用内嵌包覆盖当前程序文件，请加 -force。")
            return

        fix_systemd_unit(args.service, root)
        stop_server(root, args.service)
        clear_failed_update(root)
        apply_release(archive, root, service=args.service)
        start_server(args.service)
        log("更新完成: %s -> %s" % (current or "未知", target))
    finally:
        if temp_archive and os.path.exists(temp_archive):
            try:
                os.remove(temp_archive)
            except OSError:
                pass


if __name__ == "__main__":
    try:
        main()
    except KeyboardInterrupt:
        fail("用户取消")
