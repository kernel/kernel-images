package crashsig

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type staticIdentity struct{}

func (staticIdentity) InstanceName() string { return "instance-1" }
func (staticIdentity) Metro() string        { return "metro-1" }

// logSink collects JSON log records.
type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *logSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *logSink) records(t *testing.T, msg string) []map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]map[string]any, 0)
	for _, line := range strings.Split(strings.TrimSpace(s.buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		if rec["msg"] == msg {
			out = append(out, rec)
		}
	}
	return out
}

func (s *logSink) raw() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func startWatcher(t *testing.T, dirs []string) *logSink {
	t.Helper()
	sink := &logSink{}
	w := NewWatcher(dirs, staticIdentity{}, slog.New(slog.NewJSONHandler(sink, nil)))
	w.pollEvery = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		assert.NoError(t, w.Run(ctx))
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return sink
}

// writeReport writes a dump the way crashpad does: complete in new/, then
// renamed into pending/.
func writeReport(t *testing.T, dir, id string, b []byte) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "new"), 0o700))
	tmp := filepath.Join(dir, "new", id+".dmp")
	require.NoError(t, os.WriteFile(tmp, b, 0o600))
	require.NoError(t, os.Rename(tmp, filepath.Join(dir, "pending", id+".dmp")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pending", id+".meta"), []byte("meta"), 0o600))
}

func waitFor(t *testing.T, sink *logSink, msg string, n int) []map[string]any {
	t.Helper()
	var recs []map[string]any
	require.Eventually(t, func() bool {
		recs = sink.records(t, msg)
		return len(recs) >= n
	}, 5*time.Second, 20*time.Millisecond, "waiting for %d %q records", n, msg)
	return recs
}

func TestWatcherLogsNewReportsOnly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "pending"), 0o700))
	writeReport(t, dir, "before-start", fixture(t, "gpu-segv"))

	sink := startWatcher(t, []string{filepath.Join(t.TempDir(), "missing"), dir})
	time.Sleep(100 * time.Millisecond)
	writeReport(t, dir, "renderer-1", fixture(t, "renderer-segv"))

	rec := waitFor(t, sink, "browser crash signature", 1)[0]
	assert.Equal(t, "renderer-1", rec["report_id"])
	assert.Equal(t, "instance-1", rec["instance_name"])
	assert.Equal(t, "metro-1", rec["metro"])
	assert.Equal(t, "renderer", rec["process_type"])
	assert.EqualValues(t, 11, rec["signal"])
	assert.Equal(t, true, rec["null_deref"])
	assert.Equal(t, chromiumBuildID, rec["build_id"])
	assert.True(t, strings.HasPrefix(rec["frames"].(string), "chromium+0x87c22c0 chromium+0x87bfdbf"))

	time.Sleep(3 * settle)
	assert.Len(t, sink.records(t, "browser crash signature"), 1, "the report present at startup is not logged")
	assert.NotContains(t, sink.raw(), fixtureHost, "the site the page was on is not logged")
	assert.NotContains(t, sink.raw(), "http://", "no URL is logged")
	assert.NotContains(t, sink.raw(), "--", "no command-line switch is logged")
}

func TestWatcherWaitsForPartialWrites(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "pending"), 0o700))
	sink := startWatcher(t, []string{dir})
	time.Sleep(100 * time.Millisecond)

	b := fixture(t, "browser-trap")
	path := filepath.Join(dir, "pending", "partial.dmp")
	f, err := os.Create(path)
	require.NoError(t, err)
	_, err = f.Write(b[:len(b)/3])
	require.NoError(t, err)
	time.Sleep(settle / 2)
	_, err = f.Write(b[len(b)/3:])
	require.NoError(t, err)
	require.NoError(t, f.Close())

	rec := waitFor(t, sink, "browser crash signature", 1)[0]
	assert.Equal(t, "browser", rec["process_type"])
	assert.Empty(t, sink.records(t, "crash signatures: unreadable crash report"))
}

func TestWatcherFindsDirectoryCreatedLater(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sink := startWatcher(t, []string{dir})
	time.Sleep(100 * time.Millisecond)

	// Chromium creates the database on its first launch, after the API.
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "pending"), 0o700))
	writeReport(t, dir, "first", fixture(t, "renderer-segv"))
	waitFor(t, sink, "browser crash signature", 1)

	writeReport(t, dir, "second", fixture(t, "gpu-segv"))
	recs := waitFor(t, sink, "browser crash signature", 2)
	assert.Equal(t, "gpu-process", recs[1]["process_type"])
}

func TestWatcherReportsUnreadableDumpOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "pending"), 0o700))
	sink := startWatcher(t, []string{dir})
	time.Sleep(100 * time.Millisecond)

	writeReport(t, dir, "garbage", []byte("not a minidump"))
	recs := waitFor(t, sink, "crash signatures: unreadable crash report", 1)
	assert.Equal(t, "garbage", recs[0]["report_id"])
	time.Sleep(4 * settle)
	assert.Len(t, sink.records(t, "crash signatures: unreadable crash report"), 1)
	assert.Empty(t, sink.records(t, "browser crash signature"))
}

func TestHandleCapsLoggedSignatures(t *testing.T) {
	t.Parallel()
	sink := &logSink{}
	w := NewWatcher(nil, nil, slog.New(slog.NewJSONHandler(sink, nil)))
	b := fixture(t, "renderer-segv")
	w.readFile = func(string) ([]byte, error) { return b, nil }
	for i := range maxLogged + 5 {
		require.True(t, w.handle(filepath.Join("pending", "r"+strings.Repeat("x", i)+".dmp"), true))
	}
	require.True(t, w.handle(filepath.Join("pending", "r.dmp"), true), "a repeated report is done")
	assert.Len(t, sink.records(t, "browser crash signature"), maxLogged)
	assert.Len(t, sink.records(t, "crash signatures: limit reached, not logging more"), 1)
}

func TestReadReportSkipsOversizedDumps(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "big.dmp")
	require.NoError(t, os.WriteFile(path, make([]byte, MaxReportBytes+1), 0o600))
	_, err := readReport(path)
	require.ErrorIs(t, err, errTooLarge)
}

func BenchmarkParse(b *testing.B) {
	dump := fixture(b, "browser-trap")
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Parse(dump); err != nil {
			b.Fatal(err)
		}
	}
}

func TestWatcherWatchesEveryExistingDirectory(t *testing.T) {
	t.Parallel()
	first, second := t.TempDir(), t.TempDir()
	for _, dir := range []string{first, second} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "pending"), 0o700))
	}
	sink := startWatcher(t, []string{first, second})
	waitFor(t, sink, "crash signatures: watching crash reports", 2)

	writeReport(t, second, "in-second", fixture(t, "renderer-segv"))
	rec := waitFor(t, sink, "browser crash signature", 1)[0]
	assert.Equal(t, "in-second", rec["report_id"])
}

func TestWatcherRewatchesRecreatedDirectory(t *testing.T) {
	t.Parallel()
	first, second := t.TempDir(), t.TempDir()
	for _, dir := range []string{first, second} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "pending"), 0o700))
	}
	sink := startWatcher(t, []string{first, second})
	waitFor(t, sink, "crash signatures: watching crash reports", 2)

	require.NoError(t, os.RemoveAll(filepath.Join(second, "pending")))
	time.Sleep(100 * time.Millisecond)
	require.NoError(t, os.MkdirAll(filepath.Join(second, "pending"), 0o700))
	waitFor(t, sink, "crash signatures: watching crash reports", 3)

	writeReport(t, second, "after-recreate", fixture(t, "gpu-segv"))
	rec := waitFor(t, sink, "browser crash signature", 1)[0]
	assert.Equal(t, "after-recreate", rec["report_id"])
}

// A renderer crash records the site its page was on. Whether the dump parses
// or not, that site never reaches the log.
func TestWatcherNeverLogsTheSite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "pending"), 0o700))
	sink := startWatcher(t, []string{dir})
	time.Sleep(100 * time.Millisecond)

	dump := fixture(t, "renderer-segv")
	writeReport(t, dir, "parsed", dump)
	writeReport(t, dir, "truncated", dump[:len(dump)/2])
	waitFor(t, sink, "browser crash signature", 1)
	waitFor(t, sink, "crash signatures: unreadable crash report", 1)

	assert.NotContains(t, sink.raw(), fixtureHost)
	assert.NotContains(t, sink.raw(), "origin")
}
