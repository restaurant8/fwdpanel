#!/usr/bin/env python3
"""Check the actual Git objects being submitted. Never print matched lines or values."""
import argparse
import hashlib
import io
import ipaddress
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tarfile


def git(*args, data=None):
    return subprocess.check_output(["git", *args], input=data, stderr=subprocess.DEVNULL)


def reject(reason):
    raise SystemExit("隐私检查未通过。"+reason)


def private_dir():
    return Path(os.fsdecode(git("rev-parse", "--git-common-dir").strip())).resolve() / "privacy"


PRIVATE = re.compile(
    r"(^|/)(?:\.env(?:\..*)?|\.npmrc|\.netrc|\.?pgpass|config\.ya?ml|config\.(?:local|private)\..*"
    r"|database\.ya?ml|\.envrc|\.npmrc|\.netrc|\.pgpass|group\.json|node_id(?:\..*)?|env\.sh|panel\.url|.*-password\.txt|tokens\.txt|.*-token"
    r"|id_(?:ed25519|rsa).*|(?:demo|release|bin|\.local|private|\.ssh|\.claude|\.codex|\.cursor|\.idea|\.vscode"
    r"|node_modules|test-results|playwright-report|artifacts|screenshots|deploy/data|frontend/dist|qa|work)/.*"
    r"|.*\.(?:key|pem|cer|crt|p12|pfx|jks|keystore|mobileprovision|db(?:-.*)?|sqlite\d*(?:-.*)?|bak|dump"
    r"|log|patch|map|zip|gz|tgz|tar|csv|har|pcap\w*|dmp|trace|png|jpe?g|webp|pyc|out))$", re.I)
HOME = re.compile(rb"(?:/(?:Users|home)/[^/\s]+/|/private/(?:var/folders|tmp)/|[a-zA-Z]:[\\/]+Users[\\/]+[^\\/\s]+[\\/])")
ADDRESS = re.compile(rb"(?<![\w.])(?:\d{1,3}\.){3}\d{1,3}(?![\w.])")
RESULTS = re.compile(r"^## (?:测试情况|(?:本机|本地)?(?:实测结果|对照结果|验收记录)|实测方法和结果|复测记录)\s*$", re.M)
# Existing public examples and the UDP route lookup destination.
PUBLIC = {b"1.2.3.4", b"5.6.7.8", b"8.8.8.8"}
KEY = re.compile(rb"-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY-----\s+(?:[A-Za-z0-9+/]{48}|Proc-Type:\s*4,ENCRYPTED)")
CREDENTIAL = re.compile(rb"(?i)\b(?:https?|socks5h?|postgres(?:ql)?|mysql)://[^\s:/@\[]+:[^\s/@]+@")
PROXY_CREDENTIAL = re.compile(rb"(?i)\b(?:ss|trojan|tuic)://(?:[^/@\s'\"`]+@|[a-z0-9+/_=-]{24,})")
IPV6 = re.compile(rb"(?<![\w:])(?:[a-fA-F0-9]{0,4}:){2,7}[a-fA-F0-9]{0,4}(?![\w:]|\.\d)")
TOKEN = re.compile(rb"(?:gh[pousr]_[A-Za-z0-9]{32,}|github_pat_[A-Za-z0-9_]{60,}|AKIA[A-Z0-9]{16})")


EMAIL = re.compile(rb"[\w.%+-]+@([\w.-]+\.[a-zA-Z]{2,})\b")
PUBLIC_MAIL = re.compile(rb"(?:.*\.)?example\.(?:org|net|com)|(?:.*\.)?(?:test|example|invalid|local)|users\.noreply\.github\.com")


