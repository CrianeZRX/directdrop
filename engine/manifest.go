package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"
)

const chunkSize = 1 << 20

// manifest 描述一次传输。所有普通文件首尾相接，看成一个连续的字节序列，再切成 1 MiB 的块：
// 大文件可以断点续传，成千上万个小文件也会自动合并成整块发送。
type manifest struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"` // 界面上显示的名字
	Size    int64   `json:"size"`
	Entries []entry `json:"entries"`

	offs []int64 // 每个条目的起始偏移
}

type entry struct {
	Path string `json:"p"`           // 相对路径，用 / 分隔
	Kind string `json:"k,omitempty"` // "" 文件，"d" 目录，"l" 符号链接
	Size int64  `json:"s,omitempty"`
	Mode uint32 `json:"m,omitempty"`
	Time int64  `json:"t,omitempty"` // 修改时间，纳秒
	Link string `json:"l,omitempty"`

	src string // 发送方：本地绝对路径
}

func (m *manifest) index() {
	m.offs = make([]int64, len(m.Entries))
	var off int64
	for i, e := range m.Entries {
		m.offs[i] = off
		off += e.Size
	}
	m.Size = off
}

func (m *manifest) chunks() int { return int((m.Size + chunkSize - 1) / chunkSize) }

func (m *manifest) chunkLen(i int) int64 {
	return min(chunkSize, m.Size-int64(i)*chunkSize)
}

func (m *manifest) fileCount() int {
	n := 0
	for _, e := range m.Entries {
		if e.Kind != "d" {
			n++
		}
	}
	return n
}

// segments 把 [off, off+n) 映射到具体文件。
func (m *manifest) segments(off, n int64, fn func(e *entry, fileOff, n int64) error) error {
	i := sort.Search(len(m.offs), func(i int) bool { return m.offs[i]+m.Entries[i].Size > off })
	for ; n > 0 && i < len(m.Entries); i++ {
		e := &m.Entries[i]
		if e.Size == 0 {
			continue
		}
		fo := off - m.offs[i]
		l := min(n, e.Size-fo)
		if err := fn(e, fo, l); err != nil {
			return err
		}
		off += l
		n -= l
	}
	if n > 0 {
		return errors.New("chunk out of range")
	}
	return nil
}

// tops 返回顶层条目的名字，也就是最终会出现在接收目录里的东西。
func (m *manifest) tops() []string {
	var out []string
	seen := map[string]bool{}
	for _, e := range m.Entries {
		t, _, _ := strings.Cut(e.Path, "/")
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

// buildManifest 扫描用户选择的文件和文件夹。
func buildManifest(roots []string) (*manifest, error) {
	m := &manifest{ID: fmt.Sprintf("%x", randomBytes(16))}
	used := map[string]bool{}
	for _, root := range roots {
		root = filepath.Clean(root)
		top := uniqueName(filepath.Base(root), func(s string) bool { return used[strings.ToLower(s)] })
		used[strings.ToLower(top)] = true
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return readError(p, err)
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			fi, err := d.Info()
			if err != nil {
				return readError(p, err)
			}
			e := entry{
				Path: path.Join(top, filepath.ToSlash(rel)), Mode: uint32(fi.Mode().Perm()),
				Time: fi.ModTime().UnixNano(), src: p,
			}
			if !utf8.ValidString(e.Path) {
				return fmt.Errorf("文件名编码无效: %q", p)
			}
			switch {
			case fi.IsDir():
				e.Kind = "d"
			case fi.Mode()&fs.ModeSymlink != 0:
				e.Kind = "l"
				if e.Link, err = os.Readlink(p); err != nil {
					return readError(p, err)
				}
			case fi.Mode().IsRegular():
				e.Size = fi.Size()
			default:
				return nil // 套接字、管道之类没有内容可传
			}
			m.Entries = append(m.Entries, e)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if len(m.Entries) == 0 {
		return nil, errors.New("没有可发送的文件")
	}
	tops := m.tops()
	m.Name = tops[0]
	if len(tops) > 1 {
		m.Name = fmt.Sprintf("%s 等 %d 项", tops[0], len(tops))
	}
	m.index()
	return m, nil
}

func readError(p string, err error) error {
	if errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("没有权限读取 %s", p)
	}
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("找不到 %s", p)
	}
	return fmt.Errorf("无法读取 %s: %v", p, err)
}

// unchanged 确认源文件和扫描时一致，防止续传时拼出一半新一半旧的文件。
func (m *manifest) unchanged() error {
	for i := range m.Entries {
		e := &m.Entries[i]
		if e.Kind != "" {
			continue
		}
		fi, err := os.Lstat(e.src)
		if err != nil {
			return readError(e.src, err)
		}
		if fi.Size() != e.Size || fi.ModTime().UnixNano() != e.Time {
			return fmt.Errorf("%s 在发送过程中被修改，请重新发送", filepath.Base(e.src))
		}
	}
	return nil
}

func (m *manifest) readChunk(i int, buf []byte) error {
	pos := int64(0)
	return m.segments(int64(i)*chunkSize, m.chunkLen(i), func(e *entry, off, n int64) error {
		f, err := os.Open(e.src)
		if err != nil {
			return readError(e.src, err)
		}
		defer f.Close()
		if _, err := f.ReadAt(buf[pos:pos+n], off); err != nil {
			return readError(e.src, err)
		}
		pos += n
		return nil
	})
}

// validate 检查对方发来的清单，确保任何路径都落在接收目录之内。
func (m *manifest) validate() error {
	if len(m.ID) != 32 || strings.Trim(m.ID, "0123456789abcdef") != "" || len(m.Entries) == 0 {
		return errors.New("清单无效")
	}
	kinds := map[string]string{}
	for _, e := range m.Entries {
		if e.Path == "" || !filepath.IsLocal(e.Path) || path.Clean(e.Path) != e.Path || strings.ContainsRune(e.Path, 0) {
			return fmt.Errorf("清单无效：路径 %q", e.Path)
		}
		key := strings.ToLower(e.Path)
		if _, dup := kinds[key]; dup {
			return fmt.Errorf("有两个名字只差大小写的文件：%q", e.Path)
		}
		// 父级必须是清单里先出现的真实目录；如果是符号链接，就可能写到接收目录外面。
		if dir := path.Dir(key); dir != "." && kinds[dir] != "d" {
			return fmt.Errorf("清单无效：%q 的上级不是文件夹", e.Path)
		}
		if e.Size < 0 || e.Kind != "" && e.Size != 0 || !slices.Contains([]string{"", "d", "l"}, e.Kind) {
			return fmt.Errorf("清单无效：条目 %q", e.Path)
		}
		kinds[key] = e.Kind
	}
	m.index()
	return nil
}

// uniqueName 按访达的习惯处理重名："报告.pdf" → "报告 2.pdf"。
func uniqueName(name string, taken func(string) bool) string {
	if !taken(name) {
		return name
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if stem == "" {
		stem, ext = name, ""
	}
	for i := 2; ; i++ {
		if c := fmt.Sprintf("%s %d%s", stem, i, ext); !taken(c) {
			return c
		}
	}
}

func isDiskFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

func splitTop(p string) (top, rest string) {
	top, rest, _ = strings.Cut(p, "/")
	return top, rest
}
