#!/usr/bin/env python3
"""传输引擎的端到端测试（Linux + root）。每个用例有自己的 NAT 环境，默认 4 个并行。

  python3 tests/run.py            全部
  python3 tests/run.py resume_net 指定用例
  python3 tests/run.py --part 1/3 只跑其中一份（分给几台机器同时跑）
"""
import concurrent.futures as cf, json, os, stat, subprocess, sys, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from lab import *


def tree(root):
    """目录结构的完整描述：类型、权限、修改时间、内容。"""
    out = {}
    for d, dirs, files in os.walk(root):
        for n in dirs + files:
            p = os.path.join(d, n)
            st, rel = os.lstat(p), os.path.relpath(p, root)
            if stat.S_ISLNK(st.st_mode):
                out[rel] = ("link", os.readlink(p))
            elif stat.S_ISDIR(st.st_mode):
                out[rel] = ("dir", oct(st.st_mode), st.st_mtime_ns)
            else:
                out[rel] = ("file", oct(st.st_mode), st.st_mtime_ns, st.st_size, digest(p))
    return out


def start_both(l, **env):
    l.start("A", **env); l.start("B", **env)
    return l.online()


def progress(l, x, tid, frac, timeout=30):
    l.wait(lambda: (t := l.transfer(x, tid)) and t["done"] > t["size"] * frac, timeout, f"进度 {frac:.0%}")


def no_leftovers(l, x):
    assert not os.path.exists(f"{l.tmp}/{x}/recv/.directdrop-partial"), "暂存目录没有清理"


def t_folder():
    """文件夹：中文名、空文件、空目录、权限、符号链接、只读目录、同名改名"""
    with Lab() as l:
        start_both(l)
        r = f"{l.tmp}/src/项目 资料"
        make_file(f"{r}/视频/大文件.mov", 7_345_678)
        make_file(f"{r}/刚好一块", 1 << 20)
        make_file(f"{r}/run.sh", 100); os.chmod(f"{r}/run.sh", 0o755)
        open(f"{r}/空文件", "w").close(); os.makedirs(f"{r}/空目录")
        make_file(f"{r}/只读/a.txt", 10); os.chmod(f"{r}/只读/a.txt", 0o444); os.chmod(f"{r}/只读", 0o555)
        os.symlink("视频/大文件.mov", f"{r}/快捷方式"); os.symlink("/etc", f"{r}/外部链接")
        os.utime(f"{r}/run.sh", (1e9, 1e9)); os.utime(f"{r}/视频", (1.1e9, 1.1e9))
        for want in ("项目 资料", "项目 资料 2"):
            tid = l.send("A", r); l.finished("A", tid)
            got = l.transfer("B", tid)["path"]
            assert os.path.basename(got) == want, got
            assert tree(got) == tree(r), "目录内容不一致"
        no_leftovers(l, "B")


def t_small_files():
    """5000 个小文件，加上多选、同名顶层文件、全是空文件的传输"""
    with Lab(delay="20ms") as l:
        start_both(l)
        for i in range(5000):
            make_file(f"{l.tmp}/src/many/d{i%50}/f{i}", i % 3000, seed=i % 7)
        t = time.time(); tid = l.send("A", f"{l.tmp}/src/many"); l.finished("A", tid); dt = time.time() - t
        assert tree(l.transfer("B", tid)["path"]) == tree(f"{l.tmp}/src/many")
        make_file(f"{l.tmp}/x/报告.pdf", 5000, 1); make_file(f"{l.tmp}/y/报告.pdf", 6000, 2)
        tid = l.send("A", f"{l.tmp}/x/报告.pdf", f"{l.tmp}/y/报告.pdf"); l.finished("A", tid)
        assert digest(f"{l.tmp}/B/recv/报告.pdf") == digest(f"{l.tmp}/x/报告.pdf")
        assert digest(f"{l.tmp}/B/recv/报告 2.pdf") == digest(f"{l.tmp}/y/报告.pdf")
        open(f"{l.tmp}/empty", "w").close()
        tid = l.send("B", f"{l.tmp}/empty"); l.finished("B", tid)
        assert os.path.getsize(f"{l.tmp}/A/recv/empty") == 0
        return f"5000 个文件 {dt:.1f}s"


def big(l, mb=80):
    make_file(f"{l.tmp}/src/big.bin", mb << 20)
    return f"{l.tmp}/src/big.bin"


