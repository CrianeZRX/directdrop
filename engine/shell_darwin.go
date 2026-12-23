package main

// macOS 原生外壳：窗口、拖放、菜单栏、通知。通过 purego 直接调用 AppKit，
// 不需要 cgo，也就不需要 Xcode，任何平台都能交叉编译出成品。
//
// 传输引擎是同一个可执行文件的子进程（directdrop engine --native）。

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"structs"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

func init() { runtime.LockOSThread() } // AppKit 只能在主线程上用

type nsPoint struct {
	_    structs.HostLayout
	X, Y float64
}
type nsSize struct {
	_    structs.HostLayout
	W, H float64
}
type nsRect struct {
	_      structs.HostLayout
	Origin nsPoint
	Size   nsSize
}

const (
	pbFilenames = "NSFilenamesPboardType" // 访达拖出的文件：路径数组
	pbFileURL   = "public.file-url"
)

var selCache = map[string]objc.SEL{}
var selMu sync.Mutex

func sel(name string) objc.SEL {
	selMu.Lock()
	defer selMu.Unlock()
	s, ok := selCache[name]
	if !ok {
		s = objc.RegisterName(name)
		selCache[name] = s
	}
	return s
}

func class(name string) objc.ID {
	c := objc.GetClass(name)
	if c == 0 {
		panic("missing Objective-C class " + name)
	}
	return objc.ID(c)
}

func nsString(s string) objc.ID {
	return class("NSString").Send(sel("stringWithUTF8String:"), strings.ReplaceAll(s, "\x00", ""))
}

func goString(id objc.ID) string {
	if id == 0 {
		return ""
	}
	return objc.Send[string](id, sel("UTF8String"))
}

func nsStrings(arr objc.ID, each func(objc.ID) objc.ID) []string {
	var out []string
	if arr == 0 {
		return nil
	}
	for i := range objc.Send[uint](arr, sel("count")) {
		if s := goString(each(arr.Send(sel("objectAtIndex:"), i))); s != "" {
			out = append(out, s)
		}
	}
	return out
}

type shell struct {
	delegate, window, web, status objc.ID
	statusLine                    objc.ID
	statusIcon, statusText        string

	mu     sync.Mutex
	queue  []func()
	url    string
	token  string
	stdin  io.WriteCloser
	engine *exec.Cmd
	exited chan struct{}
	quit   bool
	ready  bool     // 页面已加载
	opened []string // 页面加载之前拖到 Dock 图标上的文件
}

var sh = &shell{}

// onMain 把 fn 放到主线程执行。
func (s *shell) onMain(fn func()) {
	s.mu.Lock()
	s.queue = append(s.queue, fn)
	s.mu.Unlock()
	s.delegate.Send(sel("performSelectorOnMainThread:withObject:waitUntilDone:"), sel("ddDrain:"), objc.ID(0), false)
}

func (s *shell) drain() {
	for {
		s.mu.Lock()
		if len(s.queue) == 0 {
			s.mu.Unlock()
			return
		}
		fn := s.queue[0]
		s.queue = s.queue[1:]
		s.mu.Unlock()
		fn()
	}
}

func runShell() {
	h, _ := os.UserHomeDir()
	logPath := filepath.Join(h, "Library/Logs/DirectDrop-window.log")
	os.MkdirAll(filepath.Dir(logPath), 0o755)
	if f, err := os.Create(logPath); err == nil {
		syscall.Dup2(int(f.Fd()), 2) // 崩溃堆栈也会写进来
		log.SetOutput(f)
	}
	background := slices.Contains(os.Args, "--background")

	// 引擎先于任何窗口代码启动：万一窗口部分在这台 Mac 上出问题，
	// 引擎发现外壳没了，会改用浏览器显示同一个界面，照样能传文件。
	startErr := sh.startEngine()
	if errors.Is(startErr, errAlreadyRunning) {
		openRunningUI()
		return
	}

	for _, fw := range []string{"Cocoa", "WebKit", "UserNotifications"} {
		if _, err := purego.Dlopen("/System/Library/Frameworks/"+fw+".framework/"+fw, purego.RTLD_GLOBAL|purego.RTLD_LAZY); err != nil {
			log.Printf("加载 %s: %v", fw, err)
		}
	}
	class("NSAutoreleasePool").Send(sel("new"))
	app := class("NSApplication").Send(sel("sharedApplication"))
	sh.registerClasses()
	sh.delegate = class("DDDelegate").Send(sel("new"))
	app.Send(sel("setDelegate:"), sh.delegate)
	sh.setDock(!background)

	if startErr != nil {
		sh.alert("DirectDrop 无法启动", startErr.Error(), "好")
		return
	}
	if sh.offerMove() {
		return
	}
	sh.buildMenu(app)
	sh.buildWindow()
	sh.buildStatusItem()
	sh.load()
	if !background {
		sh.show()
	}
	go sh.watchState()
	app.Send(sel("run"))
}

