#!/usr/bin/env python3
"""仅在临时目录内模拟安装依赖，PATH 不包含宿主的包管理器或服务命令。"""
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


def fragment(role):
    script = Path(__file__).with_name(role + "-install.sh").read_text()
    start = script.index("# BEGIN FWD_INSTALL_DEPS")
    end = script.index("# END FWD_INSTALL_DEPS", start)
    return script[start:end]


PROXY = "socks5h://user:install-secret@127.0.0.1:1080"
TOOLS = ("sha256sum tr mktemp cp chmod mv rm mkdir head od sleep cat dirname rmdir sort "
         "grep awk cmp curl tar gzip").split()

# 模拟安装成功、更新失败、安装失败、包管理器返回成功但工具仍缺失。
MANAGER = r'''
import os
from pathlib import Path
import sys

root = Path.cwd()
env = os.environ
args = sys.argv[1:]
with (root / "calls").open("a") as log:
    print(Path(sys.argv[0]).name, *args, file=log)
assert "INSTALL_PROXY" not in env and "NYA_PROXY" not in env
if env.get("PROXY_EXPECTED"):
    for key in ("http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY"):
        assert env[key] == env["PROXY_EXPECTED"]
    for key in ("no_proxy", "NO_PROXY", "all_proxy", "ALL_PROXY"):
        assert not env.get(key)
    print(env["https_proxy"])
    print(env["https_proxy"], file=sys.stderr)
if env.get("FAIL_STEP") == args[0]:
    sys.exit(1)
if args[0] == "install" and not env.get("SKIP_INSTALL"):
    for pkg in args[1:]:
        if pkg.startswith("-"):
            continue
        if pkg == "ca-certificates":
            (root / "etc/ssl/cert.pem").write_text("test CA")
            continue
        tools = {"coreutils": "sha256sum od", "gawk": "awk", "diffutils": "cmp"}.get(pkg, pkg)
        for tool in tools.split():
            path = root / "bin" / tool
            path.write_text("#!/bin/bash\nexit 101\n")
            path.chmod(0o700)
'''


class Dependencies(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)
        self.bin = self.root / "bin"
        self.bin.mkdir()
        self.ca = self.root / "etc/ssl/cert.pem"
        self.ca.parent.mkdir(parents=True)
        self.ca.write_text("test CA")
        self.calls = self.root / "calls"
        self.calls.touch()
        for name in TOOLS:
            self.stub(name, "exit 101")
        self.stub("id", 'echo "${TEST_UID:-0}"')
        self.stub("uname", 'echo "${TEST_OS:-Linux}"')
        self.stub("systemctl", '[[ $* == "show --property=Version" && ! $NO_SYSTEMD ]]')

    def stub(self, name, code, interpreter="/bin/bash"):
        path = self.bin / name
        path.write_text(f"#!{interpreter}\n{code}\n")
        path.chmod(0o700)

    def remove(self, *names):
        for name in names:
            (self.bin / name).unlink()

    def check(self, role="node", online=1, ok=True, **options):
        env = dict(options, PATH=str(self.bin), NYA_PROXY="https://user:runtime-secret@proxy.invalid",
                   NO_PROXY="*", no_proxy="*", ALL_PROXY="other", all_proxy="other")
        if options.get("INSTALL_PROXY"):
            env["PROXY_EXPECTED"] = options["INSTALL_PROXY"]
        source = ('set -e\nfail() { echo "$*" >&2; exit 1; }\n'
                  + fragment(role).replace("/etc/", str(self.root / "etc") + "/")
                  + '\nfwd_check_host\nfwd_install_deps "$1" "$2"\n'
                  + '[[ $NO_PROXY == "*" && $all_proxy == other && -z $https_proxy ]]')
        result = subprocess.run(["/bin/bash", "-c", source, "test", role, str(online)],
                                cwd=self.root, env=env, stdin=subprocess.DEVNULL,
                                capture_output=True, text=True, timeout=10)
        output = result.stdout + result.stderr
        self.assertNotIn("secret", output + self.calls.read_text())
        self.assertEqual(result.returncode == 0, ok, output)
        return output

    def test_standalone_installers_match(self):
        self.assertEqual(fragment("node"), fragment("panel"))

    def test_no_unneeded_installs(self):
        self.stub("apt-get", MANAGER, sys.executable)
        self.check("panel")
        self.remove("cmp", "tar", "gzip")
        self.ca.rename(self.root / "ca")
        self.check(CURL_CA_BUNDLE=str(self.root / "ca"))
        self.remove("curl")
        self.check(online=0)
        self.assertFalse(self.calls.read_text())

    def test_unsupported_host_and_invalid_proxy(self):
        self.stub("apt-get", MANAGER, sys.executable)
        self.remove("curl")
        for key, value, expected in (("TEST_UID", "1234", "root"), ("TEST_OS", "Darwin", "Linux"),
                                     ("NO_SYSTEMD", "1", "systemd"),
                                     ("INSTALL_PROXY", "ss://secret", "INSTALL_PROXY")):
            self.assertIn(expected, self.check(ok=False, **{key: value}))
        self.remove("systemctl")
        self.assertIn("systemd", self.check(ok=False))
        self.assertFalse(self.calls.read_text())

    def test_apt_minimum_and_private_proxy(self):
        for manager in ("apt-get", "dnf", "yum"):
            self.stub(manager, MANAGER, sys.executable)
        self.remove("sha256sum", "od", "grep", "awk", "cmp", "curl", "tar", "gzip")
        self.ca.unlink()
        self.check("panel", INSTALL_PROXY=PROXY)
        self.check("panel")  # 已补齐，无需再次访问仓库。
        self.assertEqual(self.calls.read_text().splitlines(), [
            "apt-get update",
            "apt-get install -y --no-install-recommends --no-remove coreutils grep gawk "
            "diffutils curl ca-certificates tar gzip"])

    def test_dnf_and_yum_node_without_archive_tools(self):
        self.stub("dnf", MANAGER, sys.executable)
        self.stub("yum", MANAGER, sys.executable)
        self.remove("curl", "tar", "gzip", "cmp")
        self.check(INSTALL_PROXY=PROXY)
        self.remove("dnf", "curl")
        self.check()
        self.assertEqual(self.calls.read_text().splitlines(), [
            "dnf install -y --setopt=install_weak_deps=False curl", "yum install -y curl"])

    def test_offline_disabled_and_missing_manager(self):
        self.stub("apt-get", MANAGER, sys.executable)
        self.remove("sha256sum", "awk", "curl")
        for options in (dict(online=0), dict(NO_DOWNLOAD="1")):
            output = self.check(ok=False, **options)
            self.assertIn("离线", output)
            self.assertIn("coreutils gawk", output)
            self.assertNotIn("curl", output)
        self.assertIn("已关闭", self.check(ok=False, AUTO_INSTALL_DEPS="0"))
        self.remove("apt-get")
        self.assertIn("手动安装", self.check(ok=False))
        self.assertFalse(self.calls.read_text())

    def test_package_failure_and_recheck(self):
        self.stub("apt-get", MANAGER, sys.executable)
        self.remove("curl")
        for phase in ("update", "install"):
            self.assertIn("补装失败", self.check(ok=False, INSTALL_PROXY=PROXY, FAIL_STEP=phase))
        self.assertIn("补装后仍缺少", self.check(ok=False, SKIP_INSTALL="1"))
        self.assertEqual(self.calls.read_text().count("apt-get install"), 2)


if __name__ == "__main__":
    unittest.main()