def t_resume_net():
    """传到一半断网 20 秒，恢复后自动续传"""
    with Lab(delay="10ms", mbps=100) as l:
        start_both(l); f = big(l); tid = l.send("A", f)
        progress(l, "B", tid, 0.3)
        l.sh("ip netns exec @natA iptables -I FORWARD -j DROP; ip netns exec @natB iptables -I FORWARD -j DROP")
        l.wait(lambda: l.transfer("A", tid)["status"] == "waiting", 25, "发现断线")
        l.wait(lambda: l.transfer("B", tid)["status"] == "waiting", 25, "对方也发现断线")
        kept = l.transfer("B", tid)["done"]
        l.sh("ip netns exec @natA iptables -D FORWARD 1; ip netns exec @natB iptables -D FORWARD 1")
        _, back = l.wait(lambda: l.transfer("A", tid)["status"] == "active", 30, "恢复传输")
        assert l.transfer("A", tid)["done"] >= kept * 0.9, "没有从断点继续"
        l.finished("A", tid); assert digest(l.transfer("B", tid)["path"]) == digest(f)
        return f"恢复用时 {back:.1f}s"


def t_resume_kill():
    """分别强杀接收端和发送端，重启后续传"""
    with Lab(delay="10ms", mbps=100) as l:
        start_both(l); f = big(l); tid = l.send("A", f)
        for x, frac in (("B", 0.25), ("A", 0.5)):
            progress(l, "B", tid, frac)
            time.sleep(2.2)
            l.stop(x, kill=True); l.start(x)
            l.wait(lambda: (t := l.transfer("A", tid)) and t["status"] == "active", 40, "恢复传输")
            assert l.transfer("A", tid)["done"] > (80 << 20) * frac * 0.8, "没有从断点继续"
        l.finished("A", tid); assert digest(l.transfer("B", tid)["path"]) == digest(f)
        no_leftovers(l, "B")


def t_corrupt_partial():
    """接收端断电导致暂存数据损坏：续传时必须发现并重传坏块"""
    with Lab(mbps=100) as l:
        start_both(l); f = big(l, 60); tid = l.send("A", f)
        progress(l, "B", tid, 0.4); time.sleep(2.2)
        l.stop("B", kill=True)
        p = f"{l.tmp}/B/recv/.directdrop-partial/{tid}/data/big.bin"
        with open(p, "r+b") as h:
            h.seek(3 << 20); h.write(b"\0" * (2 << 20))
        l.start("B"); l.finished("A", tid, 60)
        assert digest(l.transfer("B", tid)["path"]) == digest(f)


def t_offline_queue():
    """对方没开机时先发送，对方上线后自动传；发送端重启也不丢"""
    with Lab() as l:
        start_both(l); l.stop("B")
        l.wait(lambda: not l.api("A", "state")["peers"][0]["online"], 5, "立即显示离线")
        f = big(l, 5); tid = l.send("A", f)
        assert l.transfer("A", tid)["status"] == "waiting"
        l.stop("A"); l.start("A"); l.start("B")
        l.finished("A", tid, 40); assert digest(l.transfer("B", tid)["path"]) == digest(f)


def t_cancel():
    """两端取消、离线取消，都要清掉暂存；失败后可重试"""
    with Lab(mbps=80) as l:
        start_both(l); f = big(l, 60)
        for canceler in "AB":
            tid = l.send("A", f); progress(l, "B", tid, 0.1)
            l.api(canceler, "cancel", {"id": tid})
            for x in "AB":
                l.finished(x, tid, 10, "canceled")
            time.sleep(0.5); no_leftovers(l, "B")
        tid = l.send("A", f); progress(l, "B", tid, 0.1)
        l.stop("B"); l.api("A", "cancel", {"id": tid}); l.start("B")
        l.finished("B", tid, 40, "canceled"); time.sleep(0.3); no_leftovers(l, "B")
        l.api("A", "retry", {"id": tid})
        new = l.api("A", "state")["transfers"][0]["id"]
        assert new != tid; l.finished("A", new, 40)


def t_source_changed():
    """发送途中源文件被改：必须报错，不能交付拼接的文件"""
    with Lab(mbps=80) as l:
        start_both(l); f = big(l, 60); tid = l.send("A", f); progress(l, "B", tid, 0.2)
        with open(f, "r+b") as h:
            h.seek(50 << 20); h.write(b"changed")
        t, _ = l.finished("A", tid, 40, "failed"); assert "修改" in t["error"], t
        l.finished("B", tid, 10, "failed"); assert not os.path.exists(f"{l.tmp}/B/recv/big.bin")
        l.api("A", "retry", {"id": tid})
        new = l.api("A", "state")["transfers"][0]["id"]
        l.finished("A", new, 40); assert digest(f"{l.tmp}/B/recv/big.bin") == digest(f)


