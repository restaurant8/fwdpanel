#!/usr/bin/env python3
"""Exercise real TLS scheduling on loopback. Run after building panel and nodeclient."""
import argparse
import contextlib
import http.client
import http.server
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
PAYLOAD = 32 * 1024


def serve(stack, handler):
    server = stack.enter_context(socketserver.ThreadingTCPServer((HOST, 0), handler))
    server.daemon_threads = True
    threading.Thread(target=server.serve_forever, args=(0.05,), daemon=True).start()
    stack.callback(server.shutdown)
    return server.server_address[1]


def reserve(stack):
    sock = stack.enter_context(socket.socket())
    sock.bind((HOST, 0))
    return sock


class Echo(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        # One long-lived connection, roughly 10 Mbps. The relay counts only
        # large client uploads as POSTs, so new decisions remain observable.
        if self.path != "/load":
            self.send_error(404)
            return
        with contextlib.suppress(OSError):
            self.send_response(200)
            self.end_headers()
            chunk = bytes(64 * 1024)
            for _ in range(800):
                self.wfile.write(chunk)
                time.sleep(0.05)

    def do_POST(self):
        if int(self.headers.get("Content-Length", 0)) != PAYLOAD:
            self.send_error(400)
            return
        data = self.rfile.read(PAYLOAD)
        self.send_response(200)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *_):
        pass


class Link:
    """One TCP relay per egress. Faults affect new handshakes only."""

    def __init__(self, stack, delay=0):
        self.listener = reserve(stack)
        self.target = self.listener.getsockname()
        self.delay = delay
        self.lock = threading.Lock()
        self.mode = "forward"
        self.requests = self.probes = self.faults = 0
        self.port = serve(stack, self.handle)

    def handle(self, client, _peer, _server):
        with self.lock:
            mode = self.mode
            if mode != "forward":
                self.faults += 1
        with contextlib.suppress(OSError):
            if mode == "close":
                return  # TCP accept succeeds, TLS immediately fails.
            if mode == "stall":
                client.settimeout(15)
                while client.recv(4096):  # Never reply to ClientHello.
                    pass
                return
            if self.delay:
                time.sleep(self.delay)
            with socket.create_connection(self.target, timeout=3) as upstream:
                sockets = (client, upstream)
                sent = received = 0
                while True:
                    ready, _, _ = select.select(sockets, [], [], 10)
                    if not ready:
                        return
                    for src in ready:
                        packet = src.recv(65536)
                        if not packet:
                            if received and sent < PAYLOAD:
                                with self.lock:
                                    self.probes += 1
                            return
                        if src is client:
                            # Mux is disabled. Only an echo POST exceeds this
                            # threshold, even with concurrent TLS health probes.
                            if sent < PAYLOAD <= sent + len(packet):
                                with self.lock:
                                    self.requests += 1
                            sent += len(packet)
                            upstream.sendall(packet)
                        else:
                            received += len(packet)
                            client.sendall(packet)


def stop(proc):
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=3)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()


