#!/usr/bin/env python3
"""Verify node management and automatic recovery on a private loopback panel."""
import argparse
import contextlib
import http.client
import json
import os
from pathlib import Path
import re
import secrets
import signal
import socket
import socketserver
import subprocess
import tempfile
import threading
import time


HOST = "127.0.0.1"
BIN = Path(__file__).resolve().parents[1] / "bin"
SERVICES = "admin/services"


def reserve(stack):
    sock = stack.enter_context(socket.socket())
    sock.bind((HOST, 0))
    return sock


def echo(client, _peer, _server):
    with contextlib.suppress(OSError):
        while True:
            packet = client.recv(8192)
            if not packet:
                return
            client.sendall(packet)


def exchange(conn):
    data = secrets.token_bytes(1024)
    conn.sendall(data)
    result = bytearray()
    while len(result) < len(data):
        part = conn.recv(len(data) - len(result))
        assert part, "stream unexpectedly closed"
        result.extend(part)
    assert result == data, "echo payload mismatch"


def roundtrip(port):
    with socket.create_connection((HOST, port), timeout=3) as conn:
        exchange(conn)


def stop(proc):
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()


def exercise(stack, root, binaries):
    children = {}
    server = stack.enter_context(socketserver.ThreadingTCPServer((HOST, 0), echo))
    server.daemon_threads = True
    threading.Thread(target=server.serve_forever, args=(0.05,), daemon=True).start()
    stack.callback(server.shutdown)
    panel = reserve(stack)
    panel_port = panel.getsockname()[1]
    origin = f"http://{HOST}:{panel_port}"
    password = secrets.token_hex(24)
    token = ""

    def launch(name, binary, *args, **settings):
        home = root / name
        home.mkdir(mode=0o700, exist_ok=True)
        env = dict(PATH=os.environ["PATH"], HOME=str(home), TMPDIR=str(home),
                   LOCAL_DEMO="1", BIND_INBOUND=HOST, BIND_OUTBOUND_4=HOST, **settings)
        proc = subprocess.Popen([binaries / binary, *args], cwd=home, env=env,
                                stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                                stderr=subprocess.DEVNULL)
        stack.callback(stop, proc)
        children[name] = proc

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
            return json.load(response)

    def start_panel():
        nonlocal token
        token = ""
        launch("panel", "panel", "-listen", f"{HOST}:{panel_port}", "-db", "qa.db",
               "-update-repo=", "-allow-register=false", PANEL_ADMIN_PASSWORD=password)

        def ready():
            try:
                return api("site")
            except (ConnectionRefusedError, ConnectionResetError):
                return False

        until(ready, "private panel")
        token = api("auth/login", dict(username="admin", password=password))["token"]

    panel.close()
    start_panel()
    assert not api(SERVICES)["nodes"], "expected an empty test database"
    account = dict(username="viewer", password=secrets.token_hex(16))
    api("admin/users", dict(**account, enabled=True))
    viewer = api("auth/login", account)["token"]
    api(SERVICES, auth=viewer, expected=403)
    api(SERVICES, auth="", expected=401)

    groups = {}

    def rule(name, port):
        api("rules", dict(name=f"{name}-{port}", in_group_id=groups[name]["id"],
                          listen_port=port, targets=f"{HOST}:{server.server_address[1]}"))

    def start_node(name, *flags, enabled=False, **settings):
        group = api("admin/groups", dict(name=name, type="in", ratio=1, direct_policy=1))
        groups[name] = group
        api(f"admin/groups/{group['id']}/config", dict(disable_udp=True), "PUT")
        home = root / name
        home.mkdir(mode=0o700)
        config = f'base-url: {origin}\ntoken: {json.dumps(group["token"])}\n'
        if enabled:
            config += "enable-restart: true\n"
        (home / "config.yml").write_text(config)
        listener = reserve(stack)
        port = listener.getsockname()[1]
        rule(name, port)
        listener.close()
        launch(name, "nodeclient", "-name", name, "-connect-host", HOST, *flags, **settings)
        return port

    manual_port = start_node("manual", "-enable-restart")
    auto_port = start_node("auto", enabled=True)
    start_node("default")
    start_node("locked", "-enable-restart", DISABLE_EXECUTE="1")

    def ready_nodes():
        nodes = {n["name"]: n for n in api(SERVICES)["nodes"]}
        if nodes.keys() == groups.keys() and all(
                n["state"] == "healthy" and n["can_refresh"] and n["generation"] > 0
                for n in nodes.values()):
            return nodes

    nodes = until(ready_nodes, "initial node reports")
    for name, n in nodes.items():
        assert n["group_id"] == groups[name]["id"] and n["online"] and n["connected"]
        assert re.fullmatch("[a-f0-9]{32}", n["boot"])
        assert not n["policy"]["enabled"] and not n["policy"]["auto_restart"]
        assert n["restart_enabled"] == n["can_restart"] == (name in ("manual", "auto"))
    manual, auto = nodes["manual"], nodes["auto"]

    def row(node, page=None):
        if page is None:
            page = api(SERVICES)
        matches = [n for n in page["nodes"] if n["name"] == node["name"]]
        assert len(matches) == 1 and matches[0]["id"] == node["id"], "node identity changed"
        return matches[0]

    def action(node, name, force=False, auth=None, expected=202):
        result = api(f"{SERVICES}/{node['id']}/actions",
                     dict(action=name, boot=node["boot"], force=force), auth=auth, expected=expected)
        if expected == 202:
            job = result["job"]
            assert job["node_id"] == node["id"] and job["action"] == name
            assert job["source"] == "manual" and job["force"] == force
            return job["id"]

    def completed(job_id, expected="succeeded"):
        def check():
            job = next(j for j in api(SERVICES)["jobs"] if j["id"] == job_id)
            if job["state"] in ("pending", "accepted"):
                return
            assert job["state"] == expected, f"{job['action']} job {job_id} ended {job['state']}"
            assert job["message"] and job["updated_at"] >= job["created_at"]
            return job
        return until(check, f"job {job_id} to finish")

    policy_path = f"{SERVICES}/{auto['id']}/policy"
    policy = dict(auto["policy"], enabled=True, auto_restart=True, hold_sec=10,
                  verify_sec=5, cooldown_sec=60, max_per_hour=2)
    api(policy_path, policy, "PUT", auth=viewer, expected=403)
    api(policy_path, dict(policy, cooldown_sec=1), "PUT", expected=400)
    action(manual, "restart", auth=viewer, expected=403)
    action(manual, "refresh", force=True, expected=400)
    action(manual, "invalid", expected=400)
    for name in ("default", "locked"):
        action(nodes[name], "restart", force=True, expected=409)
        assert row(nodes[name])["boot"] == nodes[name]["boot"]
    print("PASS administrator checks, policy validation, local opt-in and DISABLE_EXECUTE", flush=True)

    with socket.create_connection((HOST, manual_port), timeout=3) as stream:
        exchange(stream)
        until(lambda: row(manual)["active"] > 0, "active connection report")
        action(manual, "restart", expected=409)
        generation = row(manual)["generation"]
        completed(action(manual, "refresh"))
        refreshed = row(manual)
        assert refreshed["generation"] > generation and refreshed["boot"] == manual["boot"]
        exchange(stream)
    until(lambda: not row(manual)["active"], "active connection to drain")
    completed(action(manual, "restart"))
    restarted = row(manual)
    assert restarted["boot"] != manual["boot"] and restarted["generation"] > 0
    action(manual, "refresh", expected=409)  # The old boot cannot accept commands.
    action(restarted, "restart", expected=409)  # Minimum manual restart interval.
    roundtrip(manual_port)
    print("PASS manual refresh on live stream, restart after drain, stale boot and replay guards",
          flush=True)

    def auto_jobs(page, kind=None):
        return [j for j in page["jobs"] if j["node_id"] == auto["id"]
                and j["source"] == "auto" and (kind is None or j["action"] == kind)]

    def single_job(kind):
        jobs = auto_jobs(api(SERVICES), kind)
        assert len(jobs) <= 1, f"repeated {kind} while listener blocked"
        if jobs:
            assert not jobs[0]["force"]
            return jobs[0]["id"]

    saved = api(policy_path, policy, "PUT")["policy"]
    assert saved == dict(policy, revision=policy["revision"] + 1)
    api(policy_path, policy, "PUT", expected=409)
    assert row(manual)["policy"] == manual["policy"], "policy leaked to another node"
    blocker = reserve(stack)
    blocker.listen()
    blocked_port = blocker.getsockname()[1]

    def fault():
        n = row(auto)
        if n["faults"] == 1 and n["fault_since"]:
            return n

    # Keep a real session on the healthy rule while a second listener fails.
    # The scheduler must recheck the fault but cannot interrupt this connection.
    with socket.create_connection((HOST, auto_port), timeout=3) as stream:
        exchange(stream)
        rule("auto", blocked_port)
        observed = until(fault, "real listener collision")
        assert observed["boot"] == auto["boot"] and not auto_jobs(api(SERVICES))
        refresh_id = until(lambda: single_job("refresh"), "automatic refresh")
        refresh = completed(refresh_id)
        assert refresh["created_at"] >= observed["fault_since"] + saved["hold_sec"]
        until(lambda: row(auto)["state"] == "blocked", "session-protected automatic restart")
        checked = row(auto)
        assert checked["generation"] > observed["generation"] and checked["faults"] == 1
        assert checked["boot"] == auto["boot"] and checked["active"] > 0
        assert checked["reported_at"] >= refresh["updated_at"] + saved["verify_sec"]
        until(lambda: row(auto)["reported_at"] > checked["reported_at"], "next protected report")
        assert not auto_jobs(api(SERVICES), "restart")
        exchange(stream)
    print("PASS automatic refresh, active session protected through recheck and next report",
          flush=True)
    restart_id = until(lambda: single_job("restart"), "automatic restart")
    restart = completed(restart_id, "failed")
    assert restart["created_at"] >= refresh["updated_at"] + saved["verify_sec"]
    # The process restarted, but the collision remains. The task must not claim recovery.
    protected = row(auto)
    assert protected["boot"] != auto["boot"] and protected["faults"] == 1
    assert protected["restarts_hour"] == 1 and protected["cooldown_until"] > restart["created_at"]
    roundtrip(auto_port)
    print("PASS natural drain, real restart and unresolved listener failure",
          flush=True)

    with socket.create_connection((HOST, manual_port), timeout=3) as stream:
        exchange(stream)
        stop(children.pop("panel"))
        exchange(stream)
        start_panel()
        until(lambda: row(auto)["connected"] and row(auto)["boot"] == protected["boot"],
              "node reconnect on the original boot")
        # Keep the fault through another observation window after panel restart.
        end = time.monotonic() + saved["hold_sec"] + saved["verify_sec"] + 1
        while time.monotonic() < end:
            page = api(SERVICES)
            current = row(auto, page)
            assert current["policy"] == saved and current["boot"] == protected["boot"]
            assert current["faults"] == 1 and current["restarts_hour"] == 1
            assert current["cooldown_until"] > page["now"] and current["state"] == "cooldown"
            assert {j["id"] for j in auto_jobs(page)} == {refresh_id, restart_id}
            time.sleep(0.5)
        exchange(stream)
    # Without the control plane, the local repair loop must still reconcile
    # the last applied listeners. No panel nudge or rule edit is possible here.
    stop(children.pop("panel"))
    blocker.close()

    def rebound():
        try:
            roundtrip(blocked_port)
            return True
        except ConnectionRefusedError:
            return False

    until(rebound, "local recovery while panel offline", timeout=30)
    roundtrip(auto_port)
    print("PASS local rebind with panel offline and both TCP ports forwarding", flush=True)
    start_panel()
    until(lambda: row(auto)["state"] == "healthy" and row(manual)["can_refresh"],
          "healthy after control plane returns")
    restored = row(auto)
    assert restored["boot"] == protected["boot"] and restored["fault_since"] == 0
    print("PASS panel restart, preserved policy and cooldown, no loop, both ports forwarding",
          flush=True)

    stop(children.pop("auto"))
    until(lambda: not row(auto)["connected"], "offline control channel")
    action(restored, "restart", force=True, expected=409)
    action(restored, "refresh", expected=409)
    until(lambda: not row(auto)["online"], "offline node", timeout=35)
    final = api(SERVICES)
    offline = row(auto, final)
    assert not offline["can_restart"] and not offline["can_refresh"]
    assert {j["id"] for j in auto_jobs(final)} == {refresh_id, restart_id}
    assert row(manual, final)["boot"] == restarted["boot"]
    for group in groups.values():
        assert group["token"] not in json.dumps(final), "service API leaked device credentials"
    print("PASS offline protection, unrelated worker preserved, no group secrets in service API",
          flush=True)

    # Only an explicit, confirmed administrative request can interrupt a session.
    with socket.create_connection((HOST, manual_port), timeout=3) as stream:
        exchange(stream)
        until(lambda: row(manual)["active"] > 0 and row(manual)["can_restart"],
              "manual restart outside the guard interval")
        forced = completed(action(restarted, "restart", force=True))
        assert forced["force"] and row(manual)["boot"] != restarted["boot"]
        try:
            assert not stream.recv(1), "forced restart left the old stream live"
        except ConnectionResetError:
            pass
    roundtrip(manual_port)
    print("PASS explicit forced restart, old stream closed and new connection usable", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bin-dir", "--bin", type=Path, default=BIN,
                        help="directory containing panel and nodeclient (default: project bin/)")
    args = parser.parse_args()
    if not __debug__:
        parser.error("run without -O so the checks are enabled")
    os.umask(0o077)
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    with tempfile.TemporaryDirectory(prefix="fwdpanel-services-") as work:
        with contextlib.ExitStack() as cleanup:
            exercise(cleanup, Path(work), args.bin_dir.resolve())