// ---- 类 ----

func (s *shell) registerClasses() {
	must := func(c objc.Class, err error) objc.Class {
		if err != nil {
			panic(err)
		}
		return c
	}
	m := func(name string, fn any) objc.MethodDef { return objc.MethodDef{Cmd: sel(name), Fn: fn} }
	delegate := must(objc.RegisterClass("DDDelegate", objc.GetClass("NSObject"), nil, nil, []objc.MethodDef{
		m("ddDrain:", func(_ objc.ID, _ objc.SEL, _ objc.ID) { s.drain() }),
		m("ddShow:", func(_ objc.ID, _ objc.SEL, _ objc.ID) { s.show() }),
		m("ddUpdate:", func(_ objc.ID, _ objc.SEL, _ objc.ID) {
			s.show()
			s.js("dd.checkUpdate")
		}),
		m("ddLink:", func(_ objc.ID, _ objc.SEL, _ objc.ID) {
			s.show()
			s.js("dd.openLink")
		}),
		m("ddAccount:", func(_ objc.ID, _ objc.SEL, _ objc.ID) { go s.post("open-account", nil) }),
		m("ddOpenDest:", func(_ objc.ID, _ objc.SEL, _ objc.ID) { go s.post("open-dest", nil) }),
		m("applicationShouldHandleReopen:hasVisibleWindows:", func(_ objc.ID, _ objc.SEL, _ objc.ID, _ bool) bool {
			s.show()
			return true
		}),
		m("applicationShouldTerminateAfterLastWindowClosed:", func(_ objc.ID, _ objc.SEL, _ objc.ID) bool { return false }),
		m("applicationSupportsSecureRestorableState:", func(_ objc.ID, _ objc.SEL, _ objc.ID) bool { return true }),
		m("applicationWillTerminate:", func(_ objc.ID, _ objc.SEL, _ objc.ID) { s.stopEngine() }),
		m("application:openURLs:", func(_ objc.ID, _ objc.SEL, _ objc.ID, urls objc.ID) {
			paths := nsStrings(urls, func(u objc.ID) objc.ID { return u.Send(sel("path")) })
			s.show()
			s.mu.Lock()
			ready := s.ready
			if !ready {
				s.opened = append(s.opened, paths...)
			}
			s.mu.Unlock()
			if ready {
				s.js("dd.drop", paths, -1, -1)
			}
		}),
		// 关窗口只是隐藏，菜单栏里继续运行，随时可以接收文件。
		m("windowShouldClose:", func(_ objc.ID, _ objc.SEL, w objc.ID) bool {
			w.Send(sel("orderOut:"), objc.ID(0))
			s.setDock(false)
			return false
		}),
		m("userContentController:didReceiveScriptMessage:", func(_ objc.ID, _ objc.SEL, _ objc.ID, msg objc.ID) {
			body := goString(msg.Send(sel("body")).Send(sel("description")))
			s.onMain(func() { s.onPageMessage(body) }) // 先让 WebKit 的回调返回，再弹系统面板
		}),
	}))
	for _, name := range []string{"NSApplicationDelegate", "NSWindowDelegate", "WKScriptMessageHandler"} {
		if p := objc.GetProtocol(name); p != nil {
			delegate.AddProtocol(p)
		}
	}

	// 网页拿不到拖入文件的真实路径，所以在 WKWebView 子类里接管拖放。
	files := func(info objc.ID) []string {
		pb := info.Send(sel("draggingPasteboard"))
		arr := pb.Send(sel("propertyListForType:"), nsString(pbFilenames))
		if paths := nsStrings(arr, func(x objc.ID) objc.ID { return x }); len(paths) > 0 {
			return paths
		}
		// 新式写法：每个文件一项 file:// 地址。
		return nsStrings(pb.Send(sel("pasteboardItems")), func(it objc.ID) objc.ID {
			u := it.Send(sel("stringForType:"), nsString(pbFileURL))
			if u == 0 {
				return 0
			}
			if u = class("NSURL").Send(sel("URLWithString:"), u); u == 0 {
				return 0
			}
			return u.Send(sel("path"))
		})
	}
	hover := func(info objc.ID) uint {
		if len(files(info)) == 0 {
			return 0
		}
		p := objc.Send[nsPoint](info, sel("draggingLocation"))
		s.js("dd.dragOver", p.X, p.Y)
		return 1 // NSDragOperationCopy
	}
	// 网页铺到了标题栏下面，会吃掉那里的鼠标事件，窗口就拖不动了。
	// 所以在网页最上面盖一条透明的视图，专门用来拖动窗口。
	must(objc.RegisterClass("DDDragStrip", objc.GetClass("NSView"), nil, nil, []objc.MethodDef{
		m("mouseDownCanMoveWindow", func(_ objc.ID, _ objc.SEL) bool { return false }), // 由下面的 mouseDown: 处理
		m("acceptsFirstMouse:", func(_ objc.ID, _ objc.SEL, _ objc.ID) bool { return true }),
		m("mouseDown:", func(v objc.ID, _ objc.SEL, e objc.ID) {
			w := v.Send(sel("window"))
			if objc.Send[int](e, sel("clickCount")) != 2 {
				w.Send(sel("performWindowDragWithEvent:"), e)
				return
			}
			// 双击标题栏：按用户在系统设置里选的来。
			switch goString(class("NSUserDefaults").Send(sel("standardUserDefaults")).Send(sel("stringForKey:"), nsString("AppleActionOnDoubleClick"))) {
			case "Minimize":
				w.Send(sel("performMiniaturize:"), objc.ID(0))
			case "None":
			default:
				w.Send(sel("performZoom:"), objc.ID(0))
			}
		}),
	}))
	must(objc.RegisterClass("DDWebView", objc.GetClass("WKWebView"), nil, nil, []objc.MethodDef{
		m("draggingEntered:", func(_ objc.ID, _ objc.SEL, info objc.ID) uint { return hover(info) }),
		m("draggingUpdated:", func(_ objc.ID, _ objc.SEL, info objc.ID) uint { return hover(info) }),
		m("draggingExited:", func(_ objc.ID, _ objc.SEL, _ objc.ID) { s.js("dd.dragEnd") }),
		m("prepareForDragOperation:", func(_ objc.ID, _ objc.SEL, info objc.ID) bool { return len(files(info)) > 0 }),
		m("performDragOperation:", func(_ objc.ID, _ objc.SEL, info objc.ID) bool {
			paths := files(info)
			p := objc.Send[nsPoint](info, sel("draggingLocation"))
			s.js("dd.drop", paths, p.X, p.Y)
			return len(paths) > 0
		}),
		m("concludeDragOperation:", func(_ objc.ID, _ objc.SEL, _ objc.ID) {}),
		// 窗口在后台时，第一次点击也直接生效。
		m("acceptsFirstMouse:", func(_ objc.ID, _ objc.SEL, _ objc.ID) bool { return true }),
	}))
}

