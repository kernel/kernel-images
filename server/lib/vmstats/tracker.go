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

type sampler func() Snapshot

// Tracker samples in-guest resource usage and retains memory high-water marks.
type Tracker struct {
	mu              sync.Mutex
	interval        time.Duration
	sample          sampler
	resetCh         chan struct{}
	gen             uint64
	peakMemoryUsed  int64
	peakChromiumRSS *int64
}

// NewTracker creates a tracker. Non-positive intervals use a two-second interval.
func NewTracker(interval time.Duration) *Tracker {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	return newTracker(interval, sample)
}

func newTracker(interval time.Duration, sampleFn sampler) *Tracker {
	return &Tracker{
		interval: interval,
		sample:   sampleFn,
		resetCh:  make(chan struct{}, 1),
	}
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

// recordSample executes t.sample() outside t.mu so slow /proc walks or
// subprocesses never block Reset or concurrent callers. If Reset ran while
// sampling, the stale sample is discarded rather than folding pre-reset values
// into the new baseline's peaks.
func (t *Tracker) recordSample() (Snapshot, bool) {
	t.mu.Lock()
	gen := t.gen
	t.mu.Unlock()

	snapshot := t.sample()

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.gen != gen {
		return snapshot, false
	}
	if snapshot.MemoryUsedBytes > t.peakMemoryUsed {
		t.peakMemoryUsed = snapshot.MemoryUsedBytes
	}
	snapshot.PeakMemoryUsedBytes = t.peakMemoryUsed
	if snapshot.ChromiumMemoryRSSBytes != nil {
		rss := *snapshot.ChromiumMemoryRSSBytes
		if t.peakChromiumRSS == nil || rss > *t.peakChromiumRSS {
			t.peakChromiumRSS = &rss
		}
		peak := *t.peakChromiumRSS
		snapshot.PeakChromiumMemoryRSSBytes = &peak
	}
	return snapshot, true
}

// Snapshot returns a fresh sample and folds it into the memory high-water marks.
func (t *Tracker) Snapshot() Snapshot {
	for range 2 {
		if s, ok := t.recordSample(); ok {
			return s
		}
	}
	s := t.sample()
	s.PeakMemoryUsedBytes = s.MemoryUsedBytes
	if s.ChromiumMemoryRSSBytes != nil {
		rss := *s.ChromiumMemoryRSSBytes
		s.PeakChromiumMemoryRSSBytes = &rss
	}
	return s
}

// Reset clears the high-water marks without blocking and schedules an
// asynchronous baseline sample if Start is running.
func (t *Tracker) Reset() {
	t.mu.Lock()
	t.gen++
	t.peakMemoryUsed = 0
	t.peakChromiumRSS = nil
	t.mu.Unlock()
	select {
	case t.resetCh <- struct{}{}:
	default:
	}
}
