package main

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apernet/quic-go"
)

const (
	stWaiting  = "waiting" // 等对方上线，或排队
	stPrepare  = "prepare" // 正在协商，续传时会校验已有数据
	stActive   = "active"
	stFinish   = "finishing"
	stDone     = "done"
	stFailed   = "failed"
	stCanceled = "canceled"

	chunkMagic   = 0xD7
	chunkHeader  = 1 + 16 + 4 + 4
	sendWorkers  = 6 // 并行读盘的协程数；同时写网络的块数由通道数决定
	maxParallel  = 3 // 同一台对端同时进行的传输数，小文件不用排在大文件后面
	maxHistory   = 200
	partialDir   = ".directdrop-partial"
	partialLimit = 30 * 24 * time.Hour
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

type record struct {
	ID       string   `json:"id"`
	Dir      string   `json:"dir"` // out | in
	PeerID   string   `json:"peer"`
	PeerName string   `json:"peerName"`
	Name     string   `json:"name"`
	Count    int      `json:"count"`
	Size     int64    `json:"size"`
	Status   string   `json:"status"`
	Error    string   `json:"error,omitempty"`
	Created  int64    `json:"created"`
	Finished int64    `json:"finished,omitempty"`
	Path     string   `json:"path,omitempty"`  // 接收方：最终位置
	Dest     string   `json:"dest,omitempty"`  // 接收方：目标目录
	Roots    []string `json:"roots,omitempty"` // 发送方：用户选的路径
	Elapsed  int64    `json:"elapsed,omitempty"`
}

func (r *record) finished() bool {
	return r.Status == stDone || r.Status == stFailed || r.Status == stCanceled
}

type sample struct {
	at    time.Time
	bytes int64
}

type transfer struct {
	rec  record // 由 transfers.mu 保护
	man  *manifest
	done atomic.Int64

	samples []sample
	speed   float64
	running bool
	stop    context.CancelFunc
	sess    *session

	inbox chan msg // 发送方等待的应答

	// 接收方状态
	have    []uint32 // 每块的 CRC32C，配合 got 使用
	got     []bool
	left    int
	sentOK  bool
	rx      int       // 正在接收的块
	lastRx  time.Time // 最近一次有块开始或结束
	closing bool
	io      sync.RWMutex // 写块时持读锁，收尾和删除时持写锁
}

type transfers struct {
	n    *Node
	home string

	mu    sync.Mutex
	all   map[string]*transfer
	awake func()
}

func newTransfers(n *Node, home string) *transfers {
	ts := &transfers{n: n, home: home, all: map[string]*transfer{}}
	os.MkdirAll(filepath.Join(home, "outbox"), 0o700)
	var recs []record
	if b, err := os.ReadFile(filepath.Join(home, "transfers.json")); err == nil {
		json.Unmarshal(b, &recs)
	}
	for _, r := range recs {
		t := &transfer{rec: r}
		if !r.finished() {
			t.rec.Status = stWaiting
		}
		if r.Dir == "out" && r.Status != stDone && r.Status != stCanceled {
			if err := ts.loadOutbox(t); err != nil && !r.finished() {
				t.rec.Status, t.rec.Error = stFailed, "发送记录丢失，请重新发送"
			}
		}
		ts.all[r.ID] = t
	}
	return ts
}

func (ts *transfers) loop() {
	ts.cleanPartials()
	for i := 1; sleep(ts.n.ctx, 500*time.Millisecond); i++ {
		ts.tick()
	}
}

// tick 更新速度，并在有传输时阻止系统睡眠。
func (ts *transfers) tick() {
	ts.mu.Lock()
	active := false
	for _, t := range ts.all {
		if t.rec.Status != stActive {
			t.samples, t.speed = nil, 0
			active = active || t.rec.Status == stPrepare || t.rec.Status == stFinish
			continue
		}
		active = true
		t.rec.Elapsed += 500
		t.samples = append(t.samples, sample{time.Now(), t.done.Load()})
		if len(t.samples) > 9 {
			t.samples = t.samples[1:]
		}
		first, last := t.samples[0], t.samples[len(t.samples)-1]
		if dt := last.at.Sub(first.at).Seconds(); dt > 0 {
			t.speed = float64(last.bytes-first.bytes) / dt
		}
	}
	if active && ts.awake == nil {
		ts.awake = platformStayAwake()
	} else if !active && ts.awake != nil {
		ts.awake()
		ts.awake = nil
	}
	ts.mu.Unlock()
	if active {
		ts.n.hub.changed()
	}
}

func (ts *transfers) shutdown() {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.awake != nil {
		ts.awake()
	}
	for _, t := range ts.all {
		if t.rec.Dir == "in" && t.got != nil && !t.rec.finished() {
			ts.saveHaveLocked(t)
		}
	}
	ts.saveLocked()
}

func (ts *transfers) saveLocked() {
	recs := make([]record, 0, len(ts.all))
	for _, t := range ts.all {
		recs = append(recs, t.rec)
	}
	slices.SortFunc(recs, func(a, b record) int { return int(b.Created - a.Created) })
	kept, finished := recs[:0], 0
	for _, r := range recs {
		if r.finished() {
			if finished++; finished > maxHistory {
				delete(ts.all, r.ID)
				os.Remove(ts.outboxPath(r.ID))
				continue
			}
		}
		kept = append(kept, r)
	}
	if err := writeJSONAtomic(filepath.Join(ts.home, "transfers.json"), kept); err != nil {
		log.Printf("保存传输记录失败: %v", err)
	}
}

func (ts *transfers) set(t *transfer, status, errText string) {
	ts.mu.Lock()
	ts.setLocked(t, status, errText)
	ts.mu.Unlock()
	ts.n.hub.changed()
}

func (ts *transfers) setLocked(t *transfer, status, errText string) {
	t.rec.Status, t.rec.Error = status, errText
	if t.rec.finished() {
		t.rec.Finished = time.Now().UnixMilli()
		if errText != "" {
			log.Printf("传输 %s (%s) %s: %s", t.rec.Name, t.rec.Dir, status, errText)
		} else {
			log.Printf("传输 %s (%s) %s", t.rec.Name, t.rec.Dir, status)
		}
	}
	ts.saveLocked()
}

func (ts *transfers) get(id string) *transfer {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.all[id]
}

// ---- 发送方 ----

type outboxFile struct {
	Manifest *manifest `json:"manifest"`
	Sources  []string  `json:"sources"`
}

func (ts *transfers) outboxPath(id string) string {
	return filepath.Join(ts.home, "outbox", id+".json")
}

func (ts *transfers) loadOutbox(t *transfer) error {
	b, err := os.ReadFile(ts.outboxPath(t.rec.ID))
	if err != nil {
		return err
	}
	var o outboxFile
	if err := json.Unmarshal(b, &o); err != nil {
		return err
	}
	if o.Manifest == nil || len(o.Sources) != len(o.Manifest.Entries) {
		return errors.New("corrupt outbox")
	}
	for i := range o.Sources {
		o.Manifest.Entries[i].src = o.Sources[i]
	}
	o.Manifest.index()
	t.man = o.Manifest
	return nil
}

func (ts *transfers) send(peerID string, roots []string) (string, error) {
	p := ts.n.peer(peerID)
	if p == nil {
		return "", errors.New("设备不存在")
	}
	m, err := buildManifest(roots)
	if err != nil {
		return "", err
	}
	o := outboxFile{Manifest: m}
	for _, e := range m.Entries {
		o.Sources = append(o.Sources, e.src)
	}
	if err := writeJSONAtomic(ts.outboxPath(m.ID), o); err != nil {
		return "", err
	}
	t := &transfer{man: m, rec: record{
		ID: m.ID, Dir: "out", PeerID: peerID, PeerName: p.card().Name, Name: m.Name, Count: m.fileCount(),
		Size: m.Size, Status: stWaiting, Created: time.Now().UnixMilli(), Roots: roots,
	}}
	ts.mu.Lock()
	ts.all[m.ID] = t
	ts.saveLocked()
	ts.mu.Unlock()
	ts.n.hub.changed()
	ts.schedule(peerID)
	return m.ID, nil
}

// schedule 在会话可用时启动排队中的发送任务。
func (ts *transfers) schedule(peerID string) {
	p := ts.n.peer(peerID)
	if p == nil {
		return
	}
	s := p.session()
	if s == nil || !s.alive() {
		return
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	var queue []*transfer
	running := 0
	for _, t := range ts.all {
		if t.rec.Dir != "out" || t.rec.PeerID != peerID {
			continue
		}
		if t.running {
			running++
		} else if t.rec.Status == stWaiting && t.man != nil {
			queue = append(queue, t)
		}
	}
	slices.SortFunc(queue, func(a, b *transfer) int { return int(a.rec.Created - b.rec.Created) })
	for _, t := range queue {
		if running >= maxParallel {
			return
		}
		running++
		ctx, cancel := context.WithCancel(s.conn.Context())
		t.running, t.stop, t.sess = true, cancel, s
		t.inbox = make(chan msg, 8)
		ts.setLocked(t, stPrepare, "")
		go func() {
			err := ts.runOut(ctx, s, t)
			disconnected := ctx.Err() != nil || connLost(err) // 要在 cancel 之前取值
			cancel()
			ts.mu.Lock()
			t.running = false
			if !t.rec.finished() {
				switch {
				case err == nil:
					t.done.Store(t.rec.Size)
					os.Remove(ts.outboxPath(t.rec.ID))
					ts.setLocked(t, stDone, "")
				case disconnected:
					ts.setLocked(t, stWaiting, "") // 连接断了，重连后继续
				default:
					ts.setLocked(t, stFailed, err.Error())
				}
			}
			ts.mu.Unlock()
			ts.n.hub.changed()
			ts.schedule(peerID)
		}()
	}
}

// connLost：出错是因为连接本身断了（超时、被新连接顶替、对方退出），而不是这次传输有问题。
// 不能只看 ctx：连接刚关闭的一瞬间，流上的读写已经报错，ctx 却可能还没来得及取消。
func connLost(err error) bool {
	var (
		app  *quic.ApplicationError
		tr   *quic.TransportError
		idle *quic.IdleTimeoutError
		hs   *quic.HandshakeTimeoutError
		rst  *quic.StatelessResetError
	)
	return errors.As(err, &app) || errors.As(err, &tr) || errors.As(err, &idle) || errors.As(err, &hs) ||
		errors.As(err, &rst) || errors.Is(err, net.ErrClosed) || errors.Is(err, context.Canceled)
}

func (ts *transfers) runOut(ctx context.Context, s *session, t *transfer) error {
	m := t.man
	id := t.rec.ID
	fail := func(err error) error {
		var remote remoteError
		if ctx.Err() == nil && s.alive() && !errors.As(err, &remote) {
			s.send(msg{T: msgFail, ID: id, Reason: err.Error()})
		}
		return err
	}
	if err := m.unchanged(); err != nil {
		return fail(err)
	}
	if err := s.send(msg{T: msgOffer, ID: id, Offer: m}); err != nil {
		return err
	}
	reply, err := waitReply(ctx, t, msgWant)
	if err != nil {
		return err
	}
	// 一般一轮就结束。接收方最后核对时如果发现缺块（某条通道中途断了），会再要一轮。
	for round := 0; ; round++ {
		var todo []int
		var have int64
		for i := range m.chunks() {
			if i/8 < len(reply.Have) && reply.Have[i/8]&(1<<(i%8)) != 0 {
				have += m.chunkLen(i)
			} else {
				todo = append(todo, i)
			}
		}
		if round == 0 {
			t.done.Store(have)
			if have > 0 {
				log.Printf("续传 %s：对方已有 %d%%", t.rec.Name, have*100/max(1, m.Size))
			}
			ts.set(t, stActive, "")
		} else {
			log.Printf("%s：补发 %d 块", t.rec.Name, len(todo))
		}
		if err := ts.sendChunks(ctx, s, t, todo); err != nil {
			return fail(err)
		}
		if err := m.unchanged(); err != nil {
			return fail(err)
		}
		if err := s.send(msg{T: msgSent, ID: id}); err != nil {
			return err
		}
		if reply, err = waitReply(ctx, t, msgDone, msgWant); err != nil {
			return err
		}
		if reply.T == msgDone {
			return nil
		}
	}
}

func (ts *transfers) sendChunks(ctx context.Context, s *session, t *transfer, todo []int) error {
	m, id := t.man, t.rec.ID
	wctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	// 接收方中途失败（例如磁盘满）时立即停下。
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		for {
			select {
			case <-wctx.Done():
				return
			case r := <-t.inbox:
				if r.T == msgFail {
					cancel(remoteError{r.Reason})
					return
				}
			}
		}
	}()
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(sendWorkers, len(todo)) {
		wg.Go(func() {
			buf := make([]byte, chunkHeader+chunkSize+4)
			for wctx.Err() == nil {
				k := int(next.Add(1) - 1)
				if k >= len(todo) {
					return
				}
				n, err := packChunk(m, id, todo[k], buf)
				if err == nil {
					err = s.sendChunk(wctx, buf[:n])
				}
				if err != nil {
					cancel(err)
					return
				}
			}
		})
	}
	wg.Wait()
	err := context.Cause(wctx)
	cancel(nil)
	<-watched
	return err
}

// backlog：这个会话上还没发完的字节数，并发调节器据此决定要不要加通道。
func (ts *transfers) backlog(s *session) int64 {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	var n int64
	for _, t := range ts.all {
		if t.running && t.sess == s && t.rec.Dir == "out" && t.rec.Status == stActive {
			n += max(0, t.rec.Size-t.done.Load())
		}
	}
	return n
}

type remoteError struct{ reason string }

func (e remoteError) Error() string { return e.reason }

func waitReply(ctx context.Context, t *transfer, want ...string) (msg, error) {
	for {
		select {
		case <-ctx.Done():
			return msg{}, context.Cause(ctx)
		case m := <-t.inbox:
			if slices.Contains(want, m.T) {
				return m, nil
			}
			if m.T == msgFail {
				return m, remoteError{m.Reason}
			}
		}
	}
}

// packChunk 把第 i 块读进 buf：块头 + 数据 + CRC。返回总长度。
func packChunk(m *manifest, id string, i int, buf []byte) (int, error) {
	n := int(m.chunkLen(i))
	data := buf[chunkHeader : chunkHeader+n]
	if err := m.readChunk(i, data); err != nil {
		return 0, err
	}
	buf[0] = chunkMagic
	hex.Decode(buf[1:17], []byte(id))
	binary.BigEndian.PutUint32(buf[17:], uint32(i))
	binary.BigEndian.PutUint32(buf[21:], uint32(n))
	binary.BigEndian.PutUint32(buf[chunkHeader+n:], crc32.Checksum(data, castagnoli))
	return chunkHeader + n + 4, nil
}

// ---- 接收方 ----

func (t *transfer) partial() string { return filepath.Join(t.rec.Dest, partialDir, t.rec.ID) }
func (t *transfer) dataPath(rel string) string {
	return filepath.Join(t.partial(), "data", filepath.FromSlash(rel))
}

func (ts *transfers) onOffer(s *session, m *manifest) {
	reject := func(err error) {
		log.Printf("无法接收 %s: %v", m.Name, err)
		s.send(msg{T: msgFail, ID: m.ID, Reason: "对方：" + err.Error()})
	}
	if err := m.validate(); err != nil {
		reject(err)
		return
	}
	ts.mu.Lock()
	t := ts.all[m.ID]
	if t != nil && (t.rec.Dir != "in" || t.rec.PeerID != s.p.id) {
		ts.mu.Unlock()
		reject(errors.New("传输编号冲突"))
		return
	}
	if t != nil && (t.rec.Status == stDone || t.rec.Status == stCanceled) {
		reply := msgDone
		if t.rec.Status == stCanceled {
			reply = msgCancel
		}
		ts.mu.Unlock()
		s.send(msg{T: reply, ID: m.ID})
		return
	}
	if t == nil {
		t = &transfer{rec: record{
			ID: m.ID, Dir: "in", PeerID: s.p.id, Name: m.Name, Count: m.fileCount(), Size: m.Size,
			Created: time.Now().UnixMilli(), Dest: ts.n.cfg.get().Dest,
		}}
		ts.all[m.ID] = t
	}
	t.rec.PeerName = s.p.card().Name
	t.man = m
	t.sess = s
	t.sentOK = false
	t.rec.Finished = 0
	ts.setLocked(t, stPrepare, "")
	ts.mu.Unlock()
	ts.n.hub.changed()

	if err := ts.prepareIn(t); err != nil {
		ts.set(t, stFailed, err.Error())
		reject(err)
		return
	}
	ts.mu.Lock()
	if t.sess != s || t.rec.finished() {
		ts.mu.Unlock()
		return
	}
	bits := t.bitmapLocked()
	ts.setLocked(t, stActive, "")
	ts.mu.Unlock()
	ts.n.hub.changed()
	if s.send(msg{T: msgWant, ID: m.ID, Have: bits}) == nil {
		go ts.reportProgress(s, t)
	}
}

// prepareIn 建好暂存目录。上次没传完的数据，逐块校验 CRC 后再复用。
func (ts *transfers) prepareIn(t *transfer) error {
	t.io.Lock()
	defer t.io.Unlock()
	if t.got != nil {
		return nil // 内存里的状态是准确的，断线重连走这里
	}
	m := t.man
	if err := os.MkdirAll(filepath.Join(t.partial(), "data"), 0o700); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("没有权限写入接收文件夹 %s", t.rec.Dest)
		}
		return err
	}
	for _, e := range m.Entries {
		if e.Kind == "d" {
			if err := os.MkdirAll(t.dataPath(e.Path), 0o700); err != nil {
				return err
			}
		}
	}
	n := m.chunks()
	got, have := make([]bool, n), make([]uint32, n)
	left, done := n, int64(0)
	if saved, err := os.ReadFile(filepath.Join(t.partial(), "have.bin")); err == nil && len(saved) == 5*n {
		buf := make([]byte, chunkSize)
		for i := range n {
			rec := saved[5*i:]
			if rec[0] != 1 {
				continue
			}
			crc := binary.BigEndian.Uint32(rec[1:5])
			if l := m.chunkLen(i); t.readBack(i, buf[:l]) == nil && crc32.Checksum(buf[:l], castagnoli) == crc {
				got[i], have[i] = true, crc
				left--
				done += l
			}
		}
		log.Printf("续传 %s：本地已有 %d/%d 块", t.rec.Name, n-left, n)
	}
	free, err := freeSpace(t.partial())
	if err == nil && free < m.Size-done+(64<<20) {
		return fmt.Errorf("磁盘空间不足，还需要 %s", humanBytes(m.Size-done-free+(64<<20)))
	}
	ts.mu.Lock()
	t.got, t.have, t.left = got, have, left
	t.done.Store(done)
	ts.mu.Unlock()
	return nil
}

