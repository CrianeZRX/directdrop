package main

import (
	"bytes"
	"context"
	"errors"
	"html"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
	"golang.org/x/sys/unix"
)

func platformPaths() (home, cloud, dest, logFile string) {
	h, _ := os.UserHomeDir()
	return filepath.Join(h, "Library/Application Support/DirectDrop"),
		filepath.Join(h, "Library/Mobile Documents/com~apple~CloudDocs"),
		filepath.Join(h, "Downloads/DirectDrop"),
		filepath.Join(h, "Library/Logs/DirectDrop.log")
}

func output(timeout time.Duration, name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	b, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func platformName() string {
	if n := output(3*time.Second, "/usr/sbin/scutil", "--get", "ComputerName"); n != "" {
		return n
	}
	n, _ := os.Hostname()
	return strings.TrimSuffix(n, ".local")
}

func platformKind() string {
	if strings.Contains(output(3*time.Second, "/usr/bin/pmset", "-g", "batt"), "InternalBattery") {
		return "laptop"
	}
	return "desktop"
}

// platformCloudDownload 让系统下载一个还只是占位符的 iCloud 文件。
func platformCloudDownload(path string) {
	go output(20*time.Second, "/usr/bin/brctl", "download", path)
}

// platformDataless：macOS 14 起，没下载的 iCloud 文件看起来和普通文件一样，但内容不在本机。
func platformDataless(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Flags&0x40000000 != 0 // SF_DATALESS
}

func platformOS() string {
	return "macOS " + output(3*time.Second, "/usr/bin/sw_vers", "-productVersion")
}

// platformCloudItem 向系统查询一个文件的 iCloud 同步状态。
func platformCloudItem(path string) (item cloudItem) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	const lib = "/System/Library/Frameworks/Foundation.framework/Foundation"
	h, err := purego.Dlopen(lib, purego.RTLD_GLOBAL|purego.RTLD_LAZY)
	if err != nil {
		return item
	}
	pool := class("NSAutoreleasePool").Send(sel("new"))
	defer pool.Send(sel("drain"))
	url := class("NSURL").Send(sel("fileURLWithPath:"), nsString(path))
	get := func(name string) objc.ID {
		key, err := purego.Dlsym(h, name)
		if err != nil {
			return 0
		}
		values := url.Send(sel("resourceValuesForKeys:error:"),
			class("NSArray").Send(sel("arrayWithObject:"), **(**objc.ID)(unsafe.Pointer(&key))), objc.ID(0))
		if values == 0 {
			return 0
		}
		return values.Send(sel("objectForKey:"), **(**objc.ID)(unsafe.Pointer(&key)))
	}
	yes := func(name string) bool {
		v := get(name)
		return v != 0 && objc.Send[bool](v, sel("boolValue"))
	}
	item.Ubiquitous = yes("NSURLIsUbiquitousItemKey")
	item.Uploaded = yes("NSURLUbiquitousItemIsUploadedKey")
	item.Uploading = yes("NSURLUbiquitousItemIsUploadingKey")
	if e := get("NSURLUbiquitousItemUploadingErrorKey"); e != 0 {
		item.Error = goString(e.Send(sel("localizedDescription")))
	}
	return item
}

// platformBypassInterface：如果默认路由走 VPN / 代理的虚拟网卡，返回真正的物理网卡。
// 这类软件通常会让打洞失败，所以要额外准备一个绑定物理网卡的套接字。
// 代理软件的“增强模式 / TUN 模式”不一定改默认路由，更常见的是加几条更具体的路由把公网流量引走，
// 所以要看去公网地址实际走哪块网卡。这两个地址分别落在地址空间的两半。
var routeProbes = []string{"default", "1.1.1.1", "223.5.5.5"}

func physicalInterface(name string) bool {
	return strings.HasPrefix(name, "en") || strings.HasPrefix(name, "bridge")
}

// platformRoutes 给“连接诊断”说明去公网的流量走哪块网卡。
func platformRoutes() string {
	var parts []string
	for _, dst := range routeProbes {
		parts = append(parts, dst+"→"+orDefault(routeInterface(dst), "无"))
	}
	return "路由: " + strings.Join(parts, " ") + "\n"
}

