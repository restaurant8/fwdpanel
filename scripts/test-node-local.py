#!/usr/bin/env python3
"""Exercise a real panel, ingress, egress, failover and loopback targets without touching the demo."""
import contextlib
import http.server
import json
import os
from pathlib import Path
import secrets
import socket
import socketserver
import sqlite3
import subprocess
import tempfile
import threading
import time
import urllib.error
import urllib.request


class Web(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.send_header("Content-Length", str(len(self.server.marker)))
        self.end_headers()
        self.wfile.write(self.server.marker)

    def log_message(self, *_):
        pass


class Echo(socketserver.BaseRequestHandler):
    def handle(self):
        packet, sock = self.request
        sock.sendto(b"echo:" + packet, self.client_address)


HOST = "127.0.0.1"
BIN = Path(__file__).resolve().parents[1] / "bin"


def until(check, label):
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        try:
            if check():
                return
        except (OSError, http.client.HTTPException):
            pass
        time.sleep(0.15)
    raise RuntimeError("Timeout waiting for " + label)


def reserve_ports(count):
    with contextlib.ExitStack() as held:
        ports = []
        for _ in range(count):
            s = held.enter_context(socket.socket())
            s.bind((HOST, 0))
            port = s.getsockname()[1]
            u = held.enter_context(socket.socket(socket.AF_INET, socket.SOCK_DGRAM))
            u.bind((HOST, port))
            ports.append(port)
        return ports


def stop(proc):
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=6)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()


