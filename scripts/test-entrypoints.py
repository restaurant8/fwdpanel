#!/usr/bin/env python3
"""Verify the copyable GitHub block and Linux bundle using isolated fake tools."""
import hashlib
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
DIGEST = lambda data: hashlib.sha256(data).hexdigest()


class EntryPoints(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="release with spaces ")
        self.addCleanup(temp.cleanup)
        self.work = Path(temp.name)
        self.bin = self.work / "bin"
        self.release = self.work / "release"
        self.bin.mkdir()
        self.release.mkdir()
        self.env = dict(PATH=str(self.bin), HERE=str(self.work), TMPDIR=str(self.work),
                        CURL_CA_BUNDLE=str(self.work / "install.sh"), OSTYPE="linux-gnu")
        for exe in ["bash", "mktemp", "sha256sum", "cp", "rm", "tar", "gzip"]:
            (self.bin / exe).symlink_to(shutil.which(exe))
        self.stub("systemctl", '[[ $* == "show --property=Version" ]]')
        self.stub("uname", 'echo "${TEST_ARCH:-arm64}"')
        shutil.copyfile(ROOT / "install.sh", self.work / "install.sh")
        self.installer = self.release / "install.sh"
        self.installer.write_text('set -eu\nprintf "%s" "$REPO/$VERSION/$PANEL_PACKAGE_SHA256" > "$HERE/installed"\n')
        self.sums = self.release / "SHA256SUMS"
        self.sums.write_text(DIGEST(self.installer.read_bytes()) + "  install.sh\n" +
                             "a"*64 + "  fwdpanel_linux_arm64.tar.gz\n" +
                             "b"*64 + "  fwdpanel_linux_amd64.tar.gz\n")
        cmd = subprocess.check_output(["node", ROOT / "scripts/release-install.mjs", "owner/project", "v1.2.3"],
                                      cwd=self.work, text=True)
        self.command = cmd.replace("$EUID == 0", "0 == 0").replace("$OSTYPE == linux*", "1 == 1")
        self.stub("curl-template", r'''
[[ ${!#} == https://github.com/owner/project/releases/download/v1.2.3/install.sh ]] || exit 2
[[ $* != *secret* && -z ${INSTALL_PROXY:-} ]] || exit 3
[[ -z ${EXPECT_PROXY:-} || $https_proxy == "$EXPECT_PROXY" ]] || exit 4
while [[ $1 != -o ]]; do shift; done
cp "$HERE/release/install.sh" "$2"
''')
        manager = r'''
echo "$*" >> "$HERE/calls"
[[ -z ${EXPECT_PROXY:-} || $https_proxy == "$EXPECT_PROXY" ]] || exit 5
echo "${https_proxy:-}" >&2
[[ -z ${FAIL_MANAGER:-} ]] || exit 6
if [[ $1 == install ]]; then cp "$HERE/bin/curl-template" "$HERE/bin/curl"; fi
'''
        self.stub("apt-get", manager)

    def stub(self, name, body):
        f = self.bin / name
        f.write_text("#!/bin/bash\nset -e\n" + body + "\n")
        f.chmod(0o700)

    def run_command(self, ok=True, command=None, **extra):
        result = subprocess.run(["bash", "-c", command or self.command], cwd=self.work,
                                env={**self.env, **extra}, text=True, capture_output=True, timeout=12)
        self.assertEqual(result.returncode == 0, ok, result.stdout + result.stderr)
        self.assertNotIn("secret", result.stdout + result.stderr)
        if not ok:
            self.assertFalse((self.work / "installed").exists())

    def test_first_fetch_with_proxy_and_pinned_artifacts(self):
        proxy = "socks5h://user:secret@local.test:1080"
        self.run_command(INSTALL_PROXY=proxy, EXPECT_PROXY=proxy)
        self.assertEqual((self.work / "calls").read_text().splitlines(),
                         ["update", "install -y --no-install-recommends --no-remove curl"])
        self.assertEqual((self.work / "installed").read_text(), "owner/project/v1.2.3/"+"a"*64)
        self.run_command(TEST_ARCH="x86_64")
        self.assertEqual((self.work / "installed").read_text(), "owner/project/v1.2.3/"+"b"*64)
        self.assertEqual(len((self.work / "calls").read_text().splitlines()), 2)

    def test_no_implicit_download_on_failure_or_opt_out(self):
        self.run_command(False, AUTO_INSTALL_DEPS="0")
        self.run_command(False, NO_DOWNLOAD="1")
        self.assertFalse((self.work / "calls").exists())
        self.run_command(False, FAIL_MANAGER="1")
        self.assertEqual((self.work / "calls").read_text(), "update\n")

    def test_dnf_yum_and_tamper_rejection(self):
        (self.bin / "apt-get").rename(self.bin / "dnf")
        self.installer.write_text('echo tampered > "$HERE/installed"')
        self.run_command(False)
        (self.bin / "dnf").rename(self.bin / "yum")
        (self.bin / "curl").unlink()
        self.run_command(False)
        self.assertEqual((self.work / "calls").read_text().splitlines(),
                         ["install -y --setopt=install_weak_deps=False curl", "install -y curl"])

    def test_offline_bundle_routes_by_arch_and_forwards_args(self):
        cmd = 'bash install.sh -port 9000'
        self.run_command(False, command=cmd)
        package = self.work / "pkg"
        package.mkdir()
        (package / "install.sh").write_text('[[ $NO_DOWNLOAD == 1 && "$*" == "-port 9000" ]] && echo yes > "$HERE/installed"')
        (package / "panel").write_text("stub")
        (package / "SHA256SUMS").write_text("".join(DIGEST((package / f).read_bytes())+"  "+f+"\n"
                                                         for f in ["install.sh", "panel"]))
        archive = self.release / "fwdpanel_linux_arm64.tar.gz"
        with tarfile.open(archive, "w:gz", format=tarfile.GNU_FORMAT) as tar:
            tar.add(package, "fwdpanel")
        self.sums.write_text(DIGEST(archive.read_bytes())+"  "+archive.name+"\n")
        self.run_command(command=cmd)
        (self.work / "installed").unlink()
        archive.write_text("tampered")
        self.run_command(False, command=cmd)
        self.assertFalse((self.work / "calls").exists())


if __name__ == "__main__":
    unittest.main()