func platformBypassInterface() string {
	captured := false
	for _, dst := range routeProbes {
		if via := routeInterface(dst); via != "" && !physicalInterface(via) {
			captured = true
			break
		}
	}
	if !captured {
		return ""
	}
	ifs, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, i := range ifs {
		if !strings.HasPrefix(i.Name, "en") || i.Flags&net.FlagUp == 0 || i.Flags&net.FlagRunning == 0 {
			continue
		}
		if !hasRoutableIPv4(i) {
			continue
		}
		if routeInterface("-ifscope", i.Name, "default") == i.Name {
			return i.Name
		}
	}
	return ""
}

func routeInterface(args ...string) string {
	out := output(3*time.Second, "/sbin/route", append([]string{"-n", "get"}, args...)...)
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "interface:"); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func platformBindInterface(rc syscall.RawConn, name string) error {
	ifi, err := net.InterfaceByName(name)
	if err != nil {
		return err
	}
	var e4, e6 error
	if err := rc.Control(func(fd uintptr) {
		e6 = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_BOUND_IF, ifi.Index)
		e4 = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_BOUND_IF, ifi.Index)
	}); err != nil {
		return err
	}
	if e4 != nil && e6 != nil {
		return errors.Join(e4, e6)
	}
	return nil
}

func platformReveal(path string) error { return exec.Command("/usr/bin/open", "-R", path).Run() }
func platformOpen(path string) error   { return exec.Command("/usr/bin/open", path).Run() }

// platformPickFiles 只在没有原生外壳（直接用浏览器打开界面）时使用。
func platformPickFiles() ([]string, error) {
	script := `set out to ""
repeat with f in (choose file with prompt "选择要发送的文件" with multiple selections allowed)
set out to out & POSIX path of f & linefeed
end repeat
return out`
	b, err := exec.Command("/usr/bin/osascript", "-e", script).Output()
	if err != nil {
		return nil, nil // 用户点了取消
	}
	var paths []string
	for _, l := range bytes.Split(b, []byte("\n")) {
		if len(bytes.TrimSpace(l)) > 0 {
			paths = append(paths, string(l))
		}
	}
	return paths, nil
}

// platformStayAwake 在传输期间阻止系统因空闲而睡眠。
func platformStayAwake() (release func()) {
	cmd := exec.Command("/usr/bin/caffeinate", "-i", "-m", "-w", strconv.Itoa(os.Getpid()))
	if cmd.Start() != nil {
		return func() {}
	}
	return func() {
		cmd.Process.Kill()
		cmd.Wait()
	}
}

func freeSpace(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

const loginAgent = "local.directdrop.login"

func loginPlist() string {
	h, _ := os.UserHomeDir()
	return filepath.Join(h, "Library/LaunchAgents", loginAgent+".plist")
}

// bundlePath 返回 .app 的路径；不是从 .app 里运行时为空。
func bundlePath() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if app, _, ok := strings.Cut(exe, ".app/Contents/MacOS/"); ok {
		return app + ".app"
	}
	return ""
}

func platformLoginItem() (can, on bool) {
	app := bundlePath()
	can = app != "" && !strings.Contains(app, "/AppTranslocation/")
	b, err := os.ReadFile(loginPlist())
	return can, err == nil && strings.Contains(string(b), "<string>"+html.EscapeString(app)+"</string>")
}