// ---- 窗口和菜单 ----

const stripHeight = 48 // 窗口顶部可以拖动的高度；页面在这个范围里不放按钮（见 app.css 的 #app）

func (s *shell) buildWindow() {
	const style = 1 | 2 | 4 | 8 | 1<<15 // 标题、关闭、最小化、缩放、内容延伸到标题栏
	frame := nsRect{Size: nsSize{W: 720, H: 620}}
	w := class("NSWindow").Send(sel("alloc")).Send(sel("initWithContentRect:styleMask:backing:defer:"), frame, uint(style), uint(2), false)
	w.Send(sel("setReleasedWhenClosed:"), false)
	w.Send(sel("setTitle:"), nsString("DirectDrop"))
	w.Send(sel("setTitleVisibility:"), 1)
	w.Send(sel("setTitlebarAppearsTransparent:"), true)
	w.Send(sel("setContentMinSize:"), nsSize{W: 520, H: 460})
	w.Send(sel("setDelegate:"), s.delegate)
	w.Send(sel("center"))
	w.Send(sel("setFrameAutosaveName:"), nsString("DirectDropMain"))

	cfg := class("WKWebViewConfiguration").Send(sel("new"))
	cfg.Send(sel("userContentController")).Send(sel("addScriptMessageHandler:name:"), s.delegate, nsString("dd"))
	web := class("DDWebView").Send(sel("alloc")).Send(sel("initWithFrame:configuration:"), frame, cfg)
	web.Send(sel("setAutoresizingMask:"), uint(2|16))
	types := class("NSMutableArray").Send(sel("array"))
	types.Send(sel("addObject:"), nsString(pbFilenames))
	types.Send(sel("addObject:"), nsString(pbFileURL))
	web.Send(sel("registerForDraggedTypes:"), types)
	w.Send(sel("setContentView:"), web)
	s.window, s.web = w, web

	size := objc.Send[nsRect](web, sel("bounds")).Size
	strip := nsRect{Size: nsSize{W: size.W, H: stripHeight}}
	mask := uint(2 | 32) // 宽度跟随窗口，贴住上边
	if !objc.Send[bool](web, sel("isFlipped")) {
		strip.Origin.Y = size.H - stripHeight
		mask = 2 | 8
	}
	drag := class("DDDragStrip").Send(sel("alloc")).Send(sel("initWithFrame:"), strip)
	drag.Send(sel("setAutoresizingMask:"), mask)
	web.Send(sel("addSubview:"), drag) // 放在网页里面，拖文件到这一条上时仍由网页接收
}

