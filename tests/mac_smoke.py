#!/usr/bin/env python3
"""在真实的 macOS 上运行打包好的应用（GitHub Actions 的 Mac 上用，会覆盖 /Applications/DirectDrop.app）。

  python3 tests/mac_smoke.py DirectDrop-1.2.3.zip <截图目录>

一台机器上跑两份：A 是完整的应用（有窗口），B 只有传输引擎，用一个普通文件夹代替 iCloud 云盘。
真实的 iCloud 同步和首次打开时的系统拦截在这里测不到。
设了环境变量 DIAGNOSE 时，把截图也写进日志（base64），并报告已发布的旧版本能不能拖动窗口。
"""
import base64, functools, hashlib, http.server, json, os, plistlib, re, shutil, struct, subprocess, sys, tempfile, threading, time, urllib.error, urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
APP = "/Applications/DirectDrop.app"
EXE = APP + "/Contents/MacOS/DirectDrop"
PACKAGE, SHOTS = map(os.path.abspath, sys.argv[1:3])
TMP = os.path.realpath(tempfile.mkdtemp(prefix="ddmac-"))
UI = TMP + "/mac_ui"
os.makedirs(SHOTS, exist_ok=True)


def run(*cmd, **kw):
    return subprocess.run(cmd, check=True, capture_output=True, text=True, **kw).stdout.strip()


def shot(name):
    subprocess.run(["screencapture", "-x", f"{SHOTS}/{name}.png"])


def wait(what, fn, timeout=40):
    end = time.time() + timeout
    while time.time() < end:
        if v := fn():
            return v
        time.sleep(0.3)
    raise TimeoutError("等待超时：" + what)


def ok(text):
    print("✓", text, flush=True)


def painted(pid):
    """窗口里是不是真的画出了内容：除掉边缘和标题栏，看有没有足够多种颜色（文字边缘会有很多过渡色）。"""
    x, y, w, h = main_window(pid)
    f = TMP + "/window.bmp"
    run("screencapture", "-x", "-t", "bmp", "-R", f"{x + 20},{y + 60},{w - 40},{h - 80}", f)
    b = open(f, "rb").read()
    step = struct.unpack_from("<H", b, 28)[0] // 8
    px = b[struct.unpack_from("<I", b, 10)[0]:]
    return len({px[i:i + 3] for i in range(0, len(px) - 3, step)}) > 20


def check_painted(pid):
    try:
        wait("画出页面", lambda: painted(pid), 10)
        return ok("页面正常显示")
    except TimeoutError:
        shot("页面空白")
    # GitHub 的 macOS 27 虚拟机画不出任何网页。拿一个最简单的网页窗口对照，分清是机器的问题还是应用的问题。
    ref = subprocess.Popen([UI, "web"])
    try:
        wait("对照窗口出现", lambda: main_window(ref.pid), 10)
        time.sleep(5); shot("对照窗口")
        assert not painted(ref.pid), "这台机器能显示网页，但 DirectDrop 的窗口是空白的"
    finally:
        ref.kill()
        ref.wait()
    print("! 这台机器画不出任何网页，界面显示没有验证，只验证功能", flush=True)


def drag_window(pid, at, dx):
    """按住标题栏横着拖动窗口，返回窗口是不是真的跟着动了。at 是按下的位置，0 是最左边，1 是最右边。"""
    x, y, w, _ = main_window(pid)
    run(UI, "move", str(int(x + w * at)), str(y + 20), str(dx), "0")
    time.sleep(0.7)
    return abs(main_window(pid)[0] - x - dx) < 15


def digest(p):
    return hashlib.sha256(open(p, "rb").read()).hexdigest()


