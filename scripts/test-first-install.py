#!/usr/bin/env python3
"""Disposable offline Linux exercise of installer, HTTPS names and live node migration.

Run after scripts/build.sh. Requires a locally cached node:22-bookworm image.
The host only supplies read-only fixtures. No real systemd, DNS or ACME operations.
"""
import base64
import contextlib
import http.client
import http.server
import json
import os
from pathlib import Path
import platform
import secrets
import select
import shlex
import shutil
import signal
import socket
import socketserver
import ssl
import subprocess
import sys
import tempfile
import threading
import time

NAMES = ["admin.test", "nodes.test", "console.test", "next.test", "other.test", "spare.test", "reserve.test"]
ROOT = Path("/opt/fwdpanel")
LOCAL = "127.0.0.1"


def container():
    src = Path(__file__).resolve().parents[1]
    with tempfile.TemporaryDirectory() as tmp:
        shutil.copyfile(__file__, Path(tmp) / "exercise.py")
        shutil.copyfile(src / "frontend/src/nodeInstall.ts", Path(tmp) / "install.mts")
        shutil.copyfile(src / "frontend/src/downloadBootstrap.mjs", Path(tmp) / "downloadBootstrap.mjs")
        shutil.copyfile(src / "install.sh", Path(tmp) / "install.sh")
        cmd = ["docker", "run", "--init", "--pull=never", "--rm", "--network", "none",
               "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only",
               "--tmpfs", "/tmp:rw,exec", "--tmpfs", "/opt:rw,exec", "--tmpfs", "/etc/systemd/system:rw",
               "-v", f"{tmp}:/qa:ro", "-v", f"{src / 'release'}:/packages:ro"]
        for name in NAMES:
            cmd += ["--add-host", name + ":" + LOCAL]
        subprocess.run(cmd + ["node:22-bookworm", "python3", "-u", "/qa/exercise.py", "inside"],
                       timeout=420, check=True)


def assert_container():
    # Some Docker kernels expose inactive tunnel interfaces under --network none.
    if not (Path("/.dockerenv").exists() and Path(__file__).resolve() == Path("/qa/exercise.py")):
        raise RuntimeError("requires the isolated test container")
    up = {name for _, name in socket.if_nameindex()
          if int(Path(f"/sys/class/net/{name}/flags").read_text(), 16) & 1}
    tmpfs = {f[1] for line in Path("/proc/mounts").read_text().splitlines()
             if (f := line.split())[2] == "tmpfs"}
    if up != {"lo"} or not {"/opt", "/tmp", "/etc/systemd/system"} <= tmpfs:
        raise RuntimeError("requires the isolated test container")


def unit(command, *args):
    # Start the actual binary named by the generated systemd unit. The fixture
    # simulates only the service operations used by the two project installers.
    if command == "daemon-reload" or (command == "show" and "--property=Version" in args):
        return 0
    name = args[-1].removesuffix(".service")
    assert name in ("fwdpanel", "edge", "exit")
    conf = Path("/etc/systemd/system") / (name + ".service")
    pidfile = Path("/tmp") / (name + ".pid")
    if command == "cat":
        return int(not conf.exists())
    if command == "show":
        if "--property=FragmentPath" in args:
            print(conf)
        if "--property=MainPID" in args and pidfile.exists():
            print(pidfile.read_text().strip())
        return 0
    if command in ("is-enabled", "disable"):
        return 0
    if pidfile.exists():
        pid = int(pidfile.read_text())
        active = Path(f"/proc/{pid}").exists()
        if command == "is-active":
            return int(not active)
        if active and command in ("stop", "restart"):
            os.kill(pid, signal.SIGTERM)
            for _ in range(100):
                if not Path(f"/proc/{pid}").exists():
                    break
                time.sleep(.03)
    if command == "stop":
        return 0
    if command == "enable" and "--now" not in args:
        return 0
    assert command in ("restart", "enable", "start")
    fields = dict(line.split("=", 1) for line in conf.read_text().splitlines() if "=" in line)
    child_env = dict(HOME="/tmp", PATH=os.environ["PATH"], SSL_CERT_FILE="/tmp/cert.pem",
                     NO_PUBLIC_IP="1", LOCAL_DEMO="1", BIND_INBOUND=LOCAL, DISABLE_EXECUTE="1")
    with open(f"/tmp/{name}.log", "ab") as log:
        child = subprocess.Popen(shlex.split(fields["ExecStart"]), cwd=fields["WorkingDirectory"],
                                 env=child_env, stdin=subprocess.DEVNULL, stdout=log, stderr=log,
                                 start_new_session=True)
    pidfile.write_text(str(child.pid))
    return 0


