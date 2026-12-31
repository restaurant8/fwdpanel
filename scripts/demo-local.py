#!/usr/bin/env python3
"""Local sample data, direct and tunneled forwarding on loopback. Requires built bin/ and frontend/dist."""
import argparse
import http.server
import json
import os
from pathlib import Path
import secrets
import signal
import shutil
import tempfile
import socket
import subprocess
import threading
import time
import urllib.request

ROOT = Path(__file__).resolve().parents[1]
DATA = ROOT / "demo" / "local"
HOST = "127.0.0.1"
URL = "http://127.0.0.1:8080"
processes = []


def start(name, *args, **variables):
    with (DATA / (name + ".log")).open("a") as log:
        proc = subprocess.Popen(args, cwd=DATA, stdout=log, stderr=log, env={**os.environ, **variables})
        processes.append(proc)
        return proc


def api(method, path, data=None, token=""):
    req = urllib.request.Request(URL + "/api/v1/" + path,
        data=json.dumps(data).encode() if data is not None else None,
        headers={"Content-Type": "application/json", "Authorization": "Bearer " + token}, method=method)
    with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(req, timeout=4) as r:
        return json.load(r)


def seed(password):
    auth = api("POST", "auth/login", dict(username="admin", password=password))["token"]
    def post(path, data):
        return api("POST", path, data, auth)
    api("PUT", "admin/kv/site", dict(title="转发面板 · 本机演示", allow_register=False, allow_looking_glass=True, theme_policy=2,
        notice="本机演示环境 · 仅监听 127.0.0.1。可在转发规则中诊断 HTTP 服务，或在节点状态中查看本机入口。", register_policy=1), auth)
    plans = [dict(id=i, name=n, price=cost, type='月付', duration=1, group_id=0, traffic_gb=gb, max_rules=rules,
                  ip_limit=0, conn_limit=0, speed=mbps, hidden=False, desc='本机演示套餐')
             for i, n, cost, gb, rules, mbps in [(1,"基础月付",10,100,10,50),(2,"进阶月付",28,500,30,200)]]
    api("PUT","admin/kv/plans",plans,auth)
    testpw = secrets.token_hex(6)
    post("admin/users",dict(username="demo", password=testpw,enabled=True,balance=80,traffic_limit=100<<30,max_rules=10))
    (DATA/"user-password.txt").write_text(testpw+"\n")
    g = post("admin/groups",dict(name="本机入口",type="in",ratio=1,port_range="18000-18999",connect_addr=HOST,direct_policy=1))
    (DATA/"ingress-token").write_text(g["token"])
    group = post("rulegroups",dict(name="本地服务"))
    for port, target, name, paused in [(18081,19000,"示例网站",False),(18082,19001,"UDP 回显",False),(18083,19000,"备用规则",True)]:
        post("rules",dict(name=name,group_id=group["id"],in_group_id=g["id"],listen_port=port,targets=f"{HOST}:{target}",paused=paused))
    user = api("POST","auth/login",dict(username="demo",password=testpw))["token"]
    api("POST","rules",dict(name="个人网站",in_group_id=g["id"],listen_port=18084,targets=HOST+":19000"),user)
    for token in [auth,user]:
        api("POST","auth/logout",{},token)


def demo_egress(password):
    """Add the new loopback tunnel once, only to the seeded demo."""
    home = DATA/"outbound"
    config = home/"config.yml"
    if not config.exists():
        auth = api("POST", "auth/login", dict(username="admin",password=password))["token"]
        try:
            groups = api("GET","admin/groups",token=auth)
            ingress = next((g for g in groups if g["type"]=="in" and g["token"]==(DATA/"ingress-token").read_text()),None)
            if not ingress:
                return
            out = next((g for g in groups if g["type"]=="out" and g["name"]=="本机出口"),None)
            if not out:
                out = api("POST","admin/groups",dict(name="本机出口",type="out",tunnel_proto="tls_simple",ratio=1),auth)
            existing = api("GET","rules",token=auth)
            for port, target, label in [(18085,19000,"隧道网站"),(18086,19001,"隧道 UDP 回显")]:
                if not any(r["in_group_id"]==ingress["id"] and r["listen_port"]==port for r in existing):
                    api("POST","rules",dict(name=label,in_group_id=ingress["id"],out_group_id=out["id"],
                        listen_port=port,targets=f"{HOST}:{target}"),auth)
            home.mkdir(exist_ok=True)
            config.write_text(f"base-url: {URL}\ntoken: '{out['token']}'\nname: demo-out\nconnect-host: {HOST}\nis-outbound: true\n")
        finally:
            api("POST","auth/logout",{},auth)
    # Keep independent identities so the demo exercises real scheduling between
    # processes. The second outbound reuses only the seeded loopback group.
    contents = config.read_text()
    other = DATA/"outbound-b"
    homes = [home]
    if (f"base-url: {URL}\n" in contents and f"connect-host: {HOST}\n" in contents
            and "name: demo-out\n" in contents):
        other.mkdir(exist_ok=True)
        second = other/"config.yml"
        if not second.exists():
            second.write_text(contents.replace("name: demo-out\n", "name: demo-out-b\n"))
        homes.append(other)
    for node in homes:
        with (node/"node.log").open("a") as log:
            processes.append(subprocess.Popen([ROOT/"bin/nodeclient"],cwd=node,stdout=log,stderr=log,
                env={**os.environ,"BIND_INBOUND":HOST,"DISABLE_EXECUTE":"1","LOCAL_DEMO":"1","UUID":""}))
    marker = DATA/"scheduling-seeded"
    if len(homes)==2 and not marker.exists():
        try:
            seed_scheduling(password, contents, marker)
        except (OSError, ValueError) as err:
            print("保留已有演示配置，无法自动初始化调度示例", type(err).__name__, flush=True)