def exercise(stack, root):
    marker = secrets.token_hex(24).encode()
    web = stack.enter_context(http.server.ThreadingHTTPServer((HOST, 0), Web))
    web.marker = marker
    udp = stack.enter_context(socketserver.UDPServer((HOST, 0), Echo))
    for server in (web, udp):
        threading.Thread(target=server.serve_forever, daemon=True).start()
        stack.callback(server.shutdown)
    panel, website, echo, reverse, fixed = reserve_ports(5)
    origin = f"http://{HOST}:{panel}"
    client = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    auth = ""
    children = []

    def launch(name, command, *args, **settings):
        home = root/name
        home.mkdir(exist_ok=True)
        env = {"PATH": os.environ["PATH"], "HOME": str(home), "LOCAL_DEMO": "1",
               "DISABLE_EXECUTE": "1", "BIND_INBOUND": HOST, **settings}
        log = stack.enter_context((home/"test.log").open("w"))
        proc = subprocess.Popen([BIN/command, *args], cwd=home, env=env, stdout=log, stderr=log)
        children.append(proc)
        stack.callback(stop, proc)

    def api(path, data=None, method=None):
        body = json.dumps(data).encode() if data is not None else None
        request = urllib.request.Request(origin+"/api/v1/"+path, data=body, method=method,
            headers={"Content-Type": "application/json", "Authorization": "Bearer " + auth})
        with client.open(request, timeout=3) as response:
            return json.load(response)

    password = secrets.token_hex(16)
    def launch_panel():
        launch("panel", "panel", "-listen", f"{HOST}:{panel}", "-db", "qa.db", "-update-repo=",
               PANEL_ADMIN_PASSWORD=password)
    launch_panel()
    until(lambda: api("site") and children[0].poll() is None, "new panel")
    auth = api("auth/login", dict(username="admin", password=password))["token"]
    admin_auth = auth
    ingress = api("admin/groups", dict(type="in", name="in", ratio=1, direct_policy=1))
    outgoing = dict(type="out", name="out", ratio=1, tunnel_proto="direct")
    group = api("admin/groups", outgoing)
    path = "admin/groups/" + str(group["id"])
    for port, server in [(website, web), (echo, udp)]:
        api("rules", dict(name=f"Test {port}", in_group_id=ingress["id"], out_group_id=group["id"],
            listen_port=port, targets=f"{HOST}:{server.server_address[1]}"))
    launch("out", "nodeclient", "-o", "-t", group["token"], "-u", origin, "-connect-host", HOST)
    db = stack.enter_context(contextlib.closing(sqlite3.connect(root/"panel/qa.db")))

    def ports():
        return db.execute("SELECT tunnel_port,direct_port,ws_port,tls_port,udp_port "
                          "FROM nodes WHERE group_id=?", (group["id"],)).fetchone()

    until(lambda: ports() and all(ports()), "all listeners")
    initial = ports()
    assert len(set(initial[1:4])) == 3, initial
    launch("in", "nodeclient", "-t", ingress["token"], "-u", origin, "-rev-port", str(reverse),
           "-connect-host", HOST)

    def roundtrip():
        with client.open(f"http://{HOST}:{website}/", timeout=2) as response:
            if response.read() != marker:
                return False
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as sock:
            sock.settimeout(2)
            sock.sendto(marker, (HOST, echo))
            return sock.recv(512) == b"echo:" + marker

    def check(label, column, stream=False):
        def ready():
            active = ports()
            return active[0] == active[column] and all(active[:4]) and (active[4] == 0) == stream
        until(ready, label + " port")
        until(roundtrip, label + " forwarding")
        assert all(proc.poll() is None for proc in children)
        print("PASS", label, "HTTP + UDP", flush=True)

    def switch(protocol):
        outgoing["tunnel_proto"] = protocol
        api(path, outgoing, "PUT")
        time.sleep(0.9)  # WS and CONNECT share a port, allow the live config push to arrive.

    check("direct", 1)
    def loss_ready():
        return any(r["transport"] == "udp" and r["loss_samples"] >= 4 and r["samples"] > 0
                   and r["state"] == "healthy" and r["loss_pct"] == 0
                   for s in api("admin/routes")["sources"] for r in s["routes"])
    until(loss_ready, "DTLS round-trip samples")
    print("PASS authenticated UDP probe replies, no loss on loopback", flush=True)
    for proto, column in [("ws", 2), ("http", 2), ("tls_simple", 3), ("direct", 1)]:
        switch(proto)
        check(proto, column)
        assert ports()[1:] == initial[1:]
    # Force a hot configuration conflict. The other listeners must survive, and the
    # same process must acquire the fixed port after it becomes available again.
    with socket.socket() as blocked:
        blocked.bind((HOST, fixed))
        blocked.listen()
        api(path+"/config", dict(tunnel_port=fixed), "PUT")
        until(lambda: ports()[1] == 0, "occupied direct port withdrawn")
        assert all(p.poll() is None for p in children)
        assert ports()[2:4] == initial[2:4], "unrelated listeners changed"
    print("PASS occupied port withdrawn, other listeners preserved", flush=True)
    until(lambda: ports()[0] == fixed, "fixed port")
    check("fixed", 1)
    api(path+"/config", dict(connect_type="static", connect_address=HOST), "PUT")
    check("static", 1, True)
    assert ports()[0] == fixed
    api(path+"/config", {}, "PUT")
    check("dynamic", 1)
    switch("tls_simple")
    check("TLS", 3)
    api(f"admin/groups/{ingress['id']}/config", dict(reverse_group=[group["id"]]), "PUT")
    for role, log in [("out", "已通过反向隧道连到入口"), ("in", "已通过反向隧道连入")]:
        until(lambda: log in (root/role/"test.log").read_text(), "reverse " + role)
    # With normal dialing unavailable, both payloads must use the reverse session.
    with socket.socket() as unused:
        unused.bind((HOST, 0))
        api(path+"/config", dict(connect_type="static", connect_address=HOST,
            connect_port=unused.getsockname()[1]), "PUT")
        check("reverse TLS", 3, True)

    # Personal groups must work with a normal account, including a primary with no route.
    account = dict(username="owner", password=secrets.token_hex(12))
    api("admin/users", dict(**account, enabled=True, allow_device=True))
    auth = api("auth/login", account)["token"]
    backup = api("user/egress", dict(name="Backup", tunnel_proto="tls_simple"))
    primary = api("user/egress", dict(name="Primary", tunnel_proto="tls_simple",
        failover_group_id=backup["id"]))
    edited = api("user/egress/" + str(primary["id"]),
        dict(config=dict(schedule="smart", mux=False, udp_over_tcp=True, tls=dict(alpn=["http/1.1"]))), "PUT")
    assert edited["failover_group_id"] == backup["id"]
    assert json.loads(edited["config"])["mux"] is False
    assert json.loads(edited["config"])["schedule"] == "smart"
    try:
        api("admin/routes")
        raise AssertionError("personal account could see administrative routes")
    except urllib.error.HTTPError as err:
        assert err.code == 403
    website, echo = reserve_ports(2)
    for port, server in [(website, web), (echo, udp)]:
        api("rules", dict(name=f"Failover {port}", in_group_id=ingress["id"], out_group_id=primary["id"],
            listen_port=port, targets=f"{HOST}:{server.server_address[1]}"))

    def add_node(role, target):
        launch(role, "nodeclient", "-o", "-t", target["token"], "-u", origin, "-connect-host", HOST)
        until(lambda: db.execute("SELECT 1 FROM nodes WHERE group_id=? AND tls_port>0",
              (target["id"],)).fetchone(), role)
        return children[-1]

    secondary = add_node("backup", backup)
    until(roundtrip, "personal backup with missing primary")
    print("PASS personal backup only, HTTP + UDP", flush=True)
    first = add_node("primary", primary)
    stop(secondary)
    until(roundtrip, "personal primary with unreachable backup")
    print("PASS personal primary only, HTTP + UDP", flush=True)
    stop(first)
    add_node("recovered", backup)
    until(roundtrip, "personal failover after losing primary")
    print("PASS personal failover after primary shutdown, HTTP + UDP", flush=True)

    auth = admin_auth
    stop(children[0])
    for _ in range(3):
        assert roundtrip(), "forwarding interrupted while panel offline"
        time.sleep(0.75)
    print("PASS panel offline, 3 HTTP + UDP round trips", flush=True)
    launch_panel()
    def refreshed():
        return any(s["online"] and s["reporting"] and
                   any(r["group_id"] == backup["id"] and r["backup"] and r["state"] == "healthy"
                       for r in s["routes"]) for s in api("admin/routes")["sources"])
    until(refreshed, "fresh report after panel restart")
    until(roundtrip, "forwarding after panel restart")
    print("PASS panel restart, automatic reconnect, routing metrics and HTTP + UDP", flush=True)


if __name__ == "__main__":
    if not __debug__:
        raise SystemExit("Run without -O so the checks are enabled.")
    with tempfile.TemporaryDirectory() as work, contextlib.ExitStack() as cleanup:
        exercise(cleanup, Path(work))