func (t *transfer) readBack(i int, buf []byte) error {
	pos := int64(0)
	return t.man.segments(int64(i)*chunkSize, int64(len(buf)), func(e *entry, off, n int64) error {
		f, err := os.Open(t.dataPath(e.Path))
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = f.ReadAt(buf[pos:pos+n], off)
		pos += n
		return err
	})
}

func (ts *transfers) saveHaveLocked(t *transfer) {
	b := make([]byte, 5*len(t.got))
	for i, g := range t.got {
		if g {
			b[5*i] = 1
			binary.BigEndian.PutUint32(b[5*i+1:], t.have[i])
		}
	}
	if err := writeFileAtomic(filepath.Join(t.partial(), "have.bin"), b); err != nil && !os.IsNotExist(err) {
		log.Printf("保存续传进度失败: %v", err)
	}
}

func (t *transfer) bitmapLocked() []byte {
	bits := make([]byte, (len(t.got)+7)/8)
	for i, g := range t.got {
		if g {
			bits[i/8] |= 1 << (i % 8)
		}
	}
	return bits
}

func (ts *transfers) reportProgress(s *session, t *transfer) {
	var last int64 = -1
	for i := 1; sleep(s.conn.Context(), 400*time.Millisecond); i++ {
		ts.mu.Lock()
		stop := t.sess != s || t.rec.Status != stActive
		if !stop && i%5 == 0 {
			ts.saveHaveLocked(t)
		}
		// 最后的核对：对方说发完了，这边却还缺块，而且已经没有数据在路上。
		// 多半是某条并发通道中途断了，把缺的块再要一遍。
		var missing []byte
		if !stop && t.sentOK && t.left > 0 && t.rx == 0 && time.Since(t.lastRx) > max(1500*time.Millisecond, 6*s.rtt()) {
			t.sentOK = false
			missing = t.bitmapLocked()
			log.Printf("%s：还缺 %d 块，请对方补发", t.rec.Name, t.left)
		}
		ts.mu.Unlock()
		if stop {
			return
		}
		if missing != nil {
			s.send(msg{T: msgWant, ID: t.rec.ID, Have: missing})
		}
		if d := t.done.Load(); d != last {
			last = d
			s.send(msg{T: msgProgress, ID: t.rec.ID, Bytes: d})
		}
	}
}

