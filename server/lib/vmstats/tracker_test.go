package vmstats

import (
	"context"
	"sync"
	"sync/atomic"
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
	next := func() Snapshot {
		mu.Lock()
		defer mu.Unlock()
		s := samples[min(idx, len(samples)-1)]
		idx++
		return s
	}
	tr := newTracker(time.Hour, next, next)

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

func TestTrackerBackgroundUsesMemorySamplerOnly(t *testing.T) {
	var memCalls, fullCalls atomic.Int32
	tr := newTracker(
		10*time.Millisecond,
		func() Snapshot {
			memCalls.Add(1)
			return Snapshot{MemoryUsedBytes: 400}
		},
		func() Snapshot {
			fullCalls.Add(1)
			return Snapshot{MemoryUsedBytes: 200, ChromiumMemoryRSSBytes: i64(80)}
		},
	)
	ctx, cancel := context.WithCancel(context.Background())
	tr.Start(ctx)
	deadline := time.After(time.Second)
	for memCalls.Load() < 2 {
		select {
		case <-deadline:
			cancel()
			t.Fatal("background sampler did not tick")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()

	if fullCalls.Load() != 0 {
		t.Fatalf("background ticks called full sampler %d times, want 0", fullCalls.Load())
	}
	got := tr.Snapshot()
	if got.PeakMemoryUsedBytes != 400 || got.MemoryUsedBytes != 200 || fullCalls.Load() != 1 {
		t.Fatalf("Snapshot = %+v (fullCalls=%d)", got, fullCalls.Load())
	}
}

func TestTrackerResetDuringInFlightSample(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	fn := func() Snapshot {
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
	}
	tr := newTracker(time.Hour, fn, fn)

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