def prepare():
    os.chdir("/tmp")
    os.umask(0o077)
    for key in list(os.environ):
        if key.lower().endswith("_proxy"):
            del os.environ[key]
    os.environ.update(PATH="/tmp:" + os.environ["PATH"], SSL_CERT_FILE="/tmp/cert.pem",
                      CURL_CA_BUNDLE="/tmp/cert.pem", NO_PUBLIC_IP="1")
    Path("systemctl").write_text('#!/bin/sh\nexec python3 /qa/exercise.py unit "$@"\n')
    Path("systemctl").chmod(0o700)
    # Populate Go autocert's local cache with per-name test material. The
    # container has no external interface and makes no real issuance requests.
    subprocess.run(["openssl", "ecparam", "-name", "prime256v1", "-genkey", "-noout",
                    "-out", "key.pem"], check=True)
    subprocess.run(["openssl", "req", "-new", "-x509", "-key", "key.pem", "-days", "100",
                    "-subj", "/CN=admin.test", "-addext", "subjectAltName=" + ",".join("DNS:" + d for d in NAMES),
                    "-out", "cert.pem"], check=True)
    certs = ROOT / "data/certs"
    certs.mkdir(parents=True)
    for name in NAMES:
        (certs / name).write_bytes(Path("key.pem").read_bytes() + Path("cert.pem").read_bytes())
    arch = {"aarch64": "arm64", "x86_64": "amd64"}[platform.machine()]
    subprocess.run(["sha256sum", "-c", "SHA256SUMS"], cwd="/packages", check=True, stdout=subprocess.DEVNULL)
    shutil.copyfile("/qa/install.sh", "install.sh")
    Path("release").symlink_to("/packages")
    wizard = subprocess.run(["script", "-qec", "bash install.sh", "/dev/null"],
                            input=b"1\nadmin.test,nodes.test\ny\n", timeout=24, capture_output=True)
    assert wizard.returncode == 0 and b"admin-password.txt" in wizard.stdout, "guided first install"
    assert b"-domain admin.test,nodes.test" in Path("/etc/systemd/system/fwdpanel.service").read_bytes()
    return arch


class LocalProxy(http.server.BaseHTTPRequestHandler):
    """In-container HTTPS fixture, restricted to the loopback test panel."""
    def log_message(self, *args):
        pass

    def do_CONNECT(self):
        host, _, port = self.path.rpartition(":")
        if host not in NAMES or self.headers.get("Proxy-Authorization") != self.server.auth:
            return self.send_error(407)
        self.server.seen.append(host)
        try:
            upstream = socket.create_connection((LOCAL, int(port)), timeout=3)
        except OSError:
            return self.send_error(502)
        with upstream, contextlib.suppress(OSError):
            self.send_response_only(200)
            self.end_headers()
            upstream.settimeout(None)
            pair = {upstream: self.connection, self.connection: upstream}
            while True:
                ready, _, _ = select.select(list(pair), [], [], 90)
                if not ready:
                    return
                for sock in ready:
                    data = sock.recv(65536)
                    if not data:
                        return
                    pair[sock].sendall(data)


def test_proxy():
    server = http.server.ThreadingHTTPServer((LOCAL, 0), LocalProxy)
    server.seen = []
    password = secrets.token_hex(12)
    server.auth = "Basic " + base64.b64encode(("test:" + password + "'&").encode()).decode()
    server.url = f"http://test:{password}%27%26@{LOCAL}:{server.server_port}"
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server