var chunkBufs = sync.Pool{New: func() any { b := make([]byte, chunkSize+4); return &b }}

func (ts *transfers) onChunk(s *session, st *quic.ReceiveStream) {
	var hdr [chunkHeader]byte
	if _, err := io.ReadFull(st, hdr[:]); err != nil || hdr[0] != chunkMagic {
		st.CancelRead(1)
		return
	}
	id := hex.EncodeToString(hdr[1:17])
	i := int(binary.BigEndian.Uint32(hdr[17:]))
	n := int(binary.BigEndian.Uint32(hdr[21:]))
	ts.mu.Lock()
	t := ts.all[id]
	ok := t != nil && t.rec.Dir == "in" && t.sess == s && t.rec.Status == stActive &&
		i < len(t.got) && !t.got[i] && int64(n) == t.man.chunkLen(i)
	if ok {
		t.rx++
		t.lastRx = time.Now()
	}
	ts.mu.Unlock()
	if !ok {
		st.CancelRead(1)
		return
	}
	defer func() {
		ts.mu.Lock()
		t.rx--
		t.lastRx = time.Now()
		ts.mu.Unlock()
	}()
	bp := chunkBufs.Get().(*[]byte)
	defer chunkBufs.Put(bp)
	buf := (*bp)[:n+4]
	if _, err := io.ReadFull(st, buf); err != nil {
		return
	}
	data := buf[:n]
	crc := crc32.Checksum(data, castagnoli)
	if crc != binary.BigEndian.Uint32(buf[n:]) {
		ts.failIn(s, t, errors.New("数据校验失败"))
		return
	}
	t.io.RLock()
	if t.closing {
		t.io.RUnlock()
		return
	}
	pos := int64(0)
	err := t.man.segments(int64(i)*chunkSize, int64(n), func(e *entry, off, l int64) error {
		p := t.dataPath(e.Path)
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE, 0o600)
		if err != nil {
			return err
		}
		_, err = f.WriteAt(data[pos:pos+l], off)
		pos += l
		return errors.Join(err, f.Close())
	})
	t.io.RUnlock()
	if err != nil {
		ts.failIn(s, t, err)
		return
	}
	ts.mu.Lock()
	if !t.got[i] {
		t.got[i], t.have[i] = true, crc
		t.left--
		t.done.Add(int64(n))
	}
	ts.mu.Unlock()
	ts.maybeFinish(s, t)
}