def t_disk_full():
    """接收端磁盘空间不足：提前拒绝并说明"""
    with Lab() as l:
        os.makedirs(f"{l.tmp}/B/recv"); sh(f"mount -t tmpfs -o size=100m tmpfs {l.tmp}/B/recv")
        try:
            start_both(l); f = big(l, 120); tid = l.send("A", f)
            t, _ = l.finished("A", tid, 20, "failed"); assert "空间不足" in t["error"], t
            return t["error"]
        finally:
            sh(f"umount -l {l.tmp}/B/recv")


def t_same_lan():
    """同一个局域网：走内网直连"""
    with Lab(same_lan=True) as l:
        s, _ = start_both(l)
        assert s["peers"][0]["path"] == "局域网直连", s["peers"]


def t_vpn_bypass():
    """默认路由被代理软件接管（黑洞网卡）时，从物理网卡直连"""
    with Lab(delay="10ms") as l:
        l.sh("ip -n @macA tuntap add utun9 mode tun; ip -n @macA addr add 198.18.0.1/16 dev utun9; ip -n @macA link set utun9 up")
        l.sh("ip -n @macA route del default; ip -n @macA route add default dev utun9; ip -n @macA route add default via 192.168.1.1 dev eth0 metric 500")
        l.start("A", DIRECTDROP_TEST_BYPASS_IF="eth0"); l.start("B")
        _, dt = l.online(40); f = big(l, 20); tid = l.send("B", f); l.finished("B", tid)
        return f"{dt:.1f}s 连上"


def t_strangers():
    """名片不在 iCloud 里的设备不能连接；伪造的名片会被忽略"""
    with Lab() as l:
        l.start("A"); l.cloud_on = False; l.start("B"); time.sleep(3)
        card = next(f for f in os.listdir(f"{l.tmp}/A/cloud/DirectDrop"))
        d = json.load(open(f"{l.tmp}/A/cloud/DirectDrop/{card}"))
        os.makedirs(f"{l.tmp}/B/cloud/DirectDrop", exist_ok=True)
        json.dump(d, open(f"{l.tmp}/B/cloud/DirectDrop/{card}", "w"))  # B 认识 A，但 A 不认识 B
        d["id"] = "0" * 32
        json.dump(d, open(f"{l.tmp}/A/cloud/DirectDrop/{d['id']}.json", "w"))
        time.sleep(12)
        assert not l.api("A", "state")["peers"], "接受了伪造的名片"
        assert not l.api("B", "state")["peers"][0]["online"], "陌生设备连上了"


def t_cloud_renamed():
    """两台 Mac 各自新建了 DirectDrop，iCloud 把对方的改名成 DirectDrop 2，仍然能互相发现"""
    with Lab() as l:
        l.cloud_dir = "DirectDrop 2"
        _, dt = start_both(l); f = big(l, 5); tid = l.send("A", f); l.finished("A", tid)
        for x in "AB":
            assert sorted(os.listdir(f"{l.tmp}/{x}/cloud")) == ["DirectDrop", "DirectDrop 2"], "多建了文件夹"
        return f"{dt:.1f}s 连上"


def t_cloud_stuck():
    """有一份名片永远下载不下来，不影响发现其他 Mac；诊断信息里能看出来"""
    with Lab() as l:
        for x in "AB":
            os.makedirs(f"{l.tmp}/{x}/cloud/DirectDrop")
            os.mkfifo(f"{l.tmp}/{x}/cloud/DirectDrop/{'c' * 32}.json")  # 读它会一直卡住
        _, dt = start_both(l)
        assert "正在等 iCloud 下载" in l.api("A", "diag"), l.api("A", "diag")
        return f"{dt:.1f}s 连上"


