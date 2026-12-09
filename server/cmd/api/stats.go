package main

import (
	"encoding/json"
	"net/http"

	"github.com/kernel/kernel-images/server/lib/vmstats"
)

type statsTracker interface {
	Snapshot() vmstats.Snapshot
	Reset()
}

func statsHandler(tracker statsTracker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(tracker.Snapshot())
	}
}

func resetStatsHandler(tracker statsTracker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tracker.Reset()
		w.WriteHeader(http.StatusNoContent)
	}
}
