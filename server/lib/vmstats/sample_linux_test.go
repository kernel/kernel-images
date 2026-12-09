//go:build linux

package vmstats

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSampleLinuxProcFiles(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "meminfo", "MemTotal:       1024 kB\nMemAvailable:    256 kB\n")
	writeFixture(t, root, "stat", "cpu 100 20 30 400 500 5 6 7 999\ncpu0 1 2 3 4 5 6 7 8\n")
	writeFixture(t, root, "net/dev", " Inter-|   Receive                                                |  Transmit\n lo: 10 0 0 0 0 0 0 0 20 0 0 0 0 0 0 0\n eth0: 123 0 0 0 0 0 0 0 456 0 0 0 0 0 0 0\n eth1: 7 0 0 0 0 0 0 0 8 0 0 0 0 0 0 0\n")
	writeFixture(t, root, "123/comm", "chromium\n")
	writeFixture(t, root, "123/statm", "100 3 0 0 0 0 0\n")
	writeFixture(t, root, "124/comm", "chrome\n")
	writeFixture(t, root, "124/statm", "100 99 0 0 0 0 0\n")
	writeFixture(t, root, "125/comm", "chromium\n")
	writeFixture(t, root, "125/statm", "100 2 0 0 0 0 0\n")

	s := sampleLinux(root)
	if want := int64(768 * 1024); s.MemoryUsedBytes != want {
		t.Errorf("MemoryUsedBytes = %d, want %d", s.MemoryUsedBytes, want)
	}
	if s.MemoryTotalBytes != 1024*1024 || s.MemoryAvailableBytes != 256*1024 {
		t.Errorf("memory totals = (%d, %d)", s.MemoryTotalBytes, s.MemoryAvailableBytes)
	}
	if s.CPUSeconds == nil || *s.CPUSeconds != 1.68 {
		t.Errorf("CPUSeconds = %v, want 1.68", s.CPUSeconds)
	}
	if s.NetworkRxBytes == nil || s.NetworkTxBytes == nil || *s.NetworkRxBytes != 130 || *s.NetworkTxBytes != 464 {
		t.Errorf("network bytes = (%v, %v), want (130, 464)", s.NetworkRxBytes, s.NetworkTxBytes)
	}
	if want := int64(5 * os.Getpagesize()); s.ChromiumMemoryRSSBytes == nil || *s.ChromiumMemoryRSSBytes != want {
		t.Errorf("ChromiumMemoryRSSBytes = %v, want %d", s.ChromiumMemoryRSSBytes, want)
	}
}

func TestSampleLinuxMissingMemAvailable(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "meminfo", "MemTotal:       1024 kB\nMemFree:         512 kB\n")

	s := sampleLinux(root)
	if s.MemoryTotalBytes != 1024*1024 {
		t.Fatalf("MemoryTotalBytes = %d, want %d", s.MemoryTotalBytes, 1024*1024)
	}
	if s.MemoryUsedBytes != 0 {
		t.Fatalf("MemoryUsedBytes = %d, want 0 when MemAvailable is absent", s.MemoryUsedBytes)
	}
}

func writeFixture(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