def t_link_code():
    """iCloud 完全不同步时，两边互相粘贴连接码就能连上；重启之后仍然认识对方"""
    with Lab(natA="cone", natB="cone", delay="15ms") as l:
        l.cloud_on = False
        l.start("A"); l.start("B")
        code = lambda x: l.wait(lambda: (c := l.api(x, "link-code", {}).get("code")) and "198.51.100" in l.api(x, "diag") and c, 15, "连接码")[0]
        ca, cb = code("A"), code("B")
        assert "error" in l.api("A", "link", {"code": ca}), "接受了自己的连接码"
        assert "error" in l.api("A", "link", {"code": cb[:-6]}), "接受了不完整的连接码"
        assert l.api("A", "link", {"code": f"给你：{cb}"})["name"] == "Mac B"
        time.sleep(4)
        a, b = (l.api(x, "state")["peers"] for x in "AB")
        assert a[0]["hint"] in ("connecting", "silent") and not a[0]["online"] and not b, "只做了一边就连上了"
        assert l.api("B", "link", {"code": ca})["name"] == "Mac A"
        s, dt = l.online(20); assert s["peers"][0]["path"] == "互联网直连", s["peers"]
        for x in "AB":
            me = l.api(x, "state")["me"]
            assert not me["allowTailscale"] and not me["tailscale"], me
        l.stop("A"); l.start("A"); l.online(30)
        time.sleep(66)  # 不在 iCloud 里的名片，一分钟后不能被当成“已删除”
        assert l.online(5); f = big(l, 5); tid = l.send("A", f); l.finished("A", tid)
        return f"{dt:.1f}s 连上"


def t_link_late():
    """一边是对称型 NAT，两边粘贴连接码的时间错开了：到约定的时刻一起发力，仍然能连上"""
    with Lab(natA="symmetric", natB="cone", delay="15ms") as l:
        l.cloud_on = False
        timing = dict(DIRECTDROP_TEST_TIMING="6,40,30")  # 快速模式 6 秒；每 40 秒约定一次，每次 30 秒
        l.start("A", **timing); l.start("B", **timing)
        code = lambda x: l.wait(lambda: (c := l.api(x, "link-code", {}).get("code")) and "198.51.100" in l.api(x, "diag") and c, 15, "连接码")[0]
        ca, cb = code("A"), code("B")
        l.api("A", "link", {"code": cb})
        time.sleep(9)  # A 的快速模式已经结束
        l.api("B", "link", {"code": ca})
        _, dt = l.online(75)
        hint = l.api("A", "diag")
        assert "随机端口穿透" in hint + l.api("B", "diag"), "不是靠随机端口穿透连上的"
        f = big(l, 5); tid = l.send("B", f); l.finished("B", tid)
        return f"粘贴后 {dt:.0f}s 连上"


def t_no_public():
    """一台 Mac 探测不到公网地址（UDP 出不去）：两边都说明原因，而不是一直显示“正在连接”"""
    with Lab(natA="cone", natB="cone") as l:
        l.cloud_on = False
        timing = dict(DIRECTDROP_TEST_TIMING="4,600,2")
        l.start("A", DIRECTDROP_STUN="203.0.113.77:3478", **timing); l.start("B", **timing)  # A 问的服务器不存在
        cb = l.wait(lambda: (c := l.api("B", "link-code", {}).get("code")) and "198.51.100" in l.api("B", "diag") and c, 15, "连接码")[0]
        ca = l.wait(lambda: l.api("A", "link-code", {}).get("code"), 15, "A 的连接码")[0]
        assert l.api("A", "state")["me"]["public"] is False and l.api("B", "state")["me"]["public"] is True
        l.api("A", "link", {"code": cb}); l.api("B", "link", {"code": ca})
        hint = lambda x: l.api(x, "state")["peers"][0]["hint"]
        l.wait(lambda: hint("A") == "nonet" and hint("B") == "peernonet", 30, "两边说明原因")
        assert "探测 0 个回应" in l.api("A", "diag"), l.api("A", "diag")


def t_nat():
    """对称型 NAT × 普通 NAT，两个方向"""
    out = []
    for a, b in (("symmetric", "cone"), ("cone", "symmetric")):
        with Lab(natA=a, natB=b, delay="15ms") as l:
            _, dt = start_both(l); f = big(l, 10); tid = l.send("A", f); l.finished("A", tid)
            assert digest(l.transfer("B", tid)["path"]) == digest(f); out.append(f"{dt:.1f}s")
    return " / ".join(out)


def lanes(l, x="A"):
    return l.api(x, "state")["peers"][0]["lanes"]