func menuItem(title, action, key string, target objc.ID) objc.ID {
	var a objc.SEL
	if action != "" {
		a = sel(action)
	}
	it := class("NSMenuItem").Send(sel("alloc")).Send(sel("initWithTitle:action:keyEquivalent:"), nsString(title), a, nsString(key))
	if target != 0 {
		it.Send(sel("setTarget:"), target)
	}
	return it
}

func newMenu(title string, items ...objc.ID) objc.ID {
	m := class("NSMenu").Send(sel("alloc")).Send(sel("initWithTitle:"), nsString(title))
	for _, it := range items {
		if it == 0 {
			it = class("NSMenuItem").Send(sel("separatorItem"))
		}
		m.Send(sel("addItem:"), it)
	}
	return m
}

func (s *shell) buildMenu(app objc.ID) {
	bar := newMenu("")
	for _, m := range []objc.ID{
		newMenu("DirectDrop",
			menuItem("关于 DirectDrop", "orderFrontStandardAboutPanel:", "", 0),
			menuItem("检查更新…", "ddUpdate:", "", s.delegate),
			menuItem("查看 iCloud 账户…", "ddAccount:", "", s.delegate),
			menuItem("用连接码连接…", "ddLink:", "l", s.delegate), 0,
			menuItem("隐藏 DirectDrop", "hide:", "h", 0), 0,
			menuItem("退出 DirectDrop", "terminate:", "q", 0)),
		newMenu("编辑",
			menuItem("拷贝", "copy:", "c", 0),
			menuItem("粘贴", "paste:", "v", 0),
			menuItem("全选", "selectAll:", "a", 0)),
		newMenu("窗口",
			menuItem("打开主窗口", "ddShow:", "0", s.delegate),
			menuItem("最小化", "performMiniaturize:", "m", 0),
			menuItem("关闭", "performClose:", "w", 0)),
	} {
		it := class("NSMenuItem").Send(sel("new"))
		it.Send(sel("setSubmenu:"), m)
		bar.Send(sel("addItem:"), it)
	}
	app.Send(sel("setMainMenu:"), bar)
}

func (s *shell) buildStatusItem() {
	it := class("NSStatusBar").Send(sel("systemStatusBar")).Send(sel("statusItemWithLength:"), float64(-1))
	it.Send(sel("retain"))
	s.statusLine = menuItem("正在启动…", "", "", 0)
	it.Send(sel("setMenu:"), newMenu("",
		s.statusLine, 0,
		menuItem("打开 DirectDrop", "ddShow:", "", s.delegate),
		menuItem("打开接收文件夹", "ddOpenDest:", "", s.delegate),
		menuItem("检查更新…", "ddUpdate:", "", s.delegate), 0,
		menuItem("退出", "terminate:", "", 0)))
	s.status = it
	s.setStatus("bolt.horizontal", "", "正在启动…")
}

