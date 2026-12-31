#!/usr/bin/env python3
"""Exercise global scheduling on loopback with a private panel, two ingresses and two exits."""
import argparse
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
import contextlib
import http.client
import json
import os
from pathlib import Path
import secrets
import select
import signal
import socket
import socketserver
import subprocess
import tempfile
import threading
import time


HOST = "127.0.0.1"
BIN = Path(__file__).resolve().parents[1] / "bin"
PAYLOAD = 16 * 1024
CAPACITY = {"fast": 6, "slow": 4}
MBPS = 125000  # Business bytes per second per decimal megabit/s.


def reserve(stack):
    sock = stack.enter_context(socket.socket())
    sock.bind((HOST, 0))
    return sock


def serve(stack, handler):
    server = stack.enter_context(socketserver.ThreadingTCPServer((HOST, 0), handler))
    server.daemon_threads = True
    threading.Thread(target=server.serve_forever, args=(0.05,), daemon=True).start()
    stack.callback(server.shutdown)
    return server.server_address[1]


class Link:
    """Observe the real TLS path independently of the panel and node reports."""

    def __init__(self, stack, delay=0):
        self.hold = reserve(stack)
        self.target = self.hold.getsockname()
        self.port = serve(stack, self.handle)
        self.delay = delay
        self.connections = 0
        self.reject_new = False

    def handle(self, client, _peer, _server):
        if self.reject_new:
            return
        time.sleep(self.delay)
        with contextlib.suppress(OSError), socket.create_connection(self.target, timeout=4) as upstream:
            sent = 0
            while True:
                ready, _, _ = select.select([client, upstream], [], [], 120)
                if not ready:
                    return
                for src in ready:
                    data = src.recv(65536)
                    if not data:
                        return
                    if src is client:
                        # Mux is off. A business stream crosses this threshold
                        # exactly once, while a TLS health check never does.
                        if sent < PAYLOAD <= sent + len(data):
                            self.connections += 1
                        sent += len(data)
                        upstream.sendall(data)
                    else:
                        client.sendall(data)


def echo(client, _peer, _server):
    with contextlib.suppress(OSError):
        while True:
            data = client.recv(65536)
            if not data:
                return
            client.sendall(data)


def exchange(conn, data):
    conn.sendall(data)
    response = bytearray()
    while len(response) < len(data):
        packet = conn.recv(len(data) - len(response))
        assert packet, "established connection closed during forwarding"
        response.extend(packet)
    assert response == data, "echo payload mismatch"


@contextlib.contextmanager
def load(conn):
    """Keep one TCP stream busy through the outage. Never reconnect on failure."""
    finished = threading.Event()
    chunk = secrets.token_bytes(65536)

    def pump():
        while not finished.wait(0.05):
            exchange(conn, chunk)

    with ThreadPoolExecutor(max_workers=1) as executor:
        worker = executor.submit(pump)
        try:
            yield
        finally:
            finished.set()
            worker.result()


def stop(proc):
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=4)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()


