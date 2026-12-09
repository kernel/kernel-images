package vmstats

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

func i64(v int64) *int64 { return &v }

func TestTrackerPeaksAndReset(t *testing.T) {
	samples := []Snapshot{
		{MemoryUsedBytes: 100, ChromiumMemoryRSSBytes: i64(40)},
		{MemoryUsedBytes: 250, ChromiumMemoryRSSBytes: i64(70)},
		{MemoryUsedBytes: 80}, // transient nil RSS keeps existing peak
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

func TestTrackerResetNonBlockingAndAsyncRebaseline(t *testing.T) {
	entered := make(chan struct{})
	var once sync.Once
	samples := make(chan Snapshot)
	tr := newTracker(time.Hour, func() Snapshot {
		once.Do(func() { close(entered) })
		return <-samples
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	waitPeak := func(want int64) {
		t.Helper()
		for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			tr.mu.Lock()
			got := tr.peakMemoryUsed
			tr.mu.Unlock()
			if got == want {
				return
			}
		}
		t.Fatalf("timed out waiting for peakMemoryUsed = %d", want)
	}

	// Start blocks in sample(); Reset must return immediately and discard the stale 500 sample.
	tr.Start(ctx)
	<-entered
	resetDone := make(chan struct{})
	go func() { tr.Reset(); close(resetDone) }()
	select {
	case <-resetDone:
	case <-time.After(time.Second):
		t.Fatal("Reset blocked on in-flight sample")
	}

	samples <- Snapshot{MemoryUsedBytes: 500} // stale pre-reset sample, discarded
	samples <- Snapshot{MemoryUsedBytes: 120} // async baseline triggered by resetCh
	waitPeak(120)

	go func() { samples <- Snapshot{MemoryUsedBytes: 60} }()
	if got := tr.Snapshot(); got.PeakMemoryUsedBytes != 120 {
		t.Fatalf("PeakMemoryUsedBytes = %d, want 120", got.PeakMemoryUsedBytes)
	}
}

func TestSnapshotJSONZeroVsNil(t *testing.T) {
	data, err := json.Marshal(Snapshot{
		MemoryTotalBytes:           1000,
		ChromiumMemoryRSSBytes:     i64(0),
		PeakChromiumMemoryRSSBytes: i64(0),
	})
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["chromium_memory_rss_bytes"]; !ok {
		t.Fatalf("expected zero chromium_memory_rss_bytes in %v", raw)
	}
	if _, ok := raw["cpu_seconds"]; ok {
		t.Fatalf("expected nil cpu_seconds omitted in %v", raw)
	}
}
