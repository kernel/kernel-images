//go:build linux

package vmstats

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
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
	if s.CPUSeconds != 1.68 {
		t.Errorf("CPUSeconds = %v, want 1.68", s.CPUSeconds)
	}
	if s.NetworkRxBytes != 130 || s.NetworkTxBytes != 464 {
		t.Errorf("network bytes = (%d, %d), want (130, 464)", s.NetworkRxBytes, s.NetworkTxBytes)
	}
	if want := int64(5 * os.Getpagesize()); s.ChromiumMemoryRSSBytes != want {
		t.Errorf("ChromiumMemoryRSSBytes = %d, want %d", s.ChromiumMemoryRSSBytes, want)
	}
}

func TestParseVMStatAvailable(t *testing.T) {
	data := "Mach Virtual Memory Statistics: (page size of 16384 bytes)\nPages free: 2.\nPages inactive: 3.\nPages speculative: 4.\nPages purgeable: 5.\nPages wired down: 100.\n"
	if got, want := parseVMStatAvailable(data), int64(14*16384); got != want {
		t.Fatalf("parseVMStatAvailable() = %d, want %d", got, want)
	}
}

func TestTrackerPeaksAndReset(t *testing.T) {
	mu := sync.Mutex{}
	samples := []Snapshot{
		{MemoryUsedBytes: 100, ChromiumMemoryRSSBytes: 40},
		{MemoryUsedBytes: 250, ChromiumMemoryRSSBytes: 70},
		{MemoryUsedBytes: 80, ChromiumMemoryRSSBytes: 20},
		{MemoryUsedBytes: 90, ChromiumMemoryRSSBytes: 30},
	}
	index := 0
	sampleFn := func() Snapshot {
		mu.Lock()
		defer mu.Unlock()
		if index >= len(samples) {
			return samples[len(samples)-1]
		}
		s := samples[index]
		index++
		return s
	}
	tracker := newTracker(time.Hour, sampleFn)
	if got := tracker.Snapshot(); got.PeakMemoryUsedBytes != 250 || got.PeakChromiumMemoryRSSBytes != 70 {
		t.Fatalf("higher sample peaks = (%d, %d), want (250, 70)", got.PeakMemoryUsedBytes, got.PeakChromiumMemoryRSSBytes)
	}
	if got := tracker.Snapshot(); got.PeakMemoryUsedBytes != 250 || got.PeakChromiumMemoryRSSBytes != 70 {
		t.Fatalf("lower sample reduced peaks: %+v", got)
	}
	tracker.Reset()
	if got := tracker.Snapshot(); got.PeakMemoryUsedBytes != 90 || got.PeakChromiumMemoryRSSBytes != 30 {
		t.Fatalf("peaks after reset = (%d, %d), want current baseline (90, 30)", got.PeakMemoryUsedBytes, got.PeakChromiumMemoryRSSBytes)
	}
}

func TestStatsHTTPHandlers(t *testing.T) {
	var mu sync.Mutex
	used, rss := int64(200), int64(80)
	tracker := newTracker(time.Hour, func() Snapshot {
		mu.Lock()
		defer mu.Unlock()
		return Snapshot{MemoryTotalBytes: 1000, MemoryAvailableBytes: 800, MemoryUsedBytes: used, ChromiumMemoryRSSBytes: rss}
	})

	get := httptest.NewRecorder()
	StatsHandler(tracker).ServeHTTP(get, httptest.NewRequest("GET", "/internal/stats", nil))
	if get.Code != 200 || get.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("GET status/content-type = %d/%q", get.Code, get.Header().Get("Content-Type"))
	}
	var got Snapshot
	if err := json.Unmarshal(get.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.MemoryUsedBytes != 200 || got.PeakMemoryUsedBytes != 200 || got.PeakChromiumMemoryRSSBytes != 80 {
		t.Fatalf("GET snapshot = %+v", got)
	}

	mu.Lock()
	used, rss = 60, 25
	mu.Unlock()
	reset := httptest.NewRecorder()
	ResetHandler(tracker).ServeHTTP(reset, httptest.NewRequest("POST", "/internal/stats/reset", nil))
	if reset.Code != 204 || reset.Body.Len() != 0 {
		t.Fatalf("POST status/body = %d/%q", reset.Code, reset.Body.String())
	}
	if got := tracker.Snapshot(); got.PeakMemoryUsedBytes != 60 || got.PeakChromiumMemoryRSSBytes != 25 {
		t.Fatalf("snapshot after reset = %+v", got)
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
