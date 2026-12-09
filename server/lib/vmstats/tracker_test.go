package vmstats

import (
	"sync"
	"testing"
	"time"
)

func i64(v int64) *int64 { return &v }

func TestTrackerPeaksAndReset(t *testing.T) {
	samples := []Snapshot{
		{MemoryUsedBytes: 100, ChromiumMemoryRSSBytes: i64(40)},
		{MemoryUsedBytes: 250, ChromiumMemoryRSSBytes: i64(70)},
		{MemoryUsedBytes: 80},
		{MemoryUsedBytes: 90, ChromiumMemoryRSSBytes: i64(30)},
	}
	var mu sync.Mutex
	idx := 0
	tr := newTracker(time.Hour, func() Snapshot {
		mu.Lock()
		defer mu.Unlock()
		s := samples[min(idx, len(samples)-1)]
		idx++
		return s
	})

	_ = tr.Snapshot()
	if got := tr.Snapshot(); got.PeakMemoryUsedBytes != 250 || *got.PeakChromiumMemoryRSSBytes != 70 {
		t.Fatalf("peaks = (%d, %v), want (250, 70)", got.PeakMemoryUsedBytes, got.PeakChromiumMemoryRSSBytes)
	}
	if got := tr.Snapshot(); got.PeakMemoryUsedBytes != 250 || *got.PeakChromiumMemoryRSSBytes != 70 {
		t.Fatalf("lower/nil sample changed peaks: %+v", got)
	}
	tr.Reset()
	if got := tr.Snapshot(); got.PeakMemoryUsedBytes != 90 || *got.PeakChromiumMemoryRSSBytes != 30 {
		t.Fatalf("post-reset peaks = (%d, %v), want (90, 30)", got.PeakMemoryUsedBytes, got.PeakChromiumMemoryRSSBytes)
	}
}

func TestTrackerResetDuringInFlightSample(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	tr := newTracker(time.Hour, func() Snapshot {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			close(entered)
			<-release
			return Snapshot{MemoryUsedBytes: 500, ChromiumMemoryRSSBytes: i64(200)}
		}
		return Snapshot{MemoryUsedBytes: 50, ChromiumMemoryRSSBytes: i64(10)}
	})

	done := make(chan Snapshot, 1)
	go func() { done <- tr.Snapshot() }()
	<-entered

	resetDone := make(chan struct{})
	go func() { tr.Reset(); close(resetDone) }()
	select {
	case <-resetDone:
	case <-time.After(time.Second):
		t.Fatal("Reset blocked on in-flight sample")
	}

	close(release)
	got := <-done
	if got.PeakMemoryUsedBytes != 50 || *got.PeakChromiumMemoryRSSBytes != 10 {
		t.Fatalf("stale pre-reset sample leaked into peaks: %+v", got)
	}
}
