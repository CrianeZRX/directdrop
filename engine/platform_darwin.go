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
	"strconv"
	"strings"
	"syscall"
	"time"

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

// platformBypassInterface：如果默认路由走 VPN / 代理的虚拟网卡，返回真正的物理网卡。
// 这类软件通常会让打洞失败，所以要额外准备一个绑定物理网卡的套接字。
func platformBypassInterface() string {
	def := routeInterface("default")
	if def == "" || strings.HasPrefix(def, "en") || strings.HasPrefix(def, "bridge") {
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