def wait(label, check, timeout=38):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            if check():
                return
        except (OSError, http.client.HTTPException):
            pass
        time.sleep(.25)
    raise AssertionError("timeout: " + label)


def request(host, path, data=None, method=None, token="", want=200):
    with contextlib.closing(http.client.HTTPSConnection(host, timeout=4)) as c:
        headers = {"Content-Type": "application/json"}
        if token:
            headers["Authorization"] = "Bearer " + token
        c.request(method or ("GET" if data is None else "POST"), "/api/v1/" + path,
                  json.dumps(data).encode() if data is not None else None, headers)
        response = c.getresponse()
        if response.status != want:
            raise AssertionError(f"{path} returned {response.status}")
        return json.load(response)


class Echo(socketserver.BaseRequestHandler):
    def handle(self):
        with contextlib.suppress(OSError):
            while data := self.request.recv(4096):
                self.request.sendall(data)


class Other(http.server.BaseHTTPRequestHandler):
    probes = []

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        Other.probes.append((self.path, "Authorization" in self.headers, sorted(body)))
        self.send_response(200)
        self.end_headers()
        self.wfile.write(json.dumps({"proof": "0" * 64}).encode())

    def log_message(self, *_):
        pass


class NoControl(http.server.BaseHTTPRequestHandler):
    """Reverse proxy with working HTTPS sync and a broken WebSocket route."""
    attempts = []

    def do_POST(self):
        data = self.rfile.read(int(self.headers["Content-Length"]))
        try:
            with contextlib.closing(http.client.HTTPSConnection("other.test", timeout=3)) as upstream:
                upstream.request("POST", self.path, data, dict(self.headers))
                resp = upstream.getresponse()
                status, body = resp.status, resp.read()
        except (OSError, http.client.HTTPException):
            # The drill deliberately stops the upstream and all its aliases.
            status, body = 502, b"{}"
        with contextlib.suppress(OSError):
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(body)

    def do_GET(self):
        self.attempts.append((self.path, "X-Node-Check-UID" in self.headers, "X-Node-UID" in self.headers))
        self.send_response(403)
        self.end_headers()

    def log_message(self, *_):
        pass


