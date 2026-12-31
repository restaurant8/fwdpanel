#!/usr/bin/env python3
"""Exercise node history and incidents on loopback with a fresh SQLite panel and two real nodes."""
import argparse
import contextlib
import errno
import http.client
import json
import os
from pathlib import Path
import secrets
import select
import signal
import socket
import socketserver
import sqlite3
import subprocess
import tempfile
import threading
import time


HOST = "127.0.0.1"
BIN = Path(__file__).resolve().parents[1] / "bin"


def reserve(stack):
    """Hold the same ephemeral port on both transports until its owner starts."""
    while True:
        with contextlib.ExitStack() as pair:
            tcp = pair.enter_context(socket.socket())
            udp = pair.enter_context(socket.socket(socket.AF_INET, socket.SOCK_DGRAM))
            tcp.bind((HOST, 0))
            try:
                udp.bind(tcp.getsockname())
            except OSError as exc:
                if exc.errno == errno.EADDRINUSE:
                    continue
                raise
            return tcp.getsockname()[1], stack.enter_context(pair.pop_all())


def serve(stack, cls, handler):
    server = stack.enter_context(cls((HOST, 0), handler))
    threading.Thread(target=server.serve_forever, args=(0.05,), daemon=True).start()
    stack.callback(server.shutdown)
    return server.server_address[1]


class Probes:
    """Single ingress, single egress, active probes only. Both control links stay up."""

    def __init__(self, stack, target):
        self.target = (HOST, target)
        self.fail_tls = False
        self.lose_udp = True
        self.failures = self.replies = self.drops = 0
        self.client = None
        self.tls_port = serve(stack, socketserver.TCPServer, self.tls)
        self.udp_port = serve(stack, socketserver.UDPServer, self.udp)

    def tls(self, client, _addr, _server):
        if self.fail_tls:
            self.failures += 1
            return  # Accept TCP and break the TLS handshake.
        time.sleep(0.08)
        with contextlib.suppress(OSError), socket.create_connection(self.target, timeout=3) as upstream:
            while True:
                ready, _, _ = select.select([client, upstream], [], [], 3)
                if not ready:
                    return
                for src in ready:
                    data = src.recv(65536)
                    if not data:
                        return
                    (upstream if src is client else client).sendall(data)

    def udp(self, request, addr, _server):
        packet, sock = request
        if addr != self.target:
            self.client = addr
            sock.sendto(packet, self.target)
        elif self.client:
            # DTLS 1.2 application_data (23) only. Pass handshake and alerts
            # untouched. One probe sends four packets on a fresh session.
            if packet[:1] == b"\x17":
                self.replies += 1
                if self.lose_udp and self.replies % 4 == 0:
                    self.drops += 1
                    return
            sock.sendto(packet, self.client)


def stop(proc):
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=4)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()


