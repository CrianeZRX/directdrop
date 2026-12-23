#!/usr/bin/env python3
"""打包 DirectDrop.app（Intel + Apple 芯片通用），在 macOS、Linux 上都能运行。

    python3 build.py [版本号]

不写版本号时用最近的 git 标签。需要 Go。签名：macOS 上用系统自带的 codesign；其他系统用 rcodesign
（https://github.com/indygreg/apple-platform-rs，放进 PATH 或用环境变量 RCODESIGN 指定）。
这里做的是“本地签名”（ad-hoc），没有 Apple 开发者账号也能用；首次打开时需要在
系统设置里点一次“仍要打开”，见 README。
"""
import os, re, shutil, stat, struct, subprocess, sys, zipfile

ROOT = os.path.dirname(os.path.abspath(__file__))
DIST = os.path.join(ROOT, "dist")
APP = os.path.join(DIST, "DirectDrop.app")
ARCHES = [("arm64", 0x0100000C, 0), ("amd64", 0x01000007, 3)]  # GOARCH, cputype, cpusubtype


def run(*cmd, **kw):
    subprocess.run(cmd, check=True, **kw)


def version():
    v = sys.argv[1] if len(sys.argv) > 1 else subprocess.run(
        ["git", "describe", "--tags", "--abbrev=0", "--match", "v*"], cwd=ROOT, capture_output=True, text=True).stdout.strip()
    v = v.removeprefix("v") or "0.0.0"
    if not re.fullmatch(r"\d+\.\d+\.\d+", v):
        sys.exit(f"版本号要写成 1.2.3 的样子，不能是 {v}")
    return v


def build(goarch, v):
    out = os.path.join(DIST, "directdrop-" + goarch)
    env = dict(os.environ, GOOS="darwin", GOARCH=goarch, CGO_ENABLED="0")
    run("go", "build", "-trimpath", f"-ldflags=-s -w -X main.version={v}", "-o", out, ".", cwd=os.path.join(ROOT, "engine"), env=env)
    return out


def min_macos(path):
    """编译出来的程序要求的最低 macOS 版本（由 Go 决定，写进 Info.plist 时要一致）。"""
    b = open(path, "rb").read(65536)
    pos = 32
    for _ in range(struct.unpack_from("<I", b, 16)[0]):
        cmd, size = struct.unpack_from("<II", b, pos)
        if cmd == 0x32:  # LC_BUILD_VERSION
            v = struct.unpack_from("<I", b, pos + 12)[0]
            return f"{v >> 16}.{v >> 8 & 255}"
        pos += size
    sys.exit(f"{path} 里没有最低系统版本")


def universal(slices, out):
    """把两个单架构的 Mach-O 合成一个通用二进制（等同于 lipo -create）。"""
    align = 14  # 16 KB，Apple 芯片的页大小
    blobs = [open(p, "rb").read() for p, _, _ in slices]
    offset = 1 << align
    table = b""
    for blob, (_, cpu, sub) in zip(blobs, slices):
        table += struct.pack(">IIIII", cpu, sub, offset, len(blob), align)
        offset = (offset + len(blob) + (1 << align) - 1) >> align << align
    with open(out, "wb") as f:
        f.write(struct.pack(">II", 0xCAFEBABE, len(slices)) + table)
        for blob, entry in zip(blobs, struct.iter_unpack(">IIIII", table)):
            f.seek(entry[2])
            f.write(blob)
    os.chmod(out, 0o755)


def sign(app):
    if sys.platform == "darwin":
        run("codesign", "--force", "--deep", "--sign", "-", app)
        return
    tool = os.environ.get("RCODESIGN") or shutil.which("rcodesign")
    if not tool:
        sys.exit("没有找到 rcodesign，无法签名。Apple 芯片的 Mac 不能运行没有签名的程序。")
    run(tool, "sign", app, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


def zip_app(app, out):
    """zip 里要保留可执行权限，否则解压出来打不开。"""
    with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED, compresslevel=9) as z:
        base = os.path.dirname(app)
        for d, dirs, files in os.walk(app):
            dirs.sort()
            for name in sorted(dirs) + sorted(files):
                p = os.path.join(d, name)
                st = os.lstat(p)
                info = zipfile.ZipInfo(os.path.relpath(p, base) + ("/" if stat.S_ISDIR(st.st_mode) else ""))
                info.create_system = 3  # Unix
                info.external_attr = (st.st_mode & 0xFFFF) << 16
                info.date_time = (2026, 1, 1, 0, 0, 0)
                if stat.S_ISDIR(st.st_mode):
                    info.external_attr |= 0x10
                    z.writestr(info, b"")
                else:
                    info.compress_type = zipfile.ZIP_DEFLATED
                    z.writestr(info, open(p, "rb").read())


def main():
    v = version()
    shutil.rmtree(DIST, ignore_errors=True)
    for sub in ("Contents/MacOS", "Contents/Resources/zh-Hans.lproj"):
        os.makedirs(os.path.join(APP, sub))
    slices = [(build(a, v), cpu, subtype) for a, cpu, subtype in ARCHES]
    universal(slices, os.path.join(APP, "Contents/MacOS/DirectDrop"))
    macos = min_macos(slices[0][0])
    for p, _, _ in slices:
        os.remove(p)
    pk = os.path.join(ROOT, "packaging")
    plist = open(os.path.join(pk, "Info.plist"), encoding="utf-8").read().replace("@VERSION@", v).replace("@MACOS@", macos)
    open(os.path.join(APP, "Contents/Info.plist"), "w", encoding="utf-8").write(plist)
    open(os.path.join(APP, "Contents/PkgInfo"), "w").write("APPL????")
    shutil.copy(os.path.join(pk, "AppIcon.icns"), os.path.join(APP, "Contents/Resources/AppIcon.icns"))
    # 有了这个文件夹，系统自带的面板和菜单（“取消”“打开”等）才会显示中文。
    open(os.path.join(APP, "Contents/Resources/zh-Hans.lproj/InfoPlist.strings"), "w", encoding="utf-8").write(
        '"CFBundleDisplayName" = "DirectDrop";\n')
    sign(APP)
    out = os.path.join(DIST, f"DirectDrop-{v}.zip")
    zip_app(APP, out)
    print(f"{out}  {os.path.getsize(out) / 1e6:.1f} MB")


if __name__ == "__main__":
    main()
