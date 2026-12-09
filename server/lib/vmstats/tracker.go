package vmstats

import (
	"context"
	"sync"
	"time"
)

// Snapshot is a point-in-time view of in-guest VM resource usage.
// Platform-optional fields are pointers so valid zero values serialize as 0
// while unsupported platforms omit them.
type Snapshot struct {
	MemoryTotalBytes           int64    `json:"memory_total_bytes"`
	MemoryAvailableBytes       int64    `json:"memory_available_bytes"`
	MemoryUsedBytes            int64    `json:"memory_used_bytes"`
	PeakMemoryUsedBytes        int64    `json:"peak_memory_used_bytes"`
	ChromiumMemoryRSSBytes     *int64   `json:"chromium_memory_rss_bytes,omitempty"`
	PeakChromiumMemoryRSSBytes *int64   `json:"peak_chromium_memory_rss_bytes,omitempty"`
	CPUSeconds                 *float64 `json:"cpu_seconds,omitempty"`
	NetworkRxBytes             *int64   `json:"network_rx_bytes,omitempty"`
	NetworkTxBytes             *int64   `json:"network_tx_bytes,omitempty"`
}

// Tracker samples in-guest resource usage and retains memory high-water marks.
type Tracker struct {
	mu                 sync.Mutex
	interval           time.Duration
	sample             func() Snapshot
	resetCh            chan struct{}
	gen                uint64
	peakMemoryUsed     int64
	peakChromiumRSS    int64
	hasPeakChromiumRSS bool
}

// NewTracker creates a tracker. Non-positive intervals use a two-second interval.
func NewTracker(interval time.Duration) *Tracker {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	return newTracker(interval, sample)
}

func newTracker(interval time.Duration, sampleFn func() Snapshot) *Tracker {
	return &Tracker{interval: interval, sample: sampleFn, resetCh: make(chan struct{}, 1)}
}

// Start samples immediately and then at the configured interval until ctx ends.
func (t *Tracker) Start(ctx context.Context) {
	go func() {
		t.recordSample()
		ticker := time.NewTicker(t.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.resetCh:
				t.recordSample()
			case <-ticker.C:
				t.recordSample()
			}
		}
	}()
}

func (t *Tracker) recordSample() (Snapshot, bool) {
	t.mu.Lock()
	gen := t.gen
	t.mu.Unlock()

	s := t.sample()

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.gen != gen {
		return Snapshot{}, false
	}
	t.peakMemoryUsed = max(t.peakMemoryUsed, s.MemoryUsedBytes)
	s.PeakMemoryUsedBytes = t.peakMemoryUsed
	if s.ChromiumMemoryRSSBytes != nil {
		rss := *s.ChromiumMemoryRSSBytes
		if !t.hasPeakChromiumRSS || rss > t.peakChromiumRSS {
			t.peakChromiumRSS = rss
			t.hasPeakChromiumRSS = true
		}
	}
	if t.hasPeakChromiumRSS {
		peak := t.peakChromiumRSS
		s.PeakChromiumMemoryRSSBytes = &peak
	}
	return s, true
}

// Snapshot returns a fresh sample and folds it into the memory high-water marks.
func (t *Tracker) Snapshot() Snapshot {
	for {
		if s, ok := t.recordSample(); ok {
			return s
		}
	}
}

// Reset clears the high-water marks without blocking and schedules an
// asynchronous baseline sample if Start is running.
func (t *Tracker) Reset() {
	t.mu.Lock()
	t.gen++
	t.peakMemoryUsed = 0
	t.peakChromiumRSS = 0
	t.hasPeakChromiumRSS = false
	t.mu.Unlock()
	select {
	case t.resetCh <- struct{}{}:
	default:
	}
}
