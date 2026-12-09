package vmstats

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestTrackerPeaksAndReset(t *testing.T) {
	samples := []Snapshot{{MemoryUsedBytes: 100}, {MemoryUsedBytes: 250}, {MemoryUsedBytes: 80}, {MemoryUsedBytes: 90}}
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
	if got := tr.Snapshot(); got.PeakMemoryUsedBytes != 250 {
		t.Fatalf("peak = %d, want 250", got.PeakMemoryUsedBytes)
	}
	if got := tr.Snapshot(); got.PeakMemoryUsedBytes != 250 {
		t.Fatalf("lower sample changed peak: %+v", got)
	}
	tr.Reset()
	if got := tr.Snapshot(); got.PeakMemoryUsedBytes != 90 {
		t.Fatalf("post-reset peak = %d, want 90", got.PeakMemoryUsedBytes)
	}
}

func TestTrackerBackgroundUsesMemorySamplerOnly(t *testing.T) {
	var memCalls, fullCalls atomic.Int32
	tr := newTracker(
		10*time.Millisecond,
		func() Snapshot { memCalls.Add(1); return Snapshot{MemoryUsedBytes: 400} },
		func() Snapshot { fullCalls.Add(1); return Snapshot{MemoryUsedBytes: 200} },
	)
	ctx, cancel := context.WithCancel(context.Background())
	tr.Start(ctx)
	for deadline := time.After(time.Second); memCalls.Load() < 2; {
		select {
		case <-deadline:
			cancel()
			t.Fatal("background sampler did not tick")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()

	if fullCalls.Load() != 0 {
		t.Fatalf("background ticks called full sampler %d times", fullCalls.Load())
	}
	if got := tr.Snapshot(); got.PeakMemoryUsedBytes != 400 || got.MemoryUsedBytes != 200 || fullCalls.Load() != 1 {
		t.Fatalf("Snapshot = %+v (fullCalls=%d)", got, fullCalls.Load())
	}
}

func TestTrackerResetDuringInFlightSample(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	fn := func() Snapshot {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
			return Snapshot{MemoryUsedBytes: 500}
		}
		return Snapshot{MemoryUsedBytes: 50}
	}
	tr := newTracker(time.Hour, fn, fn)

	done := make(chan Snapshot, 1)
	go func() { done <- tr.Snapshot() }()
	<-entered
	tr.Reset()
	close(release)

	if got := <-done; got.PeakMemoryUsedBytes != 50 {
		t.Fatalf("stale pre-reset sample leaked: %+v", got)
	}
}
