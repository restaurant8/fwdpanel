#!/usr/bin/env python3
"""Check real node identities, pin rotation and multiplexing in an isolated loopback panel."""
import argparse
import contextlib
import http.client
import json
import os
from pathlib import Path
import re
import secrets
import select
import socket
import socketserver
import sqlite3
import subprocess
import tempfile
import threading
import time


HOST = "127.0.0.1"
BIN = Path(__file__).resolve().parents[1] / "bin"
SIZE = 32 * 1024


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
    """Relay opaque TCP to a real loopback node. Redirect only future connections."""

    def __init__(self, stack):
        self.reserved = reserve(stack)
        self.address = self.destination = self.reserved.getsockname()
        self.lock = threading.Lock()
        self.dials = self.sent = 0
        self.port = serve(stack, self.relay)

    def relay(self, client, _peer, _server):
        with contextlib.suppress(OSError), socket.create_connection(self.destination, 3) as node:
            with self.lock:
                self.dials += 1
            while True:
                ready, _, _ = select.select((client, node), [], [], 60)
                if not ready:
                    return
                for source in ready:
                    data = source.recv(65536)
                    if not data:
                        return
                    if source is client:
                        with self.lock:
                            self.sent += len(data)
                        node.sendall(data)
                    else:
                        client.sendall(data)


def stop(proc):
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()


def exchange(sock):
    data = secrets.token_bytes(SIZE)
    sock.sendall(data)
    answer = bytearray()
    while len(answer) < len(data):
        part = sock.recv(len(data) - len(answer))
        if not part:
            raise ConnectionError("stream closed before echo")
        answer.extend(part)
    assert answer == data, "corrupt echo"