def check_text(raw, literals, *, example=False, binary=False, historical=False):
    if any(item in raw for item in literals):
        reject("内容匹配本机私有规则。")
    if (not binary or any(x in raw for x in (b"/Users/", b"/home/", b"/private/", b":\\", b":/Users/"))) and HOME.search(raw):
        reject("包含个人目录或本机临时路径。")
    if KEY.search(raw) or TOKEN.search(raw):
        reject("发现凭据特征。")
    if binary:
        return
    if b"\x00" in raw:
        reject("存在未审查的二进制文件。")
    for match in EMAIL.finditer(raw):
        if not PUBLIC_MAIL.fullmatch(match[1].lower()) and match[0].lower() != b"noreply@anthropic.com":
            reject("请核对非示例邮箱和提交署名。")
    if not historical and RESULTS.search(raw.decode("utf-8", "replace")):
        reject("请将实测记录移出发布文件。")
    if not example and any(m.group().split(b"://", 1)[1] not in (b"user:pass@", b"user:password@", "用户:密码@".encode())
                           for m in CREDENTIAL.finditer(raw)):
        reject("请移除带密码的连接地址。")
    if not example and PROXY_CREDENTIAL.search(raw):
        reject("请移除带凭据的代理地址。")
    for addr in IPV6.findall(raw):
        try:
            v6 = ipaddress.IPv6Address(addr.decode())
        except ValueError:
            continue
        # 仅保留代码现有的路由探测目标和不可路由网段前缀。
        if v6.is_global and not v6.is_site_local and addr not in (b"2001:4860:4860::8888", b"2002::", b"64:ff9b::", b"64:ff9b:1::"):
            reject("请核实公网 IPv6 地址。示例请使用文档保留地址。")
    for addr in ADDRESS.findall(raw):
        try:
            ip = ipaddress.ip_address(addr.decode())
        except ValueError:
            continue
        if ip.is_global and addr not in PUBLIC:
            reject("请核实公网地址。示例请使用文档保留地址。")


def gitleaks(data):
    internal = private_dir() / "bin" / "gitleaks"
    tool = str(internal) if internal.is_file() else shutil.which("gitleaks")
    if not tool:
        reject("请先安装 Gitleaks 8.30 或更高版本。")
    # Use built-in rules, with no checked-in allowlist, ignore file or inline exemptions.
    env = {k: v for k, v in os.environ.items() if not k.startswith("GITLEAKS_")}
    scan = subprocess.run([tool, "stdin", "--redact=100", "--no-banner", "--no-color",
                           "--ignore-gitleaks-allow", "--gitleaks-ignore-path=/dev/null"],
                          input=data, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                          cwd="/", env=env)
    if scan.returncode:
        reject("Gitleaks 发现风险或未正常运行。可在本机使用 --redact 排查。")


def tracked_files(tree=None):
    args = ("ls-tree", "-rz", tree) if tree else ("ls-files", "--stage", "-z")
    for entry in git(*args).split(b"\0"):
        if not entry:
            continue
        meta, name = entry.split(b"\t", 1)
        mode, kind, oid = meta.split()
        if not tree:
            oid, stage = kind, oid
            if stage != b"0":
                reject("暂存区有未解决的冲突。")
        if mode not in (b"100644", b"100755"):
            reject("请先单独检查符号链接或子模块。")
        yield name, oid


def read_blobs(ids):
    if not ids:
        return
    raw = io.BytesIO(git("cat-file", "--batch", data=b"\n".join(ids) + b"\n"))
    for oid in ids:
        key, kind, size = raw.readline().split()
        if key != oid or kind != b"blob":
            reject("Git 文件读取不完整。")
        data = raw.read(int(size))
        if raw.read(1) != b"\n":
            reject("Git 文件长度不符。")
        yield oid, data