func (ts *transfers) failIn(s *session, t *transfer, err error) {
	if isDiskFull(err) {
		err = errors.New("磁盘空间不足")
	}
	ts.mu.Lock()
	first := !t.rec.finished()
	if first {
		ts.saveHaveLocked(t)
		ts.setLocked(t, stFailed, err.Error())
	}
	ts.mu.Unlock()
	if first {
		s.send(msg{T: msgFail, ID: t.rec.ID, Reason: "对方：" + err.Error()})
		ts.n.hub.changed()
	}
}

func (ts *transfers) maybeFinish(s *session, t *transfer) {
	ts.mu.Lock()
	ready := t.left == 0 && t.sentOK && t.rec.Status == stActive && t.sess == s
	if ready {
		ts.setLocked(t, stFinish, "")
	}
	ts.mu.Unlock()
	if !ready {
		return
	}
	ts.n.hub.changed()
	final, err := ts.finalize(t)
	if err != nil {
		ts.failIn(s, t, err)
		return
	}
	ts.mu.Lock()
	t.rec.Path = final
	t.got, t.have, t.man = nil, nil, nil
	ts.setLocked(t, stDone, "")
	ts.mu.Unlock()
	ts.n.hub.changed()
	// 此时会话可能刚好断了；对方重连后会再次提出这个传输，onOffer 会直接回复 done。
	s.send(msg{T: msgDone, ID: t.rec.ID})
}

