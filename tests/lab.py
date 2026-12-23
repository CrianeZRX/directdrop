"""用 Linux 网络命名空间搭建真实的 NAT 环境，两端各跑一个引擎。需要 root。

  macA ─ natA ─┐                ┌─ natB ─ macB
               └─ inet(+STUN) ──┘
"""
import hashlib, json, os, random, re, shutil, subprocess, sys, tempfile, threading, time

BIN = os.environ.get("DD_BIN", "/tmp/dd")
HELPER = os.environ.get("DD_HELPER", "/tmp/nethelper")


def sh(cmd, check=True):
    r = subprocess.run(cmd, shell=True, capture_output=True, text=True)
    if check and r.returncode:
        raise RuntimeError(f"{cmd}\n{r.stderr}")
    return r.stdout


class Lab:
    def sh(self, cmd, check=True):
        """命令里的 @name 会替换成带前缀的命名空间名。"""
        return sh(re.sub(r"@(mac|nat|inet)", self.px + r"\1", cmd), check)

    def __init__(self, natA="cone", natB="cone", delay="0ms", loss=0, mbps=0, flow_mbps=0, cloud_delay=1.0, same_lan=False):
        self.tmp = tempfile.mkdtemp(prefix="ddlab-")
        self.px = f"dd{os.getpid()}-"  # 命名空间前缀，多个测试可以同时跑
        self.procs, self.engines = [], {}
        self.cloud_delay, self.cloud_on = cloud_delay, True
        self.cloud_dir = "DirectDrop"  # 对方的名片同步到哪个文件夹
        self.clean()
        for ns in ("macA", "macB", "natA", "natB", "inet"):
            self.sh(f"ip netns add @{ns}; ip -n @{ns} link set lo up")
        self.sh("ip netns exec @inet sysctl -qw net.ipv4.ip_forward=1 net.ipv4.conf.all.rp_filter=0 net.ipv4.conf.default.rp_filter=0")
        self.sh("ip -n @inet addr add 203.0.113.1/32 dev lo; ip -n @inet addr add 203.0.113.2/32 dev lo")
        for i, (x, nat) in enumerate((("A", natA), ("B", natB))):
            self.sh(f"ip link add wan{x} netns @nat{x} type veth peer name in{x} netns @inet")
            self.sh(f"ip -n @inet addr add 198.51.100.{i*4+1}/30 dev in{x}; ip -n @inet link set in{x} up")
            self.sh(f"ip -n @nat{x} addr add 198.51.100.{i*4+2}/30 dev wan{x}; ip -n @nat{x} link set wan{x} up")
            self.sh(f"ip -n @nat{x} route add default via 198.51.100.{i*4+1}")
            self.sh(f"ip netns exec @nat{x} sysctl -qw net.ipv4.ip_forward=1")
            self.set_nat(x, nat)
            host = "A" if same_lan else x
            sub = 1 if same_lan else i + 1
            if same_lan and x == "B":
                self.sh("ip link add eth0 netns @macB type veth peer name lanB netns @natA; ip -n @natA link set lanB master br0 up")
            else:
                self.sh(f"ip -n @nat{x} link add br0 type bridge; ip -n @nat{x} addr add 192.168.{i+1}.1/24 dev br0; ip -n @nat{x} link set br0 up")
                self.sh(f"ip link add eth0 netns @mac{x} type veth peer name lan{x} netns @nat{x}; ip -n @nat{x} link set lan{x} master br0 up")
            self.sh(f"ip -n @mac{x} addr add 192.168.{sub}.{10+i}/24 dev eth0; ip -n @mac{x} link set eth0 up")
            self.sh(f"ip -n @mac{x} route add default via 192.168.{sub}.1")
        self.helper(["-stun", "203.0.113.1:3478,203.0.113.2:3478"])
        if delay != "0ms" or loss or mbps or flow_mbps:
            self.helper(["-tun", "wan0", "-delay", delay, "-loss", str(loss), "-mbps", str(mbps), "-flowmbps", str(flow_mbps)])
            time.sleep(0.3)
            self.sh("ip -n @inet link set wan0 up mtu 1500 txqueuelen 10000; ip -n @inet route add default dev wan0 table 100")
            self.sh("ip -n @inet rule add iif inA lookup 100; ip -n @inet rule add iif inB lookup 100")
            self.sh("ip netns exec @inet sysctl -qw net.ipv4.conf.wan0.rp_filter=0")
        for x in "AB":
            os.makedirs(f"{self.tmp}/{x}/cloud")
        threading.Thread(target=self.cloud_sync, daemon=True).start()

    def helper(self, args):
        self.procs.append(subprocess.Popen(["ip", "netns", "exec", self.px + "inet", HELPER, *args]))

    def set_nat(self, x, kind):
        """cone：端口映射固定，但只放行联系过的地址（家用宽带最常见的一种）。
        symmetric：每个目标地址分配一个随机端口（公司网络、部分手机网络）。"""
        i = f"ip netns exec @nat{x} iptables"
        self.sh(f"{i} -F; {i} -t nat -F; {i} -P FORWARD DROP; {i} -A INPUT -i wan{x} -j DROP")
        self.sh(f"{i} -A FORWARD -i br0 -j ACCEPT; {i} -A FORWARD -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT")
        extra = "--random-fully" if kind == "symmetric" else ""
        self.sh(f"{i} -t nat -A POSTROUTING -o wan{x} -j MASQUERADE {extra}")

    def cloud_sync(self):
        """模拟 iCloud：两边目录里的文件延迟一段时间后出现在对方那里。"""
        seen = {}
        while self.cloud_on:
            for a, b in ("AB", "BA"):
                src, dst = f"{self.tmp}/{a}/cloud/DirectDrop", f"{self.tmp}/{b}/cloud/{self.cloud_dir}"
                if not os.path.isdir(src):
                    continue
                own = self.engines.get(a, {}).get("id")
                for f in os.listdir(src):
                    if not os.path.isfile(f"{src}/{f}"):
                        continue
                    data = open(f"{src}/{f}", "rb").read()
                    if (own and own != f[:-5]) or seen.get(f) == data or not f.endswith(".json"):
                        continue
                    if os.path.exists(f"{dst}/{f}") and open(f"{dst}/{f}", "rb").read() == data:
                        continue
                    seen[f] = data
                    def put(p=f"{dst}/{f}", d=data):
                        os.makedirs(os.path.dirname(p), exist_ok=True)
                        open(p, "wb").write(d)
                    threading.Timer(self.cloud_delay, put).start()
            time.sleep(0.2)

    def start(self, x, **env):
        e = dict(os.environ, DIRECTDROP_HOME=f"{self.tmp}/{x}/home", DIRECTDROP_CLOUD=f"{self.tmp}/{x}/cloud",
                 DIRECTDROP_DEST=f"{self.tmp}/{x}/recv", DIRECTDROP_NAME=f"Mac {x}",
                 DIRECTDROP_STUN="203.0.113.1:3478,203.0.113.2:3478")
        e.update(env)
        p = subprocess.Popen(["ip", "netns", "exec", f"{self.px}mac{x}", BIN, "engine"], env=e, stdout=subprocess.PIPE,
                             stderr=open(f"{self.tmp}/{x}/stderr", "a"), text=True)
        line = json.loads(p.stdout.readline())
        if "error" in line:
            raise RuntimeError(line["error"])
        self.engines.setdefault(x, {}).update(proc=p, token=line["token"], host=line["url"].split("/")[2])

    def stop(self, x, kill=False):
        p = self.engines[x]["proc"]
        p.kill() if kill else p.terminate()
        p.wait(10)

    def api(self, x, path, body=None):
        """API 只监听命名空间内的 127.0.0.1，所以要进到里面去调用。"""
        e = self.engines[x]
        cmd = ["ip", "netns", "exec", f"{self.px}mac{x}", "curl", "-s", "--noproxy", "*", "-H", f"Authorization: Bearer {e['token']}"]
        if body is not None:
            cmd += ["-H", "Content-Type: application/json", "-d", json.dumps(body)]
        out = subprocess.run(cmd + [f"http://{e['host']}/api/{path}"], capture_output=True, text=True).stdout
        return json.loads(out) if out.startswith(("{", "[")) else out

    def wait(self, fn, timeout, what):
        t = time.time()
        while time.time() - t < timeout:
            v = fn()
            if v:
                return v, time.time() - t
            time.sleep(0.15)
        raise TimeoutError(f"等待超时：{what}\n" + "\n".join(self.log(x) for x in "AB"))

    def log(self, x):
        try:
            return f"--- {x} ---\n" + "".join(open(f"{self.tmp}/{x}/home/engine.log").readlines()[-40:])
        except OSError:
            return ""

    def online(self, timeout=60):
        def f():
            a, b = (self.api(x, "state") for x in "AB")
            return all(s and any(p["online"] for p in s["peers"]) for s in (a, b)) and a
        return self.wait(f, timeout, "两端连接")

    def send(self, x, *paths):
        peer = self.api(x, "state")["peers"][0]["id"]
        r = self.api(x, "send", {"peer": peer, "paths": list(paths)})
        if "id" not in r:
            raise RuntimeError(r)
        return r["id"]

    def transfer(self, x, tid):
        return next((t for t in self.api(x, "state")["transfers"] if t["id"] == tid), None)

    def finished(self, x, tid, timeout=120, status="done"):
        def f():
            t = self.transfer(x, tid)
            if t and t["status"] in ("failed", "canceled") and t["status"] != status:
                raise RuntimeError(f"{t}\n" + "\n".join(self.log(y) for y in "AB"))
            return t and t["status"] == status and t
        return self.wait(f, timeout, f"{x} 传输 {status}")

    def clean(self):
        for ns in ("macA", "macB", "natA", "natB", "inet"):
            self.sh(f"ip netns pids @{ns} 2>/dev/null | xargs -r kill -9; ip netns del @{ns}", check=False)

    def close(self):
        self.cloud_on = False
        for e in self.engines.values():
            e["proc"].kill()
        for p in self.procs:
            p.kill()
        self.clean()
        # 用 -race 编译的引擎会把发现的数据竞争写到标准错误里。
        self.races = ""
        for x, e in self.engines.items():
            e["proc"].wait(10)
            try:
                err = open(f"{self.tmp}/{x}/stderr", errors="replace").read()
            except OSError:
                continue
            if "DATA RACE" in err:
                self.races += err[err.index("WARNING: DATA RACE"):][:6000]
        shutil.rmtree(self.tmp, ignore_errors=True)

    def __enter__(self):
        return self

    def __exit__(self, kind, *a):
        self.close()
        if self.races and kind is None:
            raise AssertionError("检测到数据竞争：\n" + self.races)


def make_file(path, size, seed=1):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    r = random.Random(seed)
    with open(path, "wb") as f:
        block = r.randbytes(1 << 20)
        left = size
        i = 0
        while left > 0:
            b = (i.to_bytes(8, "big") + block[8:])[:left]
            f.write(b)
            left -= len(b)
            i += 1


def digest(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        while b := f.read(1 << 20):
            h.update(b)
    return h.hexdigest()