def exercise(stack, root, binaries):
    panel = reserve(stack)
    panel_port = panel.getsockname()[1]
    origin = f"http://{HOST}:{panel_port}"
    password = secrets.token_hex(24)
    token = ""
    children = {}
    accepted = 0
    accept_lock = threading.Lock()

    def echo(sock, _peer, _server):
        nonlocal accepted
        with accept_lock:
            accepted += 1
        with contextlib.suppress(OSError):
            while True:
                data = sock.recv(65536)
                if not data:
                    return
                sock.sendall(data)

    def launch(name, binary, *args, group=None, **settings):
        home = root / name
        home.mkdir(mode=0o700, exist_ok=True)  # Reuse the node ID across restarts.
        if group:
            (home / "config.yml").write_text(
                f'base-url: {origin}\ntoken: {json.dumps(group["token"])}\n')
            args = ("-name", name, "-connect-host", HOST, *args)
        # Disable background probes so every relay connection is test traffic.
        env = dict(PATH=os.environ["PATH"], HOME=str(home), LOCAL_DEMO="1", HEALTH_CHECK="0",
                   DISABLE_EXECUTE="1", BIND_INBOUND=HOST, BIND_OUTBOUND_4=HOST, **settings)
        proc = subprocess.Popen([binaries / binary, *args], cwd=home, env=env,
                                stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                                stderr=subprocess.DEVNULL)
        children[name] = proc
        stack.callback(stop, proc)

    def until(check, label):
        end = time.monotonic() + 35
        while time.monotonic() < end:
            for name, proc in children.items():
                if proc.poll() is not None:
                    raise RuntimeError(f"{name} exited with status {proc.returncode}")
            try:
                result = check()
                if result:
                    return result
            except (OSError, http.client.HTTPException):
                pass
            time.sleep(0.15)
        raise RuntimeError("Timeout waiting for " + label)

    def api(path, data=None, method=None):
        headers = {"Content-Type": "application/json", "Authorization": "Bearer " + token}
        body = json.dumps(data) if data is not None else None
        with contextlib.closing(http.client.HTTPConnection(HOST, panel_port, timeout=3)) as conn:
            conn.request(method or ("GET" if data is None else "POST"), "/api/v1/" + path, body, headers)
            res = conn.getresponse()
            if res.status != 200:
                raise RuntimeError(f"{path} returned HTTP {res.status}")
            return json.load(res)

    def start_panel():
        launch("panel", "panel", "-listen", f"{HOST}:{panel_port}", "-db", "qa.db",
               "-update-repo=", "-allow-register=false", PANEL_ADMIN_PASSWORD=password)
        until(lambda: api("site"), "panel")

    panel.close()
    start_panel()
    token = api("auth/login", dict(username="admin", password=password))["token"]
    ingress = api("admin/groups", dict(name="entry", type="in", ratio=1, direct_policy=1))
    group = api("admin/groups", dict(name="pair", type="out", ratio=1, tunnel_proto="tls_simple"))
    api(f"admin/groups/{ingress['id']}/config", dict(disable_udp=True, max_fail=30), "PUT")
    target = serve(stack, echo)
    a, b = Link(stack), Link(stack)
    db = stack.enter_context(contextlib.closing(
        sqlite3.connect((root / "panel/qa.db").as_uri() + "?mode=ro", uri=True)))

    def configure(mux):
        api(f"admin/groups/{group['id']}/config",
            dict(mux=mux, tls=dict(sni="identity.test", alpn=["node-test"])), "PUT")

    def add_rule(name):
        listener = reserve(stack)
        port = listener.getsockname()[1]
        api("rules", dict(name=name, in_group_id=ingress["id"], out_group_id=group["id"],
                          listen_port=port, targets=f"{HOST}:{target}"))
        listener.close()
        return port

    def start_exit(name, link):
        link.reserved.close()
        launch(name, "nodeclient", "-o", "-multi-listen=false", "-tls-port", str(link.address[1]),
               "-connect-tls-port", str(link.port), group=group)

    def identities():
        return {name: (node, pin, port) for name, node, pin, port in db.execute(
            "SELECT name, id, tls_spki, tls_port FROM nodes")}

    def registered():
        nodes = identities()
        return all(name in nodes and nodes[name][2] == link.port for name, link in [("a", a), ("b", b)])

    def request(port):
        with socket.create_connection((HOST, port), timeout=3) as client:
            exchange(client)
        return True

    configure(False)
    port = add_rule("identity")
    start_exit("a", a)
    start_exit("b", b)
    until(registered, "both advertised TLS ports")
    launch("entry", "nodeclient", group=ingress)

    def open_pair():
        # Keep one stream on each node. Count only bulk traffic on the opaque
        # relays, so a failed attempt followed by a retry cannot fake a pair.
        sessions = {}
        with contextlib.ExitStack() as trial:
            for _ in range(2):
                before = (a.sent, b.sent)
                client = trial.enter_context(socket.create_connection((HOST, port), timeout=4))
                exchange(client)
                used = [link for link, old in zip((a, b), before) if link.sent - old >= SIZE]
                assert len(used) == 1, "unexpected number of routes carrying an echo"
                sessions[used[0]] = client
            if len(sessions) == 2:
                return trial.pop_all(), sessions[a], sessions[b]

    cleanup, _, _ = until(open_pair, "successful forwarding on both original paths")
    cleanup.close()
    initial = identities()
    pins = {row[1] for row in initial.values()}
    assert len(pins) == 3 and all(re.fullmatch("[0-9a-f]{64}", pin) for pin in pins)
    print("PASS three distinct node identities and both authorized TLS paths", flush=True)

    # Same group, same HMAC secret and same target permissions. Only the identities differ.
    a.destination, b.destination = b.address, a.address
    before = (a.dials, b.dials)
    prior = accepted
    with socket.create_connection((HOST, port), timeout=5) as client:
        with contextlib.suppress(ConnectionResetError, BrokenPipeError):
            client.sendall(secrets.token_bytes(128))
            assert client.recv(1) == b"", "unexpected data from mismatched peer"
    assert a.dials > before[0] and b.dials > before[1], "both misrouted paths must be attempted"
    assert accepted == prior, "a wrong identity reached the business target"
    print("PASS crossed same-group endpoints rejected, zero target connections", flush=True)

    a.destination, b.destination = a.address, b.address
    configure(True)
    barrier = add_rule("mux")
    until(lambda: request(barrier), "new rule after enabling multiplexing")
    cleanup, first, second = until(open_pair, "one multiplexed stream on each exit")
    with cleanup:
        before = (a.dials, b.dials)
        extra = add_rule("refresh")
        until(lambda: request(extra), "live rule refresh")
        exchange(first)
        exchange(second)
        stop(children.pop("panel"))
        request(port)
        exchange(first)
        exchange(second)
        last = dict(db.execute("SELECT name, last_seen FROM nodes"))
        start_panel()
        until(lambda: all(last[name] != stamp for name, stamp in db.execute(
            "SELECT name, last_seen FROM nodes")), "all three nodes resynced")
        assert identities() == initial, "panel restart changed node identity"
        exchange(first)
        exchange(second)
        request(port)
        assert before == (a.dials, b.dials), "a healthy multiplexed connection was replaced"
        print("PASS rule refresh and panel restart preserved both sessions and multiplexing", flush=True)

        stop(children.pop("a"))
        exchange(second)
        start_exit("a", a)
        until(lambda: registered() and identities()["a"][1] != initial["a"][1], "new exit pin")
        current = identities()
        assert current["a"][0] == initial["a"][0] and current["b"] == initial["b"]
        assert current["entry"] == initial["entry"]

        def via_new_identity():
            sent = a.sent
            request(port)
            return a.sent - sent >= SIZE

        until(via_new_identity, "successful traffic to the restarted exit")
        exchange(second)
        print("PASS same node ID, rotated pin, fresh TLS forwarding and sibling stream intact", flush=True)

    stop(children.pop("entry"))
    launch("entry", "nodeclient", group=ingress)
    cleanup, _, _ = until(open_pair, "both exits accepting the restarted client")
    cleanup.close()
    final = identities()
    assert final["entry"][0] == initial["entry"][0] and final["entry"][1] != initial["entry"][1]
    assert final["a"] == current["a"] and final["b"] == current["b"]
    print("PASS rotated client identity accepted by both exits", flush=True)


if __name__ == "__main__":
    if not __debug__:
        raise SystemExit("Run without -O so the checks are enabled.")
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bin-dir", type=Path, default=BIN)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory() as work, contextlib.ExitStack() as cleanup:
        exercise(cleanup, Path(work).resolve(), args.bin_dir.resolve())
