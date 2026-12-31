#!/usr/bin/env python3
"""Real cold boot of both ends of a TLS + DTLS tunnel, with the panel offline."""
import argparse
import contextlib
import http.client
import json
import os
from pathlib import Path
import secrets
import socket
import socketserver
import subprocess
import tempfile
import threading
import time

HOST = "127.0.0.1"


def free_port():
    with socket.socket() as sock:
        sock.bind((HOST, 0))
        return sock.getsockname()[1]


def target(stack, tag):
    def tcp(sock, *_):
        with contextlib.suppress(OSError):
            sock.sendall(tag + sock.recv(1024))

    def udp(request, peer, _):
        data, sock = request
        sock.sendto(tag + data, peer)

    server = stack.enter_context(socketserver.ThreadingTCPServer((HOST, 0), tcp))
    for s in (server, stack.enter_context(socketserver.UDPServer(server.server_address, udp))):
        threading.Thread(target=s.serve_forever, args=(0.05,), daemon=True).start()
        stack.callback(s.shutdown)
    return "%s:%s" % server.server_address


def run(root, stack, binaries):
    panel_port = free_port()
    origin = f"http://{HOST}:{panel_port}"
    admin = secrets.token_hex(20)
    processes = {}
    sequence = {}
    auth = ""

    def stop(name):
        proc = processes.pop(name, None)
        if proc and proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(4)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()

    def launch(name, *args, **env):
        home = root / name
        home.mkdir(exist_ok=True, mode=0o700)
        proc_env = dict(PATH=os.environ["PATH"], HOME=str(home), LOCAL_DEMO="1",
                        NO_PUBLIC_IP="1", HEALTH_CHECK="0", DISABLE_EXECUTE="1",
                        BIND_INBOUND=HOST, BIND_OUTBOUND_4=HOST, **env)
        sequence[name] = sequence.get(name, 0) + 1
        with (home / f"run-{sequence[name]}.log").open("wb") as log:
            processes[name] = subprocess.Popen([binaries / ("panel" if name == "panel" else "nodeclient"), *args],
                                               cwd=home, stdout=log, stderr=log, env=proc_env)
        stack.callback(stop, name)

    def wait(label, check, timeout=32):
        until = time.monotonic() + timeout
        while time.monotonic() < until:
            for name, proc in processes.items():
                assert proc.poll() is None, name + " exited"
            try:
                if check():
                    return
            except (OSError, http.client.HTTPException):
                pass
            time.sleep(0.1)
        raise AssertionError("timeout waiting for " + label)

    def api(path, data=None, method=None):
        with contextlib.closing(http.client.HTTPConnection(HOST, panel_port, timeout=3)) as conn:
            conn.request(method or ("GET" if data is None else "POST"), "/api/v1/" + path,
                         None if data is None else json.dumps(data),
                         {"Authorization": "Bearer " + auth, "Content-Type": "application/json"})
            response = conn.getresponse()
            if response.status != 200:
                raise AssertionError(f"{path} HTTP {response.status}")
            return json.load(response)

    def panel():
        nonlocal auth
        launch("panel", "-listen", f"{HOST}:{panel_port}", "-db", "panel.db",
               "-allow-register=false", "-update-repo=", PANEL_ADMIN_PASSWORD=admin)
        wait("panel", lambda: api("site"))
        auth = api("auth/login", dict(username="admin", password=admin))["token"]

    panel()
    check_dir = root / "preflight"
    check_dir.mkdir()
    subprocess.run([binaries / "nodeclient", "-check-panel", "-u", origin], check=True,
                   cwd=check_dir, timeout=15, env=dict(PATH=os.environ["PATH"], HOME=str(check_dir)))
    assert not (check_dir / "node_id").exists()
    group_in = api("admin/groups", dict(name="in", type="in", ratio=1, direct_policy=1))
    group_out = api("admin/groups", dict(name="out", type="out", ratio=1, tunnel_proto="tls_simple"))
    api(f"admin/groups/{group_out['id']}/config", dict(mux=True), "PUT")
    port = free_port()
    body = dict(name="restore", in_group_id=group_in["id"], out_group_id=group_out["id"],
                listen_port=port, targets=target(stack, b"A"))
    rule = "rules/" + str(api("rules", body)["id"])
    caches = [root / name / "node_id.recovery" for name in ("in", "out")]

    def nodes():
        for name, group, args in (("out", group_out, ["-o"]), ("in", group_in, [])):
            home = root / name
            home.mkdir(exist_ok=True, mode=0o700)
            (home / "config.yml").write_text(f'base-url: {origin}\ntoken: {json.dumps(group["token"])}\nrecovery-ttl: 1h\n')
            launch(name, "-name", name, "-connect-host", HOST, *args)

    def tcp(tag):
        msg = secrets.token_bytes(128)
        with socket.create_connection((HOST, port), timeout=1.5) as sock:
            sock.sendall(msg)
            return sock.recv(len(tag) + len(msg), socket.MSG_WAITALL) == tag + msg

    def udp(tag):
        msg = secrets.token_bytes(256)
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as sock:
            sock.settimeout(2)
            sock.sendto(msg, (HOST, port))
            return sock.recvfrom(1024)[0] == tag + msg

    def stopped():
        with socket.socket() as sock:
            sock.settimeout(1)
            return sock.connect_ex((HOST, port)) != 0

    nodes()
    wait("both recovery files and TLS", lambda: all(p.is_file() for p in caches) and tcp(b"A"))
    wait("initial UDP", lambda: udp(b"A"))
    for cache in caches:
        assert cache.stat().st_mode & 0o777 == 0o600
        assert all(group["token"].encode() not in cache.read_bytes() for group in (group_in, group_out))
    def metrics():
        nodes = [n for g in api("status") for n in g["nodes"]]
        return len(nodes) == 2 and all((n.get("status") or {}).get("panel_sync_ms", 0) > 0 for n in nodes)

    wait("sync latency from both nodes", metrics)
    print("PASS live TCP and UDP, both snapshots 0600", flush=True)
    stop("panel")
    wait("forwarding without panel", lambda: tcp(b"A") and udp(b"A"))
    stop("in")
    stop("out")
    assert stopped()
    start = time.monotonic()
    nodes()
    wait("cold TLS", lambda: tcp(b"A"))
    elapsed = time.monotonic() - start
    wait("cold UDP", lambda: udp(b"A"))
    for name in ("in", "out"):
        assert "已从本地恢复" in (root / name / "run-2.log").read_text()
    print(f"PASS cold restart without panel, TCP and UDP recovered, first TCP within {elapsed:.2f}s", flush=True)
    panel()
    body["targets"] = target(stack, b"B")
    api(rule, body, "PUT")
    wait("new TCP target after resync", lambda: tcp(b"B"))
    wait("new UDP target after resync", lambda: udp(b"B"))
    print("PASS reconnected and switched both protocols to the new target", flush=True)
    api(rule, dict(body, paused=True), "PUT")
    wait("stop listeners and discard snapshots", lambda: stopped() and not any(p.exists() for p in caches))
    stop("panel")
    stop("out")
    stop("in")
    nodes()
    wait("offline sync attempted", lambda: all("同步失败" in (root / n / "run-3.log").read_text() for n in ("in", "out")))
    assert stopped()
    print("PASS paused rule not replayed on subsequent offline boot", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--bin", type=Path, default=Path(__file__).resolve().parents[1] / "bin")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory() as tmp, contextlib.ExitStack() as stack:
        run(Path(tmp), stack, args.bin.resolve())