def exercise(stack, root, binaries):
    children = {}
    panel = reserve(stack)
    panel_port = panel.getsockname()[1]
    origin = f"http://{HOST}:{panel_port}"
    token = ""

    def launch(name, binary, *args, group=None, **settings):
        home = root / name
        home.mkdir(mode=0o700)
        if group:
            # The temporary group token stays out of argv and test logs.
            (home / "config.yml").write_text(
                f'base-url: {origin}\ntoken: {json.dumps(group["token"])}\n')
            args = ("-name", name, "-connect-host", HOST, *args)
        env = dict(PATH=os.environ["PATH"], HOME=str(home), LOCAL_DEMO="1",
                   DISABLE_EXECUTE="1", BIND_INBOUND=HOST, BIND_OUTBOUND_4=HOST, **settings)
        proc = subprocess.Popen([binaries / binary, *args], env=env, cwd=home,
                                stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                                stderr=subprocess.DEVNULL)
        stack.callback(stop, proc)
        children[name] = proc

    def check_children():
        for name, proc in children.items():
            if proc.poll() is not None:
                raise RuntimeError(f"{name} exited with status {proc.returncode}")

    def until(check, label, timeout=24, interval=0.1):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            check_children()
            result = check()
            if result:
                return result
            time.sleep(interval)
        raise RuntimeError("Timeout waiting for " + label)

    def api(path, data=None, method=None):
        method = method or ("GET" if data is None else "POST")
        headers = {"Content-Type": "application/json", "Authorization": "Bearer " + token}
        body = json.dumps(data) if data is not None else None
        with contextlib.closing(http.client.HTTPConnection(HOST, panel_port, timeout=3)) as conn:
            conn.request(method, "/api/v1/" + path, body, headers)
            res = conn.getresponse()
            if res.status != 200:
                raise RuntimeError(f"{method} {path} returned HTTP {res.status}")
            return json.load(res)

    def ready():
        try:
            return api("site")
        except ConnectionRefusedError:
            return False

    password = secrets.token_hex(24)
    panel.close()
    launch("panel", "panel", "-listen", f"{HOST}:{panel_port}", "-db", "qa.db",
           "-update-repo=", "-allow-register=false", PANEL_ADMIN_PASSWORD=password)
    until(ready, "panel")
    token = api("auth/login", dict(username="admin", password=password))["token"]
    api("admin/routes")  # Fail early with older binaries.
    ingress = api("admin/groups", dict(name="ingress", type="in", ratio=1, direct_policy=1))
    out = dict(type="out", ratio=1, tunnel_proto="tls_simple")
    backup = api("admin/groups", dict(out, name="backup"))
    primary = api("admin/groups", dict(out, name="primary", failover_group_id=backup["id"]))

    def configure(group, **config):
        api(f"admin/groups/{group['id']}/config", config, "PUT")

    configure(ingress, disable_udp=True, max_fail=2, fail_timeout_sec=5)
    configure(primary, schedule="latency", mux=False)
    configure(backup, schedule="latency", mux=False)
    target = serve(stack, Echo)
    listener = reserve(stack)
    port = listener.getsockname()[1]
    api("rules", dict(name="echo", in_group_id=ingress["id"], out_group_id=primary["id"],
                      listen_port=port, targets=f"{HOST}:{target}"))

    fast, slow, spare = Link(stack), Link(stack, delay=0.12), Link(stack)
    links = {"fast": fast, "slow": slow, "spare": spare}
    for name, link in links.items():
        link.listener.close()
        launch(name, "nodeclient", "-o", "-multi-listen=false", "-tls-port", str(link.target[1]),
               "-connect-tls-port", str(link.port), group=backup if link is spare else primary)

    def registered():
        nodes = {n["name"]: n for n in api("admin/nodes") if n["online"]}
        return nodes if all(name in nodes and nodes[name]["tls_port"] == link.port
                            for name, link in links.items()) else None

    nodes = until(registered, "three advertised TLS relay ports")
    capacities = {"fast": 20, "slow": 2000}

    def set_capacity(name, capacity):
        api(f"admin/nodes/{nodes[name]['id']}/capacity", dict(capacity_mbps=capacity), "PUT")

    for name, capacity in capacities.items():
        set_capacity(name, capacity)
    listener.close()
    launch("ingress", "nodeclient", group=ingress)

    def routes():
        for source in api("admin/routes")["sources"]:
            if source["name"] == "ingress" and source["online"] and source["reporting"]:
                assert source["active_checks"] and not source.get("truncated")
                return {r["node_name"]: r for r in source["routes"] if r["transport"] == "tcp"}
        return {}

    def wait_routes(predicate, label):
        def check():
            rows = routes()
            return rows if rows.keys() == links.keys() and predicate(rows) else None
        return until(check, label, interval=0.25)

    def policy(mode, capacity):
        # The panel can reflect a policy before the node receives its sync
        # response. Wait for a fresh probe report after changing the policy.
        previous = routes()["fast"]
        if previous["capacity_mbps"] != capacity:
            set_capacity("fast", capacity)
        if previous["schedule"] != mode:
            configure(primary, schedule=mode, mux=False)
        return wait_routes(lambda rs: rs["fast"]["last_check"] > previous["last_check"] and
                           rs["fast"]["capacity_mbps"] == capacity and
                           all(rs[n]["schedule"] == mode for n in capacities), "live " + mode)

    def forward(expected, count=1):
        for i in range(count):
            if i:
                time.sleep(0.03)  # Let both sides release the previous connection.
            before = {name: link.requests for name, link in links.items()}
            body = secrets.token_bytes(PAYLOAD)
            with contextlib.closing(http.client.HTTPConnection(HOST, port, timeout=3)) as conn:
                conn.request("POST", "/echo", body)
                response = conn.getresponse()
                assert response.status == 200 and response.read() == body, "HTTP echo mismatch"
            used = [name for name, link in links.items() if link.requests > before[name]]
            assert used == [expected], f"expected {expected}, forwarded via {used}"

    rows = wait_routes(lambda rs: all(r["state"] == "healthy" and r["samples"] > 0
                                      for r in rs.values()), "three healthy TLS paths")
    for name, row in rows.items():
        assert row["node_id"] == nodes[name]["id"] and row["schedule"] == "latency"
        assert row["backup"] == (name == "spare")
        if name in capacities:
            assert row["capacity_mbps"] == capacities[name]
    gap = rows["slow"]["latency_ms"] - rows["fast"]["latency_ms"]
    assert gap >= 70, f"measured latency gap only {gap} ms"
    forward("fast", 6)
    print(f"PASS latency, measured gap {gap:.1f} ms, 6/6 via fast", flush=True)

    rows = policy("bandwidth", capacities["fast"])
    assert rows["fast"]["selected"] == fast.requests and rows["fast"]["rate_bps"] > 0
    forward("slow", 6)
    print("PASS bandwidth, 6/6 via higher-capacity delayed node", flush=True)

    policy("smart", capacities["slow"])
    forward("fast", 3)
    policy("smart", capacities["fast"])
    forward("slow", 3)
    print("PASS smart prefers low latency at equal capacity and reacts to live capacity cuts", flush=True)

    # Use a real byte stream to separate measured load from nominal capacity.
    # Without throughput accounting, even with 1 active connection the faster
    # 5 Mbps path would still win over an idle 1 Mbps path (2/5 < 1/1).
    set_capacity("slow", 1)
    policy("bandwidth", 5)
    forward("fast")
    time.sleep(0.15)
    with contextlib.closing(http.client.HTTPConnection(HOST, port, timeout=4)) as conn:
        conn.request("GET", "/load")
        with contextlib.closing(conn.getresponse()) as response:
            assert response.status == 200
            exiting = threading.Event()

            def drain():
                while not exiting.is_set() and response.read(65536):
                    pass

            reader = threading.Thread(target=drain, daemon=True)
            reader.start()
            try:
                rows = wait_routes(lambda rs: rs["fast"]["active"] == 1 and
                                   rs["fast"]["rate_bps"] > 5 * 125000 and
                                   rs["slow"]["capacity_mbps"] == 1, "real bandwidth saturation")
                forward("slow", 3)
                print(f"PASS measured {rows['fast']['rate_bps']/125000:.1f} Mbps on 5 Mbps reference, "
                      "3/3 new requests used the idle 1 Mbps route", flush=True)
                policy("least_load", 5)
                assert reader.is_alive() and routes()["fast"]["active"] == 1
                forward("slow", 3)
                print("PASS least-load, 3/3 via idle node while first stream survives policy change", flush=True)
            finally:
                exiting.set()
                reader.join(2)
    policy("bandwidth", 5)
    wait_routes(lambda rs: rs["fast"]["active"] == 0 and
                rs["fast"]["rate_bps"] < 2 * 125000, "throughput decay")
    forward("fast", 3)
    print("PASS bandwidth returns to the larger route as real traffic subsides", flush=True)
    set_capacity("slow", capacities["slow"])
    policy("smart", capacities["fast"])

    # Leave control connections intact. A stalled TLS handshake must fail
    # active probes even though the TCP listener always accepts connections.
    slow.mode = "stall"
    rows = wait_routes(lambda rs: rs["slow"]["state"] == "down", "stalled TLS egress down")
    assert slow.faults >= 2 and rows["slow"]["consecutive_failures"] >= 2
    assert rows["slow"]["selected"] == slow.requests and rows["slow"]["failure_pct"] > 0
    assert rows["slow"]["retry_at"] > rows["slow"]["last_check"]
    forward("fast")
    print("PASS stalled TLS isolated by active probes, remaining primary serves HTTP", flush=True)

    # Start just after a successful health check so no other probe consumes
    # the one injected failure between these two requests.
    probes = fast.probes
    until(lambda: fast.probes > probes, "fresh fast probe")
    fast.mode = "close"
    forward("spare")
    fast.mode = "forward"
    forward("fast")
    print("PASS one handshake failure stays below max_fail=2", flush=True)

    fast.mode = "close"
    attempts = fast.faults
    forward("spare", 3)
    assert fast.faults == attempts + 2, "third request should skip the failed primary"
    rows = wait_routes(lambda rs: all(rs[n]["state"] == "down" for n in capacities),
                       "both primary links down")
    assert rows["fast"]["consecutive_failures"] >= 2 and rows["spare"]["state"] == "healthy"
    assert registered(), "egress control connection lost during fault injection"
    attempts = fast.faults + slow.faults
    forward("spare", 6)
    assert fast.faults + slow.faults <= attempts + 2, "down nodes retried per request"
    print("PASS primary group down, backup serves HTTP without per-request retries", flush=True)

    probes = fast.probes
    fast.mode = "forward"
    until(lambda: fast.probes > probes, "first successful recovery probe")
    forward("spare")
    rows = wait_routes(lambda rs: rs["fast"]["state"] == "healthy", "automatic failback")
    assert fast.probes >= probes + 2 and rows["fast"]["consecutive_failures"] == 0
    assert rows["spare"]["selected"] == spare.requests
    forward("fast", 3)
    check_children()
    print("PASS first good probe held back, second restores primary without restart", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bin", "--bin-dir", type=Path, default=BIN,
                        help="directory containing panel and nodeclient (default: project bin/)")
    args = parser.parse_args()
    if not __debug__:
        parser.error("run without -O so the checks are enabled")
    os.umask(0o077)
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    with tempfile.TemporaryDirectory(prefix="fwdpanel-scheduling-") as work:
        with contextlib.ExitStack() as cleanup:
            exercise(cleanup, Path(work), args.bin.resolve())