func platformSetLoginItem(on bool) error {
	if !on {
		err := os.Remove(loginPlist())
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	app := bundlePath()
	if app == "" || strings.Contains(app, "/AppTranslocation/") {
		return errors.New("请先把 DirectDrop 移到“应用程序”文件夹")
	}
	if err := os.MkdirAll(filepath.Dir(loginPlist()), 0o755); err != nil {
		return err
	}
	return os.WriteFile(loginPlist(), []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>`+loginAgent+`</string>
<key>ProgramArguments</key><array><string>/usr/bin/open</string><string>-g</string><string>-a</string><string>`+html.EscapeString(app)+`</string><string>--args</string><string>--background</string></array>
<key>RunAtLoad</key><true/>
</dict></plist>
`), 0o644)
}

// ---- 更新 ----

func platformProxySettings() string { return output(3*time.Second, "/usr/sbin/scutil", "--proxy") }

func platformCanUpdate() bool {
	app := bundlePath()
	return app != "" && !strings.Contains(app, "/AppTranslocation/") &&
		unix.Access(filepath.Dir(app), unix.W_OK) == nil && unix.Access(app, unix.W_OK) == nil
}

// platformInstallUpdate 用新版本替换正在运行的应用，并安排它在当前应用退出后打开。
// 先在旁边准备好并核对完，最后只做两次改名；中途失败时旧版本原样保留。
func platformInstallUpdate(version string, native bool, download func(zip string) error) error {
	app := bundlePath()
	dir, err := os.MkdirTemp(filepath.Dir(app), ".DirectDrop-update-")
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			os.RemoveAll(dir)
		}
	}()
	zip := filepath.Join(dir, "new.zip")
	if err := download(zip); err != nil {
		return err
	}
	if err := exec.Command("/usr/bin/ditto", "-x", "-k", zip, filepath.Join(dir, "new")).Run(); err != nil {
		return errors.New("安装包解压失败")
	}
	fresh := filepath.Join(dir, "new", "DirectDrop.app")
	if err := exec.Command("/usr/bin/codesign", "--verify", "--deep", "--strict", fresh).Run(); err != nil {
		return errors.New("安装包不完整，已放弃")
	}
	info := func(key string) string {
		return output(5*time.Second, "/usr/bin/plutil", "-extract", key, "raw", filepath.Join(fresh, "Contents/Info.plist"))
	}
	if info("CFBundleIdentifier") != bundleID || info("CFBundleShortVersionString") != version {
		return errors.New("安装包和版本号对不上，已放弃")
	}
	old := filepath.Join(dir, "old.app")
	if err := os.Rename(app, old); err != nil {
		return errors.New("系统不允许替换应用，请到下载页手动更新")
	}
	if err := os.Rename(fresh, app); err != nil {
		os.Rename(old, app)
		return errors.New("系统不允许替换应用，请到下载页手动更新")
	}
	keep = true // 旧版本还在运行，由下面的脚本等它退出后清理
	pid := os.Getpid()
	if native {
		pid = os.Getppid()
	}
	cmd := exec.Command("/bin/sh", "-c",
		`i=0; while kill -0 "$1" 2>/dev/null && [ $i -lt 100 ]; do sleep 0.2; i=$((i+1)); done; rm -rf "$2"; exec /usr/bin/open "$3"`,
		"sh", strconv.Itoa(pid), dir, app)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}

// ---- iCloud 账户 ----

// platformAccount 读出登录的 iCloud 账户。系统没有给普通应用提供查询接口，只能读系统自己的偏好设置；
// macOS 27 起这里不再有账户，新的位置需要“完全磁盘访问权限”，不值得为此索取，所以返回空。
func platformAccount() string {
	return parseAccounts(output(5*time.Second, "/usr/bin/defaults", "export", orDefault(os.Getenv("DIRECTDROP_ACCOUNTS"), "MobileMeAccounts"), "-"))
}

func platformOpenAccountSettings() error {
	return exec.Command("/usr/bin/open", "x-apple.systempreferences:com.apple.systempreferences.AppleIDSettings").Run()
}

// 只读状态；Finder 启动的应用没有终端里的 PATH。显式指定 CLI 模式，
// 不启动图形界面、不登录、不更改用户的路由或 VPN 开关。
func platformTailStatus() []byte {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, path := range []string{"/Applications/Tailscale.app/Contents/MacOS/Tailscale", "/opt/homebrew/bin/tailscale", "/usr/local/bin/tailscale"} {
		if _, err := os.Stat(path); err == nil {
			cmd := exec.CommandContext(ctx, path, "status", "--json")
			cmd.Env = append(os.Environ(), "TAILSCALE_BE_CLI=1")
			data, err := cmd.Output()
			if err == nil {
				return data
			}
			break
		}
	}
	return nil
}