def seed_scheduling(password, contents, marker):
    """Initialize only an unconfigured, auto-created sample. Leave later edits intact."""
    auth = api("POST","auth/login",dict(username="admin",password=password))["token"]
    try:
        groups = api("GET","admin/groups",token=auth)
        out = next((g for g in groups if g["name"]=="本机出口" and g["type"]=="out"
                    and f"token: '{g['token']}'\n" in contents), None)
        if not out or json.loads(out.get("config") or "{}"):
            return
        capacities = {"demo-out":100, "demo-out-b":300}
        for _ in range(50):
            nodes = [n for n in api("GET","admin/nodes",token=auth)
                     if n["group_id"]==out["id"] and n["online"]]
            if len(nodes)==2 and {n["name"] for n in nodes}==capacities.keys():
                break
            time.sleep(0.15)
        else:
            return
        if any(n.get("capacity_mbps",0) for n in nodes):
            return
        for n in nodes:
            api("PUT",f"admin/nodes/{n['id']}/capacity",dict(capacity_mbps=capacities[n["name"]]),auth)
        api("PUT",f"admin/groups/{out['id']}/config",dict(schedule="smart"),auth)
        marker.write_text("Example capacities only, Mbps. These do not limit throughput.\n")
    finally:
        api("POST","auth/logout",{},auth)


def demo_ingress_b(password):
    """Only extend the unchanged, automatically seeded loopback example."""
    home = DATA/"ingress-b"
    config = home/"config.yml"
    marker = home/"seeded"
    if not marker.exists():
        if not (DATA/"scheduling-seeded").is_file():
            return
        auth = api("POST","auth/login",dict(username="admin",password=password))["token"]
        try:
            groups = api("GET","admin/groups",token=auth)
            contents = (DATA/"outbound"/"config.yml").read_text()
            out = next((g for g in groups if g["name"]=="本机出口" and g["type"]=="out"
                       and f"token: '{g['token']}'\n" in contents), None)
            if not out or json.loads(out.get("config") or "{}")!={"schedule":"smart"}:
                return
            nodes = [n for n in api("GET","admin/nodes",token=auth) if n["group_id"]==out["id"]]
            if len(nodes)!=2 or {n["name"]:n.get("capacity_mbps") for n in nodes}!={"demo-out":100,"demo-out-b":300}:
                return
            if not any(g["type"]=="in" and g["token"]==(DATA/"ingress-token").read_text() for g in groups):
                return
            rules = api("GET","rules",token=auth)
            group = next((g for g in groups if g["name"]=="本机入口 B" and g["type"]=="in"),None)
            if group and (not config.is_file() or f"token: '{group['token']}'\n" not in config.read_text()):
                return
            if not group:
                if config.exists() or any(r["listen_port"]==18087 for r in rules):
                    return
                with socket.socket() as check:
                    check.bind((HOST,18087))
                group = api("POST","admin/groups",dict(name="本机入口 B",type="in",ratio=1,
                    port_range="18087",connect_addr=HOST,direct_policy=1,block_udp=True),auth)
                home.mkdir(exist_ok=True)
                config.write_text(f"base-url: {URL}\ntoken: '{group['token']}'\nname: local-demo-b\nconnect-host: {HOST}\n")
            if not any(r["in_group_id"]==group["id"] and r["listen_port"]==18087 for r in rules):
                api("POST","rules",dict(name="隧道网站 · 入口 B",in_group_id=group["id"],
                    out_group_id=out["id"],listen_port=18087,targets=f"{HOST}:19000"),auth)
            api("PUT",f"admin/groups/{out['id']}/config",dict(schedule="global"),auth)
            marker.write_text("Shared loopback egress with a separate inbound process.\n")
        finally:
            api("POST","auth/logout",{},auth)
    if config.is_file():
        with (home/"node.log").open("a") as log:
            processes.append(subprocess.Popen([ROOT/"bin/nodeclient"],cwd=home,stdout=log,stderr=log,
                env={**os.environ,"BIND_INBOUND":HOST,"DISABLE_EXECUTE":"1","LOCAL_DEMO":"1","UUID":""}))


