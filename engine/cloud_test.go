package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestCloudPartialScanKeepsKnownDevice(t *testing.T) {
	c := newCloudStore(t.TempDir(), t.TempDir())
	old, fresh := testDevice(t), testDevice(t)
	c.remember(old)
	c.missingSince[old.ID] = time.Now().Add(-2 * time.Minute)
	path, err := c.publish(fresh)
	if err != nil {
		t.Fatal(err)
	}

	// 两次 ReadDir 之间 iCloud 改了目录名。用不存在的目录模拟，root 也能复现。
	dirs := []string{filepath.Join(c.base, "DirectDrop 2"), filepath.Dir(path)}
	devs, removed, _ := c.loadDirs("self", dirs)
	if len(removed) != 0 || len(devs) != 2 || c.seen[old.ID].ID != old.ID || c.seen[fresh.ID].ID != fresh.ID {
		t.Fatalf("目录没读全时应保留旧设备并接收新设备，实际设备 %d 台，移除 %d 台", len(devs), len(removed))
	}
	if _, ok := c.missingSince[old.ID]; ok {
		t.Fatal("扫描不完整时没有重置缺失计时")
	}

	devs, removed, _, err = c.load("self")
	if err != nil || len(removed) != 0 || len(devs) != 2 || c.missingSince[old.ID].IsZero() {
		t.Fatalf("恢复后的第一次完整扫描应从头计时，错误 %v", err)
	}
	c.missingSince[old.ID] = time.Now().Add(-2 * time.Minute)
	devs, removed, _, err = c.load("self")
	if err != nil || !slices.Equal(removed, []string{old.ID}) || len(devs) != 1 || devs[0].ID != fresh.ID {
		t.Fatalf("完整扫描确认持续缺失后应只移除旧设备，错误 %v", err)
	}
}

func TestCloudUnavailableResetsRemovalTimer(t *testing.T) {
	c := newCloudStore(filepath.Join(t.TempDir(), "offline"), t.TempDir())
	d := testDevice(t)
	c.remember(d)
	c.missingSince[d.ID] = time.Now().Add(-2 * time.Minute)
	_, removed, _, err := c.load("self")
	if !errors.Is(err, errCloudOff) || len(removed) != 0 || len(c.missingSince) != 0 || len(c.seen) != 1 {
		t.Fatalf("云盘不可用时应重置计时并保留缓存，错误 %v", err)
	}
	if err := os.Mkdir(c.base, 0o700); err != nil {
		t.Fatal(err)
	}
	devs, removed, _, err := c.load("self")
	if err != nil || len(removed) != 0 || len(devs) != 1 || devs[0].ID != d.ID {
		t.Fatalf("云盘恢复时不应立即忘记设备，错误 %v", err)
	}
	if err := c.remove(d.ID); err != nil || len(c.seen) != 0 || len(c.missingSince) != 0 {
		t.Fatalf("手动移除设备应立即清理缓存和计时，错误 %v", err)
	}
}
