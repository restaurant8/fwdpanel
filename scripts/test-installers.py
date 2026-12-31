#!/usr/bin/env python3
"""临时目录内替代系统命令。INSTALL_TEST_LOOPBACK=1 额外测试本机代理，不安装服务。"""
import base64
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import os
from pathlib import Path
import select
import subprocess
import tarfile
import tempfile
import termios
import threading
import time
import unittest
from urllib.parse import urlsplit


SCRIPTS = Path(__file__).resolve().parent
CONNECT = ["rel_nodeclient", "-o -t test-secret -u https://panel.invalid"]
UPGRADE = ["rel_nodeclient", "update"]
PROXY = "socks5h://install:install-secret@127.0.0.1:8888"


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def checksums(folder, *names, manifest="SHA256SUMS"):
    (folder / manifest).write_text("".join(f"{digest(folder / name)}  {name}\n" for name in names))


def elf(tag, machine=62):
    return b"\x7fELF" + bytes(14) + bytes([machine, 0]) + tag.encode()


class Installers(unittest.TestCase):
    def setUp(self):
        sandbox = tempfile.TemporaryDirectory()
        self.addCleanup(sandbox.cleanup)
        self.base = root = Path(sandbox.name).resolve()
        for name in ("etc/systemd/system", "etc/ssl", "proc", "opt", "usr/local/bin", "bin", "dist", "node", "panel"):
            (root / name).mkdir(mode=0o755, parents=True)
        self.fwd = root / "usr/local/bin/fwd"
        self.env = dict(PATH=f"{root}/bin:{root}/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin",
                        HERE=str(root), TMPDIR=str(root))
        (root / "etc/ssl/cert.pem").write_text("test CA bundle\n")
        self.node = root / "node/install.sh"
        self.panel = root / "panel/install.sh"
        self.server = root / "dist"
        self.target = root / "opt/test"
        self.urls = root / "urls"
        self.calls = root / "calls"
        self.urls.touch()
        self.calls.touch()
        self.cpu = root / "proc/cpuinfo"
        self.cpu.write_text("flags: avx2 bmi2 fma\n")
        for path in (self.node, self.panel):
            text = (SCRIPTS / (path.parent.name + "-install.sh")).read_text()
            for prefix in ("/usr/local/bin", "/opt", "/etc", "/proc"):
                text = text.replace(prefix, str(root) + prefix)
            # 引导和安装后生成的菜单只读取测试传入的终端或标准输入。
            path.write_text(text.replace("</dev/tty", ""))

        def stub(name, text):
            path = root / "bin" / name
            path.write_text("#!/bin/bash\n" + text + "\n")
            path.chmod(0o700)

        stub("uname", 'if [[ $1 == -s ]]; then echo Linux; else echo "${CPU:-x86_64}"; fi')
        stub("id", "echo 0")
        stub("sleep", ":")
        stub("hostname", "echo 192.0.2.1")
        stub("journalctl", '''echo "journalctl $*" >> "$HERE/calls"
echo "address already in use, NYA_PROXY=proxy-secret, token=test-secret"''')
        # 模拟 root 安装，保留临时文件的实际权限，以便验证不安全的写权限。
        stub("stat", r'''
path="${!#}"
[[ $1 == -c && $path == "$HERE/"* ]] || exit 1
case $OSTYPE in
  darwin*) mode=$(/usr/bin/stat -f %Lp "$path") || exit 1 ;;
  *) mode=$(/usr/bin/stat -c %a "$path") || exit 1 ;;
esac
owner=0
if [[ $path == "$OTHER_OWNER" ]]; then owner=1000; fi
out=${2//%u/$owner}
echo "${out//%a/$mode}"''')
        for tool in ("apt-get", "yum", "dnf", "sysctl", "modprobe"):
            stub(tool, 'echo forbidden >> "$HERE/urls"; exit 1')
        stub("systemctl", r'''
[[ $* != 'show --property=Version' ]] || exit 0
echo "$*" >> "$HERE/calls"
case $1 in
  cat) exit 1 ;;
  show)
    case $2 in
      --property=FragmentPath) echo "$HERE/etc/systemd/system/${!#}" ;;
      --property=DropInPaths) echo "${DROP_IN:-}" ;;
      --property=ActiveState) echo "${ACTIVE_STATE:-active}" ;;
      *) exit 1 ;;
    esac ;;
  enable) if [[ $2 == --now ]]; then touch "$HERE/new"; fi ;;
  stop|restart)
    rm -f "$HERE/new"
    if [[ $1 == restart && -f $HERE/fail-restart ]]; then rm -f "$HERE/fail-restart"; exit 1; fi ;;
  is-active)
    if [[ -n $FAIL_ADDRESS ]] && grep -Fq -- "$FAIL_ADDRESS" "$HERE/etc/systemd/system/fwdpanel.service"; then exit 1; fi
    [[ -z $FAIL_START || ! -f $HERE/new ]] ;;
esac''')
        stub("curl", r'''
url="${!#}"
[[ -z ${INSTALL_PROXY+x} && -z ${NYA_PROXY+x} && "$*" != *secret* ]] || exit 55
if [ -n "$EXPECT_PROXY" ]; then
  [[ $http_proxy == "$EXPECT_PROXY" && $https_proxy == "$EXPECT_PROXY" && -z $NO_PROXY && -z $no_proxy ]] || exit 56
fi
[[ $1 == -q && "$*" == *--connect-timeout* && "$*" == *--max-time* ]] || exit 57
if [[ "$*" == *--head* ]]; then
  echo "HEAD $url" >> "$HERE/urls"
  if [[ $url == *fast.invalid* ]]; then echo 0.015; else echo 0.120; fi
  exit 0
fi
echo "GET $url" >> "$HERE/urls"
[[ "$*" == *--retry* && "$*" == *--max-filesize* ]] || exit 58
while [[ $# -gt 0 && $1 != -o ]]; do shift; done
case $url in
  *down.invalid*) exit 28 ;;
  *fast.invalid*) printf 'corrupt' > "$2" ;;
  *) cp "$HERE/dist/${url##*/}" "$2" ;;
esac''')
        names = []
        for arch in ("amd64", "amd64v3", "arm64"):
            name = "nodeclient_linux_" + arch
            (self.server / name).write_bytes(elf(arch, 183 if arch == "arm64" else 62))
            names.append(name)
        checksums(self.server, *names)

    def install(self, script, args, ok=True, answers=None, **extra):
        (self.base / "new").unlink(missing_ok=True)
        env = {**self.env, **extra}
        if script == self.node:
            env.setdefault("S", "test")
        # 运行测试根中的入口本身，验证可执行权限，绝不从宿主 PATH 查找 fwd。
        cmd = [str(self.fwd)] if script == self.fwd else ["bash", str(script)]
        result = subprocess.run([*cmd, *args], cwd=self.base, env=env, capture_output=True,
                                input=answers, stdin=subprocess.DEVNULL if answers is None else None,
                                text=True, timeout=10)
        combined = result.stdout + result.stderr + self.urls.read_text() + self.calls.read_text()
        self.assertFalse("secret" in combined, "安装或管理输出泄露凭据，已隐藏原文")
        self.assertEqual(result.returncode == 0, ok, combined)
        self.assertEqual(list((self.base / "opt").glob(".*")), [], combined)
        self.assertEqual(list((self.base / "etc/systemd/system").glob(".fwdpanel.*")), [], combined)
        self.assertEqual(list(self.fwd.parent.glob(".fwd.*")), [], combined)
        return result.stdout + result.stderr

    def menu(self, answers, **extra):
        self.assertTrue(self.fwd.is_file() and not self.fwd.is_symlink())
        return self.install(self.fwd, [], answers=answers, **extra)

    def assert_no_changes(self):
        self.assertNotRegex(self.calls.read_text(), r"(?m)^(start|stop|restart|enable|disable|daemon-reload)\b")
        self.assertFalse(self.urls.read_text())

    def panel_files(self):
        panel = self.panel.parent / "panel"
        panel.write_bytes(elf("old"))
        checksums(panel.parent, "install.sh", "panel")
        self.unit = self.base / "etc/systemd/system/fwdpanel.service"
        self.managed = self.base / "opt/fwdpanel/manage.sh"

    def guided_panel(self, answers, ok=True):
        return self.guided(self.panel, answers, ok=ok, NO_DOWNLOAD="1")

    def guided(self, script, answers, args=(), ok=True, **extra):
        # Route the temporary installer copy's prompts to a dedicated PTY.
        # No process takes control of the caller's terminal. The Linux
        # integration test exercises /dev/tty with an actual login session.
        env = {**self.env, **extra}
        master, slave = os.openpty()
        try:
            with subprocess.Popen(["bash", str(script), *args], cwd=self.base, env=env, stdin=slave,
                                  stdout=subprocess.PIPE, stderr=subprocess.STDOUT) as child:
                output = b""
                try:
                    if isinstance(answers, str):
                        os.write(master, answers.encode())
                    else:
                        # read -s may flush pending input. Wait for each prompt and
                        # verify that the terminal actually disabled echo for secrets.
                        for answer in answers:
                            prompt, value = answer[:2]
                            hidden = len(answer) == 3 and answer[2]
                            start = len(output)
                            deadline = time.monotonic() + 5
                            while prompt.encode() not in output[start:]:
                                wait = max(0, deadline - time.monotonic())
                                self.assertTrue(select.select([child.stdout], [], [], wait)[0], prompt)
                                data = os.read(child.stdout.fileno(), 4096)
                                self.assertTrue(data, prompt)
                                output += data
                            if hidden:
                                while termios.tcgetattr(slave)[3] & termios.ECHO:
                                    self.assertLess(time.monotonic(), deadline, "输入凭据时未关闭回显")
                                    # macOS waits for previous echoed input to drain
                                    # before switching the PTY to no-echo mode.
                                    if select.select([master], [], [], .01)[0]:
                                        self.assertFalse(b"secret" in os.read(master, 4096), "终端回显了凭据")
                            os.write(master, (value + "\n").encode())
                    output += child.communicate(timeout=12)[0]
                finally:
                    if child.poll() is None:
                        child.kill()
            text = output.decode()
            self.assertFalse("secret" in text + self.calls.read_text() + self.urls.read_text(), "交互输出泄露凭据，已隐藏原文")
            self.assertEqual(child.returncode == 0, ok, text)
            return text
        finally:
            os.close(master)
            os.close(slave)

    def test_shared_launcher_source(self):
        def launcher(role):
            script = (SCRIPTS / f"{role}-install.sh").read_text()
            self.assertEqual(script.count("# BEGIN FWD_MENU"), 1)
            self.assertEqual(script.count("# END FWD_MENU"), 1)
            return script.split("# BEGIN FWD_MENU")[1].split("# END FWD_MENU")[0]
        self.assertEqual(launcher("panel"), launcher("node"))

    def test_fwd_panel_then_multiple_nodes(self):
        self.panel_files()
        self.assertIn("输入 fwd", self.install(self.panel, ["-domain", "admin.test,nodes.test"]))
        launcher = digest(self.fwd)
        (self.managed.parent / "data/admin-password.txt").write_text("panel-secret")
        self.assertIn("admin.test", self.menu("1\n0\n"))
        # 故意先安装排序靠后的出口，再安装入口。
        self.install(self.node, CONNECT, S="z_out", NYA_PROXY=PROXY)
        self.install(self.node, ["-t", "entry-secret", "-u", "https://panel.invalid"], S="a_in")
        self.assertEqual(digest(self.fwd), launcher)
        for path in [self.fwd, *(self.base / "opt").glob("*/manage.sh")]:
            self.assertFalse("-secret" in path.read_text(), "管理脚本保存了凭据")
            self.assertEqual(path.stat().st_mode & 0o777, 0o700)
        self.urls.write_text("")
        self.calls.write_text("")
        for answer in ("", "\n", "0\n"):
            view = self.menu(answer)
            self.assertRegex(view, r"1\) 面板\s+2\) 节点\s+a_in\s+3\) 节点\s+z_out")
        self.assertFalse(self.calls.read_text())
        for number, service in enumerate(["fwdpanel", "a_in", "z_out"], 1):
            with self.subTest(service=service):
                self.calls.write_text("")
                view = self.menu(f"999\n{number}\n1\n0\n0\n")
                self.assertIn(service, self.calls.read_text(), view)
                self.assert_no_changes()

    def test_fwd_node_first_and_reinstall(self):
        self.assertIn("输入 fwd", self.install(self.node, CONNECT, NYA_PROXY=PROXY))
        launcher = digest(self.fwd)
        self.calls.write_text("")
        self.urls.write_text("")
        self.assertIn("代理", self.guided(self.fwd, "1\n0\n"))
        self.assertIn("test.service", self.calls.read_text())
        self.assert_no_changes()
        self.panel_files()
        self.install(self.panel, ["-port", "8080"])
        self.install(self.node, UPGRADE)
        self.assertEqual(digest(self.fwd), launcher)
        self.assertRegex(self.menu("0\n"), r"1\) 面板\s+2\) 节点\s+test")

    def test_fwd_conflicts_keep_local_menus(self):
        self.panel_files()
        foreign = '#!/bin/bash\ntouch "$HERE/unexpected"\n'
        self.fwd.write_text(foreign)
        self.fwd.chmod(0o755)
        self.assertIn(str(self.managed), self.install(self.panel, ["-port", "8080"]))
        self.assertEqual(self.fwd.read_text(), foreign)
        self.install(self.managed, [], answers="0\n")
        other = self.base / "other"
        self.fwd.rename(other)
        self.fwd.symlink_to(other)
        manager = self.target / "manage.sh"
        self.assertIn(str(manager), self.install(self.node, CONNECT))
        self.assertTrue(self.fwd.is_symlink())
        self.assertEqual(other.read_text(), foreign)
        self.install(manager, [], answers="0\n")
        self.fwd.unlink()
        self.fwd.parent.chmod(0o777)
        self.assertIn(str(manager), self.install(self.node, UPGRADE))
        self.assertFalse(self.fwd.exists())
        self.assertFalse((self.base / "unexpected").exists())

    def test_fwd_refuses_untrusted_managers(self):
        self.install(self.node, CONNECT)
        manager = self.target / "manage.sh"
        self.calls.write_text("")
        self.urls.write_text("")
        self.menu("0\n", ok=False, OTHER_OWNER=str(manager))
        for path in [manager, self.target, self.target.parent]:
            mode = path.stat().st_mode & 0o777
            path.chmod(mode | 0o020)
            self.menu("0\n", ok=False)
            path.chmod(mode)
        copy = self.base / "manager-copy"
        manager.rename(copy)
        manager.symlink_to(copy)
        self.menu("0\n", ok=False)
        manager.unlink()
        manager.write_text('#!/bin/bash\ntouch "$HERE/unexpected"\n')
        manager.chmod(0o700)
        self.menu("0\n", ok=False)
        original = manager.read_bytes()
        self.install(self.node, UPGRADE, ok=False)
        self.assertEqual(manager.read_bytes(), original)
        self.assertFalse((self.base / "unexpected").exists())
        self.assert_no_changes()

    def test_fwd_panel_confirmations_and_domain(self):
        self.panel_files()
        self.install(self.panel, ["-domain", "admin.test,nodes.test"])
        database = self.managed.parent / "data/panel.db"
        database.write_bytes(b"panel-secret")
        original = self.unit.read_text()
        self.calls.write_text("")
        self.assertIn("端口占用", self.menu("5\n0\n"))
        for answers in ("", "3\n\n0\n", "4\n\n0\n", "6\n5\n\n0\n", "6\n1\nconsole.test\n\n0\n"):
            self.menu(answers)
        self.menu("6\n4\n\n0\n", ACTIVE_STATE="inactive")
        self.assertFalse(list(database.parent.glob("admin-recovery.*")))
        self.assert_no_changes()
        self.assertEqual(self.unit.read_text(), original)
        self.menu("6\n1\nconsole.test\ny\n0\n")
        self.assertEqual(self.unit.read_text(), original.replace("admin.test,nodes.test", "console.test,nodes.test,admin.test"))
        self.assertIn("restart fwdpanel", self.calls.read_text())
        self.assertTrue(database.read_bytes() == b"panel-secret", "地址切换影响了数据库")

    def test_fwd_panel_remove_and_restore(self):
        self.panel_files()
        self.install(self.panel, ["-port", "8080"])
        panel = self.managed.parent / "panel"
        database = self.managed.parent / "data/panel.db"
        database.write_bytes(b"panel-secret")
        before = {path: digest(path) for path in (panel, self.unit, database, self.managed)}
        self.menu("6\n5\ny\n0\n")
        self.assertFalse(self.unit.exists())
        self.assertFalse(panel.exists())
        self.assertEqual(digest(database), before[database])
        self.menu("6\n5\ny\n0\n")
        for path, checksum in before.items():
            self.assertEqual(digest(path), checksum)

    def stub_node_checks(self):
        # 检查菜单通过环境传值，不运行真实节点或联网。
        (self.target / "nodeclient").write_text('''#!/bin/bash
case "$1" in
  -version) echo 1.2.3 ;;
  -check-proxy) [[ $# == 1 && $NYA_PROXY == *secret* ]] ;;
  -check-address) [[ $# == 1 && $NODE_PANEL_URL == https://new.invalid:8443 ]] ;;
  *) exit 1 ;;
esac
''')

    def test_fwd_node_confirmations_and_proxy(self):
        self.install(self.node, CONNECT)
        self.stub_node_checks()
        env = self.target / "env.sh"
        env.write_text("export CUSTOM=42\n")
        self.calls.write_text("")
        self.urls.write_text("")
        self.assertIn("监听异常 1", self.menu("5\n0\n"))
        for answers in ("", "3\n\n0\n", "4\n\n0\n", "9\n1\nother-node\n0\n"):
            self.menu(answers)
        self.assert_no_changes()
        answers = [("请输入编号", "6"), ("请输入编号", "1"), ("粘贴完整代理链接", PROXY, True),
                   ("输入 1 确认", "1"), ("请输入编号", "0")]
        self.guided(self.fwd, answers)
        self.assertIn("restart test.service", self.calls.read_text())
        saved = env.read_text()
        self.assertTrue(PROXY in saved, "代理没有保存")
        self.assertEqual(env.stat().st_mode & 0o777, 0o600)
        (self.base / "fail-restart").touch()
        self.assertIn("已恢复", self.menu("6\n3\n1\n0\n"))
        self.assertTrue(env.read_text() == saved, "代理回滚未恢复原文件")
        self.calls.write_text("")
        self.menu("6\n3\n1\n0\n", ACTIVE_STATE="inactive")
        self.assertTrue(PROXY in env.read_text(), "暂停时丢失代理")
        self.assertTrue("unset NYA_PROXY" in env.read_text(), "暂停后未禁用代理")
        self.menu("6\n2\n1\n0\n", ACTIVE_STATE="inactive")
        self.assertTrue(env.read_text() == saved, "启用代理时改动了其他设置")
        self.menu("6\n4\n1\n0\n", ACTIVE_STATE="inactive")
        self.assertFalse(PROXY in env.read_text(), "代理清除失败")
        self.assertNotIn("unset NYA_PROXY", env.read_text())
        self.assertIn("export CUSTOM=42", env.read_text())
        custom = env.read_text() + "export NYA_PROXY=http://manual.invalid\n"
        env.write_text(custom + "unset NYA_PROXY # fwdpanel-managed-proxy\n")
        self.menu("6\n4\n1\n0\n", ACTIVE_STATE="inactive")
        self.assertEqual(env.read_text(), custom)
        self.assertIn("export CUSTOM=42", env.read_text())
        self.assert_no_changes()

    def test_fwd_node_advanced_options(self):
        self.install(self.node, [*CONNECT, "-name", "test exit"], TERMINAL="0", NYA_PROXY=PROXY)
        self.stub_node_checks()
        self.calls.write_text("")
        self.urls.write_text("")
        env, start = self.target / "env.sh", self.target / "start.sh"
        old_env, old_start = digest(env), digest(start)
        command = start.read_text().splitlines()[-1]

        def configure(answers):
            return self.menu(f"8\n{answers}\n0\n", ACTIVE_STATE="inactive")

        configure("1\nhttps://wrong.invalid/path")
        self.assertEqual(digest(env), old_env)
        configure("1\nhttps://new.invalid:8443\n1")
        self.assertTrue("export NODE_PANEL_URL=https://new.invalid:8443" in env.read_text())
        self.assertEqual((self.target / "panel.url").read_text().strip(), "https://panel.invalid")
        configure("2\n1")
        self.assertEqual(digest(env), old_env)

        # 开启在线终端需先确认权限，再确认应用，两步中任意一步取消都不能改动。
        configure("6\n1\n")
        configure("6\n1\n1\n")
        configure("7\n1\n")
        configure("7\n1\n1\n")
        self.assertEqual(digest(start), old_start)
        for answers in ("3\n2\n1", "4\n1\n1", "5\n1\n1", "6\n1\n1\n1"):
            configure(answers)
        self.assertTrue("-enable-terminal=true" in start.read_text())
        configure("7\n1\n1\n1")
        self.assertIn("-enable-uninstall=true", start.read_text())
        configure("7\n2\n1")
        self.assertIn("-enable-uninstall=false", start.read_text())
        self.assertNotIn("-enable-uninstall=true", start.read_text())
        configure("3\n4\n1")
        configure("6\n2\n1")
        script = start.read_text()
        self.assertTrue(script.splitlines()[-1].startswith(command + " "), "原参数丢失或改动")
        for flag in ("recovery-ttl=72h", "enable-restart=true", "enable-upgrade=true", "enable-terminal=false"):
            self.assertEqual(script.count("-" + flag.split("=")[0] + "="), 1, flag)
            self.assertTrue("-" + flag in script, flag)
        self.assert_no_changes()

    def test_remote_capabilities_opt_in(self):
        self.install(self.node, CONNECT)
        start = self.target / "start.sh"
        for capability in ("terminal", "restart", "upgrade", "uninstall"):
            self.assertNotIn("-enable-" + capability, start.read_text())
        self.install(self.node, [*CONNECT, "-enable-uninstall"], TERMINAL="1")
        settings = start.read_text()
        self.assertIn("-enable-terminal", settings)
        self.assertIn("-enable-uninstall", settings)
        self.assertNotIn("-enable-restart", settings)
        self.assertNotIn("-enable-upgrade", settings)
        self.install(self.node, UPGRADE)
        self.assertEqual(start.read_text(), settings)

    def test_fwd_node_remove_only_selected_service(self):
        self.install(self.node, CONNECT)
        self.install(self.node, ["-t", "entry-secret", "-u", "https://panel.invalid"], S="z_keep")
        other = self.base / "opt/z_keep"
        original = {item: digest(item) for item in other.iterdir()}
        custom = self.target / "local.conf"
        custom.write_text("preserve")
        self.calls.write_text("")
        self.menu("1\n9\n1\ntest\n0\n", ACTIVE_STATE="inactive")
        self.assertIn("disable --now test.service", self.calls.read_text())
        self.assertNotIn("disable --now z_keep.service", self.calls.read_text())
        self.assertFalse((self.base / "etc/systemd/system/test.service").exists())
        self.assertTrue((self.base / "etc/systemd/system/z_keep.service").is_file())
        self.assertEqual(list(self.target.iterdir()), [custom])
        self.assertEqual(custom.read_text(), "preserve")
        self.assertEqual({item: digest(item) for item in other.iterdir()}, original)

    def test_node_guided_from_copy_and_cancel(self):
        options = dict(TERMINAL="0", INSTALL_PROXY=PROXY, EXPECT_PROXY=PROXY, NYA_PROXY=PROXY)
        self.assertIn("已取消", self.guided(self.node, "test\nn\n", CONNECT, **options))
        self.assertFalse(self.target.exists())
        self.assertFalse(self.urls.read_text())
        self.install(self.node, [*CONNECT, "-enable-terminal"], ok=False, **options)
        self.assertFalse(self.urls.read_text())
        output = self.guided(self.node, "test\ny\n", CONNECT, **options)
        self.assertIn("出口节点", output)
        self.assertNotIn("以 root 执行命令", output)
        self.assertNotIn("-enable-terminal", (self.target / "start.sh").read_text())
        self.assertIn(PROXY, (self.target / "env.sh").read_text())

    def test_node_guided_without_args(self):
        proxy = "http://user:runtime-secret@proxy.invalid:8888"
        answers = [("服务名 [", "test"), ("设备组类型", "2"), ("面板通信地址", "https://panel.invalid"),
                   ("对接密钥", "test-secret", True), ("安装代理", PROXY, True), ("节点通信代理", proxy, True),
                   ("以 root 执行命令", ""), ("确认继续", "")]
        output = self.guided(self.node, answers, EXPECT_PROXY=PROXY)
        self.assertIn("以 root 执行命令", output)
        self.assertIn("-o -t test-secret -u https://panel.invalid", (self.target / "start.sh").read_text())
        self.assertNotIn("-enable-terminal", (self.target / "start.sh").read_text())
        self.assertIn(proxy, (self.target / "env.sh").read_text())
        self.assertNotIn(PROXY, (self.target / "env.sh").read_text())

    def test_failed_dependencies_preserve_existing_node(self):
        self.install(self.node, CONNECT)
        self.calls.write_text("")
        self.urls.write_text("")
        before = {path: path.read_bytes() for path in self.target.iterdir()}
        (self.base / "etc/ssl/cert.pem").unlink()
        result = self.install(self.node, UPGRADE, ok=False, AUTO_INSTALL_DEPS="0")
        self.assertIn("ca-certificates", result)
        self.assertFalse(self.urls.read_text())
        self.assertFalse(self.calls.read_text())
        for path, data in before.items():
            self.assertEqual(path.read_bytes(), data)

    def test_proxy_probe_fallback_and_config(self):
        proxy = "socks5://u:run-secret$(touch${IFS}injected)@127.0.0.1:9000"
        self.install(self.node, CONNECT, DOWNLOAD_MIRRORS="https://fast.invalid", NYA_PROXY=proxy,
                     INSTALL_PROXY=PROXY, EXPECT_PROXY=PROXY, NO_PROXY="*", no_proxy="*", TERMINAL="0", TOOLS="1")
        self.assertNotIn("forbidden", self.urls.read_text())
        gets = [s for s in self.urls.read_text().splitlines() if s.startswith("GET")]
        self.assertEqual(gets, ["GET https://panel.invalid/download/SHA256SUMS",
                                "GET https://fast.invalid/download/nodeclient_linux_amd64v3",
                                "GET https://panel.invalid/download/nodeclient_linux_amd64v3"])
        self.assertEqual((self.target / "nodeclient").read_bytes(), elf("amd64v3"))
        self.assertNotIn("-enable-terminal", (self.target / "start.sh").read_text())
        env = self.target / "env.sh"
        self.assertEqual(env.stat().st_mode & 0o777, 0o600)
        self.assertNotIn("install-secret", env.read_text())
        self.assertEqual(subprocess.check_output(
            ["bash", "-c", '. ./env.sh && printf %s "$NYA_PROXY"'], cwd=self.target, text=True), proxy)
        self.assertFalse((self.target / "injected").exists())
        env.write_text("export CUSTOM=42\n" + env.read_text())
        original = env.read_bytes()
        self.install(self.node, UPGRADE, DOWNLOAD_ROUTE="panel", OVERSEAS_HOST="https://down.invalid")
        self.assertEqual(env.read_bytes(), original)
        self.install(self.node, UPGRADE, NYA_PROXY="")
        self.assertNotIn("run-secret", env.read_text())
        self.assertIn("export CUSTOM=42", env.read_text())

    def test_pinned_overseas_then_fallback(self):
        self.cpu.write_text("Intel Core Processor (Broadwell)\nflags: avx2 bmi2 fma\n")
        pin = digest(self.server / "nodeclient_linux_amd64")
        self.install(self.node, CONNECT, DOWNLOAD_ROUTE="overseas", PFX="/releases/",
                     OVERSEAS_HOST="https://down.invalid", DOWNLOAD_HOST="https://dist.invalid",
                     NODE_SHA256_LINUX_AMD64=pin, NODE_SHA256_LINUX_AMD64V3="0" * 64)
        self.assertEqual(self.urls.read_text().splitlines(),
                         ["GET https://down.invalid/releases/nodeclient_linux_amd64",
                          "GET https://dist.invalid/releases/nodeclient_linux_amd64"])
        self.assertEqual((self.target / "nodeclient").read_bytes(), elf("amd64"))

    @unittest.skipUnless(os.environ.get("INSTALL_TEST_LOOPBACK") == "1", "可选回环测试")
    def test_real_curl_proxy(self):
        # 使用两个独立回环端口分别计数。安装代理失效时，即使直连可用也不能放行。
        dist = self.server
        hits = []

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_GET(self):
                url = urlsplit(self.path)
                expected = b"Basic " + base64.b64encode(b"user:secret")
                auth_ok = self.headers.get("Proxy-Authorization", "").encode() == expected
                hits.append((self.server.server_port, url.hostname, auth_ok))
                name = Path(url.path).name
                if name not in {"SHA256SUMS", "nodeclient_linux_amd64v3"}:
                    self.send_error(404)
                    return
                data = (dist / name).read_bytes()
                self.send_response(200)
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

        (self.base / "bin/curl").unlink()
        with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as direct:
            threading.Thread(target=direct.serve_forever, daemon=True).start()
            try:
                with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as via:
                    threading.Thread(target=via.serve_forever, daemon=True).start()
                    try:
                        args = ["-panel", f"http://127.0.0.1:{direct.server_port}", "-token", "test-secret"]
                        opts = dict(INSTALL_PROXY=f"http://user:secret@127.0.0.1:{via.server_port}", NO_PROXY="*")
                        self.install(self.node, args, **opts)
                        self.assertEqual(hits, [(via.server_port, "127.0.0.1", True)] * 2)
                    finally:
                        via.shutdown()
                self.install(self.node, UPGRADE, ok=False, **opts)
                self.assertEqual(len(hits), 2)
            finally:
                direct.shutdown()

    def test_failed_download_never_stops_service(self):
        self.install(self.node, CONNECT)
        old = (self.target / "nodeclient").read_bytes()
        self.calls.write_text("")
        for opts in ({"NODE_SHA256": "0" * 64}, {"NODE_SHA256_LINUX_ARM64": "a" * 64},
                     {"DOWNLOAD_HOST": "http://down.invalid"}, {"DOWNLOAD_ROUTE": "overseas"},
                     {"INSTALL_PROXY": "ss://install-secret"}, {"NYA_PROXY": "bad://run-secret"},
                     {"DOWNLOAD_MIRRORS": "https://bad.invalid\nhttps://extra.invalid"}):
            self.install(self.node, UPGRADE, ok=False, **opts)
        manifest = self.server / "SHA256SUMS"
        manifest.write_text(manifest.read_text() * 2)
        self.install(self.node, UPGRADE, ok=False)
        manifest.unlink()
        self.install(self.node, UPGRADE, ok=False)
        self.assertEqual(self.calls.read_text(), "")
        self.assertEqual((self.target / "nodeclient").read_bytes(), old)

    def test_offline_installs_and_rollback(self):
        folder = self.node.parent
        offline = folder / "nodeclient"
        offline.write_bytes(elf("old"))
        (folder / "ARCH").write_text("linux_amd64\n")
        checksums(folder, "nodeclient", "install.sh", "ARCH")
        self.install(self.node, CONNECT, NO_DOWNLOAD="1", TOOLS="1", NYA_PROXY="socks5h://proxy.invalid:1080",
                     NODE_SHA256_LINUX_AMD64=digest(offline), NODE_SHA256_LINUX_AMD64V3="0" * 64)
        start = (self.target / "start.sh").read_text()
        self.assertNotIn("-enable-terminal", start)
        self.assertNotIn("-enable-uninstall", start)
        unit = self.base / "etc/systemd/system/test.service"
        unit.write_text(unit.read_text() + "# custom\n")
        before = {file: file.read_bytes() for file in [unit, *self.target.iterdir()]}
        self.calls.write_text("")
        offline.write_bytes(elf("new"))
        self.install(self.node, UPGRADE, ok=False)
        checksums(folder, "nodeclient", "install.sh", "ARCH")
        self.install(self.node, UPGRADE, ok=False, NODE_SHA256="0" * 64)
        self.install(self.node, UPGRADE, ok=False, CPU="aarch64")
        self.assertEqual(self.calls.read_text(), "")
        self.install(self.node, UPGRADE, ok=False, FAIL_START="1", NYA_PROXY="http://new.invalid")
        self.assertIn("restart test.service", self.calls.read_text())
        for file, payload in before.items():
            self.assertEqual(file.read_bytes(), payload)
        self.install(self.node, UPGRADE, NO_DOWNLOAD="1")
        self.assertIn("# custom", unit.read_text())
        self.assertEqual((self.target / "nodeclient").read_bytes(), elf("new"))
        self.assertEqual(self.urls.read_text(), "")

    def test_upgrade_does_not_contact_retired_address(self):
        self.install(self.node, CONNECT)
        self.urls.write_text("")
        record = self.target / "node_id.panel"
        record.write_text("opaque")
        self.install(self.node, UPGRADE, ok=False)
        self.install(self.node, UPGRADE, ok=False, DOWNLOAD_HOST="http://new.invalid")
        self.assertFalse(self.urls.read_text())
        self.install(self.node, UPGRADE, DOWNLOAD_HOST="https://new.invalid", DOWNLOAD_ROUTE="panel")
        self.assertIn("https://new.invalid/download/", self.urls.read_text())
        self.assertNotIn("panel.invalid", self.urls.read_text())
        self.assertEqual(record.read_text(), "opaque")
        record.unlink()
        self.urls.write_text("")
        fallback = self.target / "node_id.fallback"
        fallback.write_text("opaque")
        self.install(self.node, UPGRADE, ok=False)
        self.assertFalse(self.urls.read_text())
        fallback.unlink()
        (self.target / "env.sh").write_text("export NODE_PANEL_URL=https://new.invalid\n")
        self.install(self.node, UPGRADE, ok=False)
        self.assertFalse(self.urls.read_text())

    def test_arm64_and_legacy_args(self):
        self.install(self.node, ["-panel", "https://panel.invalid", "-token", "test-secret",
                                 "-name", "legacy node"], CPU="aarch64")
        self.assertEqual((self.target / "nodeclient").read_bytes(), elf("arm64", 183))
        self.assertIn(r"legacy\ node", (self.target / "start.sh").read_text())

    def test_panel_guided_install_and_admin_change(self):
        self.panel_files()
        out = self.guided_panel("1\nAdmin.test, Nodes.test\ny\n")
        self.assertIn("https://admin.test", out)
        self.assertIn("节点默认通信地址  https://nodes.test", out)
        self.assertIn("-domain admin.test,nodes.test\n", self.unit.read_text())
        self.assertEqual(self.managed.stat().st_mode & 0o777, 0o700)
        data = self.managed.parent / "data/panel.db"
        data.write_bytes(b"placeholder")
        before = self.unit.read_text()
        out = self.install(self.managed, ["-admin", "Console.TEST"])
        self.assertIn("节点默认通信地址  https://nodes.test", out)
        changed = before.replace("admin.test,nodes.test", "console.test,nodes.test,admin.test")
        self.assertEqual(self.unit.read_text(), changed)
        self.calls.write_text("")
        self.install(self.managed, ["-admin", "console.test"])
        self.assertNotIn("restart", self.calls.read_text())
        self.install(self.managed, ["-admin", "nodes.test"], ok=False)
        self.assertEqual(self.unit.read_text(), changed)
        self.install(self.managed, ["-admin", "admin.test"])
        self.assertEqual(self.unit.read_text(), before.replace("nodes.test", "nodes.test,console.test"))
        self.install(self.managed, ["-domain", "admin.test,nodes.test"])
        self.assertEqual(self.unit.read_text(), before)
        self.assertEqual(data.read_bytes(), b"placeholder")
        self.assertFalse(self.urls.read_text())

    def test_panel_guided_cancel_and_default_port(self):
        self.panel_files()
        self.assertIn("已取消", self.guided_panel("1\nadmin.test\nN\n"))
        self.guided_panel("9\n", ok=False)
        self.guided_panel("2\n8080\nunknown\n", ok=False)
        self.assertFalse(self.unit.exists())
        self.assertFalse(self.calls.read_text())
        self.guided_panel("\n\n\n")
        self.assertIn("-listen :8080\n", self.unit.read_text())
        self.calls.write_text("")
        self.assertIn("已取消", self.guided_panel("No\n"))
        self.assertFalse(self.calls.read_text())

    def test_panel_single_domain_and_port(self):
        self.panel_files()
        self.install(self.panel, ["-domain", "original.test"])
        self.install(self.managed, ["-admin", "console.test"])
        self.assertIn("-domain console.test,original.test\n", self.unit.read_text())
        self.install(self.managed, ["-admin", "admin.test"])
        self.assertIn("-domain admin.test,original.test,console.test\n", self.unit.read_text())
        self.install(self.managed, ["-port", "09001"])
        self.assertIn("-listen :9001\n", self.unit.read_text())
        self.assertNotIn("-domain", self.unit.read_text())
        self.install(self.managed, ["-admin", "admin.test"], ok=False)
        self.install(self.managed, ["-domain", "admin.test,new.test,original.test"])
        self.assertIn("-domain admin.test,new.test,original.test\n", self.unit.read_text())
        self.assertNotIn("-listen", self.unit.read_text())

    def test_panel_invalid_addresses(self):
        self.panel_files()
        invalid = ["", "127.0.0.1", "hello", "a.localhost", "https://a.test", "a.test:443",
                   "a.test/path", "a..test", "a.test,", "-a.test", "a.test,A.TEST",
                   "a.test\nAnother=bad", "a.test,,b.test", "a" * 64 + ".test",
                   ",".join(f"{i}.test" for i in range(9))]
        for value in invalid:
            with self.subTest(domain=value):
                self.install(self.panel, ["-domain", value], ok=False)
        self.assertFalse(self.unit.exists())
        self.install(self.panel, ["-domain", "original.test"])
        original = self.unit.read_bytes()
        self.calls.write_text("")
        for args in (["-admin", "a.test,b.test"], ["-domain", "a.test,"], ["-port", "0"],
                     ["-port", "65536"], ["-port", "bad"], ["-port", "443", "-domain", "a.test"]):
            self.install(self.managed, args, ok=False)
        self.assertEqual(self.unit.read_bytes(), original)
        self.assertFalse(self.calls.read_text())

    def test_panel_address_refuses_ambiguous_units(self):
        self.panel_files()
        self.install(self.panel, ["-port", "8080"])
        original = self.unit.read_text()
        args = ["-domain", "admin.test,nodes.test"]
        self.calls.write_text("")
        self.install(self.managed, args, ok=False, DROP_IN="/custom.conf")
        config = self.managed.parent / "config.yml"
        config.touch()
        self.install(self.managed, args, ok=False)
        config.unlink()
        for replacement in ("-listen 127.0.0.1:8080", "-listen :8080 -domain old.test",
                            "-listen :8080 -c custom.yml", "-listen :8080 -tls-cert cert.pem",
                            "-listen :8080\nExecStart=/bin/false", "-listen :8080 --config=path",
                            "-listen :8080 -db \"secret value\""):
            with self.subTest(custom=replacement):
                custom = original.replace("-listen :8080", replacement)
                self.unit.write_text(custom)
                self.install(self.managed, args, ok=False)
                self.assertEqual(self.unit.read_text(), custom)
        self.assertNotIn("restart", self.calls.read_text())
        self.assertNotIn("daemon-reload", self.calls.read_text())

    def test_panel_address_failure_rolls_back(self):
        self.panel_files()
        self.install(self.panel, ["-domain", "admin.test,nodes.test"])
        # A permitted extra option must survive a successful change as well as a rollback.
        original = self.unit.read_text().replace("-domain ", "-allow-register -domain ")
        self.unit.write_text(original)
        self.calls.write_text("")
        out = self.install(self.managed, ["-admin", "fail.test"], ok=False, FAIL_ADDRESS="fail.test")
        self.assertIn("已恢复原服务配置", out)
        self.assertEqual(self.unit.read_text(), original)
        self.assertEqual(self.calls.read_text().count("restart fwdpanel"), 2)
        self.install(self.managed, ["-admin", "next.test"])
        self.assertEqual(self.unit.read_text(), original.replace("admin.test,nodes.test", "next.test,nodes.test,admin.test"))
        self.assertFalse(self.urls.read_text())

    def test_panel_offline_and_update(self):
        panel = self.panel.parent / "panel"
        panel.write_bytes(elf("old"))
        self.install(self.panel, ["-port", "8080"], NO_DOWNLOAD="1", ok=False)
        checksums(panel.parent, "install.sh", "panel")
        self.install(self.panel, ["-port", "8080"], NO_DOWNLOAD="1")
        installed = self.base / "opt/fwdpanel/panel"
        unit = self.base / "etc/systemd/system/fwdpanel.service"
        unit.write_text(unit.read_text() + "# custom\n")
        panel.write_bytes(elf("new"))
        self.install(self.panel, [], ok=False)
        checksums(panel.parent, "install.sh", "panel")
        self.install(self.panel, [], ok=False, FAIL_START="1")
        self.assertEqual(installed.read_bytes(), elf("old"))
        self.assertIn("restart fwdpanel", self.calls.read_text())
        self.assertIn("# custom", unit.read_text())
        self.assertEqual(self.urls.read_text(), "")
        pkg = self.server / "fwdpanel_linux_amd64.tar.gz"
        with tarfile.open(pkg, "w:gz") as tar:
            tar.add(panel, "fwdpanel/panel")
        panel.unlink()
        self.install(self.panel, [], ok=False, NO_DOWNLOAD="1")
        self.assertEqual(self.urls.read_text(), "")
        self.install(self.panel, [], ok=False, PANEL_PACKAGE_SHA256="0" * 64)
        self.assertEqual(installed.read_bytes(), elf("old"))
        checksums(self.server, pkg.name, manifest="sha256sums.txt")
        self.install(self.panel, [], INSTALL_PROXY=PROXY, EXPECT_PROXY=PROXY,
                     PANEL_MIRRORS="https://fast.invalid/release")
        self.assertIn("fast.invalid/release/", self.urls.read_text())
        self.assertEqual(installed.read_bytes(), elf("new"))
        self.assertIn("# custom", unit.read_text())


if __name__ == "__main__":
    unittest.main(verbosity=2)