// finalize 补齐空文件、权限、时间和符号链接，然后一次性移到接收目录。
func (ts *transfers) finalize(t *transfer) (string, error) {
	t.io.Lock()
	defer t.io.Unlock()
	m := t.man
	for _, e := range m.Entries {
		p := t.dataPath(e.Path)
		switch e.Kind {
		case "":
			f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE, 0o600)
			if err != nil {
				return "", err
			}
			fi, err := f.Stat()
			if err == nil && fi.Size() != e.Size {
				err = fmt.Errorf("%s 大小不符", e.Path)
			}
			if err == nil && e.Size >= 16<<20 {
				err = f.Sync()
			}
			if err = errors.Join(err, f.Close()); err != nil {
				return "", err
			}
			mt := time.Unix(0, e.Time)
			if err := errors.Join(os.Chmod(p, os.FileMode(e.Mode&0o777)), os.Chtimes(p, mt, mt)); err != nil {
				return "", err
			}
		case "l":
			if err := os.Symlink(e.Link, p); err != nil && !os.IsExist(err) {
				return "", err
			}
		}
	}
	t.closing = true
	renamed := map[string]string{}
	first := ""
	for _, top := range m.tops() {
		name := uniqueName(top, func(s string) bool {
			_, err := os.Lstat(filepath.Join(t.rec.Dest, s))
			return err == nil
		})
		dst := filepath.Join(t.rec.Dest, name)
		if err := os.Rename(t.dataPath(top), dst); err != nil {
			t.closing = false
			return "", err
		}
		renamed[top] = dst
		if first == "" {
			first = dst
		}
	}
	// 目录的权限和时间最后处理：只读目录会挡住改名，往里写文件也会改掉它的修改时间。
	for _, e := range slices.Backward(m.Entries) {
		if e.Kind != "d" {
			continue
		}
		top, rest := splitTop(e.Path)
		p := filepath.Join(renamed[top], filepath.FromSlash(rest))
		mt := time.Unix(0, e.Time)
		os.Chtimes(p, mt, mt)
		os.Chmod(p, os.FileMode(e.Mode&0o777))
	}
	removePartial(t)
	return first, nil
}

