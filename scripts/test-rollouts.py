#!/usr/bin/env python3
"""Real loopback rollout tests. Use isolated binaries built from the same node source.

With -ldflags "-X main.version=0.15.9-dev" build nodeclient-old and with
"-X main.version=0.15.8-dev" build nodeclient-bad. Build panel and nodeclient
normally. The hot scenario also uses nodeclient-mid and panel-mid at the same
intermediate version. See scripts/test-rollouts.sh for all build flags.
Each node runs its own private copy, never the original in --bin-dir.
"""

import argparse
import contextlib
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import socket
import socketserver
import subprocess
import tempfile
import threading
import time

HOST = "127.0.0.1"
BIN = Path(__file__).resolve().parents[1] / "bin"
API = "admin/rollouts"
NAMES = ("canary", "east", "west")
TERMINAL = {"succeeded", "failed", "cancelled"}


def digest(path):
    return hashlib.sha256(path.read_bytes()).digest()


def bound(stack):
    sk = stack.enter_context(socket.socket())
    sk.bind((HOST, 0))
    return sk


def echo(sock, _peer, _server):
    with contextlib.suppress(OSError):
        while True:
            buf = sock.recv(8192)
            if not buf:
                return
            sock.sendall(buf)


def echo_datagram(packet, peer, _server):
    data, sock = packet
    sock.sendto(data, peer)


def exchange(sock):
    payload = secrets.token_bytes(2048)
    sock.sendall(payload)
    rx = bytearray()
    while len(rx) < len(payload):
        packet = sock.recv(len(payload) - len(rx))
        assert packet, "an established connection was interrupted"
        rx.extend(packet)
    assert rx == payload, "TCP echo mismatch"


def stop(proc):
    # Each launch owns a private process group, including any temporary supervisor.
    if proc.poll() is not None:
        return
    with contextlib.suppress(ProcessLookupError):
        os.killpg(proc.pid, signal.SIGTERM)
    try:
        proc.wait(timeout=6)
    except subprocess.TimeoutExpired:
        with contextlib.suppress(ProcessLookupError):
            os.killpg(proc.pid, signal.SIGKILL)
        proc.wait(timeout=4)


