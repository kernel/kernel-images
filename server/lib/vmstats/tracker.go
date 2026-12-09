package vmstats

import (
	"context"
	"sync"
	"time"
)

const defaultSampleInterval = 5 * time.Second

// Snapshot is a point-in-time view of in-guest VM resource usage.
type Snapshot struct {
	MemoryTotalBytes       int64    `json:"memory_total_bytes"`
	MemoryAvailableBytes   int64    `json:"memory_available_bytes"`
	MemoryUsedBytes        int64    `json:"memory_used_bytes"`
	PeakMemoryUsedBytes    int64    `json:"peak_memory_used_bytes"`
	ChromiumMemoryRSSBytes *int64   `json:"chromium_memory_rss_bytes,omitempty"`
	CPUSeconds             *float64 `json:"cpu_seconds,omitempty"`
	NetworkRxBytes         *int64   `json:"network_rx_bytes,omitempty"`
	NetworkTxBytes         *int64   `json:"network_tx_bytes,omitempty"`
}

// Tracker polls in-guest memory on a background interval to retain the
// high-water mark, and collects full stats (CPU, network, Chromium RSS) only on
// demand in Snapshot.
type Tracker struct {
	mu             sync.Mutex
	interval       time.Duration
	sampleMemory   func() Snapshot
	sampleFull     func() Snapshot
	gen            uint64
	peakMemoryUsed int64
}

// NewTracker creates a tracker. Non-positive intervals default to 5s.
func NewTracker(interval time.Duration) *Tracker {
	if interval <= 0 {
		interval = defaultSampleInterval
	}
	return newTracker(interval, sampleMemory, sampleFull)
}

func newTracker(interval time.Duration, memoryFn, fullFn func() Snapshot) *Tracker {
	return &Tracker{interval: interval, sampleMemory: memoryFn, sampleFull: fullFn}
}

// Start samples memory immediately and then at the configured interval until ctx ends.
func (t *Tracker) Start(ctx context.Context) {
	go func() {
		t.recordSample(t.sampleMemory)
		ticker := time.NewTicker(t.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				t.recordSample(t.sampleMemory)
			}
		}
	}()
}

func (t *Tracker) recordSample(fn func() Snapshot) (Snapshot, bool) {
	t.mu.Lock()
	gen := t.gen
	t.mu.Unlock()

	s := fn()

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.gen != gen {
		return Snapshot{}, false
	}
	t.peakMemoryUsed = max(t.peakMemoryUsed, s.MemoryUsedBytes)
	s.PeakMemoryUsedBytes = t.peakMemoryUsed
	return s, true
}

// Snapshot runs a full on-demand sample and folds it into the peak high-water mark.
func (t *Tracker) Snapshot() Snapshot {
	for {
		if s, ok := t.recordSample(t.sampleFull); ok {
			return s
		}
	}
}

// Reset clears the peak high-water mark without blocking.
func (t *Tracker) Reset() {
	t.mu.Lock()
	t.gen++
	t.peakMemoryUsed = 0
	t.mu.Unlock()
}