func removePartial(t *transfer) {
	if t.rec.Dest == "" || t.rec.ID == "" {
		return
	}
	os.RemoveAll(t.partial())
	os.Remove(filepath.Join(t.rec.Dest, partialDir)) // 只有空目录才会删掉
}

// ---- 消息分发 ----

func (ts *transfers) onSession(s *session) {
	ts.mu.Lock()
	var pending []string
	for id, t := range ts.all {
		if t.rec.Dir == "in" && t.rec.PeerID == s.p.id && !t.rec.finished() {
			pending = append(pending, id)
		}
	}
	ts.mu.Unlock()
	// 问一声没收完的传输是否还有效，对方可能在离线时取消了。
	for _, id := range pending {
		s.send(msg{T: "query", ID: id})
	}
	ts.schedule(s.p.id)
}

func (ts *transfers) onSessionClosed(s *session) {
	ts.mu.Lock()
	for _, t := range ts.all {
		if t.sess == s && t.rec.Dir == "in" && !t.rec.finished() && t.rec.Status != stFinish {
			if t.got != nil {
				ts.saveHaveLocked(t)
			}
			t.sess = nil
			ts.setLocked(t, stWaiting, "")
		}
	}
	ts.mu.Unlock()
}

func (ts *transfers) onMessage(s *session, m msg) {
	if m.T == msgOffer {
		if m.Offer != nil {
			go ts.onOffer(s, m.Offer)
		}
		return
	}
	t := ts.get(m.ID)
	if t == nil || t.rec.PeerID != s.p.id {
		if m.T == "query" {
			s.send(msg{T: msgCancel, ID: m.ID})
		}
		return
	}
	switch m.T {
	case "query":
		ts.mu.Lock()
		gone := t.rec.Status == stCanceled || t.rec.Dir != "out"
		ts.mu.Unlock()
		if gone {
			s.send(msg{T: msgCancel, ID: m.ID})
		}
	case msgWant, msgDone:
		ts.deliver(s, t, m)
	case msgProgress:
		ts.mu.Lock()
		if t.sess == s && t.rec.Dir == "out" && m.Bytes <= t.rec.Size {
			t.done.Store(m.Bytes)
		}
		ts.mu.Unlock()
	case msgSent:
		ts.mu.Lock()
		if t.sess == s && t.rec.Dir == "in" {
			t.sentOK = true
			t.lastRx = time.Now()
		}
		ts.mu.Unlock()
		go ts.maybeFinish(s, t)
	case msgFail:
		if t.rec.Dir == "out" {
			ts.deliver(s, t, m)
			return
		}
		ts.mu.Lock()
		if t.sess == s && !t.rec.finished() {
			ts.setLocked(t, stFailed, "对方："+m.Reason)
		}
		ts.mu.Unlock()
		ts.n.hub.changed()
	case msgCancel:
		ts.cancelLocal(t, "对方已取消")
	}
}