def exercise():
    arch = prepare()
    admin = "admin.test"
    old, new = "https://nodes.test", "https://next.test"
    auth = ""

    def api(path, data=None, method=None):
        return request(admin, path, data, method, auth)

    def change(flag, addr):
        subprocess.run(["bash", str(ROOT / "manage.sh"), flag, addr], check=True, stdout=subprocess.DEVNULL, timeout=18)

    def status():
        return api("admin/node_address")

    def migrate(url, ids):
        policy = status()["policy"]
        return api("admin/node_address", dict(url=url, nodes=ids, revision=policy["revision"]), "PUT")

    def connected(urls):
        rows = status()["devices"]
        return len(rows) == len(urls) and all(d["online"] and d["connected"] and d["url"] == urls[d["id"]] for d in rows)

    wait("first HTTPS request", lambda: api("site")["node_base_url"] == old)
    password_file = ROOT / "data/admin-password.txt"
    assert password_file.stat().st_mode & 0o777 == 0o600
    first = password_file.read_text().strip()
    auth = api("auth/login", dict(username="admin", password=first))["token"]
    password = secrets.token_hex(16)
    api("user/password", dict(old=first, new=password))
    password_file.unlink()
    auth = api("auth/login", dict(username="admin", password=password))["token"]
    assert api("user/me")["admin"]
    print("PASS interactive domain setup, initial password 0600, HTTPS login and password change")
    ing = api("admin/groups", dict(name="edge", type="in", ratio=1, direct_policy=1))
    out = api("admin/groups", dict(name="exit", type="out", ratio=1, tunnel_proto="tls_simple"))
    echo = socketserver.ThreadingTCPServer((LOCAL, 0), Echo)
    echo.daemon_threads = True
    threading.Thread(target=echo.serve_forever, daemon=True).start()
    def reply_udp(pair, client, _):
        data, sock = pair
        sock.sendto(data, client)
    udp = socketserver.UDPServer(echo.server_address, reply_udp)
    threading.Thread(target=udp.serve_forever, daemon=True).start()
    api("rules", dict(name="trial", in_group_id=ing["id"], out_group_id=out["id"],
                      listen_port=18550, targets=LOCAL + ":" + str(echo.server_address[1])))
    site = api("site")
    with contextlib.closing(http.client.HTTPSConnection(admin, timeout=5)) as c:
        c.request("GET", "/download/SHA256SUMS")
        sums = c.getresponse().read().decode()
        c.request("GET", "/download/nodeclient_linux_" + arch + ".tar.gz")
        Path("nodeclient_linux_" + arch + ".tar.gz").write_bytes(c.getresponse().read())
    # Use the same command generator as the UI. Never put a group token in
    # the host test output or docker command line.
    download, control = test_proxy(), test_proxy()
    for name, group in (("exit", out), ("edge", ing)):
        spec = dict(group=group, site=site, sums=sums, arch="linux_" + arch if name == "exit" else None)
        spec["proxy"] = dict(installProxy=True, installProxyURL=download.url, communication="preset",
                             communicationURL=control.url) if name == "edge" else {}
        js = """import {nodeInstallCommand,installDefaults,parseManifest} from '/qa/install.mts'
import {readFileSync} from 'node:fs'
const {group,site,sums,arch,proxy}=JSON.parse(readFileSync(0,'utf8'))
console.log(nodeInstallCommand(group,site.node_base_url,false,false,parseManifest(sums),{...installDefaults(site),arch,checkPanel:true,...proxy}))"""
        cmd = subprocess.run(["node", "--experimental-strip-types", "--input-type=module", "-e", js],
                             input=json.dumps(spec), text=True, check=True, stdout=subprocess.PIPE).stdout
        assert old in cmd and "admin.test" not in cmd
        result = subprocess.run(["bash"], input=cmd, text=True, timeout=30, capture_output=True,
                                env=dict(os.environ, S=name, TERMINAL="0"))
        if result.returncode:
            raise AssertionError(f"{name} installer failed with code {result.returncode}")
        if name == "edge":
            assert "面板连通性检查通过" in result.stdout
            env = Path("/opt/edge/env.sh")
            assert env.stat().st_mode & 0o777 == 0o600
            assert control.url in env.read_text() and download.url not in env.read_text()
            assert not any(proxy.url in cmd + result.stdout + result.stderr for proxy in (download, control))
            assert download.seen.count("nodes.test") >= 2 and "nodes.test" in control.seen
            download.shutdown()
            download.server_close()
            print("PASS distinct authenticated download and control proxies, only control persisted with 0600")
    dev = {r["group_id"]: r["id"] for r in status()["devices"]}
    edge, exit_id = dev[ing["id"]], dev[out["id"]]
    wait("both original addresses", lambda: connected({edge: old, exit_id: old}))

    def exchange(sock):
        data = secrets.token_bytes(128)
        sock.sendall(data)
        return sock.recv(len(data), socket.MSG_WAITALL) == data

    def roundtrip():
        with socket.create_connection((LOCAL, 18550), 2) as sock:
            return exchange(sock)

    wait("TLS tunnel", roundtrip)
    print("PASS site-based online install and offline package install, both WSS, TLS echo")
    stream = socket.create_connection((LOCAL, 18550), 4)
    assert exchange(stream)
    change("-admin", "console.test")
    admin = "console.test"
    assert api("site")["node_base_url"] == old
    assert api("user/me")["admin"]
    assert exchange(stream)
    wait("unchanged communication domain", lambda: connected({edge: old, exit_id: old}))
    print("PASS management rename retained node domain, database and open stream")

    wrong = http.server.ThreadingHTTPServer((LOCAL, 0), Other)
    cfg = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    cfg.load_cert_chain("cert.pem", "key.pem")
    wrong.socket = cfg.wrap_socket(wrong.socket, server_side=True)
    threading.Thread(target=wrong.serve_forever, daemon=True).start()
    migrate("https://other.test:" + str(wrong.server_port), [edge])
    wait("challenge sent", lambda: Other.probes)
    wait("wrong target refused", lambda: any(d["id"] == edge and d["status"] == "failed" for d in status()["devices"]))
    assert all(req == ("/api/v1/node/check-origin", False, ["challenge"]) for req in Other.probes)
    assert connected({edge: old, exit_id: old}) and exchange(stream) and roundtrip()
    print("PASS wrong server with trusted certificate received only a challenge, original route intact")
    migrate("", [])
    change("-domain", "console.test,nodes.test,next.test,other.test")
    wait("old addresses after restart", lambda: connected({edge: old, exit_id: old}))
    assert exchange(stream)
    blocked = http.server.ThreadingHTTPServer((LOCAL, 0), NoControl)
    blocked.socket = cfg.wrap_socket(blocked.socket, server_side=True)
    threading.Thread(target=blocked.serve_forever, daemon=True).start()
    migrate("https://other.test:" + str(blocked.server_port), [edge])
    wait("blocked WSS attempt", lambda: NoControl.attempts)
    wait("blocked WSS refused", lambda: any(d["id"] == edge and d["status"] == "failed" for d in status()["devices"]))
    assert all(req == ("/api/v1/node/ws", True, False) for req in NoControl.attempts)
    assert not Path("/opt/edge/node_id.panel").exists()
    assert connected({edge: old, exit_id: old}) and exchange(stream) and roundtrip()
    print("PASS reverse proxy allowing HTTPS but blocking WSS retained original connection")
    migrate(new, [edge])
    wait("first node only", lambda: connected({edge: new, exit_id: old}), 55)
    assert exchange(stream) and roundtrip()
    migrate(new, [edge, exit_id])
    wait("remaining node", lambda: connected({edge: new, exit_id: new}), 55)
    assert exchange(stream) and roundtrip()
    print("PASS one-node canary, remaining node, WSS and pre-existing TLS stream survived")
    change("-domain", "console.test,next.test")
    wait("after retiring the old name", lambda: connected({edge: new, exit_id: new}))
    assert exchange(stream)
    stream.close()
    try:
        request("nodes.test", "site")
    except (OSError, http.client.HTTPException):
        pass
    else:
        raise AssertionError("retired domain still served")
    subprocess.run(["systemctl", "stop", "fwdpanel"], check=True)
    for name in ("exit", "edge"):
        subprocess.run(["systemctl", "restart", name], check=True)
    wait("cold recovery after migration", roundtrip)
    subprocess.run(["systemctl", "start", "fwdpanel"], check=True)
    wait("both moved and reconnected", lambda: connected({edge: new, exit_id: new}))
    assert roundtrip()
    print("PASS obsolete hostname rejected, cold boot without panel, new address persisted after restart")

    # Keep previous migration assignments in place. Temporary failover must
    # not retrigger them, including after a panel restart with an empty hub.
    spare, reserve = "https://spare.test", "https://reserve.test"
    bad = "https://other.test:" + str(wrong.server_port)
    ws_blocked = "https://other.test:" + str(blocked.server_port)
    secondaries = [bad, ws_blocked, spare, reserve]
    def backups(urls):
        policy = status()["policy"]
        policy["backups"] = urls
        return api("admin/node_address", policy, "PUT")["policy"]["revision"]

    def prechecked():
        rows = status()["devices"]
        return len(rows) == 2 and all(
            r.get("backup", {}).get("revision") == revision and
            r["backup"].get("primary") == new and r["backup"].get("ready") == [spare, reserve] and
            r["backup"].get("failed") == [bad, ws_blocked] and not r["backup"].get("save_error")
            for r in rows)

    def both(address):
        return connected({edge: address, exit_id: address})

    change("-domain", "console.test,next.test,other.test,spare.test,reserve.test")
    wait("both ready for standby setup", lambda: both(new))
    Other.probes.clear()
    NoControl.attempts.clear()
    revision = backups(secondaries)
    wait("standby verification results", prechecked)
    assert both(new) and NoControl.attempts
    for name in ("exit", "edge"):
        cache = Path("/opt") / name / "node_id.fallback"
        assert cache.stat().st_mode & 0o777 == 0o600
        assert all(u.encode() not in cache.read_bytes() for u in secondaries)
    print("PASS backup origins pre-provisioned, wrong panel and blocked WSS excluded, local files 0600")
    stream = socket.create_connection((LOCAL, 18550), 4)
    packets = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    packets.settimeout(3)
    def udp_exchange():
        data = secrets.token_bytes(96)
        packets.sendto(data, (LOCAL, 18550))
        return packets.recv(4096) == data
    assert exchange(stream) and udp_exchange()
    for names, active in (("console.test,other.test,spare.test,reserve.test", spare),
                          ("console.test,other.test,reserve.test", reserve)):
        started = time.monotonic()
        change("-domain", names)
        wait("automatic switch to " + active, lambda: both(active), 50)
        assert exchange(stream) and roundtrip() and udp_exchange()
        print("PASS failover to", active, "with pre-existing TLS stream, fresh TCP and UDP in",
              round(time.monotonic()-started, 2), "s")
    assert Other.probes and all(p == ("/api/v1/node/check-backup", False, ["challenge"]) for p in Other.probes)
    assert all(p == ("/api/v1/node/ws", True, False) for p in NoControl.attempts)
    stream.close()
    packets.close()
    # Restart the nodes with both earlier origins still absent.
    subprocess.run(["systemctl", "stop", "fwdpanel"], check=True)
    for name in ("exit", "edge"):
        subprocess.run(["systemctl", "restart", name], check=True)
    wait("offline recovery while on standby", roundtrip)
    subprocess.run(["systemctl", "start", "fwdpanel"], check=True)
    wait("reconnect to persisted standby", lambda: both(reserve))
    assert roundtrip()
    print("PASS offline cold boot on second standby and reconnect after panel restart")
    stream = socket.create_connection((LOCAL, 18550), 4)
    change("-domain","console.test,next.test,other.test,spare.test,reserve.test")
    wait("still on standby during primary recovery",lambda: both(reserve), 16)
    assert exchange(stream)
    wait("stable automatic return",lambda: both(new), 99)
    assert exchange(stream) and roundtrip()
    stream.close()
    revision = backups([])
    wait("backup list cleared",lambda: all(not (Path("/opt") / s / "node_id.fallback").exists() for s in ("exit","edge")))
    assert both(new) and roundtrip()
    print("PASS stable automatic return, pre-existing TLS stream preserved and standby list revoked")

    # Simulate an operator repairing an isolated node after losing its old name.
    for name in ("exit", "edge"):
        assert (Path("/opt") / name / "node_id.panel").stat().st_mode & 0o777 == 0o600
    subprocess.run(["systemctl", "stop", "edge"], check=True)
    Path("/opt/edge/node_id.panel").rename("/opt/edge/backup.panel")
    with Path("/opt/edge/env.sh").open("a") as env:
        env.write("\nexport NODE_PANEL_URL='https://console.test'\n")
    subprocess.run(["systemctl", "start", "edge"], check=True)
    wait("manual address recovery", lambda: connected({edge: "https://console.test", exit_id: new}))
    assert any(d["id"] == edge and d["status"] == "manual" for d in status()["devices"])
    wait("manual address forwarding", roundtrip)
    print("PASS manual NODE_PANEL_URL override with original domain offline")


if __name__ == "__main__":
    if len(sys.argv) == 1:
        container()
    else:
        assert_container()
        if sys.argv[1] == "unit":
            sys.exit(unit(*sys.argv[2:]))
        if sys.argv[1] == "inside":
            exercise()
