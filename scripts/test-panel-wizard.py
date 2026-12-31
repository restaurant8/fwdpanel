#!/usr/bin/env python3
"""Exercise the standalone panel wizard in a temporary filesystem and PTY."""
from pathlib import Path
import runpy
import tarfile
import unittest


fixture = runpy.run_path(str(Path(__file__).with_name("test-installers.py")))
checksums = fixture["checksums"]
PORT = [("请选择", "3"), ("访问方式", ""), ("请输入面板端口", "8081")]
DOMAIN = [("请选择", "3"), ("访问方式", "1"), ("请输入域名", "Admin.TEST,Nodes.TEST")]
SQLITE = [("数据库模式", ""), ("允许用户自行注册", "")]
PG = "postgres://app:db-secret@db.test:5432/app?sslmode=verify-full"
MYSQL = "mysql://app:db-secret@tcp(db.test:3306)/app?charset=utf8mb4&parseTime=true"
PROXY = fixture["PROXY"]


class Wizard(unittest.TestCase):
    def setUp(self):
        case = self.case = fixture["Installers"]()
        case.setUp()
        self.addCleanup(case.doCleanups)
        case.panel_files()
        self.home = case.managed.parent
        self.data = self.home / "data"
        self.config = self.data / "database.yml"
        self.panel = case.panel
        self.panel.write_text(case.panel.read_text().replace("</dev/tty", ""))
        # Only the transfer helper may inherit an installation proxy. The admin
        # password and DSN should never reach package or service managers.
        command = case.base / "bin/systemctl"
        command.write_text(command.read_text().replace("#!/bin/bash\n", r'''#!/bin/bash
[[ -z ${NEW_ADMIN_PASSWORD+x} && -z ${PANEL_ADMIN_PASSWORD+x} && -z ${REPLY+x} &&
   -z ${DB_DSN+x} && -z ${INSTALL_PROXY+x} ]] || exit 59
'''))

    def run_wizard(self, replies, *, online=False, ok=True, **options):
        if not online:
            options["NO_DOWNLOAD"] = "1"
            checksums(self.panel.parent, "install.sh", "panel")
        log = self.case.guided(self.panel, replies, ok=ok, **options)
        self.assertNotIn("secret", log + self.case.calls.read_text() + self.case.urls.read_text())
        self.assertFalse(list((self.case.base / "opt").glob(".fwdpanel.*")))
        for path in (self.case.unit, self.home / "panel", self.case.managed):
            if path.is_file():
                self.assertNotIn(b"secret", path.read_bytes())
        return log

    def test_quick_profiles(self):
        self.run_wizard([("请选择", "4"), ("访问方式", "2"), ("请输入面板端口", "8081"), ("确认安装", "")])
        self.assertIn("-initial-profile=multi", self.case.unit.read_text())
        self.case.install(self.case.managed, ["-port", "8082"])
        self.assertIn("-initial-profile=multi", self.case.unit.read_text())

    def test_default_sqlite(self):
        log = self.run_wizard(PORT + SQLITE + [("设置 admin 密码", "", True), ("确认安装", "")])
        self.assertIn("离线安装", log)
        self.assertNotIn("安装代理链接", log)
        self.assertIn("-listen :8081 -allow-register=false", self.case.unit.read_text())
        self.assertFalse(self.config.exists())
        self.assertFalse(self.case.urls.read_text())
        self.case.install(self.case.managed, ["-domain", "go.test"])
        self.assertIn("-domain go.test -allow-register=false", self.case.unit.read_text())

    def test_hidden_password(self):
        # The test package only has an ELF header. Mock its one-shot database
        # command and check that secrets go to that command by environment only.
        init = self.case.base / "bin/init-admin"
        init.write_text(r'''#!/bin/bash
[[ $MIGRATE == 1 && $ADMIN == admin && $PANEL_ADMIN_PASSWORD == 'admin-secret $(touch injected)' &&
   $# == 2 && $1 == -db && $2 == "$HERE/opt/fwdpanel/data/panel.db" ]] || exit 1
printf initialized > "$2"
''')
        init.chmod(0o700)
        self.panel.write_text(self.panel.read_text().replace(
            '"$TMP/panel" -db "$DIR/data/panel.db"', '"$HERE/bin/init-admin" -db "$DIR/data/panel.db"'))
        password = "admin-secret $(touch injected)"
        log = self.run_wizard(DOMAIN + [("数据库模式", "1"), ("允许用户自行注册", "y"),
                                        ("设置 admin 密码", password, True), ("再次输入", password, True),
                                        ("确认安装", "y")])
        self.assertIn("密码未写入文件", log)
        self.assertIn("-domain admin.test,nodes.test -allow-register=true", self.case.unit.read_text())
        self.assertFalse((self.home / "injected").exists())
        self.assertFalse((self.data / "admin-password.txt").exists())
        self.assertEqual((self.data / "panel.db").read_text(), "initialized")
        original = self.case.unit.read_bytes()
        self.case.install(self.panel, [])
        self.assertEqual(self.case.unit.read_bytes(), original)

    def test_retry_address(self):
        log = self.run_wizard(DOMAIN[:2] + [("请输入域名", "https://bad.example.com"),
                                           ("请输入域名", "q")])
        self.assertIn("已取消", log)
        self.assertFalse(self.case.unit.exists())
        log = self.run_wizard(PORT[:2] + [("请输入面板端口", "65536"), PORT[-1]] + SQLITE +
                              [("设置 admin 密码", "", True), ("确认安装", "")])
        self.assertIn("请重新输入", log)
        self.assertIn("-listen :8081", self.case.unit.read_text())

    def test_invalid_and_cancel(self):
        for replies in [
            SQLITE + [("设置 admin 密码", "短", True)],
            SQLITE + [("设置 admin 密码", "长" * 25, True)],
            SQLITE + [("设置 admin 密码", "some-secret", True), ("再次输入", "other-secret", True)],
            [("数据库模式", "4"), ("请粘贴完整连接串", MYSQL, True)],
            [("数据库模式", "3"), ("请粘贴完整连接串", PG, True)],
            [("数据库模式", "4"), ("请粘贴完整连接串", PG, True), ("本机实例 ID", "../bad")],
        ]:
            self.run_wizard(PORT + replies, ok=False)
        log = self.run_wizard(PORT + [("数据库模式", "2"), ("请粘贴完整连接串", PG, True),
                                      ("允许用户自行注册", ""), ("确认连接并安装", "")])
        self.assertIn("已取消", log)
        self.assertFalse(self.home.exists())
        self.assertFalse(self.case.unit.exists())
        self.assertFalse(self.case.calls.read_text())

    def test_postgres_ha(self):
        dsn = "postgres://host=db1,db2 dbname=app user=app password='db-secret#1' sslmode=verify-full"
        log = self.run_wizard(DOMAIN + [("数据库模式", "4"), ("请粘贴完整连接串", dsn, True),
                                        ("本机实例 ID", "panel-A"), ("允许用户自行注册", "n"),
                                        ("确认连接并安装", "y")])
        self.assertIn("逐台操作", log)
        self.assertIn("/readyz 返回 200", log)
        self.assertIn("备用面板持续返回 503", log)
        self.assertIn("password=''db-secret#1''", self.config.read_text())
        self.assertIn("ha-id: 'panel-A'", self.config.read_text())
        self.assertEqual(self.config.stat().st_mode & 0o777, 0o600)
        self.assertEqual(self.data.stat().st_mode & 0o777, 0o700)
        unit = self.case.unit.read_text()
        self.assertIn(f"-config {self.config}", unit)
        self.assertNotIn("-db ", unit)
        self.assertIn(f"WorkingDirectory={self.data}", unit)
        original = self.config.read_bytes()
        self.case.install(self.case.managed, ["-admin", "console.test"])
        self.assertEqual(self.case.unit.read_text(), unit.replace("admin.test,nodes.test",
                                                                   "console.test,nodes.test,admin.test"))
        self.case.install(self.panel, ["-port", "8443"])
        self.assertIn("-listen :8443 -allow-register=false", self.case.unit.read_text())
        self.case.install(self.panel, [], FAIL_START="1", ok=False)
        self.assertEqual(self.config.read_bytes(), original)

    def test_mysql_and_pg_rollback(self):
        self.run_wizard(PORT + [("数据库模式", "2"), ("请粘贴完整连接串", PG, True),
                                ("允许用户自行注册", ""), ("确认连接并安装", "Y")],
                        FAIL_START="1", ok=False)
        self.assertFalse(self.config.exists())
        self.assertFalse(self.case.unit.exists())
        tcp = self.case.base / "proc/net/tcp"
        tcp.parent.mkdir()
        tcp.write_text("0: 00000000:1F91 00000000:0000 0A 0 0 0 0 0 100\n")
        self.run_wizard(PORT + [("数据库模式", "3"), ("请粘贴完整连接串", MYSQL, True),
                                ("允许用户自行注册", ""), ("确认连接并安装", "y")])
        self.assertIn(MYSQL, self.config.read_text())
        self.assertNotIn("ha-id:", self.config.read_text())
        self.assertIn(f"-config {self.config}", self.case.unit.read_text())

    def test_existing_data(self):
        self.data.mkdir(parents=True)
        old = self.data / "panel.db"
        old.write_text("keep")
        self.run_wizard(PORT + [("数据库模式", "2")], ok=False)
        log = self.run_wizard(PORT + SQLITE + [("确认安装", "y")])
        self.assertNotIn("设置 admin 密码", log)
        self.assertEqual(old.read_text(), "keep")

    def test_online_proxy(self):
        package = self.case.server / "fwdpanel_linux_amd64.tar.gz"
        panel = self.panel.parent / "panel"
        with tarfile.open(package, "w:gz") as archive:
            archive.add(panel, "fwdpanel/panel")
        panel.unlink()
        checksums(self.case.server, package.name, manifest="sha256sums.txt")
        start = PORT + SQLITE + [("设置 admin 密码", "", True)]
        self.run_wizard(start + [("安装代理链接", "ss://proxy-secret", True), ("确认安装", "y")],
                        online=True, ok=False)
        self.assertFalse(self.case.urls.read_text())
        self.run_wizard(start + [("安装代理链接", PROXY, True), ("确认安装", "y")],
                        online=True, EXPECT_PROXY=PROXY, NO_PROXY="*", no_proxy="*")
        self.assertIn("sha256sums.txt", self.case.urls.read_text())
        self.assertIn(package.name, self.case.urls.read_text())


if __name__ == "__main__":
    unittest.main(verbosity=2)
