#!/usr/bin/env python3
"""End-to-end database failover in a disposable Linux network namespace.

docker build -t fwdpanel-ha-qa:bookworm - <deploy/ha-test.Dockerfile
python3 scripts/test-ha-db.py [--bin directory-of-Linux-binaries]
"""
import argparse
import contextlib
import http.client
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import socket
import subprocess
import tempfile
import time

ROOT = Path(__file__).resolve().parents[1]
HOST = "127.0.0.1"
NODES = (1, 2, 3)


def container(binaries):
    with tempfile.TemporaryDirectory() as tmp:
        qa = Path(tmp)
        shutil.copyfile(ROOT / "scripts/test-ha.py", qa / "exercise.py")
        shutil.copyfile(ROOT / "deploy/ha/haproxy.cfg", qa / "haproxy.cfg")
        shutil.copyfile(__file__, qa / "replication.py")
        if binaries:
            packages = qa / "bin"
            packages.mkdir()
            for name in ("panel", "nodeclient"):
                shutil.copy2(binaries / name, packages / name)
        else:
            packages = ROOT / "release"
        # QA modules and release files must be readable by the unprivileged user.
        qa.chmod(0o755)
        cid = qa / "fixture.cid"
        try:
            subprocess.run(["docker", "run", "--rm", "--pull=never", "--network", "none", "--init",
                            "--add-host", "primary.test:127.0.0.1", "--add-host", "standby.test:127.0.0.1",
                            "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only",
                            "--tmpfs", "/tmp:rw,exec,mode=1777,size=1536m", "--cidfile", cid,
                            "-v", f"{qa}:/qa:ro", "-v", f"{packages}:/packages:ro", "fwdpanel-ha-qa:bookworm",
                            "python3", "-Bu", "/qa/replication.py", "--inside"], check=True, timeout=330)
        finally:
            if cid.exists() and re.fullmatch("[a-f0-9]{64}", cid.read_text().strip()):
                subprocess.run(["docker", "stop", "-t", "3", cid.read_text().strip()], timeout=15,
                               stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


def wait(label, check, timeout=65):
    until = time.monotonic() + timeout
    while time.monotonic() < until:
        if check():
            return
        time.sleep(.35)
    raise RuntimeError("timeout waiting for " + label)


def primary(i):
    try:
        with contextlib.closing(http.client.HTTPConnection(HOST, 8000 + i, timeout=.75)) as conn:
            conn.request("GET", "/primary")
            return conn.getresponse().status == 200
    except (OSError, http.client.HTTPException):
        return False


def sql(i, query, database="postgres"):
    return subprocess.check_output(["psql", "-X", "-v", "ON_ERROR_STOP=1", "-tA", "-U", "postgres",
                                    "-h", HOST, "-p", str(5400 + i), "-d", database, "-c", query],
                                   text=True, timeout=8, stderr=subprocess.DEVNULL).strip()


def run(stack):
    up = {name for _, name in socket.if_nameindex()
          if int(Path(f"/sys/class/net/{name}/flags").read_text(), 16) & 1}
    if (Path(__file__).resolve() != Path("/qa/replication.py") or not Path("/.dockerenv").exists()
            or up != {"lo"} or os.geteuid() == 0):
        raise RuntimeError("requires disposable unprivileged loopback-only Docker fixture")
    import exercise
    os.chdir("/tmp")
    os.umask(0o077)

    def launch(name, *cmd):
        with Path(name + ".log").open("wb") as log:
            child = subprocess.Popen(cmd, stdout=log, stderr=log, start_new_session=True)
        stack.callback(child.wait, 6)
        stack.callback(child.kill)
        return child

    peers = ",".join(f"q{i}=http://{HOST}:{2500+i}" for i in NODES)
    hosts = [f"{HOST}:{2400+i}" for i in NODES]
    quorum, patrons = {}, {}
    for i in NODES:
        peer, client = f"http://{HOST}:{2500+i}", f"http://{hosts[i-1]}"
        quorum[i] = launch(f"etcd{i}", "etcd", "--name", f"q{i}", "--data-dir", f"/tmp/q{i}",
                             "--listen-client-urls", client, "--advertise-client-urls", client,
                             "--listen-peer-urls", peer, "--initial-advertise-peer-urls", peer,
                             "--initial-cluster", peers, "--initial-cluster-state", "new")

    # Trust is limited to loopback inside this private namespace. No credentials
    # from a host, a live service, or a development database are used.
    passwords = {k: {"username": u, "password": secrets.token_hex(24)}
                 for k, u in (("superuser", "postgres"), ("replication", "replica"))}
    for i in NODES:
        address, rest = f"{HOST}:{5400+i}", f"{HOST}:{8000+i}"
        cfg = {
            "name": f"pg{i}", "scope": "fwdtest", "etcd3": {"hosts": hosts},
            "restapi": {"listen": rest, "connect_address": rest},
            "bootstrap": {
                "dcs": {"ttl": 12, "loop_wait": 2, "retry_timeout": 3, "synchronous_mode": True,
                        "synchronous_mode_strict": True, "synchronous_node_count": 1,
                        "postgresql": {"use_slots": True, "parameters": {"synchronous_commit": "on"}}},
                "initdb": ["data-checksums", {"encoding": "UTF8"}],
                "pg_hba": ["local all all trust", "host all all 127.0.0.1/32 trust",
                           "host replication replica 127.0.0.1/32 trust"]},
            "postgresql": {"listen": address, "connect_address": address,
                           "data_dir": f"/tmp/pg{i}", "bin_dir": "/usr/lib/postgresql/15/bin",
                           "pgpass": f"/tmp/pgpass{i}", "authentication": passwords,
                           "parameters": {"unix_socket_directories": "/tmp", "shared_buffers": "24MB"}}
        }
        conf = Path(f"patroni{i}.yaml")
        conf.write_text(json.dumps(cfg))
        patrons[i] = launch(f"patroni{i}", "patroni", str(conf))

    def cluster_up():
        leaders = [i for i in NODES if primary(i)]
        if len(leaders) != 1:
            return False
        return sql(leaders[0], "SELECT count(*)=2 AND bool_or(sync_state='sync') FROM pg_stat_replication"
                   " WHERE state='streaming'") == "t"

    wait("three streaming database members with synchronous replication", cluster_up, 90)
    first = next(i for i in NODES if primary(i))
    sql(first, "CREATE ROLE ha_test LOGIN")
    sql(first, "GRANT pg_read_all_stats TO ha_test")
    sql(first, "CREATE DATABASE ha_test OWNER ha_test")
    ordered = [first] + [i for i in NODES if i != first]
    exercise.DB = ("postgres://host=" + ",".join([HOST] * 3) + " port=" +
                   ",".join(str(5400 + i) for i in ordered) + " user=ha_test dbname=ha_test sslmode=disable")
    print("PASS PostgreSQL 15 and Patroni elected a primary with two streaming replicas and three etcd voters")

    def fail_database():
        assert primary(first)
        replicas = [i for i in NODES if i != first]

        def replicated():
            for i in replicas:
                try:
                    if sql(i, "SELECT pg_is_in_recovery() AND EXISTS (SELECT FROM sessions)"
                              " AND EXISTS (SELECT FROM rules) AND EXISTS (SELECT FROM traffic_receipts)"
                              " AND (SELECT count(*) FROM nodes WHERE name IN ('edge','exit'))=2"
                              " AND EXISTS (SELECT FROM kvs WHERE key='node_backup_signer')", "ha_test") != "t":
                        return False
                except subprocess.CalledProcessError:
                    return False
            return True

        wait("users, sessions, routing and identity on both replicas", replicated, 10)
        print("PASS both read-only replicas hold sessions, rules, nodes and the panel identity")
        for child in (quorum[first], patrons[first]):
            child.kill()
            child.wait(5)
        subprocess.run(["pg_ctl", "-D", f"/tmp/pg{first}", "-w", "-t", "8", "-m", "immediate", "stop"],
                       check=True, stdout=subprocess.DEVNULL)
        then = time.monotonic()
        wait("automatic database promotion", lambda: sum(primary(i) for i in replicas) == 1, 40)
        successor = next(i for i in replicas if primary(i))
        wait("synchronous replica of new database leader", lambda: sql(successor,
             "SELECT count(*) FROM pg_stat_replication WHERE sync_state='sync'") == "1", 20)
        print(f"PASS database pg{first} and one voter lost, pg{successor} automatically promoted with "
              f"a synchronous standby in {time.monotonic() - then:.2f}s")

    def through_proxy(leader, token, tls):
        conf = Path("/tmp/haproxy.cfg")
        if not conf.exists():
            cfg = (Path("/qa/haproxy.cfg").read_text()
                   .replace("bind :443", "bind 127.0.0.1:20443")
                   .replace("192.0.2.11:8443", "127.0.0.1:18443")
                   .replace("192.0.2.12:8443", "127.0.0.1:19443")
                   .replace("admin.example.com", "primary.test")
                   .replace("/etc/ssl/certs/ca-certificates.crt", "/tmp/cert.pem"))
            conf.write_text(cfg)
            launch("haproxy", "haproxy", "-db", "-f", str(conf))

        def proxy_ready():
            try:
                with contextlib.closing(http.client.HTTPSConnection("primary.test:20443", context=tls, timeout=2)) as conn:
                    conn.request("GET", "/api/v1/admin/ha", headers={"Authorization": "Bearer " + token})
                    response = conn.getresponse()
                    if response.status != 200:
                        return False
                    state = json.loads(response.read())
                    return state["leader"] == leader and state["replication"]["sync"] >= 1
            except (OSError, http.client.HTTPException):
                return False

        wait("HAProxy routing to " + leader, proxy_ready, 12)
        print(f"PASS management HTTPS preserved session and selected {leader}, synchronous standby visible")

    exercise.exercise(stack, db_fault=fail_database, proxy=through_proxy)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--inside", action="store_true", help=argparse.SUPPRESS)
    parser.add_argument("--bin", type=Path)
    args = parser.parse_args()
    if args.inside:
        with contextlib.ExitStack() as cleanup:
            try:
                run(cleanup)
            except Exception:
                for log in sorted(Path("/tmp").glob("*.log")):
                    for line in log.read_text(errors="replace").splitlines()[-5:]:
                        if not re.search("password|secret|token|key|dsn|postgres://", line, re.I):
                            print(log.name, line[:180])
                raise
    else:
        container(args.bin)