def scan_source(mode, literals, remote_name=None):
    files = {}
    parts = []
    legacy = set()
    exclude = set()
    if mode == "index":
        trees = [None]
        for field in ("GIT_AUTHOR_IDENT", "GIT_COMMITTER_IDENT"):
            identity = git("var", field)
            if not re.search(rb"<[^<> ]+@users\.noreply\.github\.com>", identity, re.I):
                reject("请为本仓库设置 GitHub noreply 提交邮箱。")
            parts.append(identity)
    else:
        if mode == "push":
            refs = []
            for line in sys.stdin.buffer:
                _, oid, remote, old = line.split()
                if not oid.strip(b"0"):
                    continue
                if not re.fullmatch(b"[a-f0-9]{40}|[a-f0-9]{64}", oid):
                    reject("推送对象格式异常。")
                # Git supplies the actual old object for the destination.
                if old.strip(b"0") and re.fullmatch(rb"[a-f0-9]{40}|[a-f0-9]{64}", old):
                    if subprocess.run(["git", "cat-file", "-e", old + b"^{commit}"],
                                      stderr=subprocess.DEVNULL).returncode == 0:
                        exclude.add(old)
                refs.append(oid)
                parts.append(remote)
            if not refs:
                return
            # For new branches and tags only skip history already known on this same remote.
            if remote_name and re.fullmatch(r"[a-zA-Z0-9._-]+", remote_name):
                known = git("for-each-ref", "--format=%(objectname)", "refs/remotes/" + remote_name + "/")
                exclude.update(known.splitlines())
        else:
            refs = git("for-each-ref", "--format=%(objectname)").splitlines()
            refs.append(git("rev-parse", "HEAD").strip())
        tips = set()
        for ref in set(refs):
            obj = ref
            while git("cat-file", "-t", obj).strip() == b"tag":
                tag = git("cat-file", "tag", obj)
                parts.append(tag)
                obj = tag.splitlines()[0].split()[1]
            if git("cat-file", "-t", obj).strip() != b"commit":
                reject("发现未指向提交的引用。")
            tips.add(obj)
        revs = refs + [b"^" + old for old in exclude]
        trees = set(git("rev-list", "--stdin", data=b"\n".join(revs)+b"\n").splitlines()) | tips
        parts.extend(git("cat-file", "commit", tree) for tree in trees)
    for tree in trees:
        for name, oid in tracked_files(tree):
            s = os.fsdecode(name)
            if PRIVATE.search(s) and not re.fullmatch(r"\.env(?:\.\w+)?\.example", s):
                if mode == "history" and s == ".claude/launch.json":
                    legacy.add("历史编辑器设置")
                else:
                    reject("包含本机配置、临时文件或未经审查的产物。")
            check_text(name, literals)
            # When the same bytes are present in production and tests, use the stricter check.
            fixture = s.endswith("_test.go") or s.startswith(("frontend/test/", "scripts/test-"))
            files[oid] = fixture and files.get(oid, True)
    for data in parts:
        check_text(data, literals)
    for oid, data in read_blobs(files):
        if mode == "history" and RESULTS.search(data.decode("utf-8", "replace")):
            legacy.add("历史测试记录")
        check_text(data, literals, example=files[oid], historical=mode == "history")
        parts.append(data)
    gitleaks(b"\n".join(parts))
    if legacy:
        print("请人工复核" + "、".join(sorted(legacy)) + "。")


def verify_checksums(data, expected):
    found = set()
    for line in data.splitlines():
        digest, sep, name = line.partition(b"  ")
        filename = os.fsdecode(name)
        if not sep or filename in found or expected.get(filename) != digest:
            reject("文件校验清单不匹配。")
        found.add(filename)
    if found != set(expected):
        reject("文件校验清单不完整。")