def exercise(stack, root, binaries, operations=False):
    children = {}
    panel = reserve(stack)
    panel_port = panel.getsockname()[1]
    origin = f"http://{HOST}:{panel_port}"
    password = secrets.token_hex(24)
    token = ""

    def launch(name, binary, *args, group=None, **settings):
        home = root / name
        home.mkdir(mode=0o700, exist_ok=True)
        if group:
            (home / "config.yml").write_text(
                f'base-url: {origin}\ntoken: {json.dumps(group["token"])}\n')
            args = ("-name", name, "-connect-host", HOST, *args)
        env = dict(PATH=os.environ["PATH"], HOME=str(home), TMPDIR=str(home), LOCAL_DEMO="1",
                   DISABLE_EXECUTE="1", BIND_INBOUND=HOST, BIND_OUTBOUND_4=HOST, **settings)
        proc = subprocess.Popen([binaries / binary, *args], cwd=home, env=env,
                                stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                                stderr=subprocess.DEVNULL)
        children[name] = proc
        stack.callback(stop, proc)

    def until(check, label, timeout=45):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            for name, proc in children.items():
                if proc.poll() is not None:
                    raise RuntimeError(f"{name} exited with status {proc.returncode}")
            result = check()
            if result:
                return result
            time.sleep(0.25)
        raise RuntimeError("Timeout waiting for " + label)

    def api(path, data=None, method=None, auth=None, expected=200):
        method = method or ("GET" if data is None else "POST")
        headers = {"Content-Type": "application/json",
                   "Authorization": "Bearer " + (token if auth is None else auth)}
        body = json.dumps(data) if data is not None else None
        with contextlib.closing(http.client.HTTPConnection(HOST, panel_port, timeout=4)) as conn:
            conn.request(method, "/api/v1/" + path, body, headers)
            response = conn.getresponse()
            if response.status != expected:
                raise RuntimeError(f"{method} {path} expected HTTP {expected}, got {response.status}")
            if expected == 200 and path == "admin/scheduling":
                assert response.getheader("Cache-Control") == "no-store"
            if path.endswith("format=csv") and expected==200:
                assert "text/csv" in response.getheader("Content-Type")
                return response.read().decode("utf-8-sig")
            return json.load(response)

    def start_panel():
        nonlocal token
        token = ""
        # Keep egress membership stable across a brief outage so that this
        # tests hint expiration independently of offline node removal.
        launch("panel", "panel", "-listen", f"{HOST}:{panel_port}", "-db", "qa.db",
               "-update-repo=", "-allow-register=false", "-offline-node-time=120",
               PANEL_ADMIN_PASSWORD=password)

        def ready():
            try:
                return api("site")
            except ConnectionRefusedError:
                return False

        until(ready, "panel startup")
        token = api("auth/login", dict(username="admin", password=password))["token"]

    panel.close()
    start_panel()
    endpoint = "admin/scheduling"
    assert not api(endpoint)["decisions"]
    account = dict(username="viewer", password=secrets.token_hex(16))
    api("admin/users", dict(**account, enabled=True))
    viewer = api("auth/login", account)["token"]
    api(endpoint, auth=viewer, expected=403)
    print("PASS scheduling API rejects a non-admin", flush=True)

    out = api("admin/groups", dict(name="shared", type="out", ratio=1, tunnel_proto="tls_simple"))
    api(f"admin/groups/{out['id']}/config", dict(schedule="global", mux=False), "PUT")
    target = serve(stack, echo)
    groups, ports, rules, listeners = {}, {}, {}, {}
    for name in ("A", "B"):
        group = api("admin/groups", dict(name="in-" + name, type="in", ratio=1, direct_policy=1))
        groups[name] = group
        cfg = dict(disable_udp=True)
        if operations:
            cfg.update(max_fail=2, fail_timeout_sec=4)
        api(f"admin/groups/{group['id']}/config", cfg, "PUT")
        listeners[name] = reserve(stack)
        ports[name] = listeners[name].getsockname()[1]
        rule = api("rules", dict(name="echo-" + name, in_group_id=group["id"], out_group_id=out["id"],
                                 listen_port=ports[name], targets=f"{HOST}:{target}"))
        rules[name] = rule["id"]

    links = {"fast": Link(stack), "slow": Link(stack, delay=0.15)}
    for name, link in links.items():
        link.hold.close()
        launch(name, "nodeclient", "-o", "-multi-listen=false", "-tls-port", str(link.target[1]),
               "-connect-tls-port", str(link.port), group=out)

    def registered():
        nodes = {n["name"]: n for n in api("admin/nodes") if n["online"]}
        if all(k in nodes and nodes[k]["tls_port"] == link.port for k, link in links.items()):
            return {k: n["id"] for k, n in nodes.items()}

    ids = until(registered, "two advertised TLS relays")
    for name, capacity in CAPACITY.items():
        api(f"admin/nodes/{ids[name]}/capacity", dict(capacity_mbps=capacity), "PUT")
    for name, group in groups.items():
        listeners[name].close()
        launch(name, "nodeclient", group=group)

    def healthy():
        sources = {s["name"]: s for s in api("admin/routes")["sources"]
                   if s["online"] and s["reporting"]}
        if sources.keys() != groups.keys():
            return
        for name, source in sources.items():
            assert source["active_checks"] and source["group_id"] == groups[name]["id"]
            rows = {r["node_name"]: r for r in source["routes"] if r["transport"] == "tcp"}
            if rows.keys() != links.keys() or any(r["state"] != "healthy" or r["samples"] < 2
                                                 for r in rows.values()):
                return
            for key, row in rows.items():
                assert row["schedule"] == "global" and row["node_id"] == ids[key]
                assert row["capacity_mbps"] == CAPACITY[key]
            if rows["slow"]["latency_ms"] - rows["fast"]["latency_ms"] < 50:
                return  # Ignore startup jitter until the probe estimates settle.
            ids[name] = source["id"]
        return True

    until(healthy, "two healthy paths per ingress")

    def snapshot(busy, learned=False):
        # An admin snapshot can precede delivery of its hints. Wait for
        # another real report from both ingresses after a change is visible.
        first = None

        def check():
            nonlocal first
            page = api(endpoint)
            exits = {e["node_name"]: e for e in page["exits"]}
            if exits.keys() != links.keys():
                return
            for name, row in exits.items():
                assert row["node_id"] == ids[name] and row["group_id"] == out["id"]
                assert row["capacity_mbps"] == CAPACITY[name]
                by_source = {s["source_name"]: s for s in row["sources"]}
                assert len(by_source) == len(row["sources"])
                if by_source.keys() != groups.keys():
                    return
                for source, item in by_source.items():
                    assert item["source_id"] == ids[source] and item["global_capable"]
                    assert item["schedule"] == "global"
                for key in ("active", "rate_bps"):
                    assert row[key] == sum(s[key] for s in by_source.values())
            fast = exits["fast"]
            a, b = sorted(fast["sources"], key=lambda s: s["source_name"])
            if busy:
                if a["active"] != 1 or a["rate_bps"] <= CAPACITY["fast"] * MBPS:
                    return
                assert fast["state"] == "congested" and fast["available_mbps"] == 0
                assert b["active"] == 0 and b["rate_bps"] < MBPS
                if learned and (not fast["trend_ready"] or fast["estimated_mbps"] <= CAPACITY["fast"]):
                    return  # Wait for real samples to yield a higher passive estimate.
            elif fast["active"] or fast["state"] != "healthy" or fast["available_mbps"] < 5:
                return
            if first is None:
                first = page["updated_at"]
            if min(a["updated_at"], b["updated_at"]) > first:
                return page, a["rate_bps"], fast["estimated_mbps"]

        label = "shared congestion" if busy else "shared capacity recovery"
        return until(check, "passive estimate" if learned else label, timeout=65 if learned else 45)

    expected = Counter()

    @contextlib.contextmanager
    def connection(source, exit_name, mode="global"):
        before = {name: link.connections for name, link in links.items()}
        with socket.create_connection((HOST, ports[source]), timeout=5) as conn:
            exchange(conn, secrets.token_bytes(PAYLOAD))
            used = [name for name, link in links.items() if link.connections > before[name]]
            assert used == [exit_name], f"{source} expected {exit_name}, used {used}"
            expected[source, exit_name, mode] += 1
            yield conn

    def batch(name, mode="global"):
        for _ in range(3):
            with connection("B", name, mode):
                pass
            time.sleep(0.05)

    def decisions():
        records = api(endpoint)["decisions"]
        assert len({d["id"] for d in records}) == len(records), "duplicate decisions"
        if len(records) < sum(expected.values()):
            return
        actual = Counter((d["source_name"], d["node_name"], d["mode"]) for d in records)
        assert actual == expected, f"relay counts {expected}, panel counts {actual}"
        for d in records:
            src, dest = d["source_name"], d["node_name"]
            assert d["source_id"] == ids[src] and d["rule_id"] == rules[src]
            assert d["node_id"] == ids[dest] and d["group_id"] == out["id"]
            assert d["transport"] == "tcp" and not d["backup"] and d["candidates"] == 2
            alt = "slow" if dest == "fast" else "fast"
            assert d["alternate_id"] == ids[alt] and d["alternate_name"] == alt
            assert d["alternate_capacity_mbps"] == CAPACITY[alt]
            assert d["cost"] < d["alternate_cost"] and d["capacity_mbps"] == CAPACITY[dest]
            if d["mode"] == "global":
                assert d["reason"] == "cost" and d["sources"] == 2
                if dest == "slow":
                    # A is the only active user of fast. B's own slow
                    # stream must never reappear in its other-source load.
                    assert d["alternate_active"] == 1 and d["alternate_bps"] > CAPACITY[alt] * MBPS
                    assert d["other_active"] == d["other_bps"] == 0
            else:
                assert d["reason"] == "expired" and d["sources"] == 0
                assert d["other_bps"] == d["other_active"] == d["reserve_bps"] == 0
        return True

    if operations:
        prefix = "admin/operations"
        for path in [prefix, prefix+"/reports", prefix+"/reports?format=csv"]:
            api(path, auth=viewer, expected=403)
        policy = api(prefix)["policy"]
        assert not policy["enabled"] and policy["revision"] == 0
        policy.update(enabled=True, group_ids=[out["id"]], latency_ms=3000, failure_pct=100,
                      hold_sec=5, healthy_sec=5, ramp_sec=20, floor_pct=10)
        api(prefix+"/policy", policy, "PUT", auth=viewer, expected=403)
        result = api(prefix+"/policy", policy, "PUT")["policy"]
        api(prefix+"/policy", policy, "PUT", expected=409)
        assert result["revision"] == 1
        print("PASS operator permissions, opt-in and stale edit protection", flush=True)

        def both(check):
            rows = [r for r in api(prefix)["routes"] if r["node_name"] == "fast" and r["transport"] == "tcp"]
            return rows if {r["source_name"] for r in rows} == {"A","B"} and all(check(r) for r in rows) else None

        def full(r):
            return r["stage"] == "normal" and r["pct"] == r["applied_pct"] == 100

        until(lambda: both(full), "operations activation")
        with connection("A", "fast") as pinned:
            with load(pinned):
                rows = until(lambda: both(lambda r: r["reason"] == "congestion" and r["stage"] == "reduced"
                             and r["pct"] == r["applied_pct"] == 10), "sustained shared congestion", 65)
                assert all(r["utilization_pct"] >= 90 for r in rows)
                batch("slow")
                until(lambda: sum(1 for r in api(endpoint)["decisions"] if r["source_name"] == "B"
                      and r["node_name"] == "slow" and r.get("ops_pct") == 100
                      and r.get("alternate_ops_pct") == 10) >= 3, "actual decision weights")
                print("PASS sustained shared congestion, 100% -> 10% and 3/3 diversions", flush=True)
            exchange(pinned, secrets.token_bytes(PAYLOAD))
            until(lambda: both(lambda r: r["stage"] == "recovering"), "cooldown after traffic drained", 60)
            # Reject only new handshakes, leaving the existing business stream open.
            links["fast"].reject_new = True
            until(lambda: both(lambda r: r["state"] == "down" and r["stage"] == "reduced"
                  and r["pct"] == 10 and r["reason"] == "down"), "failure during ramp", 50)
            with connection("B", "slow"):
                pass
            exchange(pinned, secrets.token_bytes(PAYLOAD))
            stop(children.pop("panel"))
            start_panel()
            assert api(prefix)["policy"] == result
            until(lambda: both(lambda r: r["stage"] == "reduced" and r["pct"] == 10 and r["reason"] == "down"),
                  "protected state after panel restart")
            print("PASS fault during recovery, stream survived, policy and actions persisted", flush=True)
            links["fast"].reject_new = False
            middle = until(lambda: both(lambda r: r["stage"] == "recovering" and 10 < r["pct"] < 100),
                           "intermediate ramp after healthy confirmations", 80)
            print("PASS intermediate ramp", [r["pct"] for r in middle], flush=True)
            until(lambda: both(full), "all routes back to full weight", 65)
            exchange(pinned, secrets.token_bytes(PAYLOAD))
        events = api(prefix)["events"]
        for name in ("A", "B"):
            changes = [e for e in reversed(events) if e["source_name"] == name and e["node_name"] == "fast"]
            stages = [e["stage"] for e in changes]
            assert stages[:2] == ["reduced","recovering"] and stages[-3:] == ["reduced","recovering","normal"], stages
            assert changes[0]["reason"] == "congestion" and any(e["reason"] == "down" for e in changes)
        report = api(prefix+"/reports")
        assert report["in_progress"] and len(report["nodes"]) == 4
        for r in report["nodes"]:
            if r["node_name"] in ("A", "B"):
                assert r["actions"] >= 2 and r["recoveries"] >= 1 and r["online_pct"] is not None
        csv = api(prefix+"/reports?format=csv")
        assert "fast" in csv and "slow" in csv
        result["enabled"] = False
        api(prefix+"/policy", result, "PUT")
        until(lambda: both(lambda r: r["stage"] == "inactive" and r["applied_pct"] == 0), "clean rollback")
        print("PASS full weight restored, 2 ingresses, continuous service, daily JSON/CSV, rollback", flush=True)
        return

    page, _, _ = snapshot(False)
    assert not page["decisions"] and all(link.connections == 0 for link in links.values())
    batch("fast")
    until(decisions, "initial B decisions")
    print("PASS two healthy exits, no probe decisions, B sent 3/3 via fast", flush=True)

    with contextlib.ExitStack() as established:
        with connection("A", "fast") as active, load(active):
            page, rate, _ = snapshot(True)
            batch("slow")
            pinned = established.enter_context(connection("B", "slow"))
            until(decisions, "B diversion decisions")
            print(f"PASS A carried {rate / MBPS:.1f} Mbps on the 6 Mbps reference, "
                  "B sent 4/4 new streams via slow", flush=True)

            ttl = page["ttl"]
            assert ttl == 15
            stop(children.pop("panel"))
            with socket.socket() as hold:
                # Keep this ephemeral port private while the nodes retry.
                hold.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                hold.bind((HOST, panel_port))
                time.sleep(ttl + 1)
                exchange(pinned, secrets.token_bytes(PAYLOAD))
                batch("fast", "local")
            print("PASS panel offline beyond TTL, B kept its slow stream and sent 3/3 "
                  "new streams via fast", flush=True)

            start_panel()
            _, _, estimate = snapshot(True, learned=True)
            until(decisions, "replayed local expiration decisions")
            batch("slow")
            exchange(pinned, secrets.token_bytes(PAYLOAD))
            until(decisions, "global decisions after reconnect")
            print(f"PASS reconnected, estimate {estimate:.1f} Mbps, manual 6 Mbps still applied, "
                  "3/3 via slow, both streams survived", flush=True)

        snapshot(False)
        exchange(pinned, secrets.token_bytes(PAYLOAD))
    batch("fast")
    until(decisions, "decisions after load drained")
    print(f"PASS B returned to fast, all {sum(expected.values())} real TLS streams "
          "matched unique decisions", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bin", "--bin-dir", type=Path, default=BIN,
                        help="directory containing panel and nodeclient (default: project bin/)")
    parser.add_argument("--operations", action="store_true",
                        help="verify 0.14 automatic protection, recovery, journal and daily quality")
    args = parser.parse_args()
    if not __debug__:
        parser.error("run without -O so the checks are enabled")
    os.umask(0o077)
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    with tempfile.TemporaryDirectory(prefix="fwdpanel-global-") as work:
        with contextlib.ExitStack() as cleanup:
            exercise(cleanup, Path(work), args.bin.resolve(), args.operations)
