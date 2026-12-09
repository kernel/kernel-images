//go:build linux

package vmstats

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSampleLinux(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("meminfo", "MemTotal: 1024 kB\nMemAvailable: 256 kB\n")
	write("stat", "cpu 100 20 30 400 500 5 6 7 999\n")
	write("net/dev", " lo: 10 0 0 0 0 0 0 0 20 0 0 0 0 0 0 0\n eth0: 123 0 0 0 0 0 0 0 456 0 0 0 0 0 0 0\n")
	write("123/comm", "chromium\n")
	write("123/statm", "100 5 0 0 0 0 0\n")

	s := sampleLinux(root)
	if s.MemoryTotalBytes != 1024*1024 || s.MemoryAvailableBytes != 256*1024 || s.MemoryUsedBytes != 768*1024 {
		t.Fatalf("memory = %+v", s)
	}
	if s.CPUSeconds == nil || *s.CPUSeconds != 1.68 {
		t.Fatalf("CPUSeconds = %v, want 1.68", s.CPUSeconds)
	}
	if s.NetworkRxBytes == nil || *s.NetworkRxBytes != 123 || s.NetworkTxBytes == nil || *s.NetworkTxBytes != 456 {
		t.Fatalf("network = (%v, %v), want (123, 456)", s.NetworkRxBytes, s.NetworkTxBytes)
	}
	if want := int64(5 * os.Getpagesize()); s.ChromiumMemoryRSSBytes == nil || *s.ChromiumMemoryRSSBytes != want {
		t.Fatalf("ChromiumMemoryRSSBytes = %v, want %d", s.ChromiumMemoryRSSBytes, want)
	}

	// Missing MemAvailable must not latch MemoryUsedBytes to MemTotal.
	write("meminfo", "MemTotal: 1024 kB\nMemFree: 512 kB\n")
	if s := sampleLinux(root); s.MemoryTotalBytes != 1024*1024 || s.MemoryUsedBytes != 0 {
		t.Fatalf("missing MemAvailable = %+v", s)
	}

	// Unreadable proc root leaves optional pointers nil.
	if s := sampleLinux(filepath.Join(root, "missing")); s.ChromiumMemoryRSSBytes != nil || s.CPUSeconds != nil {
		t.Fatalf("unreadable proc root = %+v", s)
	}
}