func (s *shell) setStatus(icon, text, line string) {
	btn := s.status.Send(sel("button"))
	if icon != s.statusIcon {
		s.statusIcon = icon
		img := class("NSImage").Send(sel("imageWithSystemSymbolName:accessibilityDescription:"), nsString(icon), nsString("DirectDrop"))
		if img != 0 {
			btn.Send(sel("setImage:"), img)
			btn.Send(sel("setImagePosition:"), uint(2)) // 图标在左
		} else if text == "" {
			text = "DD"
		}
	}
	if text != s.statusText {
		s.statusText = text
		btn.Send(sel("setTitle:"), nsString(text))
	}
	s.statusLine.Send(sel("setTitle:"), nsString(line))
}

// setDock：有窗口时是普通应用（程序坞里有图标）；窗口关掉后只留菜单栏图标。
func (s *shell) setDock(visible bool) {
	policy := 1 // NSApplicationActivationPolicyAccessory
	if visible {
		policy = 0
	}
	class("NSApplication").Send(sel("sharedApplication")).Send(sel("setActivationPolicy:"), policy)
}

func (s *shell) show() {
	if s.window == 0 {
		return
	}
	s.setDock(true)
	class("NSApplication").Send(sel("sharedApplication")).Send(sel("activateIgnoringOtherApps:"), true)
	s.window.Send(sel("makeKeyAndOrderFront:"), objc.ID(0))
}

func (s *shell) load() {
	s.mu.Lock()
	u := s.url
	s.ready = false
	s.mu.Unlock()
	req := class("NSURLRequest").Send(sel("requestWithURL:"), class("NSURL").Send(sel("URLWithString:"), nsString(u)))
	s.web.Send(sel("loadRequest:"), req)
}

// js 调用页面里的函数，参数用 JSON 编码，不会有注入问题。
func (s *shell) js(fn string, args ...any) {
	parts := make([]string, len(args))
	for i, a := range args {
		b, _ := json.Marshal(a)
		parts[i] = string(b)
	}
	s.web.Send(sel("evaluateJavaScript:completionHandler:"), nsString(fmt.Sprintf("%s(%s)", fn, strings.Join(parts, ","))), objc.ID(0))
}

func (s *shell) onPageMessage(body string) {
	var m struct{ Do, Peer string }
	if json.Unmarshal([]byte(body), &m) != nil {
		return
	}
	switch m.Do {
	case "ready":
		s.mu.Lock()
		s.ready = true
		opened := s.opened
		s.opened = nil
		io.WriteString(s.stdin, "ready\n")
		s.mu.Unlock()
		if len(opened) > 0 {
			s.js("dd.drop", opened, -1, -1)
		}
	case "pick":
		if paths := openPanel("发送", true); len(paths) > 0 {
			s.js("dd.send", m.Peer, paths)
		}
	case "dest":
		if paths := openPanel("选择", false); len(paths) > 0 {
			s.js("dd.setDest", paths[0])
		}
	}
}

func openPanel(prompt string, files bool) []string {
	p := class("NSOpenPanel").Send(sel("openPanel"))
	p.Send(sel("setCanChooseFiles:"), files)
	p.Send(sel("setCanChooseDirectories:"), true)
	p.Send(sel("setAllowsMultipleSelection:"), files)
	p.Send(sel("setCanCreateDirectories:"), !files)
	p.Send(sel("setPrompt:"), nsString(prompt))
	if objc.Send[int](p, sel("runModal")) != 1 {
		return nil
	}
	return nsStrings(p.Send(sel("URLs")), func(u objc.ID) objc.ID { return u.Send(sel("path")) })
}

func (s *shell) alert(title, text string, buttons ...string) int {
	class("NSApplication").Send(sel("sharedApplication")).Send(sel("activateIgnoringOtherApps:"), true)
	a := class("NSAlert").Send(sel("new"))
	a.Send(sel("setMessageText:"), nsString(title))
	a.Send(sel("setInformativeText:"), nsString(text))
	for _, b := range buttons {
		a.Send(sel("addButtonWithTitle:"), nsString(b))
	}
	return objc.Send[int](a, sel("runModal")) - 1000
}

// ---- 引擎子进程 ----

var errAlreadyRunning = errors.New("already running")

