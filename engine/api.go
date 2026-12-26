package main

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

// hub 把状态变化推送给界面，合并过于密集的更新。
type hub struct {
	mu   sync.Mutex
	subs map[chan struct{}]bool
}

func newHub() *hub { return &hub{subs: map[chan struct{}]bool{}} }

func (h *hub) changed() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.subs {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

func (h *hub) subscribe() (chan struct{}, func()) {
	c := make(chan struct{}, 1)
	h.mu.Lock()
	h.subs[c] = true
	h.mu.Unlock()
	return c, func() {
		h.mu.Lock()
		delete(h.subs, c)
		h.mu.Unlock()
	}
}

type uiState struct {
	Me        uiMe         `json:"me"`
	Peers     []uiPeer     `json:"peers"`
	Transfers []uiTransfer `json:"transfers"`
}

type uiMe struct {
	Name           string  `json:"name"`
	Kind           string  `json:"kind"`
	NAT            string  `json:"nat"`
	CloudErr       string  `json:"cloudErr"`
	Account        string  `json:"account"`
	Published      bool    `json:"published"`
	Public         bool    `json:"public"`
	Tailscale      bool    `json:"tailscale"`
	AllowTailscale bool    `json:"allowTailscale"`
	Cloud          uiCloud `json:"cloud"`
	Dest           string  `json:"dest"`
	DestShort      string  `json:"destShort"`
	Login          bool    `json:"login"`
	CanLogin       bool    `json:"canLogin"`
	Native         bool    `json:"native"`
	Version        string  `json:"version"`

	Update uiUpdate `json:"update"`
}

type uiPeer struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Online      bool   `json:"online"`
	Path        string `json:"path"`
	RTT         int64  `json:"rtt"`
	Lanes       int    `json:"lanes"`
	LastSeen    int64  `json:"lastSeen"`
	Hint        string `json:"hint"`
	CodeOnly    bool   `json:"codeOnly"`
	CardUpdated int64  `json:"cardUpdated"`
	Tailscale   bool   `json:"tailscale"`
}

type uiTransfer struct {
	record
	Done  int64   `json:"done"`
	Speed float64 `json:"speed"`
}

func (n *Node) snapshot() uiState {
	var st uiState
	st.Peers, st.Transfers = []uiPeer{}, []uiTransfer{}
	n.mu.Lock()
	st.Me = uiMe{
		Name: n.name, Kind: n.kind, NAT: n.nat, CloudErr: n.cloudErr, Account: n.account, Published: !n.publishedAt.IsZero(), Cloud: n.cloudState,
		Public:    n.self.ID == "" || hasPublic(n.self.Candidates),
		Tailscale: n.tail.Load().active(), AllowTailscale: n.cfg.get().AllowTailscale,
		Dest: n.cfg.get().Dest, Native: n.native, Version: version,
	}
	n.mu.Unlock()
	st.Me.Update = n.update.ui()
	st.Me.DestShort = st.Me.Dest
	if h, err := os.UserHomeDir(); err == nil && strings.HasPrefix(st.Me.Dest, h+"/") {
		st.Me.DestShort = "~" + strings.TrimPrefix(st.Me.Dest, h)
	}
	st.Me.CanLogin, st.Me.Login = platformLoginItem()
	for _, p := range n.peerList() {
		st.Peers = append(st.Peers, p.ui(st.Me.NAT, st.Me.Public))
	}
	n.xfer.mu.Lock()
	for _, t := range n.xfer.all {
		u := uiTransfer{record: t.rec, Done: t.done.Load(), Speed: t.speed}
		u.Roots = nil
		if t.rec.Status == stDone {
			u.Done = t.rec.Size
		}
		st.Transfers = append(st.Transfers, u)
	}
	n.xfer.mu.Unlock()
	slices.SortFunc(st.Transfers, func(a, b uiTransfer) int { return int(b.Created - a.Created) })
	return st
}

type apiServer struct {
	n     *Node
	token string
	host  string
	quit  func()
}

