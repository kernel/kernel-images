package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/stretchr/testify/require"
)

func TestChromiumRestartWithoutNewLogLine(t *testing.T) {
	// A successful start doesn't mean that the old socket has gone away or
	// that the new browser can answer commands yet.
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "supervisorctl"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	var reads, probes, stale atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		id := "new"
		if reads.Add(1) == 1 {
			id = "old"
		}
		fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://%s/devtools/browser/%s"}`, r.Host, id)
	})
	mux.HandleFunc("/devtools/browser/old", func(w http.ResponseWriter, r *http.Request) {
		stale.Add(1)
		http.Error(w, "old", http.StatusGone)
	})
	mux.HandleFunc("/devtools/browser/new", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		var req struct {
			ID     int
			Method string
		}
		if wsjson.Read(r.Context(), c, &req) != nil || req.Method != "Browser.getVersion" {
			return
		}
		// Accept the first WebSocket but drop the command.
		if probes.Add(1) == 1 {
			return
		}
		_ = wsjson.Write(r.Context(), c, map[string]any{"id": req.ID, "result": map[string]string{"product": "Chrome/test"}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	base := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/browser/"
	service := newPromotionService(t, base+"old")
	updates, cancel := service.upstreamMgr.Subscribe()
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- service.startChromiumAndWait(t.Context(), "test") }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("still waiting for a log line despite a responsive new browser")
	}
	require.Zero(t, stale.Load())
	require.GreaterOrEqual(t, probes.Load(), int32(2))
	require.Equal(t, base+"new", service.upstreamMgr.Current())
	select {
	case u := <-updates:
		require.Equal(t, base+"new", u)
	default:
		t.Fatal("proxy subscribers missed the new browser")
	}
}