func (s *shell) startEngine() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "engine", "--native")
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	line, _ := bufio.NewReader(out).ReadBytes('\n')
	var hello struct{ URL, Token, Error string }
	json.Unmarshal(line, &hello)
	if hello.URL == "" {
		cmd.Wait()
		if hello.Error == errRunning.Error() {
			return errAlreadyRunning
		}
		return errors.New(orDefault(hello.Error, "传输引擎没有响应"))
	}
	exited := make(chan struct{})
	s.mu.Lock()
	s.url, s.token, s.stdin, s.engine, s.exited = hello.URL, hello.Token, in, cmd, exited
	s.mu.Unlock()
	go func() {
		err := cmd.Wait()
		close(exited)
		s.mu.Lock()
		quitting := s.quit
		s.mu.Unlock()
		if quitting {
			return
		}
		log.Printf("引擎意外退出: %v，正在重启", err)
		time.Sleep(time.Second)
		if err := s.startEngine(); err != nil {
			s.onMain(func() {
				s.alert("传输引擎停止了", err.Error()+"\n\n请重新打开 DirectDrop。", "好")
				class("NSApplication").Send(sel("sharedApplication")).Send(sel("terminate:"), objc.ID(0))
			})
			return
		}
		s.onMain(s.load)
	}()
	return nil
}

func (s *shell) stopEngine() {
	s.mu.Lock()
	s.quit = true
	in, exited := s.stdin, s.exited
	s.mu.Unlock()
	if in == nil {
		return
	}
	io.WriteString(in, "quit\n")
	select {
	case <-exited:
	case <-time.After(3 * time.Second):
		s.engine.Process.Kill()
	}
}

func (s *shell) request(method, action string, body any) (*http.Response, error) {
	s.mu.Lock()
	u, token := s.url, s.token
	s.mu.Unlock()
	base, err := url.Parse(u)
	if err != nil {
		return nil, err
	}
	b, _ := json.Marshal(body)
	req, err := http.NewRequest(method, "http://"+base.Host+"/api/"+action, strings.NewReader(string(b)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	return localHTTP.Do(req)
}

// 不走系统代理，否则代理软件会拦截对 127.0.0.1 的请求。
var localHTTP = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil}}

func (s *shell) post(action string, body any) {
	if body == nil {
		body = struct{}{}
	}
	if r, err := s.request("POST", action, body); err == nil {
		r.Body.Close()
	}
}

// ---- 菜单栏状态和通知 ----

func (s *shell) watchState() {
	notified := map[string]bool{}
	first, asked := true, false
	for ; ; time.Sleep(time.Second) {
		r, err := s.request("GET", "state", nil)
		if err != nil {
			continue
		}
		var st uiState
		err = json.NewDecoder(r.Body).Decode(&st)
		r.Body.Close()
		if err != nil {
			continue
		}
		switch up := st.Me.Update; {
		case up.State == upRestarting:
			// 新版本已经替换好，退出后会自动打开。
			s.onMain(func() { class("NSApplication").Send(sel("sharedApplication")).Send(sel("terminate:"), objc.ID(0)) })
			return
		case up.State == upAvailable && !up.Notified:
			s.post("update-notified", nil)
			s.onMain(func() { notify("DirectDrop 有新版本 "+up.Version, "打开 DirectDrop，点一下就能更新") })
		}
		icon, text, line := summarize(st)
		s.onMain(func() { s.setStatus(icon, text, line) })
		if len(st.Peers) > 0 && !asked {
			asked = true
			s.onMain(askNotifications)
		}
		for _, t := range st.Transfers {
			if !t.finished() || notified[t.ID+t.Status] {
				continue
			}
			notified[t.ID+t.Status] = true
			if first {
				continue
			}
			switch {
			case t.Status == stDone && t.Dir == "in":
				s.onMain(func() { notify("收到 "+t.Name, "来自 "+t.PeerName+"，已存到接收文件夹") })
			case t.Status == stDone:
				s.onMain(func() { notify("已发送 "+t.Name, t.PeerName+" 已收到") })
			case t.Status == stFailed:
				s.onMain(func() { notify("传输失败："+t.Name, t.Error) })
			}
		}
		first = false
	}
}

func summarize(st uiState) (icon, text, line string) {
	var done, size int64
	for _, t := range st.Transfers {
		if t.Status == stActive {
			done, size = done+t.Done, size+t.Size
		}
	}
	online := ""
	for _, p := range st.Peers {
		if p.Online {
			online = p.Name
		}
	}
	switch {
	case size > 0:
		pct := fmt.Sprintf("%d%%", done*100/size)
		return "arrow.left.arrow.right", " " + pct, "正在传输 " + pct
	case st.Me.CloudErr != "":
		return "exclamationmark.triangle", "", "需要处理：打开 DirectDrop 查看"
	case online != "":
		return "bolt.horizontal.fill", "", "已连接 " + online
	case len(st.Peers) == 0:
		return "bolt.horizontal", "", "正在等待另一台 Mac"
	}
	return "bolt.horizontal", "", "另一台 Mac 未连接"
}