func (a *apiServer) serve(ctx context.Context) (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	a.token = hex.EncodeToString(randomBytes(24))
	a.host = ln.Addr().String()
	sub, _ := fs.Sub(webFS, "web")
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(sub))
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.n.snapshot()) })
	mux.HandleFunc("GET /api/events", a.events)
	mux.HandleFunc("GET /api/diag", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, a.n.diagnostics())
	})
	mux.HandleFunc("POST /api/{action}", a.action)
	srv := &http.Server{Handler: a.guard(mux), ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(ln)
	context.AfterFunc(ctx, func() { srv.Close() })
	return fmt.Sprintf("http://%s/?k=%s", a.host, a.token), nil
}

// guard：只允许带令牌的本机界面访问。检查 Host 防止 DNS 重绑定，令牌防止其他网页或用户调用。
func (a *apiServer) guard(next http.Handler) http.Handler {
	ok := func(s string) bool { return subtle.ConstantTimeCompare([]byte(s), []byte(a.token)) == 1 }
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != a.host {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path == "/" && ok(r.URL.Query().Get("k")) {
			http.SetCookie(w, &http.Cookie{Name: "dd", Value: a.token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		c, err := r.Cookie("dd")
		if (err != nil || !ok(c.Value)) && !ok(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) {
			http.Error(w, "请从 DirectDrop 应用打开这个页面", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPost && r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (a *apiServer) events(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	c, unsub := a.n.hub.subscribe()
	defer unsub()
	rc := http.NewResponseController(w)
	for {
		b, _ := json.Marshal(a.n.snapshot())
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return
		}
		rc.Flush()
		select {
		case <-r.Context().Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
		select {
		case <-r.Context().Done():
			return
		case <-c:
		case <-time.After(5 * time.Second): // 刷新延迟、上次在线时间
		}
	}
}

func (a *apiServer) action(w http.ResponseWriter, r *http.Request) {
	var q struct {
		ID    string   `json:"id"`
		Peer  string   `json:"peer"`
		Paths []string `json:"paths"`
		Path  string   `json:"path"`
		On    bool     `json:"on"`
		Code  string   `json:"code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20)).Decode(&q); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var result any = map[string]bool{"ok": true}
	var err error
	ts := a.n.xfer
	switch r.PathValue("action") {
	case "send":
		if len(q.Paths) == 0 {
			break
		}
		var id string
		id, err = ts.send(q.Peer, q.Paths)
		result = map[string]string{"id": id}
	case "pick":
		var paths []string
		if paths, err = platformPickFiles(); err == nil && len(paths) > 0 {
			_, err = ts.send(q.Peer, paths)
		}
	case "cancel":
		err = ts.cancel(q.ID)
	case "retry":
		err = ts.retry(q.ID)
	case "forget":
		ts.forget(q.ID)
	case "clear":
		ts.clearFinished()
	case "reveal":
		err = a.reveal(q.ID)
	case "open-dest":
		dest := a.n.cfg.get().Dest
		if err = os.MkdirAll(dest, 0o755); err == nil {
			err = platformOpen(dest)
		}
	case "set-dest":
		if fi, e := os.Stat(q.Path); e != nil || !fi.IsDir() || !filepath.IsAbs(q.Path) {
			err = errors.New("请选择一个文件夹")
		} else {
			err = a.n.cfg.setDest(q.Path)
		}
	case "tailscale":
		err = a.n.setTailscale(q.On)
	case "login":
		err = platformSetLoginItem(q.On)
	case "reconnect":
		for _, p := range a.n.peerList() {
			p.hurry()
		}
		go a.n.stunRound()
	case "remove-peer":
		if p := a.n.peer(q.ID); p != nil && p.session() != nil {
			err = errors.New("这台 Mac 正在线，不能移除")
		} else if err = a.n.cloud.remove(q.ID); err == nil {
			a.n.forgetPeer(q.ID)
		}
	case "link-code":
		var code string
		code, err = a.n.linkCode()
		result = map[string]string{"code": code}
	case "link":
		var d Device
		d, err = a.n.link(q.Code)
		result = map[string]string{"id": d.ID, "name": d.Name}
	case "open-cloud":
		var dir string
		if dir, err = a.n.cloud.ownDir(a.n.id); err == nil {
			err = platformOpen(dir)
		}
	case "open-account":
		err = platformOpenAccountSettings()
	case "update-check":
		if e := a.n.update.check(r.Context()); e != nil {
			log.Printf("检查更新: %v", e)
			err = errors.New("暂时连不上 GitHub，请稍后再试")
		}
		result = a.n.update.ui()
	case "update":
		// 有窗口时由外壳退出整个应用；浏览器界面下没有外壳，引擎自己退出。
		err = a.n.update.install(a.n.ctx, func() {
			if !a.n.isNative() {
				time.AfterFunc(time.Second, a.quit)
			}
		})
	case "update-notified":
		a.n.update.notified()
	case "update-page":
		err = platformOpen(a.n.update.page())
	case "quit":
		defer time.AfterFunc(200*time.Millisecond, a.quit)
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	a.n.hub.changed()
	writeJSON(w, result)
}

func (a *apiServer) reveal(id string) error {
	t := a.n.xfer.get(id)
	if t == nil {
		return errors.New("传输不存在")
	}
	a.n.xfer.mu.Lock()
	path := t.rec.Path
	if t.rec.Dir == "out" && len(t.rec.Roots) > 0 {
		path = t.rec.Roots[0]
	}
	a.n.xfer.mu.Unlock()
	if _, err := os.Lstat(path); err != nil {
		return errors.New("文件已经被移动或删除")
	}
	return platformReveal(path)
}

// diagnostics 给用户一段可以直接复制的文字，用于排查连不上的情况。
func (n *Node) diagnostics() string {
	var b strings.Builder
	n.mu.Lock()
	fmt.Fprintf(&b, "DirectDrop %s · %s\n本机: %s (%s)\nNAT: %s\niCloud: %s\n名片更新: %s\n地址: %s\n",
		version, platformOS(), n.name, n.id[:8], n.nat, orDefault(n.cloudErr, "正常"), n.publishedAt.Format(time.DateTime),
		strings.Join(n.published.Candidates, " "))
	myNAT, myPublic := n.nat, n.self.ID == "" || hasPublic(n.self.Candidates)
	n.mu.Unlock()
	for _, e := range n.endpoints() {
		if e.advertised() {
			b.WriteString(e.describe() + "\n")
		}
	}
	if t := n.tail.Load(); !n.cfg.get().AllowTailscale {
		b.WriteString("Tailscale 选项未启用，使用局域网或互联网直连\n")
	} else if t.active() {
		fmt.Fprintf(&b, "Tailscale 已连接，检测到本机地址 %d 个，同账户 Mac %d 台（仅供已配对设备重连）\n", len(t.local), len(t.macs))
	} else {
		b.WriteString("未检测到已连接的 Tailscale 接口\n")
	}
	b.WriteString(platformRoutes() + n.cloud.describe(n.id))
	for _, p := range n.peerList() {
		d := p.card()
		fmt.Fprintf(&b, "\n设备: %s (%s)\nNAT: %s\n名片更新: %s\n地址: %s\n", d.Name, d.ID[:8], d.NAT,
			time.Unix(d.Updated, 0).Format(time.DateTime), strings.Join(d.Candidates, " "))
		fmt.Fprintf(&b, "名片含 Tailscale 地址: %t\n", d.Tailscale)
		if s := p.session(); s != nil {
			fmt.Fprintf(&b, "已连接: %s %s 延迟 %s 并发通道 %d\n", s.pathLabel(), s.remote(), s.rtt().Round(time.Millisecond), s.laneCount())
			continue
		}
		u := p.ui(myNAT, myPublic)
		p.mu.Lock()
		heard := "从没收到过它的包"
		if !p.heard.IsZero() {
			heard = "上次收到它的包 " + p.heard.Format(time.DateTime)
		}
		var from []string
		for k := range p.observed {
			from = append(from, k.addr.String())
		}
		slices.Sort(from)
		fmt.Fprintf(&b, "未连接（%s）: %s %s 打通的路径 %d 条 连接码=%v 仅连接码=%v\n", u.Hint, heard, strings.Join(from, " "), len(p.paths), p.linked, p.codeOnly)
		p.mu.Unlock()
	}
	b.WriteString("\n最近日志:\n")
	b.WriteString(logs.tail())
	return b.String()
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}