def t_lanes_perflow():
    """运营商按单条流限速 40M：自动多开通道，速度成倍提高"""
    with Lab(delay="10ms", flow_mbps=40, mbps=400) as l:
        start_both(l); f = big(l, 220); t = time.time(); tid = l.send("A", f)
        _, up = l.wait(lambda: lanes(l) >= 4, 40, "通道数增加到 4")
        l.finished("A", tid, 60); dt = time.time() - t
        assert digest(l.transfer("B", tid)["path"]) == digest(f)
        assert dt < 220 * 8.39 / 40 * 0.6, f"没有明显快于单通道：{dt:.0f}s"
        return f"{up:.0f}s 后 4 条通道；平均 {220*8.39/dt:.0f} Mbps（单通道上限 40）"


def t_lanes_shared():
    """瓶颈是带宽本身（共 50M）：加通道没用，自动撤回，速度不受影响"""
    with Lab(delay="10ms", mbps=50) as l:
        start_both(l); f = big(l, 110); t = time.time(); tid = l.send("A", f)
        l.finished("A", tid, 60); dt = time.time() - t
        assert digest(l.transfer("B", tid)["path"]) == digest(f)
        assert "没有带来提升" in l.log("A"), l.log("A")
        assert lanes(l) == 1 and dt < 110 * 8.39 / 50 * 1.3, (lanes(l), dt)
        return f"平均 {110*8.39/dt:.0f} Mbps"


def t_lane_loss():
    """传输中途额外的通道全部被掐断：换通道重发，核对后补齐，文件完整"""
    with Lab(delay="10ms", flow_mbps=40, mbps=400) as l:
        start_both(l); f = big(l, 200); tid = l.send("A", f)
        l.wait(lambda: lanes(l) >= 3, 40, "通道数增加到 3")
        port = l.api("A", "diag").split("192.168.1.10:")[1].split()[0]
        l.sh(f"ip netns exec @natA iptables -I FORWARD -p udp ! --sport {port} -i br0 -j DROP")
        l.sh(f"ip netns exec @natA iptables -I FORWARD -p udp ! --dport {port} -o br0 -j DROP")
        l.wait(lambda: lanes(l) == 1, 30, "发现通道中断")
        l.finished("A", tid, 60)
        assert digest(l.transfer("B", tid)["path"]) == digest(f)


def pair_without_cloud_or_stun(l):
    l.cloud_on = False
    env = dict(DIRECTDROP_STUN="203.0.113.77:3478")  # 不存在的服务器
    for x in "AB":
        l.start(x, **env)
    for x, y in ("AB", "BA"):
        code = l.wait(lambda: l.api(x, "link-code", {}).get("code"), 15, f"{x} 的连接码")[0]
        assert l.api(y, "link", {"code": code})["name"] == f"Mac {x}"
    return env


def add_tailscale(l):
    """只模拟 Tailscale 组网后提供的接口和路由。"""
    l.sh("ip link add tailscale0 netns @macA type veth peer name tsB netns @macB")
    l.sh("ip -n @macB link set tsB name tailscale0")
    for x, i in (("A", 1), ("B", 2)):
        l.sh(f"ip -n @mac{x} addr add 100.88.0.{i}/32 dev tailscale0")
        l.sh(f"ip -n @mac{x} link set tailscale0 mtu 1280 up")
    for x, i in (("A", 1), ("B", 2)):
        l.sh(f"ip -n @mac{x} route add 100.88.0.{3-i}/32 dev tailscale0 src 100.88.0.{i}")


def set_tailscale(l, x, on):
    result = l.api(x, "tailscale", {"on": on})
    assert "error" not in result, result
    assert l.api(x, "state")["me"]["allowTailscale"] is on