def scan_packages(directory, literals):
    allowed = {"install.sh", "update-menu.sh", "install-command.txt", "SHA256SUMS", "sha256sums.txt"}
    packages = {"fwdpanel_linux_amd64.tar.gz", "fwdpanel_linux_arm64.tar.gz"}
    nodes = {"nodeclient_linux_" + arch + ".tar.gz" for arch in ("amd64", "amd64v3", "arm64")}
    entries = {child.name for child in directory.iterdir()}
    if not packages | nodes | {"SHA256SUMS", "install.sh"} <= entries or entries - allowed - packages - nodes:
        reject("发布目录缺少面板包或包含意外文件，请改用干净输出目录。")
    text = []
    digests = {}
    for name in sorted(entries):
        path = directory / name
        if not path.is_file() or path.is_symlink():
            reject("发布目录包含链接或特殊文件。")
        if name in packages | nodes | {"install.sh", "update-menu.sh"}:
            with path.open("rb") as stream:
                digest = hashlib.sha256()
                for block in iter(lambda: stream.read(1 << 20), b""):
                    digest.update(block)
                digests[name] = digest.hexdigest().encode()
        if name in allowed:
            text.append(path.read_bytes())
            continue
        node = name in nodes
        root, executable = ("nodeclient_pkg", "nodeclient") if node else ("fwdpanel", "panel")
        expected = {root + "/" + leaf for leaf in [executable, "install.sh", "SHA256SUMS", "ARCH"]}
        if not node:
            expected.remove(root + "/ARCH")
        inside = {}
        manifest = b""
        found = set()
        with tarfile.open(path, "r:gz") as archive:
            for item in archive:
                if item.uid or item.gid or item.uname not in ("", "root") or item.gname not in ("", "root"):
                    reject("归档包含本机用户信息。")
                if item.pax_headers.keys() - {"size", "path", "mtime", "atime", "ctime"}:
                    reject("归档中存在额外文件属性。")
                if item.isdir() and item.name == root:
                    continue
                if not item.isfile() or item.name not in expected or item.name in found or item.size > 256*1024*1024:
                    reject("请核对归档文件清单和类型。")
                found.add(item.name)
                data = archive.extractfile(item).read()
                if item.name == root + "/SHA256SUMS":
                    manifest = data
                else:
                    inside[item.name.split("/")[-1]] = hashlib.sha256(data).hexdigest().encode()
                if item.name == root + "/" + executable:
                    if not data.startswith(b"\x7fELF") or b"\0.debug_info\0" in data or b"\0.debug_line\0" in data:
                        reject("请核对二进制格式和调试符号。")
                    check_text(data, literals, binary=True)
                else:
                    text.append(data)
        if found != expected:
            reject("发布包不完整。")
        verify_checksums(manifest, inside)
    verify_checksums((directory / "SHA256SUMS").read_bytes(), digests)
    if "sha256sums.txt" in entries:
        verify_checksums((directory / "sha256sums.txt").read_bytes(), {k: digests[k] for k in packages})
    for data in text:
        check_text(data, literals)
    gitleaks(b"\n".join(text))


def install():
    if subprocess.run(["git", "config", "--get", "core.hooksPath"], stdout=subprocess.DEVNULL).returncode == 0:
        reject("已有自定义 hooksPath，请在现有钩子中调用对应检查。")
    base = private_dir()
    hooks = base.parent / "hooks"
    hooks.mkdir(exist_ok=True)
    targets = {"pre-commit": "index", "pre-push": "push", "commit-msg": "message"}
    marker = "# fwdpanel privacy hook v1"
    for name in targets:
        dest = hooks / name
        if dest.is_symlink() or (dest.exists() and marker not in dest.read_text().splitlines()[:2]):
            reject("发现已有 Git 钩子，已保留原文件。")
    gitleaks(b"")
    base.mkdir(mode=0o700, exist_ok=True)
    if Path(__file__).resolve() != base / "privacy.py":
        shutil.copyfile(__file__, base / "privacy.py")
    for name, mode in targets.items():
        dest = hooks / name
        dest.write_text("#!/bin/sh\n" + marker + "\n" +
                        'exec python3 "$(git rev-parse --git-common-dir)/privacy/privacy.py" ' +
                        mode + (' "$1"' if mode in ("message", "push") else '') + "\n")
        dest.chmod(0o700)


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("mode", choices=["index", "message", "push", "history", "release", "install"])
    cli.add_argument("path", nargs="?")
    args = cli.parse_args()
    rules = private_dir() / "local.txt"
    literals = [v.strip() for v in rules.read_bytes().splitlines() if v.strip()] if rules.exists() else []
    if args.mode == "install":
        install()
    elif args.mode == "message":
        if not args.path:
            reject("请指定提交消息文件。")
        data = Path(args.path).read_bytes()
        check_text(data, literals)
        gitleaks(data)
    elif args.mode == "release":
        scan_packages(Path(args.path or "release"), literals)
    else:
        scan_source(args.mode, literals, args.path)
    print("隐私检查完成。")


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, tarfile.TarError, subprocess.CalledProcessError):
        reject("无法完整读取 Git 对象或发布包。")