func (ts *transfers) deliver(s *session, t *transfer, m msg) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if t.sess == s && t.running {
		select {
		case t.inbox <- m:
		default:
		}
	}
}

// ---- 用户操作 ----

func (ts *transfers) cancelLocal(t *transfer, reason string) {
	ts.mu.Lock()
	if t.rec.Status == stDone || t.rec.Status == stCanceled || t.rec.Status == stFinish {
		ts.mu.Unlock()
		return
	}
	ts.setLocked(t, stCanceled, reason)
	stop, in := t.stop, t.rec.Dir == "in"
	ts.mu.Unlock()
	if stop != nil {
		stop()
	}
	if in {
		t.io.Lock()
		t.closing = true
		removePartial(t)
		t.io.Unlock()
	} else {
		os.Remove(ts.outboxPath(t.rec.ID))
	}
	ts.n.hub.changed()
}

func (ts *transfers) cancel(id string) error {
	t := ts.get(id)
	if t == nil {
		return errors.New("传输不存在")
	}
	ts.cancelLocal(t, "")
	if p := ts.n.peer(t.rec.PeerID); p != nil {
		if s := p.session(); s != nil {
			go s.send(msg{T: msgCancel, ID: id})
		}
	}
	return nil
}

// retry 重新发送。源文件没变就接着上次的进度，变了就当成一次新的传输。
func (ts *transfers) retry(id string) error {
	t := ts.get(id)
	if t == nil || t.rec.Dir != "out" {
		return errors.New("只能在发送端重试")
	}
	ts.mu.Lock()
	if t.rec.Status != stFailed && t.rec.Status != stCanceled || t.running {
		ts.mu.Unlock()
		return errors.New("这个传输不需要重试")
	}
	resumable := t.rec.Status == stFailed && t.man != nil
	roots, peerID := t.rec.Roots, t.rec.PeerID
	ts.mu.Unlock()
	if resumable && t.man.unchanged() == nil {
		ts.set(t, stWaiting, "")
		ts.schedule(peerID)
		return nil
	}
	if _, err := ts.send(peerID, roots); err != nil {
		return err
	}
	ts.forget(id)
	return nil
}