def demo_operations(password):
    """Opt in only the original loopback exit. Keep all later admin changes."""
    if not (DATA/"ingress-b"/"seeded").is_file():
        return
    auth = api("POST", "auth/login", dict(username="admin", password=password))["token"]
    try:
        policy = api("GET", "admin/operations", token=auth)["policy"]
        if policy["revision"] != 0:
            return
        contents = (DATA/"outbound"/"config.yml").read_text()
        group = next((g for g in api("GET","admin/groups",token=auth)
                      if g["type"]=="out" and g["name"]=="本机出口"
                      and f"token: '{g['token']}'\n" in contents), None)
        if group and json.loads(group.get("config") or "{}")=={"schedule":"global"}:
            policy.update(enabled=True, group_ids=[group["id"]])
            api("PUT", "admin/operations/policy", policy, auth)
    finally:
        api("POST", "auth/logout", {}, auth)


def demo_services(password):
    """Optional fifth process. Never change execution permissions of existing demo nodes."""
    home = DATA/"service-example"
    config = home/"config.yml"
    name = "自愈演示入口"
    port = 18088
    if not (DATA/"ingress-b"/"seeded").is_file():
        return
    auth = api("POST","auth/login",dict(username="admin",password=password))["token"]
    try:
        groups = api("GET","admin/groups",token=auth)
        group = next((g for g in groups if g["name"] == name and g["type"] == "in"),None)
        if not group:
            if config.exists() or any(r["listen_port"] == port for r in api("GET","rules",token=auth)):
                return
            with socket.socket() as check:
                check.bind((HOST,port))
            group = api("POST","admin/groups",dict(name=name,type="in",ratio=1,
                port_range=str(port),connect_addr=HOST,direct_policy=1,block_udp=True),auth)
            home.mkdir(exist_ok=True)
            config.write_text(f"base-url: {URL}\ntoken: '{group['token']}'\nname: demo-heal\nconnect-host: {HOST}\nenable-restart: true\n")
            api("POST","rules",dict(name="自愈演示 · 独立入口",in_group_id=group["id"],
                listen_port=port,targets=f"{HOST}:19000"),auth)
        elif not config.exists() or config.read_text() != (
                f"base-url: {URL}\ntoken: '{group['token']}'\nname: demo-heal\nconnect-host: {HOST}\nenable-restart: true\n"):
            return
        with (home/"node.log").open("a") as log:
            proc = subprocess.Popen([ROOT/"bin/nodeclient"],cwd=home,stdout=log,stderr=log,
                env={**os.environ,"BIND_INBOUND":HOST,"LOCAL_DEMO":"1","UUID":""})
        processes.append(proc)
        for _ in range(60):
            rows = api("GET","admin/services",token=auth)["nodes"]
            node = next((n for n in rows if n["name"]=="demo-heal" and n["group_id"]==group["id"] and n["can_refresh"]),None)
            if node:
                policy = node["policy"]
                if not policy["revision"]:
                    policy.update(enabled=True,auto_restart=node["restart_enabled"],hold_sec=15,verify_sec=10,cooldown_sec=180)
                    api("PUT",f"admin/services/{node['id']}/policy",policy,auth)
                print("自愈示例",f"{URL}/#/admin/services?node_id={node['id']}",flush=True)
                break
            time.sleep(.2)
    finally:
        api("POST","auth/logout",{},auth)


def echo(sock):
    while True:
        data, addr = sock.recvfrom(65535)
        sock.sendto(b"echo:"+data,addr)