def exercise(stack, root, binaries):
    children = {}
    panel_port, panel_hold = reserve(stack)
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

    def until(check, label, timeout=35):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            for name, proc in children.items():
                if proc.poll() is not None:
                    raise RuntimeError(f"{name} exited with status {proc.returncode}")
            result = check()
            if result:
                return result
            time.sleep(0.3)
        raise RuntimeError("Timeout waiting for " + label)

    def api(path, data=None, method=None, auth=None, expected=200):
        method = method or ("GET" if data is None else "POST")
        body = json.dumps(data) if data is not None else None
        headers = {"Content-Type": "application/json",
                   "Authorization": "Bearer " + (token if auth is None else auth)}
        with contextlib.closing(http.client.HTTPConnection(HOST, panel_port, timeout=4)) as conn:
            conn.request(method, "/api/v1/" + path, body, headers)
            result = conn.getresponse()
            if result.status != expected:
                raise RuntimeError(f"{method} {path} expected HTTP {expected}, got {result.status}")
            if expected == 200 and path.startswith(("admin/history", "admin/incidents")):
                assert result.getheader("Cache-Control") == "no-store", "monitoring data is cacheable"
            return json.load(result)

    def start_panel():
        nonlocal token
        token = ""
        launch("panel", "panel", "-listen", f"{HOST}:{panel_port}", "-db", "qa.db",
               "-update-repo=", "-allow-register=false", "-offline-node-time=20",
               PANEL_ADMIN_PASSWORD=password)

        def ready():
            try:
                return api("site")
            except ConnectionRefusedError:
                return False

        until(ready, "panel")
        token = api("auth/login", dict(username="admin", password=password))["token"]

    panel_hold.close()
    start_panel()
    catalog = "admin/history/catalog"
    incidents = "admin/incidents"
    assert not api(catalog)["nodes"] and api(incidents)["total"] == 0
    ingress = api("admin/groups", dict(name="in", type="in", ratio=1, direct_policy=1))
    outgoing = api("admin/groups", dict(name="out", type="out", ratio=1, tunnel_proto="tls_simple"))
    api(f"admin/groups/{ingress['id']}/config", dict(max_fail=2, fail_timeout_sec=4), "PUT")
    listener, listener_hold = reserve(stack)
    target, _ = reserve(stack)  # Nothing serves this target. Probes must end at the egress.
    api("rules", dict(name="probe", in_group_id=ingress["id"], out_group_id=outgoing["id"],
                      listen_port=listener, targets=f"{HOST}:{target}"))
    port, hold = reserve(stack)
    relay = Probes(stack, port)
    hold.close()
    launch("egress", "nodeclient", "-o", "-multi-listen=false", "-tls-port", str(port),
           "-connect-tls-port", str(relay.tls_port), "-connect-udp-port", str(relay.udp_port),
           group=outgoing)

    def registered():
        return next((n["id"] for n in api("admin/nodes") if n["name"] == "egress"
                     and n["online"] and n["tls_port"] == relay.tls_port
                     and n["udp_port"] == relay.udp_port), None)

    target_id = until(registered, "egress relay ports")
    listener_hold.close()
    launch("ingress", "nodeclient", group=ingress)

    def live(state, loss=None):
        for source in api("admin/routes")["sources"]:
            if source["name"] != "ingress" or not source["online"] or not source["reporting"]:
                continue
            assert source["active_checks"] and not source["truncated"]
            routes = {row["transport"]: row for row in source["routes"]}
            if routes.keys() != {"tcp", "udp"}:
                continue
            tcp, udp = routes["tcp"], routes["udp"]
            if tcp["state"] != state or udp["state"] != "healthy" or not udp["loss_samples"]:
                continue
            if loss is not None and udp["loss_pct"] != loss:
                continue
            assert all(r["node_id"] == target_id and r["samples"] and r["selected"] == 0
                       for r in routes.values())
            assert not tcp["loss_samples"] and not udp["failure_pct"]
            return source["id"], tcp, udp

    source_id, tcp, udp = until(lambda: live("healthy", 25), "TLS probes and 25% DTLS loss")
    assert tcp["latency_ms"] >= 60 and relay.drops > 0 and udp["loss_samples"] >= 4
    print(f"PASS active TLS latency {tcp['latency_ms']:.2f} ms, 1 of 4 DTLS replies dropped, "
          "zero handshake failures", flush=True)

    group_id = outgoing["id"]
    base = f"admin/history?node_id={source_id}"
    history = base + "&range=15m"
    link = f"&group_id={group_id}&target_id={target_id}&transport="
    account = dict(username="viewer", password=secrets.token_hex(16))
    api("admin/users", dict(**account, enabled=True))
    viewer = api("auth/login", account)["token"]
    for path in (catalog, history, history + link + "udp", incidents):
        api(path, auth=viewer, expected=403)
    print("PASS non-admin denied catalog, node and route history, incidents", flush=True)

    def check_catalog(online):
        listing = api(catalog)
        nodes = {n["id"]: n for n in listing["nodes"]}
        assert nodes.keys() == {source_id, target_id}
        assert nodes[source_id]["online"] is online and nodes[target_id]["online"]
        routes = [(r["source_id"], r["group_id"], r["target_id"], r["transport"])
                  for r in listing["routes"]]
        assert sorted(routes) == [(source_id, group_id, target_id, t) for t in ("tcp", "udp")]

    def series(transport=""):
        data = api(history + (link + transport if transport else ""))
        assert data["node_id"] == source_id and data["step"] == 5
        if not transport:
            assert not data["routes"]
        rows = data["routes" if transport else "nodes"]
        times = [r["at"] for r in rows]
        assert times == sorted(set(times)) and all(t % data["step"] == 0 for t in times)
        if transport == "tcp":
            assert all(r["loss_pct"] is None for r in rows), "TCP must have no UDP loss samples"
        return rows

    def point(transport, predicate, label):
        return until(lambda: next((r for r in series(transport) if predicate(r)), None), label)

    def event(kind, status, peak=0):
        def read():
            page = api(f"{incidents}?node_id={source_id}&kind={kind}&status={status}")
            assert page["total"] == len(page["incidents"]) <= 1, "duplicate incident"
            if not page["total"]:
                return
            row = page["incidents"][0]
            assert row["node_id"] == source_id and row["kind"] == kind and row["status"] == status
            if status == "closed":
                assert row["ended_at"] >= row["started_at"] > 0
            else:
                assert row["ended_at"] == 0
            if not peak or row["peak_failures"] >= peak:
                return row

        return until(read, f"{status} {kind} incident")

    first = point("tcp", lambda r: r["state"] == "healthy" and r["latency_ms"], "TLS delay")
    loss = point("udp", lambda r: r["loss_pct"] == 25, "DTLS loss history")
    assert first["latency_ms"] >= 60 and first["failure_pct"] == 0 and first["active"] == 0
    assert loss["failure_pct"] == 0 and loss["latency_ms"] > 0 and loss["state"] == "healthy"
    assert any(n["online"] and n["tcp"] == n["udp"] == 0 for n in series())
    check_catalog(True)
    assert api(incidents)["total"] == 0
    print("PASS 5s history distinguishes 25% loss, 0% failed handshakes and missing TCP loss", flush=True)

    # Stop dropping UDP replies as TCP fails. Keep failing through another
    # retry to check that multiple bad reports only open one incident.
    relay.lose_udp = False
    relay.fail_tls = True
    _, tcp, _ = until(lambda: live("down"), "TLS circuit breaker")
    assert relay.failures >= 2 and tcp["consecutive_failures"] >= 2 and registered() == target_id
    down = point("tcp", lambda r: r["state"] == "down", "down sample")
    assert down["latency_ms"] is None and down["failure_pct"] > 0 and down["score"] == 0
    fault = event("route", "open", peak=3)
    assert fault["state"] == fault["severity"] == "down" and fault["peak_failure_pct"] > 0
    assert fault["group_id"] == group_id and fault["target_id"] == target_id
    assert fault["transport"] == "tcp" and fault["peak_loss_pct"] is None
    assert api(incidents)["total"] == 1
    print("PASS repeated TLS failures merge into one incident, healthy UDP and egress", flush=True)

    relay.fail_tls = False
    _, tcp, udp = until(lambda: live("healthy", 0), "TLS recovery and zero DTLS loss", timeout=50)
    assert tcp["consecutive_failures"] == 0 and udp["loss_samples"] == 20
    recovered = point("tcp", lambda r: r["at"] > down["at"] and r["state"] == "healthy",
                      "healthy sample after TLS failure")
    assert recovered["latency_ms"] >= 60
    point("udp", lambda r: r["at"] > loss["at"] and r["loss_pct"] == 0, "zero loss history")
    closed = event("route", "closed")
    assert closed["id"] == fault["id"] and closed["state"] == "healthy"
    assert closed["severity"] == "down" and closed["duration_sec"] > 0
    print("PASS automatic TLS recovery closes original event, DTLS window returns to 0% loss", flush=True)

    # Stop the source, leaving the target up. No synthetic clock, heartbeat or
    # backdated SQLite rows. Wait for the real 20-second online window.
    stop(children.pop("ingress"))
    offline = point("", lambda r: not r["online"], "ingress offline")
    assert all(offline[k] is None for k in ("tcp", "udp", "rx_bps", "tx_bps", "cpu", "memory", "disk"))
    outage = event("node", "open")
    assert outage["state"] == "offline" and api(incidents)["total"] == 2
    check_catalog(False)
    before = {t: series(t) for t in ("", "tcp", "udp")}
    print("PASS stopped ingress recorded offline with missing readings, one node incident", flush=True)

    # A tight range must isolate the original five-second observation.
    # A coarse chart must still flag the fault among healthy samples.
    at = down["at"]
    window = api(f"{base}&from={at}&to={at + 4}{link}tcp")
    assert window["routes"] == [down]
    coarse = api(f"{base}&range=30d{link}tcp")
    step = coarse["step"]
    assert step > window["step"] and any(r["at"] == at - at % step and r["state"] == "down"
                                         for r in coarse["routes"])
    print("PASS custom interval isolates the failure, 30-day aggregation preserves it", flush=True)

    stop(children.pop("panel"))
    database = (root / "panel" / "qa.db").as_uri() + "?mode=ro"
    with contextlib.closing(sqlite3.connect(database, uri=True)) as db:
        assert db.execute("PRAGMA quick_check").fetchone() == ("ok",)
        assert db.execute("SELECT count(*) FROM incidents").fetchone() == (2,)
        count = db.execute("SELECT count(*) FROM history_points").fetchone()[0]
        assert count >= sum(map(len, before.values()))
    start_panel()
    # Verify persistence before a new ingress can send any samples.
    check_catalog(False)
    for name, rows in before.items():
        after = series(name)
        assert all(r in after for r in rows), f"changed or missing {name or 'node'} history"
    assert event("route", "closed")["id"] == fault["id"]
    assert event("node", "open")["id"] == outage["id"]
    print(f"PASS SQLite restart with {count} points, historical routes and both event IDs intact", flush=True)

    launch("ingress", "nodeclient", group=ingress)
    assert until(lambda: live("healthy", 0), "reconnected ingress")[0] == source_id
    point("", lambda r: r["at"] > offline["at"] and r["online"], "online sample after recovery")
    online = event("node", "closed")
    assert online["id"] == outage["id"] and online["state"] == "online"
    check_catalog(True)
    assert api(incidents + "?status=open")["total"] == 0
    page = api(incidents + "?status=closed&page_size=1&page=2")
    assert page["total"] == 2 and len(page["incidents"]) == 1
    assert api(incidents + "?transport=udp")["total"] == 0
    print("PASS same ingress ID back online, 2 closed incidents and 0 open", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bin", "--bin-dir", type=Path, default=BIN,
                        help="directory containing panel and nodeclient (default: project bin/)")
    args = parser.parse_args()
    if not __debug__:
        parser.error("run without -O so the checks are enabled")
    os.umask(0o077)
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    with tempfile.TemporaryDirectory(prefix="fwdpanel-history-") as work:
        with contextlib.ExitStack() as cleanup:
            exercise(cleanup, Path(work), args.bin.resolve())