class Side:
    """一份正在运行的 DirectDrop。"""
    def __init__(self, x):
        self.x, self.home, self.recv = x, f"{TMP}/{x}/home", f"{TMP}/{x}/recv"
        self.env = dict(os.environ, DIRECTDROP_HOME=self.home, DIRECTDROP_CLOUD=TMP + "/cloud", DIRECTDROP_DEST=self.recv,
                        DIRECTDROP_NAME="Mac " + x, DIRECTDROP_UPDATE_URL=UPDATE_URL)
        if x != "B":  # B 读这台机器真实的账户：GitHub 的机器没有登录
            self.env["DIRECTDROP_ACCOUNTS"] = TMP + "/accounts.plist"

    def start(self, *args):
        self.proc = subprocess.Popen([EXE, *args], env=self.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE)
        self.info = wait(f"{self.x} 启动", self.running)

    def running(self):
        try:
            return json.load(open(self.home + "/running.json"))
        except (OSError, ValueError):
            return None

    def api(self, path, body=None):
        base, token = re.match(r"(http://[^/]+)/\?k=(\w+)", self.info["url"]).groups()
        req = urllib.request.Request(f"{base}/api/{path}", headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"},
                                     data=None if body is None else json.dumps(body).encode())
        return json.load(urllib.request.urlopen(req, timeout=10))

    def open_window(self):
        self.start()
        wait("窗口里的页面加载完", lambda: "窗口已就绪" in self.log())
        assert self.info["native"], "应用退回到了浏览器界面"
        return wait("主窗口出现", lambda: main_window(self.proc.pid))

    def update(self):
        """一键更新到 99.0.0，返回新版本的进程号。"""
        up = self.api("update-check", {})
        assert up["version"] == "99.0.0" and up["canInstall"], up
        time.sleep(1.5); shot(f"{self.x}-有新版本")
        self.api("update", {})
        try:
            self.proc.wait(60)
        except subprocess.TimeoutExpired:
            raise AssertionError(f"更新后没有退出：{self.api('state')['me']['update']}")
        assert plistlib.load(open(APP + "/Contents/Info.plist", "rb"))["CFBundleShortVersionString"] == "99.0.0"
        pid = wait("新版本自动打开", lambda: subprocess.run(["pgrep", "-f", EXE + "$"], capture_output=True, text=True).stdout.split(), 30)[0]
        wait("新版本的窗口出现", lambda: main_window(pid))
        wait("清理旧版本", lambda: not [f for f in os.listdir("/Applications") if f.startswith(".DirectDrop-update")])
        self.info = wait("新版本的引擎启动", lambda: (i := self.running()) and i["url"] != self.info["url"] and i)
        return pid

    def diag(self):
        base, token = re.match(r"(http://[^/]+)/\?k=(\w+)", self.info["url"]).groups()
        return urllib.request.urlopen(urllib.request.Request(base + "/api/diag", headers={"Authorization": "Bearer " + token}), timeout=10).read().decode()

    def online(self):
        return [p for p in self.api("state")["peers"] if p["online"]]

    def done(self, name):
        return [t for t in self.api("state")["transfers"] if t["name"] == name and t["status"] == "done"]

    def log(self):
        try:
            return open(self.home + "/engine.log").read()
        except OSError:
            return ""


def main_window(pid):
    """主窗口的位置：层级 0、够大的那个。"""
    for l in run(UI, "windows", str(pid)).splitlines():
        layer, x, y, w, h = map(int, l.split())
        if layer == 0 and w >= 500 and h >= 400:
            return x, y, w, h


def install(package):
    d = tempfile.mkdtemp(dir=TMP)
    run("ditto", "-x", "-k", package, d)
    shutil.rmtree(APP, ignore_errors=True)
    run("ditto", d + "/DirectDrop.app", APP)


def upgrade_from_released():
    """从已经发布的上一版更新到这一版，就是用户实际会走的那条路。"""
    page = run("curl", "-sI", "-o", "/dev/null", "-w", "%{redirect_url}", REPO + "/releases/latest")
    if "/tag/v" not in page:
        return print("- 还没有发布过，跳过从旧版本更新")
    v = page.rsplit("/v", 1)[1]
    run("curl", "-sfL", "--retry", "3", "-o", TMP + "/old.zip", f"{REPO}/releases/download/v{v}/DirectDrop-{v}.zip")
    install(TMP + "/old.zip")
    old = Side("old")  # 名字用在路径里；经过系统的 open，环境变量里的中文可能会坏掉
    old.env["DIRECTDROP_CLOUD"] = TMP + "/old/cloud"  # 不要出现在 A 和 B 的设备列表里
    os.makedirs(old.env["DIRECTDROP_CLOUD"])
    old.open_window()
    time.sleep(1)
    if DIAGNOSE:
        print(f"  {v} 的窗口能拖动：{drag_window(old.proc.pid, 0.5, -60)}")
    pid = old.update()
    time.sleep(1.5); shot("old-更新后")
    assert drag_window(pid, 0.5, 60), "更新后的窗口拖不动"
    os.kill(int(pid), 15)
    wait("旧版退出", lambda: subprocess.run(["pgrep", "-f", EXE], capture_output=True).returncode)
    ok(f"从已发布的 {v} 一键更新到这一版")