func notificationCenter() objc.ID {
	if bundlePath() == "" || objc.GetClass("UNUserNotificationCenter") == 0 {
		return 0
	}
	return class("UNUserNotificationCenter").Send(sel("currentNotificationCenter"))
}

var notifyAllowed atomic.Bool

func askNotifications() {
	if c := notificationCenter(); c != 0 {
		done := objc.NewBlock(func(_ objc.Block, granted bool, _ objc.ID) { notifyAllowed.Store(granted) })
		c.Send(sel("requestAuthorizationWithOptions:completionHandler:"), uint(1<<1|1<<2), done) // 声音、横幅
	}
}

func notify(title, body string) {
	c := notificationCenter()
	if c == 0 || !notifyAllowed.Load() {
		// 没有签名的应用可能拿不到通知权限，退而用系统脚本发通知。
		go exec.Command("/usr/bin/osascript",
			"-e", "on run argv",
			"-e", "display notification (item 2 of argv) with title (item 1 of argv)",
			"-e", "end run", title, body).Run()
		return
	}
	content := class("UNMutableNotificationContent").Send(sel("new"))
	content.Send(sel("setTitle:"), nsString(title))
	content.Send(sel("setBody:"), nsString(body))
	content.Send(sel("setSound:"), class("UNNotificationSound").Send(sel("defaultSound")))
	id := nsString(fmt.Sprintf("dd-%d", time.Now().UnixNano()))
	req := class("UNNotificationRequest").Send(sel("requestWithIdentifier:content:trigger:"), id, content, objc.ID(0))
	c.Send(sel("addNotificationRequest:withCompletionHandler:"), req, objc.ID(0))
	content.Send(sel("release"))
}

// ---- 安装 ----

// offerMove：从“下载”文件夹直接打开时，帮用户搬到“应用程序”。
// 系统会把未搬动的下载应用放在一个随机的只读位置运行，开机启动会因此失效。
func (s *shell) offerMove() bool {
	app := bundlePath()
	h, _ := os.UserHomeDir()
	if app == "" || strings.HasPrefix(app, "/Applications/") || strings.HasPrefix(app, filepath.Join(h, "Applications")+"/") {
		return false
	}
	if s.alert("把 DirectDrop 移到“应用程序”文件夹？", "移过去以后才能开机自动启动。", "移动并打开", "暂不") != 0 {
		return false
	}
	s.stopEngine() // 搬过去的那一份会启动自己的引擎
	restart := func() bool {
		s.mu.Lock()
		s.quit = false
		s.mu.Unlock()
		return s.startEngine() != nil
	}
	dst := "/Applications/DirectDrop.app"
	exec.Command("/usr/bin/pkill", "-f", dst+"/Contents/MacOS/").Run() // 正在运行的旧版本
	tmp := dst + ".new"
	os.RemoveAll(tmp)
	err := exec.Command("/usr/bin/ditto", app, tmp).Run()
	if err == nil {
		os.RemoveAll(dst)
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		os.RemoveAll(tmp)
		s.alert("没能自动移动", "请在访达里把 DirectDrop 拖到“应用程序”文件夹。现在先继续运行。", "好")
		return restart()
	}
	// 用户刚刚已经批准打开它；去掉“来自互联网”的标记，否则搬过去之后还会被再问一遍。
	exec.Command("/usr/bin/xattr", "-dr", "com.apple.quarantine", dst).Run()
	exec.Command("/bin/sh", "-c", `sleep 1; exec /usr/bin/open "$0"`, dst).Start()
	return true
}

// openRunningUI：DirectDrop 已经在运行时，把它叫到前台，自己退出。
func openRunningUI() {
	home, _, _, _ := platformPaths()
	var r runningInfo
	if b, err := os.ReadFile(filepath.Join(home, "running.json")); err == nil {
		json.Unmarshal(b, &r)
	}
	switch {
	case r.Native:
		exec.Command("/usr/bin/open", "-b", bundleID).Run()
	case r.URL != "":
		platformOpen(r.URL) // 引擎在用浏览器界面
	}
}

const bundleID = "local.directdrop.app"
