#!/usr/bin/env python3
"""Offline PostgreSQL + two real HTTPS panels + two nodes forwarding TCP and UDP.

Run python3 scripts/test-ha.py after scripts/build.sh, or pass --bin DIR with
Linux panel and nodeclient executables. Requires cached postgres:16-alpine and
node:22-bookworm Docker images. No external DSN, DNS or host ports are used.
"""
import argparse
import contextlib
import http.client
import json
import math
import os
from pathlib import Path
import platform
import re
import secrets
import shutil
import signal
import socket
import socketserver
import ssl
import subprocess
import tempfile
import threading
import time

LOCAL = "127.0.0.1"
HOSTS = {"a": "primary.test:18443", "b": "standby.test:19443"}
ORIGINS = {name: "https://" + host for name, host in HOSTS.items()}
DB = "postgres://ha_test@127.0.0.1:5432/ha_test?sslmode=disable"
PORT = 18550
PAYLOAD = 128


def containers(binaries):
    with tempfile.TemporaryDirectory() as tmp, contextlib.ExitStack() as stack:
        work = Path(tmp)
        script = work / "exercise.py"
        shutil.copyfile(__file__, script)
        hosts = work / "hosts"
        hosts.write_text("127.0.0.1 localhost primary.test standby.test\n")
        if binaries:
            packages = work / "bin"
            packages.mkdir()
            for name in ("panel", "nodeclient"):
                shutil.copy2(binaries / name, packages / name)
        else:
            packages = Path(__file__).resolve().parents[1] / "release"

        # Keep exact container IDs so timeouts also clean up only our own fixtures.
        def stop(cidfile):
            if cidfile.exists():
                cid = cidfile.read_text().strip()
                if re.fullmatch("[a-f0-9]{64}", cid):
                    subprocess.run(["docker", "stop", "-t", "3", cid], timeout=15,
                                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

        base = ["docker", "run", "--rm", "--pull=never", "--security-opt", "no-new-privileges"]
        pg_id = work / "pg.cid"
        stack.callback(stop, pg_id)
        subprocess.run(base + ["--cidfile", pg_id, "-d", "--network", "none",
                               "--tmpfs", "/var/lib/postgresql/data:rw", "-e", "POSTGRES_USER=ha_test",
                               "-e", "POSTGRES_HOST_AUTH_METHOD=trust", "postgres:16-alpine"],
                       timeout=45, check=True, stdout=subprocess.DEVNULL)
        db = pg_id.read_text().strip()
        for _ in range(60):
            if subprocess.run(["docker", "exec", db, "pg_isready", "-h", LOCAL, "-U", "ha_test"],
                              stdout=subprocess.DEVNULL, timeout=5).returncode == 0:
                break
            time.sleep(.25)
        else:
            raise RuntimeError("isolated test database did not become ready")
        test_id = work / "test.cid"
        stack.callback(stop, test_id)
        subprocess.run(base + ["--cidfile", test_id, "--network", "container:" + db, "--init",
                               "--cap-drop", "ALL", "--read-only", "--tmpfs", "/tmp:rw,exec",
                               "-v", f"{hosts}:/etc/hosts:ro", "-v", f"{script}:/qa/exercise.py:ro",
                               "-v", f"{packages}:/packages:ro", "node:22-bookworm",
                               "python3", "-u", "/qa/exercise.py", "--inside"], timeout=345, check=True)


def prepare():
    if not Path("/.dockerenv").exists() or Path(__file__).resolve() != Path("/qa/exercise.py"):
        raise RuntimeError("use the script without --inside")
    up = {name for _, name in socket.if_nameindex()
          if int(Path(f"/sys/class/net/{name}/flags").read_text(), 16) & 1}
    if up != {"lo"} or any(socket.gethostbyname(host.split(":")[0]) != LOCAL for host in HOSTS.values()):
        raise RuntimeError("requires an isolated loopback namespace")
    os.chdir("/tmp")
    os.umask(0o077)
    if Path("/packages/panel").exists():
        for name in ("panel", "nodeclient"):
            shutil.copyfile("/packages/" + name, name)
            Path(name).chmod(0o700)
    else:
        arch = {"aarch64": "arm64", "x86_64": "amd64"}[platform.machine()]
        subprocess.run(["sha256sum", "-c", "SHA256SUMS"], cwd="/packages", check=True, stdout=subprocess.DEVNULL)
        for name in ("fwdpanel", "nodeclient"):
            subprocess.run(["tar", "xzf", f"/packages/{name}_linux_{arch}.tar.gz"], check=True)
        Path("fwdpanel/panel").rename("panel")
        Path("nodeclient_pkg/nodeclient").rename("nodeclient")
    subprocess.run(["openssl", "ecparam", "-name", "prime256v1", "-genkey", "-noout", "-out", "key.pem"], check=True)
    subprocess.run(["openssl", "req", "-new", "-x509", "-key", "key.pem", "-days", "2",
                    "-subj", "/CN=primary.test", "-addext", "subjectAltName=DNS:primary.test,DNS:standby.test",
                    "-out", "cert.pem"], check=True)


def target(stack):
    def tcp(sock, *_):
        with contextlib.suppress(OSError):
            while data := sock.recv(4096):
                sock.sendall(data)

    def udp(pair, client, _):
        data, sock = pair
        sock.sendto(data, client)

    server = stack.enter_context(socketserver.ThreadingTCPServer((LOCAL, 0), tcp))
    server.daemon_threads = True
    for srv in (server, stack.enter_context(socketserver.UDPServer(server.server_address, udp))):
        threading.Thread(target=srv.serve_forever, args=(.05,), daemon=True).start()
        stack.callback(srv.shutdown)
    return "%s:%s" % server.server_address


def exchange(stream, packet, port):
    body = secrets.token_bytes(PAYLOAD)
    stream.sendall(body)
    assert stream.recv(len(body), socket.MSG_WAITALL) == body, "TCP stream interrupted or corrupted"
    packet.sendto(body, (LOCAL, port))
    assert packet.recv(1024) == body, "UDP datagram corrupted or out of order"


def fresh(port):
    with socket.create_connection((LOCAL, port), timeout=2) as stream, socket.socket(type=socket.SOCK_DGRAM) as packet:
        packet.settimeout(2)
        exchange(stream, packet, port)
        return True


class Continuity:
    """Every exchange must succeed on its first attempt throughout both faults."""
    def __init__(self, stack):
        self.stream = stack.enter_context(socket.create_connection((LOCAL, PORT), timeout=2))
        self.packet = stack.enter_context(socket.socket(type=socket.SOCK_DGRAM))
        self.packet.settimeout(2)
        self.durations = []
        self.error = None
        self.done = threading.Event()
        self.thread = threading.Thread(target=self.run, daemon=True)
        self.thread.start()
        stack.callback(self.stop)

    @property
    def samples(self):
        return len(self.durations)

    def latencies(self):
        # The timed unit is one full round of four exchanges, including
        # new connection establishment. Exclude the idle time between rounds.
        ordered = sorted(self.durations)
        return ", ".join(f"P{p}={ordered[math.ceil(p * len(ordered) / 100) - 1]:.2f}ms"
                         for p in (50, 95, 99))

    def run(self):
        try:
            while not self.done.is_set():
                start = time.monotonic()
                exchange(self.stream, self.packet, PORT)
                fresh(PORT)
                self.durations.append((time.monotonic() - start) * 1000)
                self.done.wait(.15)
        except Exception as error:
            self.error = error

    def check(self):
        if self.error:
            raise AssertionError(f"traffic failed after {self.samples} complete rounds") from self.error

    def stop(self):
        self.done.set()
        self.thread.join(10)
        assert not self.thread.is_alive(), "stuck forwarding test"
        self.check()


def exercise(stack, db_fault=None, proxy=None):
    prepare()
    admin = secrets.token_hex(20)
    tls = ssl.create_default_context(cafile="cert.pem")
    procs = {}
    token = ""
    traffic = None

    def launch(name, executable, *args, **env):
        home = Path("/tmp") / name
        home.mkdir(exist_ok=True)
        with (home / "process.log").open("ab") as log:
            proc = subprocess.Popen(["/tmp/" + executable, *args], cwd=home, stdout=log, stderr=log,
                                    env=dict(PATH=os.environ["PATH"], HOME=str(home), SSL_CERT_FILE="/tmp/cert.pem",
                                             LOCAL_DEMO="1", NO_PUBLIC_IP="1", HEALTH_CHECK="0", DISABLE_EXECUTE="1",
                                             BIND_INBOUND=LOCAL, BIND_OUTBOUND_4=LOCAL, **env))
        procs[name] = proc
        stack.callback(proc.wait, 5)
        stack.callback(proc.kill)

    def panel(name):
        port = HOSTS[name].split(":")[1]
        domains = "primary.test,standby.test" if proxy else HOSTS[name].split(":")[0]
        launch(name, "panel", "-ha-id", "panel-" + name, "-db", DB, "-listen", LOCAL + ":" + port,
               "-domain", domains, "-tls-cert", "/tmp/cert.pem", "-tls-key", "/tmp/key.pem",
               "-allow-register=false", "-update-repo=", PANEL_ADMIN_PASSWORD=admin)

    def wait(label, check, timeout=50):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if traffic:
                traffic.check()
            for name, proc in procs.items():
                if proc.poll() is not None:
                    raise AssertionError(f"{name} exited with status {proc.returncode} waiting for {label}")
            try:
                if check():
                    return
            except (OSError, http.client.HTTPException):
                pass
            time.sleep(.15)
        raise AssertionError("timeout waiting for " + label)

    def request(name, path, data=None, method=None, credential=None):
        auth = token if credential is None else credential
        headers = {"Content-Type": "application/json"}
        if auth:
            headers["Authorization"] = "Bearer " + auth
        with contextlib.closing(http.client.HTTPSConnection(HOSTS[name], context=tls, timeout=2)) as conn:
            conn.request(method or ("GET" if data is None else "POST"), path,
                         None if data is None else json.dumps(data), headers)
            response = conn.getresponse()
            return response.status, response.read()

    def api(name, path, *args):
        code, body = request(name, "/api/v1/" + path, *args)
        assert code == 200, f"{name} {path} returned {code}"
        return json.loads(body)

    def ready(name):
        return request(name, "/readyz")[0] == 200

    def standby(name):
        return request(name, "/livez")[0] == 200 and request(name, "/readyz")[0] == 503

    def leadership(name, previous=0, require_pair=False):
        state = api(name, "admin/ha")
        assert state["enabled"] and state["leader"] == "panel-" + name and state["term"] > previous
        if require_pair and {m["id"] for m in state["members"] if m["alive"]} != {"panel-a", "panel-b"}:
            return 0
        return state["term"]

    def connected(name, preflight=False):
        rows = [r for r in api(name, "admin/node_address")["devices"] if r["name"] != "meter-fixture"]
        return (len(rows) == 2 and {r["name"] for r in rows} == {"edge", "exit"} and
                all(r["online"] and r["connected"] and r["url"] == ORIGINS[name] and
                    (not preflight or (r.get("backup", {}).get("ready") == [ORIGINS["b"]] and
                     not r["backup"].get("save_error"))) for r in rows))

    panel("a")
    wait("first primary", lambda: ready("a"))
    panel("b")
    wait("standby", lambda: standby("b"))
    assert request("b", "/api/v1/node/sync", {})[0] == 503
    token = api("a", "auth/login", dict(username="admin", password=admin))["token"]
    wait("both HA members", lambda: leadership("a", require_pair=True))
    term = leadership("a")
    if proxy:
        proxy("panel-a", token, tls)
    assert request("b", "/api/v1/admin/users", dict(username="standby-write"))[0] == 503
    print("PASS only A ready, standby B rejects writes and ordinary node sync with 503")
    account = api("a", "admin/users", dict(username="continuity"))["user"]
    edge = api("a", "admin/groups", dict(name="edge", type="in", ratio=1, direct_policy=1))
    exit_group = api("a", "admin/groups", dict(name="exit", type="out", ratio=1, tunnel_proto="tls_simple"))
    api("a", f"admin/groups/{exit_group['id']}/config", dict(mux=True), "PUT")
    rule = dict(name="via-A", in_group_id=edge["id"], out_group_id=exit_group["id"],
                listen_port=PORT, targets=target(stack))
    rule_id = api("a", "rules", rule)["id"]
    warmup = dict(rule, name="warmup", listen_port=PORT - 1)
    warm_id = api("a", "rules", warmup)["id"]
    meter_id = api("a", "rules", dict(rule, name="meter", listen_port=PORT + 2))["id"]
    boot = secrets.token_hex(16)

    # Simulate a lost acknowledgment across each promotion on an independent rule.
    def report(name, sequence, expected):
        body = dict(uid="meter-fixture", name="meter-fixture", traffic_id=f"{boot}{sequence:016x}",
                    traffic={meter_id: 100 * sequence})
        assert request(name, "/api/v1/node/sync", body, credential=edge["token"])[0] == 200
        used = next(r["traffic_used"] for r in api(name, "rules") if r["id"] == meter_id)
        assert used == expected, f"batch {sequence} expected {expected} total bytes, got {used}"

    policy = api("a", "admin/node_address")["policy"]
    policy.update(url=ORIGINS["a"], backups=[ORIGINS["b"]])
    policy = api("a", "admin/node_address", policy, "PUT")["policy"]
    wait("standby membership refresh", lambda: request("b", "/api/v1/node/check-backup",
                                                       {"challenge": secrets.token_hex(32)}, credential="")[0] == 200)
    for name, group, flags in (("exit", exit_group, ["-o"]), ("edge", edge, [])):
        Path(name).mkdir()
        Path(name, "config.yml").write_text(f'base-url: {ORIGINS["a"]}\ntoken: {json.dumps(group["token"])}\n')
        launch(name, "nodeclient", "-name", name, "-connect-host", LOCAL, *flags)
    wait("preverified HTTPS + WSS standby", lambda: connected("a", preflight=True))
    wait("initial TLS and DTLS forwarding", lambda: fresh(PORT - 1))
    print("PASS both nodes verified B by HTTPS and WSS, TCP and UDP forwarding active")
    traffic = Continuity(stack)
    wait("continuous traffic", lambda: traffic.samples >= 3)
    report("a", 1, 100)

    def takeover(name, started):
        nonlocal term
        before = traffic.samples
        wait(name + " promotion", lambda: ready(name), 60)
        promoted = time.monotonic() - started
        term = leadership(name, term)
        if proxy:
            proxy("panel-" + name, token, tls)
        assert api(name, "user/me")["admin"]
        assert any(u["id"] == account["id"] and u["username"] == account["username"]
                   for u in api(name, "admin/users"))
        assert api(name, "admin/node_address")["policy"] == policy
        assert any(r["id"] == rule_id and all(r[k] == v for k, v in rule.items()) for r in api(name, "rules"))
        wait("both control connections on " + name, lambda: connected(name), 75)
        traffic.check()
        assert traffic.samples > before
        print(f"PASS {name.upper()} ready in {promoted:.2f}s, both nodes connected in "
              f"{time.monotonic() - started:.2f}s, original session, user, rules and policy intact")

    start = time.monotonic()
    primary = procs.pop("a")
    if db_fault is not None:
        db_fault()
        assert primary.wait(10) != 0, "A did not exit on loss of the database lease"
    else:
        primary.kill()
        primary.wait(5)
    takeover("b", start)
    report("b", 1, 100)
    report("b", 2, 300)
    panel("a")
    wait("restarted A in standby", lambda: standby("a"))
    wait("rejoined member A", lambda: leadership("b", require_pair=True))
    added = api("b", "rules", dict(rule, name="via-B", listen_port=PORT + 1))["id"]
    wait("new rule served while A is standby", lambda: fresh(PORT + 1))
    assert standby("a") and ready("b") and connected("b")
    print("PASS restarted A did not reclaim leadership, B deployed a new TCP/UDP rule")
    stalled = procs.pop("b")
    start = time.monotonic()
    stalled.send_signal(signal.SIGSTOP)
    takeover("a", start)
    stalled.send_signal(signal.SIGCONT)
    for _ in range(20):
        if stalled.poll() is not None:
            break
        with contextlib.suppress(OSError, http.client.HTTPException):
            assert request("b", "/readyz")[0] == 503, "stale leader B reclaimed readiness"
            assert request("b", "/api/v1/admin/users", dict(username="stale-write"))[0] == 503
        time.sleep(.15)
    assert ready("a") and connected("a") and fresh(PORT + 1)
    assert any(r["id"] == added for r in api("a", "rules"))
    assert {u["username"] for u in api("a", "admin/users")} == {"admin", "continuity"}
    print("PASS resumed stale B unable to write, A retained B's new rule")
    if not db_fault:
        # Outlast both the default node offline threshold and reconnect grace.
        # The forwarding processes stay up, including their existing sockets.
        finished = procs.pop("a")
        finished.kill()
        finished.wait(5)
        stalled.wait(5)
        then = time.monotonic()
        before = traffic.samples
        wait("unattended forwarding", lambda: time.monotonic() - then >= 65, 75)
        assert traffic.samples > before and fresh(PORT + 1)
        print(f"PASS all panels down for 65s, {traffic.samples - before} successful rounds")
        start = time.monotonic()
        panel("a")
        takeover("a", start)
    traffic.stop()
    print(f"PASS {traffic.samples} rounds without loss, each with persistent TCP + UDP and fresh TCP + UDP")
    print("Combined round duration", traffic.latencies())
    report("a", 2, 300)
    report("a", 1, 300)
    print("PASS repeated and delayed traffic reports counted once across both promotions")
    # Nudge a normal sync. Count the measured rule only, excluding warmup
    # and the separate rule deployed by B. Both directions count at ingress.
    api("a", f"rules/{warm_id}", dict(warmup, name="flush"), "PUT")
    expected = traffic.samples * PAYLOAD * 2 * 2 * 2

    def accounted():
        used = next(r["traffic_used"] for r in api("a", "rules") if r["id"] == rule_id)
        assert used <= expected, f"overcounted ingress traffic {used} > {expected}"
        return used == expected

    wait("all ingress traffic reported", accounted)
    print(f"PASS {expected} forwarded bytes exactly matched the rule counter after failover")


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--bin", type=Path, help="directory with Linux panel and nodeclient binaries")
    parser.add_argument("--inside", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if args.inside:
        with contextlib.ExitStack() as cleanup:
            exercise(cleanup)
    else:
        containers(args.bin)
