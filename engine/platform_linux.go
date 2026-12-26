package main

// Linux 版本只用于自动化测试（tests/），不是发行目标。

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

func platformPaths() (home, cloud, dest, logFile string) {
	h, _ := os.UserHomeDir()
	base := filepath.Join(h, ".directdrop")
	return base, filepath.Join(h, "iCloud"), filepath.Join(h, "Downloads/DirectDrop"), filepath.Join(base, "engine.log")
}

func platformName() string                 { n, _ := os.Hostname(); return n }
func platformKind() string                 { return "desktop" }
func platformDataless(os.FileInfo) bool    { return false }
func platformCloudItem(string) cloudItem   { return cloudItem{} }
func platformRoutes() string               { return "" }
func platformOS() string                   { return "Linux" }
func platformCloudDownload(string)         {}
func platformBypassInterface() string      { return os.Getenv("DIRECTDROP_TEST_BYPASS_IF") }
func platformReveal(string) error          { return nil }
func platformOpen(string) error            { return nil }
func platformPickFiles() ([]string, error) { return nil, errors.New("not supported") }
func platformStayAwake() (release func())  { return func() {} }

func platformBindInterface(rc syscall.RawConn, name string) error {
	var e error
	if err := rc.Control(func(fd uintptr) {
		e = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, name)
	}); err != nil {
		return err
	}
	return e
}

func freeSpace(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

func platformLoginItem() (can, on bool) { return true, false }
func platformSetLoginItem(bool) error   { return nil }

func platformProxySettings() string { return "" }
func platformCanUpdate() bool       { return false }
func platformInstallUpdate(string, bool, func(string) error) error {
	return errors.New("not supported")
}

func platformAccount() string            { return "" }
func platformOpenAccountSettings() error { return nil }

func platformTailStatus() []byte { return []byte(os.Getenv("DIRECTDROP_TEST_TAILSCALE_STATUS")) }
