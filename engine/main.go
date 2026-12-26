package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// 版本号在打包时由 build.py 填入（来自 git 标签）。
const devVersion = "0.0.0"

var version = "0.0.0"

// 国内外都有，任意两台能用就够了。这些服务器只会告诉我们“你的公网地址是什么”，不经手任何文件。
var defaultStun = []string{
	"stun.miwifi.com:3478",
	"stun.chat.bilibili.com:3478",
	"stun.cloudflare.com:3478",
	"stun.l.google.com:19302",
	"stun.nextcloud.com:3478",
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "engine" {
		native := len(os.Args) > 2 && os.Args[2] == "--native"
		if err := runEngine(native); err != nil {
			// 外壳从标准输出读第一行；出错时也走同一条路，好让用户看到原因。
			json.NewEncoder(os.Stdout).Encode(map[string]string{"error": err.Error()})
			log.Fatal(err)
		}
		return
	}
	runShell()
}

func runEngine(native bool) error {
	home, cloud, dest, logFile := platformPaths()
	override := func(p *string, env string) {
		if v := os.Getenv(env); v != "" {
			*p = v
		}
	}
	override(&home, "DIRECTDROP_HOME")
	override(&cloud, "DIRECTDROP_CLOUD")
	override(&dest, "DIRECTDROP_DEST")
	if os.Getenv("DIRECTDROP_HOME") != "" {
		logFile = filepath.Join(home, "engine.log")
	}
	stun := defaultStun
	if v := os.Getenv("DIRECTDROP_STUN"); v != "" {
		stun = strings.Split(v, ",")
	}

	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	logs.open(logFile)
	log.SetOutput(logs)
	unlock, err := singleInstance(filepath.Join(home, "lock"))
	if err != nil {
		return err
	}
	defer unlock()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := loadConfig(home, dest)
	if err != nil {
		return err
	}
	key := cfg.get().privateKey()
	cert, err := selfSignedCert(key)
	if err != nil {
		return err
	}
	n := &Node{
		cfg: cfg, id: deviceID(cfg.get().publicKey()), name: orDefault(os.Getenv("DIRECTDROP_NAME"), platformName()),
		kind: platformKind(), cloud: newCloudStore(cloud, home), stun: stun, hub: newHub(), tlsCert: cert,
		native: native, home: home, peers: map[string]*peer{}, nat: "unknown", ctx: ctx,
	}
	n.xfer = newTransfers(n, home)
	n.update = newUpdater(n)
	log.Printf("DirectDrop %s 启动，本机 %s (%s)", version, n.name, n.id[:8])
	if err := n.start(ctx); err != nil {
		return err
	}
	go n.xfer.loop()
	go n.update.loop(ctx)
	go n.accountLoop()
	go func() {
		// 现在就碰一下接收文件夹：系统的授权提示会在用户面前弹出，
		// 而不是等文件传到一半、电脑前没人的时候。
		d := cfg.get().Dest
		if os.MkdirAll(d, 0o755) == nil {
			os.ReadDir(d)
		}
		// 接收方要一直开着才收得到文件，所以默认开机启动；界面上可以关掉。
		// （只做一次，而且要等应用已经放进“应用程序”文件夹。）
		if can, on := platformLoginItem(); native && can && !cfg.get().LoginSet {
			if !on && platformSetLoginItem(true) == nil {
				n.hub.changed()
			}
			cfg.markLoginSet()
		}
	}()

	api := &apiServer{n: n, quit: stop}
	url, err := api.serve(ctx)
	if err != nil {
		return err
	}
	running := filepath.Join(home, "running.json")
	writeJSONAtomic(running, runningInfo{URL: url, Native: native})
	defer os.Remove(running)
	json.NewEncoder(os.Stdout).Encode(map[string]string{"url": url, "token": api.token})
	if native {
		go watchParent(url, n, stop)
	}
	<-ctx.Done()
	for _, p := range n.peerList() {
		p.stop()
	}
	n.xfer.shutdown()
	time.Sleep(100 * time.Millisecond) // 让 CLOSE 包发出去，对方立刻显示离线
	return nil
}

