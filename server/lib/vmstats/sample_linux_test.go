//go:build linux

package vmstats

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSampleLinux(t *testing.T) {
	root := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("meminfo", "MemTotal: 1024 kB\nMemAvailable: 256 kB\n")
	s := sampleLinux(root)
	if s.MemoryTotalBytes != 1024*1024 || s.MemoryAvailableBytes != 256*1024 || s.MemoryUsedBytes != 768*1024 {
		t.Fatalf("memory = %+v", s)
	}
	if s.ChromiumMemoryRSSBytes == nil || *s.ChromiumMemoryRSSBytes != 0 {
		t.Fatalf("ChromiumMemoryRSSBytes = %v, want 0", s.ChromiumMemoryRSSBytes)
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