// forget 从列表里移除一条已结束的记录，不会删除收到的文件。
func (ts *transfers) forget(id string) {
	ts.mu.Lock()
	if t := ts.all[id]; t != nil && t.rec.finished() && !t.running {
		if t.rec.Dir == "in" && t.rec.Status == stFailed {
			go removePartial(t)
		}
		delete(ts.all, id)
		os.Remove(ts.outboxPath(id))
		ts.saveLocked()
	}
	ts.mu.Unlock()
	ts.n.hub.changed()
}

func (ts *transfers) clearFinished() {
	ts.mu.Lock()
	var ids []string
	for id, t := range ts.all {
		if t.rec.finished() {
			ids = append(ids, id)
		}
	}
	ts.mu.Unlock()
	for _, id := range ids {
		ts.forget(id)
	}
}

// cleanPartials 清掉长期没有续传、也没有对应记录的暂存数据。
func (ts *transfers) cleanPartials() {
	root := filepath.Join(ts.n.cfg.get().Dest, partialDir)
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil || time.Since(fi.ModTime()) < partialLimit {
			continue
		}
		if t := ts.get(e.Name()); t == nil || t.rec.finished() {
			os.RemoveAll(filepath.Join(root, e.Name()))
		}
	}
}

func humanBytes(n int64) string {
	v, units := float64(n), []string{"B", "KB", "MB", "GB", "TB"}
	i := 0
	for v >= 1000 && i < len(units)-1 {
		v /= 1000
		i++
	}
	if i < 2 {
		return fmt.Sprintf("%.0f %s", v, units[i])
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}