def link_by_code():
    """不经过 iCloud：在窗口里用真实的按键拷贝自己的连接码、粘贴对方的。"""
    c = Side("C")
    c.env["DIRECTDROP_CLOUD"] = TMP + "/C/cloud"  # 和 A 不在同一个 iCloud 里
    os.makedirs(c.env["DIRECTDROP_CLOUD"])
    c.start("engine")

    def code():
        try:
            return c.api("link-code", {})["code"]
        except urllib.error.HTTPError:  # 还在探测网络地址
            return None
    theirs = wait("C 的连接码", code, 20)
    run(UI, "key", L, "cmd"); time.sleep(1.5)
    run(UI, "key", SPACE); time.sleep(1)
    mine = run("pbpaste")
    shot("连接码-已拷贝")
    assert mine.startswith("DirectDrop-"), f"没有拷贝到连接码：{mine[:80]!r}"
    assert c.api("link", {"code": mine})["name"] == "Mac A"
    subprocess.run(["pbcopy"], input=theirs, text=True, check=True)
    run(UI, "key", V, "cmd")
    wait("粘贴连接码后连上", lambda: a.online() and c.online(), 30)
    time.sleep(1); shot("连接码-已连上")
    run(UI, "key", ESC)
    c.proc.terminate()
    wait("C 断开", lambda: not a.online(), 30)
    a.api("remove-peer", {"id": a.api("state")["peers"][0]["id"]})
    ok("不经过 iCloud，在窗口里拷贝、粘贴连接码就能连上")


def fake_release():
    """本机上的假“发布页”：同一个应用，版本号改成 99.0.0，重新签名。返回“最新版本”的内容。"""
    d = TMP + "/release"
    run("ditto", "-x", "-k", PACKAGE, d + "/app")
    app = d + "/app/DirectDrop.app"
    info = plistlib.load(open(app + "/Contents/Info.plist", "rb"))
    info["CFBundleShortVersionString"] = "99.0.0"
    plistlib.dump(info, open(app + "/Contents/Info.plist", "wb"))
    run("codesign", "--force", "--deep", "--sign", "-", app)
    z = d + "/DirectDrop-99.0.0.zip"
    run("ditto", "-c", "-k", "--keepParent", app, z)
    return json.dumps({"tag_name": "v99.0.0", "assets": [{"name": os.path.basename(z), "size": os.path.getsize(z), "digest": "sha256:" + digest(z),
              "browser_download_url": UPDATE_URL.rsplit("/", 1)[0] + "/" + os.path.basename(z)}]})