def t_tailscale():
    """只配对一次：局域网会话同步新 Tailscale 地址，重启后无 iCloud、无 STUN 也能传文件"""
    with Lab(same_lan=True) as l:
        env = pair_without_cloud_or_stun(l)
        l.online(20)
        for x in "AB":
            s = l.api(x, "state")
            assert s["peers"][0]["path"] == "局域网直连", s["peers"]
            assert not s["me"]["allowTailscale"] and not s["me"]["tailscale"]

        # 配对时还没有这些地址，双方只能通过现有会话交换。
        add_tailscale(l)
        # 给 eth0 增加一个可观察的地址，确认已重新生成名片，避免检查到旧名片。
        for x, i in (("A", 30), ("B", 31)):
            l.sh(f"ip -n @mac{x} addr add 192.168.1.{i}/24 dev eth0")
        for x, i in (("A", 30), ("B", 31)):
            l.wait(lambda: f"192.168.1.{i}:" in l.api(x, "diag"), 15, f"{x} 刷新名片")
            folder = f"{l.tmp}/{x}/cloud/DirectDrop"
            with open(f"{folder}/{next(f for f in os.listdir(folder) if f.endswith('.json'))}") as f:
                card = json.load(f)
            assert not any(c.startswith("100.88.0.") for c in card["candidates"]), "未开启就公布了组网地址"
            s = l.api(x, "state")
            assert not s["me"]["tailscale"] and not s["peers"][0]["tailscale"], s["peers"]
        for x in "AB":
            set_tailscale(l, x, True)
        for x in "AB":
            s, _ = l.wait(lambda: (st := l.api(x, "state"))["me"].get("tailscale") and
                          st["peers"][0].get("tailscale") and st, 40, f"{x} 收到新地址")
            p = s["peers"][0]
            assert p["codeOnly"] and p["path"] == "局域网直连", p

        for x in "AB":
            l.stop(x)
            l.sh(f"ip -n @mac{x} link set eth0 down")
        start_both(l, **env)
        for x in "AB":
            s = l.api(x, "state")
            assert s["me"]["allowTailscale"] and s["me"]["tailscale"]
            p = s["peers"][0]
            assert p["path"] == "经 Tailscale" and p["codeOnly"], p
        f = big(l, 5); tid = l.send("A", f); l.finished("A", tid)
        assert digest(l.transfer("B", tid)["path"]) == digest(f)
        set_tailscale(l, "A", False)
        l.wait(lambda: not (s := l.api("A", "state"))["me"]["tailscale"] and not s["peers"][0]["online"],
               10, "关闭 Tailscale 后断开组网连接")
        l.wait(lambda: not l.api("B", "state")["peers"][0]["online"], 20, "另一端也发现组网连接断开")


def t_tailscale_old_code():
    """旧连接码没有组网地址和独立端口字段，借助同账户 Tailscale 状态重连并更新名片"""
    with Lab() as l:
        env = pair_without_cloud_or_stun(l)
        for x in "AB":
            p = l.api(x, "state")["peers"][0]
            assert p["codeOnly"] and not p["online"] and not p["tailscale"], p
            set_tailscale(l, x, True)
            l.stop(x)
            l.sh(f"ip -n @mac{x} link set eth0 down")
            path = f"{l.tmp}/{x}/home/peers.json"
            with open(path) as f:
                peers = json.load(f)
            card = peers[0]
            assert card["candidates"] and all(c.startswith("192.168.") for c in card["candidates"])
            card.pop("port", None)  # 还原 1.3.x 缓存，只能从内网候选中推断端口
            with open(path, "w") as f:
                json.dump(peers, f)

        add_tailscale(l)
        for i, (x, y) in enumerate(("AB", "BA"), 1):
            status = {"BackendState": "Running", "TailscaleIPs": [f"100.88.0.{i}"], "Self": {"UserID": 1},
                      "Peer": {"demo": {"UserID": 1, "OS": "macOS", "HostName": f"Mac {y}",
                                        "TailscaleIPs": [f"100.88.0.{3-i}"]}}}
            l.start(x, DIRECTDROP_TEST_TAILSCALE_STATUS=json.dumps(status), **env)
        l.online(30)
        for x in "AB":
            assert l.api(x, "state")["me"]["allowTailscale"]
            p, _ = l.wait(lambda: (peer := l.api(x, "state")["peers"][0])["tailscale"] and peer,
                          20, f"{x} 更新旧名片")
            assert p["path"] == "经 Tailscale" and p["codeOnly"], p


CASES = {k[2:]: v for k, v in globals().items() if k.startswith("t_")}

if __name__ == "__main__":
    if len(sys.argv) == 3 and sys.argv[1] == "--one":
        print(CASES[sys.argv[2]]() or "")
        sys.exit()
    names = sys.argv[1:] or list(CASES)
    if names[0] == "--part":
        i, n = map(int, names[1].split("/"))
        names = list(CASES)[i - 1::n]
    def one(n):
        t = time.time()
        r = subprocess.run([sys.executable, __file__, "--one", n], capture_output=True, text=True)
        return n, r, time.time() - t
    bad = 0
    with cf.ThreadPoolExecutor(4) as ex:
        for f in cf.as_completed([ex.submit(one, n) for n in names]):
            n, r, dt = f.result()
            bad += r.returncode != 0
            print(f"{'✗' if r.returncode else '✓'} {n:16} {dt:5.1f}s  {CASES[n].__doc__}  {r.stdout.strip()}", flush=True)
            if r.returncode:
                print(r.stderr[-6000:])
    sys.exit(bool(bad))
