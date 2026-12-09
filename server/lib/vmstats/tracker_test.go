package vmstats

import (
	"sync"
	"testing"
	"time"
)

func int64Ptr(v int64) *int64 { return &v }

func TestParseVMStatAvailable(t *testing.T) {
	data := "Mach Virtual Memory Statistics: (page size of 16384 bytes)\nPages free: 2.\nPages inactive: 3.\nPages speculative: 4.\nPages purgeable: 5.\nPages wired down: 100.\n"
	got, ok := parseVMStatAvailable(data)
	if !ok || got != int64(14*16384) {
		t.Fatalf("parseVMStatAvailable() = (%d, %v), want (%d, true)", got, ok, 14*16384)
	}

	zeroData := "Mach Virtual Memory Statistics: (page size of 16384 bytes)\nPages free: 0.\nPages inactive: 0.\n"
	if got, ok := parseVMStatAvailable(zeroData); !ok || got != 0 {
		t.Fatalf("zero pages = (%d, %v), want (0, true)", got, ok)
	}

	if _, ok := parseVMStatAvailable("garbage"); ok {
		t.Fatalf("expected parse failure for malformed output")
	}
}

func TestTrackerPeaksAndReset(t *testing.T) {
	var mu sync.Mutex
	samples := []Snapshot{
		{MemoryUsedBytes: 100, ChromiumMemoryRSSBytes: int64Ptr(40)},
		{MemoryUsedBytes: 250, ChromiumMemoryRSSBytes: int64Ptr(70)},
		{MemoryUsedBytes: 80, ChromiumMemoryRSSBytes: int64Ptr(20)},
		{MemoryUsedBytes: 90, ChromiumMemoryRSSBytes: int64Ptr(30)},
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
	_ = tracker.Snapshot()
	if got := tracker.Snapshot(); got.PeakMemoryUsedBytes != 250 || got.PeakChromiumMemoryRSSBytes == nil || *got.PeakChromiumMemoryRSSBytes != 70 {
		t.Fatalf("higher sample peaks = (%d, %v), want (250, 70)", got.PeakMemoryUsedBytes, got.PeakChromiumMemoryRSSBytes)
	}
	if got := tracker.Snapshot(); got.PeakMemoryUsedBytes != 250 || got.PeakChromiumMemoryRSSBytes == nil || *got.PeakChromiumMemoryRSSBytes != 70 {
		t.Fatalf("lower sample reduced peaks: %+v", got)
	}
	tracker.Reset()
	if got := tracker.Snapshot(); got.PeakMemoryUsedBytes != 90 || got.PeakChromiumMemoryRSSBytes == nil || *got.PeakChromiumMemoryRSSBytes != 30 {
		t.Fatalf("peaks after reset = (%d, %v), want current baseline (90, 30)", got.PeakMemoryUsedBytes, got.PeakChromiumMemoryRSSBytes)
	}
}

func TestTrackerResetDoesNotBlockOnInFlightSample(t *testing.T) {
	sampling := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	call := 0
	tracker := newTracker(time.Hour, func() Snapshot {
		mu.Lock()
		call++
		n := call
		mu.Unlock()
		if n == 1 {
			close(sampling)
			<-release
			return Snapshot{MemoryUsedBytes: 500, ChromiumMemoryRSSBytes: int64Ptr(200)}
		}
		return Snapshot{MemoryUsedBytes: 50, ChromiumMemoryRSSBytes: int64Ptr(10)}
	})

	done := make(chan Snapshot, 1)
	go func() {
		done <- tracker.Snapshot()
	}()
	<-sampling

	resetDone := make(chan struct{})
	go func() {
		tracker.Reset()
		close(resetDone)
	}()
	select {
	case <-resetDone:
	case <-time.After(time.Second):
		t.Fatal("Reset blocked on in-flight sample")
	}

	close(release)
	got := <-done
	if got.PeakMemoryUsedBytes != 50 || got.PeakChromiumMemoryRSSBytes == nil || *got.PeakChromiumMemoryRSSBytes != 10 {
		t.Fatalf("stale pre-reset sample leaked into peaks: %+v", got)
	}
}
