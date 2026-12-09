package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kernel/kernel-images/server/lib/vmstats"
)

type stubStatsTracker struct {
	snapshot vmstats.Snapshot
	resets   int
}

func (s *stubStatsTracker) Snapshot() vmstats.Snapshot { return s.snapshot }
func (s *stubStatsTracker) Reset()                     { s.resets++ }

func TestStatsHTTPHandlers(t *testing.T) {
	zero := int64(0)
	tracker := &stubStatsTracker{
		snapshot: vmstats.Snapshot{
			MemoryTotalBytes:           1000,
			MemoryAvailableBytes:       800,
			MemoryUsedBytes:            200,
			PeakMemoryUsedBytes:        200,
			ChromiumMemoryRSSBytes:     &zero,
			PeakChromiumMemoryRSSBytes: &zero,
		},
	}

	get := httptest.NewRecorder()
	statsHandler(tracker).ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/internal/stats", nil))
	if get.Code != http.StatusOK || get.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("GET status/content-type = %d/%q", get.Code, get.Header().Get("Content-Type"))
	}
	var raw map[string]any
	if err := json.Unmarshal(get.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["chromium_memory_rss_bytes"]; !ok {
		t.Fatalf("expected zero chromium_memory_rss_bytes to be serialized, got %v", raw)
	}
	if _, ok := raw["cpu_seconds"]; ok {
		t.Fatalf("expected nil cpu_seconds to be omitted, got %v", raw)
	}

	reset := httptest.NewRecorder()
	resetStatsHandler(tracker).ServeHTTP(reset, httptest.NewRequest(http.MethodPost, "/internal/stats/reset", nil))
	if reset.Code != http.StatusNoContent || reset.Body.Len() != 0 {
		t.Fatalf("POST status/body = %d/%q", reset.Code, reset.Body.String())
	}
	if tracker.resets != 1 {
		t.Fatalf("resets = %d, want 1", tracker.resets)
	}
}