class DemoTarget(http.server.BaseHTTPRequestHandler):
    # A repeatable, opt-in transfer. Only the loopback demo exposes this URL.
    streams = threading.BoundedSemaphore(4)

    def sample(self):
        if not self.streams.acquire(blocking=False):
            self.send_error(429)
            return
        try:
            # Six 5-second steps, 21.25 MB per transfer. No files and no external requests.
            rates = [1, 2, 4, 6, 9, 12]
            self.send_response(200)
            self.send_header("Content-Type","application/octet-stream")
            self.send_header("Cache-Control","no-store")
            self.send_header("Content-Length",str(sum(rates)*625000))
            self.end_headers()
            chunk = bytes(12500)
            tick = time.monotonic()
            for mbps in rates:
                for _ in range(50):
                    tick += .1
                    time.sleep(max(0,tick-time.monotonic()))
                    for _ in range(mbps):
                        self.wfile.write(chunk)
        except (BrokenPipeError, ConnectionResetError):
            pass
        finally:
            self.streams.release()

    def do_GET(self):
        if self.path == "/sample":
            return self.sample()
        data = "本机 HTTP 转发正常。\n".encode()
        self.send_response(200)
        self.send_header("Content-Type","text/plain; charset=utf-8")
        self.send_header("Content-Length",str(len(data)))
        self.end_headers()
        self.wfile.write(data)
    def log_message(self,*args):
        pass


def run(web, self_heal=False):
    # The panel reads the SPA index at startup. Keep this process's matching
    # hashed assets even when Vite replaces frontend/dist during development.
    dist=ROOT / "frontend" / "dist"
    if not (dist/"index.html").is_file():
        raise SystemExit("请先构建 frontend/dist")
    shutil.copytree(dist, web)
    password_file=DATA/"admin-password.txt"
    if not password_file.exists():
        password_file.write_text(secrets.token_hex(6)+"\n")
    httpd=http.server.ThreadingHTTPServer((HOST,19000),DemoTarget)
    udp=socket.socket(socket.AF_INET,socket.SOCK_DGRAM)
    udp.bind((HOST,19001))
    threading.Thread(target=httpd.serve_forever,daemon=True).start()
    threading.Thread(target=echo,args=(udp,),daemon=True).start()
    password=password_file.read_text().strip()
    (DATA/"panel.yml").write_text("{}\n")
    panel=start("panel",ROOT/"bin/panel","-config","panel.yml","-listen",HOST+":8080","-db","panel.db","-web",web,"-update-repo=",
                PANEL_ADMIN_PASSWORD=password)
    for _ in range(80):
        if panel.poll() is not None:
            raise SystemExit("面板启动失败，请查看 demo/local/panel.log")
        try:
            api('GET','site')
            break
        except OSError:
            time.sleep(.15)
    if not (DATA/"ingress-token").exists():
        seed(password)
    (DATA/"config.yml").write_text("base-url: "+URL+"\ntoken: '"+(DATA/"ingress-token").read_text()+"'\nname: local-demo\nconnect-host: 127.0.0.1\n")
    start("node",ROOT/"bin/nodeclient",BIND_INBOUND=HOST,DISABLE_EXECUTE="1",LOCAL_DEMO="1",UUID="")
    demo_egress(password)
    try:
        demo_ingress_b(password)
    except (OSError, ValueError) as err:
        print("保留已有演示配置，无法自动初始化第二入口", type(err).__name__, flush=True)
    try:
        demo_operations(password)
    except (OSError, ValueError) as err:
        print("保留当前运维策略，未初始化运维示例", type(err).__name__, flush=True)
    if self_heal:
        try:
            demo_services(password)
        except (OSError, ValueError) as err:
            print("保留已有演示配置，未初始化自愈示例",type(err).__name__,flush=True)
    (DATA/"runner.pid").write_text(str(os.getpid()))
    print("本机演示", URL, "账号 admin / demo，密码文件在",DATA,flush=True)
    while all(p.poll() is None for p in processes):
        time.sleep(1)


def raise_exit():
    raise SystemExit(0)


if __name__=="__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--self-heal", action="store_true", help="额外运行可原地重启的本机演示节点 demo-heal")
    args = parser.parse_args()
    signal.signal(signal.SIGTERM,lambda *_:raise_exit())
    os.umask(0o077)
    DATA.mkdir(parents=True,exist_ok=True)
    with tempfile.TemporaryDirectory(dir=DATA,prefix="demo-ui-") as snapshot:
        try:
            run(Path(snapshot)/"web", args.self_heal)
        except KeyboardInterrupt:
            pass
        finally:
            for proc in reversed(processes):
                if proc.poll() is None:
                    proc.terminate()
                    proc.wait(timeout=8)