// watchParent 跟踪原生外壳。页面显示出来后外壳会写一行 ready，正常退出前写一行 quit。
// 如果还没 ready 管道就断了，说明窗口在这台机器上起不来：引擎继续运行，
// 改用默认浏览器显示界面，而不是让用户面对一个打不开的应用。
func watchParent(url string, n *Node, stop func()) {
	r := bufio.NewReader(os.Stdin)
	ready := false
	for {
		line, err := r.ReadString('\n')
		switch strings.TrimSpace(line) {
		case "ready":
			ready = true
			log.Printf("窗口已就绪")
		case "quit":
			stop()
			return
		}
		if err == nil {
			continue
		}
		if ready {
			stop()
			return
		}
		log.Printf("原生窗口没能启动，改用浏览器界面")
		n.mu.Lock()
		n.native = false
		n.mu.Unlock()
		writeJSONAtomic(filepath.Join(n.home, "running.json"), runningInfo{URL: url})
		n.hub.changed()
		platformOpen(url)
		return
	}
}

// runningInfo 让第二次启动的应用找到已经在运行的那一个。
type runningInfo struct {
	URL    string `json:"url"`
	Native bool   `json:"native"`
}

var errRunning = errors.New("DirectDrop 已经在运行")

func singleInstance(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errRunning
	}
	return func() { f.Close() }, nil
}

// ---- 设备缓存：iCloud 还没同步好时也能先用上次的地址去连 ----

type savedPeer struct {
	Device
	Linked   bool `json:"linked,omitempty"`
	CodeOnly bool `json:"codeOnly,omitempty"`
}

func (n *Node) savePeers() {
	// 名片可能同时从云盘、连接码和已认证的会话到达。快照和写入要一起串行化。
	n.saveMu.Lock()
	defer n.saveMu.Unlock()
	var devs []savedPeer
	for _, p := range n.peerList() {
		p.mu.Lock()
		devs = append(devs, savedPeer{p.dev, p.linked, p.codeOnly})
		p.mu.Unlock()
	}
	if err := writeJSONAtomic(filepath.Join(n.home, "peers.json"), devs); err != nil {
		log.Printf("保存设备列表失败: %v", err)
	}
}

func (n *Node) loadPeers() {
	b, err := os.ReadFile(filepath.Join(n.home, "peers.json"))
	if err != nil {
		return
	}
	var devs []savedPeer
	if err := json.Unmarshal(b, &devs); err != nil {
		log.Printf("无法读取设备缓存: %v", err)
		return
	}
	// 启动时一次性恢复所有标记，再开始重连。逐台调用 upsertPeer 会把
	// 还没加载完的列表写回磁盘，中途退出时可能丢失仅用连接码配对的设备。
	n.mu.Lock()
	var restored []*peer
	for _, saved := range devs {
		d := saved.Device
		if !d.valid() || d.ID == n.id || n.peers[d.ID] != nil {
			continue
		}
		if !saved.CodeOnly {
			n.cloud.remember(d)
		}
		p := newPeer(n, d)
		p.linked, p.codeOnly = saved.Linked, saved.CodeOnly
		n.peers[d.ID] = p
		restored = append(restored, p)
	}
	n.mu.Unlock()
	for _, p := range restored {
		go p.run()
	}
}

// ---- 日志：写文件，同时在内存里留最近一段给“连接诊断” ----

type logSink struct {
	mu     sync.Mutex
	f      *os.File
	recent []string
}

var logs = &logSink{}

func (l *logSink) open(path string) {
	os.MkdirAll(filepath.Dir(path), 0o755)
	if fi, err := os.Stat(path); err == nil && fi.Size() > 2<<20 {
		os.Rename(path, path+".old")
	}
	l.f, _ = os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
}

func (l *logSink) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recent = append(l.recent, string(b))
	if len(l.recent) > 120 {
		l.recent = l.recent[len(l.recent)-120:]
	}
	if l.f != nil {
		l.f.Write(b)
	}
	if os.Getenv("DIRECTDROP_VERBOSE") != "" {
		fmt.Fprint(os.Stderr, string(b))
	}
	return len(b), nil
}

func (l *logSink) tail() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.recent, "")
}
