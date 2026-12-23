#!/usr/bin/env python3
"""在真实的 macOS 上运行打包好的应用（GitHub Actions 的 Mac 上用，会覆盖 /Applications/DirectDrop.app）。

  python3 tests/mac_smoke.py DirectDrop-1.2.3.zip <截图目录>

一台机器上跑两份：A 是完整的应用（有窗口），B 只有传输引擎，用一个普通文件夹代替 iCloud 云盘。
真实的 iCloud 同步和首次打开时的系统拦截在这里测不到。
"""
import functools, hashlib, http.server, json, os, plistlib, re, shutil, subprocess, sys, tempfile, threading, time, urllib.request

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


def digest(p):
    return hashlib.sha256(open(p, "rb").read()).hexdigest()


class Side:
    """一份正在运行的 DirectDrop。"""
    def __init__(self, x):
        self.x, self.home, self.recv = x, f"{TMP}/{x}/home", f"{TMP}/{x}/recv"
        self.env = dict(os.environ, DIRECTDROP_HOME=self.home, DIRECTDROP_CLOUD=TMP + "/cloud", DIRECTDROP_DEST=self.recv,
                        DIRECTDROP_NAME="Mac " + x, DIRECTDROP_UPDATE_URL=UPDATE_URL)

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


def fake_release():
    """本机上的假“发布页”：同一个应用，版本号改成 99.0.0，重新签名。"""
    d = TMP + "/release"
    run("ditto", "-x", "-k", PACKAGE, d + "/app")
    app = d + "/app/DirectDrop.app"
    info = plistlib.load(open(app + "/Contents/Info.plist", "rb"))
    info["CFBundleShortVersionString"] = "99.0.0"
    plistlib.dump(info, open(app + "/Contents/Info.plist", "wb"))
    run("codesign", "--force", "--deep", "--sign", "-", app)
    z = d + "/DirectDrop-99.0.0.zip"
    run("ditto", "-c", "-k", "--keepParent", app, z)
    json.dump({"tag_name": "v99.0.0", "assets": [{"name": os.path.basename(z), "size": os.path.getsize(z), "digest": "sha256:" + digest(z),
              "browser_download_url": UPDATE_URL.rsplit("/", 1)[0] + "/" + os.path.basename(z)}]}, open(d + "/latest", "w"))


def test():
    run("ditto", "-x", "-k", PACKAGE, TMP + "/unzipped")
    shutil.rmtree(APP, ignore_errors=True)
    run("ditto", TMP + "/unzipped/DirectDrop.app", APP)
    run("codesign", "--verify", "--deep", "--strict", APP)
    ok("安装包完整，签名有效：" + run("lipo", "-archs", EXE))
    run("swiftc", "-O", HERE + "/mac_ui.swift", "-o", UI)
    os.makedirs(TMP + "/cloud")

    a.start()
    wait("窗口里的页面加载完", lambda: "窗口已就绪" in a.log())
    assert a.info["native"], "应用退回到了浏览器界面"
    x, y, w, h = wait("主窗口出现", lambda: main_window(a.proc.pid))
    time.sleep(1); shot("1-首次打开")
    ok(f"窗口正常打开，{w}×{h}")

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
    run(UI, "escape")
    wait("面板关闭", lambda: len(run(UI, "windows", str(a.proc.pid)).splitlines()) <= before, 15)
    ok("“选择文件…”按钮打开系统的文件选择面板")

    fake_release()
    up = a.api("update-check", {})
    assert up["version"] == "99.0.0" and up["canInstall"], up
    time.sleep(1.5); shot("6-有新版本")
    a.api("update", {})
    try:
        a.proc.wait(60)
    except subprocess.TimeoutExpired:
        raise AssertionError(f"更新后没有退出：{a.api('state')['me']['update']}")
    assert plistlib.load(open(APP + "/Contents/Info.plist", "rb"))["CFBundleShortVersionString"] == "99.0.0"
    pid = wait("新版本自动打开", lambda: subprocess.run(["pgrep", "-f", EXE + "$"], capture_output=True, text=True).stdout.split(), 30)[0]
    wait("新版本的窗口出现", lambda: main_window(pid))
    wait("清理旧版本", lambda: not [f for f in os.listdir("/Applications") if f.startswith(".DirectDrop-update")])
    a.info = wait("新版本的引擎启动", lambda: (i := a.running()) and i["url"] != a.info["url"] and i)
    wait("新版本重新连上对方", lambda: a.online() and b.online())
    time.sleep(2); shot("7-更新后")
    ok("一键更新：下载、核对、替换、自动重新打开，并重新连上对方")
    assert me["version"] == re.search(r"(\d+\.\d+\.\d+)\.zip$", PACKAGE).group(1), me["version"]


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
    for f in ("A.log", "window.log"):
        if os.path.exists(f"{SHOTS}/{f}"):
            print(f"--- {f}\n" + open(f"{SHOTS}/{f}", errors="replace").read()[-3000:])
