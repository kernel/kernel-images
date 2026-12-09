package vmstats

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

// Snapshot is a point-in-time view of in-guest VM resource usage.
type Snapshot struct {
	MemoryTotalBytes           int64   `json:"memory_total_bytes"`
	MemoryAvailableBytes       int64   `json:"memory_available_bytes"`
	MemoryUsedBytes            int64   `json:"memory_used_bytes"`
	PeakMemoryUsedBytes        int64   `json:"peak_memory_used_bytes"`
	ChromiumMemoryRSSBytes     int64   `json:"chromium_memory_rss_bytes,omitempty"`
	PeakChromiumMemoryRSSBytes int64   `json:"peak_chromium_memory_rss_bytes,omitempty"`
	CPUSeconds                 float64 `json:"cpu_seconds,omitempty"`
	NetworkRxBytes             int64   `json:"network_rx_bytes,omitempty"`
	NetworkTxBytes             int64   `json:"network_tx_bytes,omitempty"`
}

type sampler func() Snapshot

// Tracker samples in-guest resource usage and retains memory high-water marks.
type Tracker struct {
	mu       sync.Mutex
	interval time.Duration
	sample   sampler
	current  Snapshot
}

// NewTracker creates a tracker. Non-positive intervals use a two-second interval.
func NewTracker(interval time.Duration) *Tracker {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	return newTracker(interval, sample)
}

func newTracker(interval time.Duration, sampleFn sampler) *Tracker {
	t := &Tracker{interval: interval, sample: sampleFn}
	t.takeSample()
	return t
}

// Start samples immediately and then at the configured interval until ctx ends.
func (t *Tracker) Start(ctx context.Context) {
	t.takeSample()
	go func() {
		ticker := time.NewTicker(t.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				t.takeSample()
			}
		}
	}()
}

func (t *Tracker) takeSample() Snapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.takeSampleLocked()
}

func (t *Tracker) takeSampleLocked() Snapshot {
	snapshot := t.sample()
	if snapshot.MemoryUsedBytes > t.current.PeakMemoryUsedBytes {
		t.current.PeakMemoryUsedBytes = snapshot.MemoryUsedBytes
	}
	if snapshot.ChromiumMemoryRSSBytes > t.current.PeakChromiumMemoryRSSBytes {
		t.current.PeakChromiumMemoryRSSBytes = snapshot.ChromiumMemoryRSSBytes
	}
	snapshot.PeakMemoryUsedBytes = t.current.PeakMemoryUsedBytes
	snapshot.PeakChromiumMemoryRSSBytes = t.current.PeakChromiumMemoryRSSBytes
	t.current = snapshot
	return snapshot
}

// Snapshot returns a fresh sample and folds it into the memory high-water marks.
func (t *Tracker) Snapshot() Snapshot { return t.takeSample() }

// Reset clears the high-water marks and takes a fresh baseline sample.
func (t *Tracker) Reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.current.PeakMemoryUsedBytes = 0
	t.current.PeakChromiumMemoryRSSBytes = 0
	t.takeSampleLocked()
}

// StatsHandler writes the current snapshot as JSON.
func StatsHandler(tracker *Tracker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(tracker.Snapshot())
	}
}

// ResetHandler clears memory peaks and returns no content.
func ResetHandler(tracker *Tracker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tracker.Reset()
		w.WriteHeader(http.StatusNoContent)
	}
}