def test():
    run("swiftc", "-O", HERE + "/mac_ui.swift", "-o", UI)
    os.makedirs(TMP + "/cloud")
    service = lambda on: [{"Name": "MOBILE_DOCUMENTS", "Enabled": on}]
    plistlib.dump({"Accounts": [{"AccountID": "only-mail@icloud.com", "Services": service(False)},
                                {"AccountID": "ceshi@icloud.com", "Services": service(True)}]}, open(TMP + "/accounts.plist", "wb"))
    release = fake_release()
    open(TMP + "/release/latest", "w").write(release)
    upgrade_from_released()
    os.remove(TMP + "/release/latest")

    install(PACKAGE)
    run("codesign", "--verify", "--deep", "--strict", APP)
    ok("安装包完整，签名有效：" + run("lipo", "-archs", EXE))

    x, y, w, h = a.open_window()
    wait("显示 iCloud 账户", lambda: a.api("state")["me"]["account"] == "ceshi@icloud.com", 10)
    time.sleep(1); shot("1-首次打开")
    check_painted(a.proc.pid)
    ok(f"窗口正常打开，{w}×{h}，显示登录的 iCloud 账户")

    assert drag_window(a.proc.pid, 0.5, -60), "按住标题拖不动窗口"
    assert drag_window(a.proc.pid, 0.9, 60), "按住右上角的账户拖不动窗口"
    size = lambda: main_window(a.proc.pid)[2:]
    for what, zoomed in (("放大", True), ("还原", False)):
        x, y, *_ = main_window(a.proc.pid)
        run(UI, "double", str(x + 200), str(y + 20))
        wait("双击标题栏" + what, lambda: (size() != (w, h)) == zoomed, 5)
        time.sleep(1)
    x, y, *_ = main_window(a.proc.pid)
    ok("按住窗口顶部可以拖动窗口，双击可以放大和还原")

    link_by_code()
    text = a.diag()
    assert "iCloud 文件夹 DirectDrop: 1 项" in text and "（这台 Mac）" in text, text
    assert re.search(r"路由: default→\w+\d 1\.1\.1\.1→\w+\d", text) and "公网地址探测" in text, text
    print("\n".join("  " + l for l in text.split("\n最近日志")[0].splitlines()[:11]))

    b.start("engine")
    wait("两边互相发现并连上", lambda: a.online() and b.online())
    time.sleep(1.5); shot("2-已连接")
    ok("自动发现并连接：" + a.online()[0]["path"])

    src = TMP + "/src"
    os.makedirs(src + "/一个文件夹/里面")
    for name, size in (("视频.mov", 60_000_000), ("文档.pdf", 300_000), ("一个文件夹/里面/照片.jpg", 2_000_000)):
        open(f"{src}/{name}", "wb").write(os.urandom(size))
    batch = [src + "/视频.mov", src + "/文档.pdf", src + "/一个文件夹"]
    # 拖到窗口下部：系统的“本地网络”授权窗口可能会弹在正中间。
    r = subprocess.run([UI, "drag", str(x + w // 2), str(y + h * 4 // 5), *batch], capture_output=True, text=True, timeout=40,
                       env=dict(os.environ, SHOT=SHOTS + "/3-拖放中.png"))
    assert r.stdout.strip() == "copy", f"拖放没有被接受：{r.stdout} {r.stderr}"
    wait("拖进窗口的一批文件送达", lambda: b.done("视频.mov 等 3 项"))
    assert digest(b.recv + "/视频.mov") == digest(src + "/视频.mov")
    assert digest(b.recv + "/一个文件夹/里面/照片.jpg") == digest(src + "/一个文件夹/里面/照片.jpg")
    time.sleep(1); shot("4-发送完成")
    ok("用鼠标把 2 个文件和 1 个文件夹拖进窗口，全部送达，内容一致")

    open(src + "/程序坞.txt", "w").write("拖到图标上")
    run("open", "-a", APP, src + "/程序坞.txt")
    wait("拖到图标上的文件送达", lambda: b.done("程序坞.txt"))
    ok("拖到程序坞图标上发送")

    me = a.api("state")["me"]
    open(src + "/回传.bin", "wb").write(os.urandom(5_000_000))
    b.api("send", {"peer": b.online()[0]["id"], "paths": [src + "/回传.bin"]})
    wait("反方向的文件送达", lambda: a.done("回传.bin"))
    assert digest(a.recv + "/回传.bin") == digest(src + "/回传.bin")
    ok("反方向接收")

    before = len(run(UI, "windows", str(a.proc.pid)).splitlines())
    run(UI, "click", str(x + w - 84), str(y + PICK_Y))
    try:
        wait("文件选择面板出现", lambda: len(run(UI, "windows", str(a.proc.pid)).splitlines()) > before, 15)
    finally:
        time.sleep(1); shot("5-选择文件")
    run(UI, "key", ESC)
    wait("面板关闭", lambda: len(run(UI, "windows", str(a.proc.pid)).splitlines()) <= before, 15)
    ok("“选择文件…”按钮打开系统的文件选择面板")

    assert b.api("state")["me"]["account"] == "", "没有登录 iCloud 的机器上不该显示账户"
    a.api("open-account", {})
    wait("打开系统设置", lambda: not subprocess.run(["pgrep", "-x", "System Settings"], capture_output=True).returncode, 15)
    time.sleep(3); shot("6-系统设置")
    subprocess.run(["pkill", "-x", "System Settings"])
    ok("“查看是哪个账户”打开系统设置")

    open(TMP + "/release/latest", "w").write(release)
    a.update()
    wait("新版本重新连上对方", lambda: a.online() and b.online())
    time.sleep(2); shot("7-更新后")
    ok("一键更新：下载、核对、替换、自动重新打开，并重新连上对方")
    assert me["version"] == re.search(r"(\d+\.\d+\.\d+)\.zip$", PACKAGE).group(1), me["version"]


REPO = "https://github.com/CrianeZRX/directdrop"
DIAGNOSE = os.environ.get("DIAGNOSE") == "true"
ESC, SPACE, L, V = "53", "49", "37", "9"
PICK_Y = 193  # 窗口里“选择文件…”按钮的纵向位置
handler = type("H", (http.server.SimpleHTTPRequestHandler,), {"log_message": lambda *a: None})
server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), functools.partial(handler, directory=TMP + "/release"))
threading.Thread(target=server.serve_forever, daemon=True).start()
UPDATE_URL = f"http://127.0.0.1:{server.server_port}/latest"
a, b = Side("A"), Side("B")
try:
    test()
except BaseException:
    shot("出错时")
    for s in (a, b):
        print(f"--- {s.x}\n{s.log()[-4000:]}")
    raise
finally:
    subprocess.run(["pkill", "-f", EXE])
    for src, dst in ((a.home + "/engine.log", "A.log"), (b.home + "/engine.log", "B.log"),
                     (os.path.expanduser("~/Library/Logs/DirectDrop-window.log"), "window.log")):
        if os.path.exists(src):
            shutil.copy(src, f"{SHOTS}/{dst}")
    if DIAGNOSE:
        for f in sorted(f for f in os.listdir(SHOTS) if f.endswith(".png")):
            run("sips", "-Z", "1000", "-s", "format", "jpeg", "-s", "formatOptions", "60", f"{SHOTS}/{f}", "--out", TMP + "/small.jpg")
            sys.stderr.flush()
            print("@@@", f + "\n" + base64.encodebytes(open(TMP + "/small.jpg", "rb").read()).decode(), end="")
        print("@@@ END", flush=True)
    for f in ("A.log", "window.log"):
        if os.path.exists(f"{SHOTS}/{f}"):
            print(f"--- {f}\n" + open(f"{SHOTS}/{f}", errors="replace").read()[-3000:])