class Cluster:
    def __init__(self, root, stack, binaries, hot=False):
        self.root, self.stack, self.bin = root, stack, binaries
        self.panel_binary = "panel-mid" if hot else "panel"
        self.dist = root / "dist"
        self.dist.mkdir()
        self.procs = {}
        self.credentials = []
        self.password = secrets.token_hex(20)
        self.auth = ""
        self.old = digest(binaries / "nodeclient-old")
        self.new = digest(binaries / "nodeclient")
        assert self.old != self.new, "use a distinct nodeclient-old build"
        endpoint = bound(stack)
        self.port = endpoint.getsockname()[1]
        endpoint.close()
        self.start_panel()
        assert not self.request()["nodes"]
        account = dict(username="viewer", password=secrets.token_hex(20))
        self.request("admin/users", dict(**account, enabled=True))
        self.viewer = self.request("auth/login", account)["token"]
        self.request(auth=self.viewer, expected=403)
        self.request(auth="", expected=401)

        server = stack.enter_context(socketserver.ThreadingTCPServer((HOST, 0), echo))
        server.daemon_threads = True
        threading.Thread(target=server.serve_forever, args=(0.05,), daemon=True).start()
        stack.callback(server.shutdown)
        if hot:
            datagrams = stack.enter_context(socketserver.UDPServer(server.server_address, echo_datagram))
            threading.Thread(target=datagrams.serve_forever, args=(0.05,), daemon=True).start()
            stack.callback(datagrams.shutdown)
        # Two nodes share the monitor group but no listening port. The canary
        # has a dedicated ingress with a real TCP echo target.
        main = self.request("admin/groups", dict(name="pilot", type="in", ratio=1, direct_policy=1))
        pair = self.request("admin/groups", dict(name="pair", type="monitor", ratio=1))
        self.request(f"admin/groups/{main['id']}/config", dict(disable_udp=not hot), method="PUT")
        listener = bound(stack)
        self.entry = listener.getsockname()[1]
        self.request("rules", dict(name="echo", in_group_id=main["id"], listen_port=self.entry,
                                   targets=f"{HOST}:{server.server_address[1]}"))
        listener.close()
        for name, group in zip(NAMES, (main, pair, pair)):
            home = self.root / name
            home.mkdir()
            self.credentials.append(group["token"])
            config = (f"base-url: http://{HOST}:{self.port}\ntoken: {json.dumps(group['token'])}\n"
                      f"name: {name}\nconnect-host: {HOST}\nenable-restart: true\n")
            flags = ["-enable-upgrade"]
            if name == "canary" and not hot:
                flags.append("-hot-upgrade=false")
            if name == "west":
                config += "enable-upgrade: true\n"
                flags = []
            (home / "config.yml").write_text(config)
            shutil.copyfile(self.bin / "nodeclient-old", home / "nodeclient")
            (home / "nodeclient").chmod(0o700)
            self.launch(name, home / "nodeclient", *flags)
        before = self.ready()
        self.previous = before[0]["version"]
        self.target = self.request()["target_version"]
        assert self.previous != self.target and all(r["version"] == self.previous for r in before)
        assert all(r["upgrade_enabled"] and r["can_restart"] for r in before)
        assert before[1]["group_id"] == before[2]["group_id"] != before[0]["group_id"]
        arch = before[0]["arch"]
        assert re.fullmatch(r"(?:darwin|linux)_(?:amd64(?:v3)?|arm64)", arch)
        assert all(r["arch"] == arch for r in before)
        self.package = self.dist / ("nodeclient_" + arch)
        self.ids = [r["id"] for r in before]
        self.probe()
        print(f"PASS loopback {arch}, distinct identities, CLI and YAML opt-in, TCP echo", flush=True)

    def launch(self, name, binary, *args, **settings):
        home = self.root / name
        home.mkdir(mode=0o700, exist_ok=True)
        env = dict(PATH=os.environ["PATH"], HOME=str(home), TMPDIR=str(home), NO_PUBLIC_IP="1",
                   BIND_INBOUND=HOST, BIND_OUTBOUND_4=HOST, **settings)
        proc = subprocess.Popen([binary, *args], cwd=home, env=env, start_new_session=True,
                                stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        self.procs[name] = proc
        self.stack.callback(stop, proc)

    def until(self, check, label, timeout=45):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            for name, proc in self.procs.items():
                if proc.poll() is not None:
                    raise RuntimeError(f"{name} exited with status {proc.returncode}")
            result = check()
            if result:
                return result
            time.sleep(0.25)
        raise RuntimeError(f"Timeout waiting for {label}")

    def request(self, path=API, data=None, method=None, auth=None, expected=200):
        method = method or ("GET" if data is None else "POST")
        headers = {"Content-Type": "application/json",
                   "Authorization": "Bearer " + (self.auth if auth is None else auth)}
        body = json.dumps(data) if data is not None else None
        with contextlib.closing(http.client.HTTPConnection(HOST, self.port, timeout=6)) as client:
            client.request(method, "/api/v1/" + path, body, headers)
            resp = client.getresponse()
            if resp.status != expected:
                raise RuntimeError(f"{method} {path} expected HTTP {expected}, got {resp.status}")
            return json.load(resp)

    def start_panel(self):
        self.auth = ""
        self.launch("panel", self.bin / self.panel_binary, "-listen", f"{HOST}:{self.port}", "-db", "qa.db",
                    "-dist", str(self.dist), "-update-repo=", "-allow-register=false",
                    PANEL_ADMIN_PASSWORD=self.password)

        def ready():
            try:
                return self.request("site")
            except (ConnectionRefusedError, ConnectionResetError):
                return False

        self.until(ready, "panel")
        self.auth = self.request("auth/login", dict(username="admin", password=self.password))["token"]

    def nodes(self, page=None):
        rows = (page or self.request())["nodes"]
        indexed = {r["name"]: r for r in rows}
        assert len(rows) == len(indexed), "duplicated node identity"
        if indexed.keys() != set(NAMES):
            return []
        ordered = [indexed[name] for name in NAMES]
        if hasattr(self, "ids"):
            assert [r["id"] for r in ordered] == self.ids, "node IDs changed"
        return ordered

    def ready(self, upgrade=False):
        def check():
            rows = self.nodes()
            if rows and all(n["online"] and n["connected"] and n["boot"] and n["generation"] > 0
                            and not n["faults"] and (not upgrade or n["can_upgrade"]) for n in rows):
                return rows

        return self.until(check, "healthy node reports")

    def stage(self, source):
        # Publish the artifact before the plan snapshots its size and digest.
        stop(self.procs.pop("panel"))
        shutil.copyfile(self.bin / source, self.package)
        self.start_panel()
        return self.ready(upgrade=True)

    def probe(self):
        with socket.create_connection((HOST, self.entry), timeout=3) as sock:
            exchange(sock)

    def body(self, action, nodes, **changes):
        settings = dict(action=action, targets=[dict(node_id=n["id"], boot=n["boot"]) for n in nodes],
                        batch_size=3, interval_sec=1, verify_sec=5, wait_sec=60,
                        target_version=self.target if action == "upgrade" else "")
        settings.update(changes)
        return settings

    def create(self, data):
        plan = self.request(data=data, expected=202)["plan"]
        assert plan["action"] == data["action"] and plan["state"] == "running"
        assert [i["node_id"] for i in plan["items"]] == [t["node_id"] for t in data["targets"]]
        return plan["id"]

    def plan(self, number):
        return next(p for p in self.request()["plans"] if p["id"] == number)

    def control(self, number, action, **options):
        return self.request(f"{API}/{number}/control", dict(action=action), **options)

    def wait_plan(self, number, state, timeout=120):
        def check():
            plan = self.plan(number)
            if plan["state"] == state:
                return plan
            if plan["state"] in TERMINAL:
                stages = [i["state"] for i in plan["items"]]
                raise AssertionError(f"plan {number} ended {plan['state']} {stages}, wanted {state}")

        return self.until(check, f"plan {number} {state}", timeout=timeout)

    def check_ids(self):
        page = self.request()
        for value in self.credentials + [self.auth, self.password]:
            assert value not in json.dumps(page)
        assert self.nodes(page) and all(not n["plan_id"] for n in self.nodes(page))

    def batch(self):
        before = self.ready()
        refresh = self.body("refresh", before)
        self.request(data=refresh, auth=self.viewer, expected=403)
        self.request(data=dict(refresh, batch_size=0), expected=400)
        self.request(data=self.body("restart", before, force=True), expected=400)
        self.request(data=self.body("refresh", before[:1] * 2), expected=400)
        stale = before[:2] + [dict(before[2], boot=secrets.token_hex(16))]
        self.request(data=self.body("refresh", stale), expected=409)
        self.request(data=self.body("upgrade", before), expected=409)  # No release staged.
        assert not self.request()["plans"], "invalid submissions must not create work"

        def healing(enabled, nodes, **kwargs):
            data = dict(enabled=enabled, targets=[dict(node_id=r["id"], revision=r["policy"]["revision"])
                                                 for r in nodes])
            return self.request(API + "/healing", data, method="PUT", **kwargs)

        # The switch must preserve each node's own policy, including opt-in restart.
        settings = dict(before[1]["policy"], auto_restart=True, hold_sec=120, max_per_hour=1)
        self.request(f"admin/services/{before[1]['id']}/policy", settings, method="PUT")
        before = self.nodes()
        healing(True, before, auth=self.viewer, expected=403)
        healing(True, before[:1] * 2, expected=400)
        assert healing(True, before)["updated"] == len(before)
        current = self.nodes()
        for original, updated in zip(before, current):
            p = original["policy"]
            assert updated["policy"] == dict(p, enabled=True, revision=p["revision"] + 1)
        healing(False, current[:2] + before[2:], expected=409)
        assert [n["policy"] for n in self.nodes()] == [n["policy"] for n in current]
        assert healing(False, current)["updated"] == len(before)
        assert all(not n["policy"]["enabled"] for n in self.nodes())
        print("PASS access checks, duplicate and stale targets, atomic policy revisions", flush=True)

        with socket.create_connection((HOST, self.entry), timeout=4) as sock:
            exchange(sock)
            self.until(lambda: self.nodes()[0]["active"], "active canary")
            plan = self.wait_plan(self.create(refresh), "succeeded")
            assert all(i["state"] == "succeeded" for i in plan["items"])
            for old, new in zip(before, self.nodes()):
                assert new["boot"] == old["boot"] and new["generation"] > old["generation"]
            exchange(sock)
            payload = self.body("restart", before[:1])
            number = self.create(payload)
            self.request(data=payload, expected=409)
            self.request(f"admin/services/{before[0]['id']}/actions",
                         dict(action="refresh", boot=before[0]["boot"], force=False), expected=409)
            assert self.nodes()[0]["plan_id"] == number
            self.control(number, "pause", auth=self.viewer, expected=403)
            self.until(lambda: self.plan(number)["items"][0]["state"] == "waiting", "session hold")
            self.control(number, "pause")
            self.wait_plan(number, "paused")
            self.control(number, "cancel")
            cancelled = self.wait_plan(number, "cancelled")
            assert cancelled["items"][0]["state"] == "cancelled"
            assert self.nodes()[0]["boot"] == before[0]["boot"]
            self.control(number, "resume", expected=409)
            exchange(sock)
            timeout = self.body("restart", before, batch_size=1, wait_sec=10)
            blocked = self.wait_plan(self.create(timeout), "failed", timeout=25)
            first, *later = blocked["items"]
            assert first["state"] == "timeout" and not first["started_at"]
            assert all(i["state"] == "cancelled" and not i["started_at"] for i in later)
            assert [r["boot"] for r in self.nodes()] == [r["boot"] for r in before]
            exchange(sock)
        print("PASS refresh, protected TCP session, concurrent reservation, pause, cancel and timeout", flush=True)

        pair = self.body("restart", before[1:])
        restarted = self.wait_plan(self.create(pair), "succeeded")
        first, second = restarted["items"]
        assert first["batch"] < second["batch"]
        assert 0 < first["finished_at"] <= second["started_at"]
        after = self.ready()
        assert after[0]["boot"] == before[0]["boot"]
        assert all(a["boot"] != b["boot"] for a, b in zip(after[1:], before[1:]))
        self.check_ids()
        print("PASS same-group rolling restarts serialized and unrelated process unchanged", flush=True)

    def rollback(self):
        before = self.stage("nodeclient-bad")
        assert digest(self.package) not in (self.old, self.new), "build a distinct wrong-version candidate"
        image = self.root / NAMES[0] / "nodeclient"
        identity = (image.parent / "node_id").read_bytes()
        plan = self.wait_plan(self.create(self.body("upgrade", before)), "failed")
        pilot, *other = plan["items"]
        assert pilot["state"] == "rolled_back" and "版本不匹配" in pilot["message"]
        assert all(i["state"] == "cancelled" and not i["started_at"] for i in other)
        after = self.ready()
        assert after[0]["boot"] != before[0]["boot"], "expected the restored original process"
        assert all(a["boot"] == b["boot"] for a, b in zip(after[1:], before[1:]))
        assert all(n["version"] == self.previous for n in after)
        assert all(digest(self.root / name / "nodeclient") == self.old for name in NAMES)
        assert (image.parent / "node_id").read_bytes() == identity
        self.probe()
        self.check_ids()
        print("PASS wrong version rolled back, original image and ID restored, TCP works, later batches untouched",
              flush=True)

        # The panel must pin the release digest at submission, even while the
        # canary waits for traffic. Change only our temporary download copy.
        with socket.create_connection((HOST, self.entry), timeout=4) as sock:
            exchange(sock)
            self.until(lambda: self.nodes()[0]["active"], "canary active before digest test")
            number = self.create(self.body("upgrade", after))
            self.until(lambda: self.plan(number)["items"][0]["state"] == "waiting", "pinned package")
            size = self.package.stat().st_size
            replacement = self.dist / "replacement"
            with replacement.open("wb") as f:
                f.truncate(size)
            replacement.replace(self.package)
            exchange(sock)
        failed = self.wait_plan(number, "failed")
        pilot, *other = failed["items"]
        assert pilot["state"] == "failed" and "摘要不匹配" in pilot["message"]
        assert all(i["state"] == "cancelled" and not i["started_at"] for i in other)
        assert [n["boot"] for n in self.ready()] == [n["boot"] for n in after]
        assert all(digest(self.root / name / "nodeclient") == self.old for name in NAMES)
        assert not any(self.root.glob("*/nodeclient.rollout-*")), "staging files remain after failure"
        self.probe()
        self.check_ids()
        print("PASS changed download with same size rejected by pinned SHA-256 before any restart", flush=True)

    def hot(self):
        before = self.stage("nodeclient-bad")
        image = self.root / NAMES[0] / "nodeclient"
        assert before[0].get("hot_upgrade"), "no listener handoff capability"
        with socket.create_connection((HOST, self.entry), timeout=4) as conn:
            exchange(conn)
            self.until(lambda: self.nodes()[0]["active"], "TCP session")
            failed = self.create(self.body("upgrade", before[:1]))
            self.wait_plan(failed, "failed", timeout=40)
            exchange(conn)
            self.probe()
            assert digest(image) == self.old and self.ready()[0]["boot"] == before[0]["boot"]
            print("PASS rejected candidate kept current worker and client", flush=True)
            before = self.stage("nodeclient-mid")
            aborted = self.create(self.body("upgrade", before[:1], verify_sec=12))
            self.until(lambda: self.nodes()[0]["version"] == self.target, "candidate synchronization")
            stop(self.procs.pop("panel"))
            exchange(conn)
            self.probe()
            time.sleep(1)
            self.start_panel()
            self.wait_plan(aborted, "failed", timeout=50)
            assert digest(image) == self.old and self.ready()[0]["boot"] == before[0]["boot"]
            exchange(conn)
            print("PASS panel outage before commit kept the old listener", flush=True)
            before = self.ready(upgrade=True)
            progress = []
            finish = threading.Event()
            errors = []
            def pump():
                try:
                    while not finish.is_set():
                        exchange(conn)
                        self.probe()
                        progress.append(time.monotonic())
                        finish.wait(.025)
                except Exception as exc:
                    errors.append(exc)
            worker = threading.Thread(target=pump, daemon=True)
            worker.start()
            try:
                number = self.create(self.body("upgrade", before[:1]))
                self.wait_plan(number, "succeeded", timeout=48)
                after = self.ready()[0]
                assert after["version"] == self.target and after["boot"] != before[0]["boot"]
                assert after.get("draining", 0) >= 1 and not after.get("hot_upgrade")
                assert digest(image) == digest(self.bin / "nodeclient-mid")
                assert not any(self.root.glob("*/nodeclient.rollout-*"))
                stop(self.procs.pop("panel"))
                time.sleep(.4)
                self.start_panel()
                self.ready()
            finally:
                finish.set()
                worker.join(timeout=6)
            assert len(progress) > 10 and not errors and not worker.is_alive(), errors
            exchange(conn)
            self.probe()
        self.until(lambda: self.nodes()[0].get("hot_upgrade") and not self.nodes()[0].get("draining"), "old process drain")
        self.check_ids()
        print("PASS existing and fresh TCP, rollback, panel outage, old worker drain", flush=True)
        self.panel_binary = "panel"
        before = self.stage("nodeclient")
        self.target = self.request()["target_version"]
        assert before[0].get("hot_upgrade")
        with socket.create_connection((HOST, self.entry), timeout=4) as conn:
            exchange(conn)
            self.until(lambda: self.nodes()[0]["active"], "second TCP session")
            number = self.create(self.body("upgrade", before[:1]))
            self.wait_plan(number, "succeeded", timeout=48)
            exchange(conn)
            self.probe()
            after = self.ready()[0]
            assert after["version"] == self.target and after["boot"] != before[0]["boot"]
            assert digest(image) == self.new
        self.until(lambda: self.nodes()[0].get("hot_upgrade"), "second old process drain")
        self.check_ids()
        print("PASS consecutive live upgrades under a single supervisor", flush=True)
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as client:
            client.settimeout(4)
            client.connect((HOST, self.entry))
            for _ in range(2):
                data = secrets.token_bytes(512)
                client.send(data)
                assert client.recv(1024) == data, "UDP listener was not transferred"
                self.until(lambda: not self.nodes()[0].get("hot_upgrade"), "UDP blocks handoff")
        self.probe()
        print("PASS mixed listener UDP forwarding after upgrade and active UDP guard", flush=True)

    def success(self):
        before = self.stage("nodeclient")
        self.request(data=self.body("upgrade", before, target_version="0.0.1"), expected=409)
        with socket.create_connection((HOST, self.entry), timeout=4) as sock:
            exchange(sock)
            self.until(lambda: self.nodes()[0]["active"], "canary active")
            payload = self.body("upgrade", before, interval_sec=4)
            number = self.create(payload)
            self.until(lambda: self.plan(number)["items"][0]["state"] == "waiting", "canary session hold")
            self.request(data=payload, expected=409)
            self.control(number, "pause")
            self.wait_plan(number, "paused")
            stop(self.procs.pop("panel"))
            exchange(sock)
            self.start_panel()
            self.ready()
            exchange(sock)
        self.until(lambda: not self.nodes()[0]["active"], "canary drained")
        paused = self.wait_plan(number, "paused")
        assert [i["batch"] for i in paused["items"]] == [1, 2, 3], "canary and shared group boundaries"
        assert [n["boot"] for n in self.nodes()] == [n["boot"] for n in before]
        print("PASS upgrade waits for idle canary, pause and active connection survive panel restart", flush=True)

        self.control(number, "resume")
        self.until(lambda: self.plan(number)["items"][0]["state"] == "succeeded", "canary committed")
        partial = self.nodes()
        assert partial[0]["version"] == self.target
        assert all(a["boot"] == b["boot"] for a, b in zip(partial[1:], before[1:]))
        stop(self.procs.pop("panel"))
        self.start_panel()
        plan = self.wait_plan(number, "succeeded")
        assert plan["target_version"] == self.target
        previous_finish = 0
        for item in plan["items"]:
            assert item["state"] == "succeeded" and item["from_version"] == self.previous
            assert item["started_at"] >= previous_finish + payload["interval_sec"]
            assert item["finished_at"] >= item["started_at"] + payload["verify_sec"] - 1
            previous_finish = item["finished_at"]
        after = self.ready()
        assert after[0]["boot"] == partial[0]["boot"], "canary replayed after panel restart"
        for old, new, name in zip(before, after, NAMES):
            assert old["boot"] != new["boot"] and new["version"] == self.target
            assert digest(self.root / name / "nodeclient") == self.new
            assert not new["can_upgrade"] and new["upgrade_problem"], "same version must be blocked"
        self.probe()
        self.request(data=self.body("refresh", before), expected=409)
        self.request(data=self.body("upgrade", after), expected=409)
        self.check_ids()
        print("PASS 3 timed waves across panel restart, no replay, correct binaries, TCP and same-version checks",
              flush=True)

        # A successful candidate serves traffic before the supervisor exits.
        # Request a normal restart to prove its installed path works as well.
        self.until(lambda: self.nodes()[0]["can_restart"], "canary restart allowed")
        self.wait_plan(self.create(self.body("restart", after[:1])), "succeeded")
        restarted = self.ready()
        assert restarted[0]["version"] == self.target and restarted[0]["boot"] != after[0]["boot"]
        assert all(old["boot"] == new["boot"] for old, new in zip(after[1:], restarted[1:]))
        assert not any(self.root.glob("*/nodeclient.rollout-*")), "staging files remain after promotion"
        self.probe()
        print("PASS canary restarts from installed release and TCP returns", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bin-dir", "--bin", type=Path, default=BIN, help="directory with test binaries")
    parser.add_argument("--scenario", choices=("batch", "rollback", "success", "hot", "all"), default="all")
    args = parser.parse_args()
    if not __debug__:
        parser.error("run without -O to keep assertions enabled")
    binaries = args.bin_dir.resolve()
    required = ["panel", "nodeclient", "nodeclient-old"]
    if args.scenario in ("all", "rollback", "hot"):
        required.append("nodeclient-bad")
    if args.scenario in ("all", "hot"):
        required.extend(["nodeclient-mid", "panel-mid"])
    for name in required:
        if not (binaries / name).is_file():
            parser.error(f"missing {name}, see --help for build instructions")
    os.umask(0o077)
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    with tempfile.TemporaryDirectory(prefix="fwdpanel-rollout-") as path, contextlib.ExitStack() as stack:
        # Resolve the macOS /var -> /private/var alias before the install path check.
        if args.scenario in ("hot", "all"):
            with tempfile.TemporaryDirectory(prefix="handoff-") as temp, contextlib.ExitStack() as stops:
                Cluster(Path(temp).resolve(), stops, binaries, hot=True).hot()
        if args.scenario == "hot":
            raise SystemExit(0)
        cluster = Cluster(Path(path).resolve(), stack, binaries)
        for scenario in ("batch", "rollback", "success"):
            if args.scenario in ("all", scenario):
                getattr(cluster, scenario)()
