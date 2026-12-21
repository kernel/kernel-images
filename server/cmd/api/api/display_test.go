package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kernel/kernel-images/server/lib/cdpclient"
	"github.com/kernel/kernel-images/server/lib/logger"
	"github.com/kernel/kernel-images/server/lib/nekoclient"
	oapi "github.com/kernel/kernel-images/server/lib/oapi"
	"github.com/kernel/kernel-images/server/lib/recorder"
	"github.com/kernel/kernel-images/server/lib/scaletozero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testMockFFmpegBin = filepath.Join("..", "..", "..", "lib", "recorder", "testdata", "mock_ffmpeg.sh")

func testFFmpegFactory(t *testing.T, tempDir string) recorder.FFmpegRecorderFactory {
	t.Helper()
	fr := 5
	disp := 0
	size := 1
	config := recorder.FFmpegRecordingParams{
		FrameRate:   &fr,
		DisplayNum:  &disp,
		MaxSizeInMB: &size,
		OutputDir:   &tempDir,
	}
	return recorder.NewFFmpegRecorderFactory(testMockFFmpegBin, config, scaletozero.NewNoopController())
}

func newTestServiceWithFactory(t *testing.T, mgr recorder.RecordManager, factory recorder.FFmpegRecorderFactory) *ApiService {
	t.Helper()
	ts, es := newTelemetrySession(t)
	svc, err := New(mgr, factory, newTestUpstreamManager(), scaletozero.NewNoopController(), newMockNekoClient(t), ts, es, 0, nil, nil, testEgressPolicy(t), testWebAuthn(t), nil, ProcessOutputConfig{})
	require.NoError(t, err)
	return svc
}

func TestStopActiveRecordings(t *testing.T) {
	t.Run("stops recording but keeps it registered", func(t *testing.T) {
		ctx := context.Background()
		tempDir := t.TempDir()
		factory := testFFmpegFactory(t, tempDir)
		mgr := recorder.NewFFmpegManager()
		svc := newTestServiceWithFactory(t, mgr, factory)

		rec, err := factory("test-rec", recorder.FFmpegRecordingParams{})
		require.NoError(t, err)
		require.NoError(t, mgr.RegisterRecorder(ctx, rec))
		require.NoError(t, rec.Start(ctx))
		time.Sleep(50 * time.Millisecond)
		require.True(t, rec.IsRecording(ctx))

		stopped, err := svc.stopActiveRecordings(ctx)
		require.NoError(t, err)
		require.Len(t, stopped, 1)
		assert.Equal(t, "test-rec", stopped[0].id)
		assert.NotNil(t, stopped[0].params.FrameRate)
		require.NotNil(t, stopped[0].metadata, "metadata should be captured")
		assert.False(t, stopped[0].metadata.StartTime.IsZero(), "start time should be set")

		oldRec, exists := mgr.GetRecorder("test-rec")
		assert.True(t, exists, "old recorder should remain registered")
		assert.False(t, oldRec.IsRecording(ctx), "old recorder should be stopped")
	})

	t.Run("stops multiple active recordings", func(t *testing.T) {
		ctx := context.Background()
		tempDir := t.TempDir()
		factory := testFFmpegFactory(t, tempDir)
		mgr := recorder.NewFFmpegManager()
		svc := newTestServiceWithFactory(t, mgr, factory)

		ids := []string{"rec-a", "rec-b"}
		for _, id := range ids {
			rec, err := factory(id, recorder.FFmpegRecordingParams{})
			require.NoError(t, err)
			require.NoError(t, mgr.RegisterRecorder(ctx, rec))
			require.NoError(t, rec.Start(ctx))
		}
		time.Sleep(50 * time.Millisecond)

		stopped, err := svc.stopActiveRecordings(ctx)
		require.NoError(t, err)
		assert.Len(t, stopped, 2)

		for _, id := range ids {
			oldRec, exists := mgr.GetRecorder(id)
			assert.True(t, exists, "recorder %s should remain registered", id)
			assert.False(t, oldRec.IsRecording(ctx), "recorder %s should be stopped", id)
		}
	})

	t.Run("skips non-recording recorders", func(t *testing.T) {
		ctx := context.Background()
		tempDir := t.TempDir()
		factory := testFFmpegFactory(t, tempDir)
		mgr := recorder.NewFFmpegManager()
		svc := newTestServiceWithFactory(t, mgr, factory)

		mock := &mockRecorder{id: "idle-rec", isRecordingFlag: false}
		require.NoError(t, mgr.RegisterRecorder(ctx, mock))

		stopped, err := svc.stopActiveRecordings(ctx)
		require.NoError(t, err)
		assert.Empty(t, stopped)

		_, exists := mgr.GetRecorder("idle-rec")
		assert.True(t, exists, "non-recording recorder should remain registered")
	})

	t.Run("returns empty when no recorders exist", func(t *testing.T) {
		ctx := context.Background()
		tempDir := t.TempDir()
		factory := testFFmpegFactory(t, tempDir)
		mgr := recorder.NewFFmpegManager()
		svc := newTestServiceWithFactory(t, mgr, factory)

		stopped, err := svc.stopActiveRecordings(ctx)
		require.NoError(t, err)
		assert.Empty(t, stopped)
	})
}

func TestStartNewRecordingSegments(t *testing.T) {
	t.Run("creates new segment with suffixed ID", func(t *testing.T) {
		ctx := context.Background()
		tempDir := t.TempDir()
		factory := testFFmpegFactory(t, tempDir)
		mgr := recorder.NewFFmpegManager()
		svc := newTestServiceWithFactory(t, mgr, factory)

		fr := 5
		disp := 0
		size := 1
		info := stoppedRecordingInfo{
			id: "test-rec",
			params: recorder.FFmpegRecordingParams{
				FrameRate:   &fr,
				DisplayNum:  &disp,
				MaxSizeInMB: &size,
				OutputDir:   &tempDir,
			},
		}

		svc.startNewRecordingSegments(ctx, []stoppedRecordingInfo{info})

		// The new recorder should have a suffixed ID, not the original
		_, existsOld := mgr.GetRecorder("test-rec")
		assert.False(t, existsOld, "original ID should not be re-registered")

		// Find the new segment by iterating active recorders
		var newRec recorder.Recorder
		for _, r := range mgr.ListActiveRecorders(ctx) {
			if r.IsRecording(ctx) {
				newRec = r
				break
			}
		}
		require.NotNil(t, newRec, "a new recording segment should be active")
		assert.Contains(t, newRec.ID(), "test-rec-", "new ID should be prefixed with the original ID")
		assert.True(t, newRec.IsRecording(ctx))

		_ = newRec.Stop(ctx)
	})

	t.Run("starts segment even when no old recorder exists in manager", func(t *testing.T) {
		ctx := context.Background()
		tempDir := t.TempDir()
		factory := testFFmpegFactory(t, tempDir)
		mgr := recorder.NewFFmpegManager()
		svc := newTestServiceWithFactory(t, mgr, factory)

		fr := 5
		disp := 0
		size := 1
		info := stoppedRecordingInfo{
			id: "fresh-rec",
			params: recorder.FFmpegRecordingParams{
				FrameRate:   &fr,
				DisplayNum:  &disp,
				MaxSizeInMB: &size,
				OutputDir:   &tempDir,
			},
		}

		svc.startNewRecordingSegments(ctx, []stoppedRecordingInfo{info})

		var newRec recorder.Recorder
		for _, r := range mgr.ListActiveRecorders(ctx) {
			if r.IsRecording(ctx) {
				newRec = r
				break
			}
		}
		require.NotNil(t, newRec, "new segment should be active")
		assert.Contains(t, newRec.ID(), "fresh-rec-")

		_ = newRec.Stop(ctx)
	})
}

func TestStopAndStartNewSegment_RoundTrip(t *testing.T) {
	ctx := context.Background()
	tempDir := t.TempDir()
	factory := testFFmpegFactory(t, tempDir)
	mgr := recorder.NewFFmpegManager()
	svc := newTestServiceWithFactory(t, mgr, factory)

	// Start a recording
	rec, err := factory("round-trip", recorder.FFmpegRecordingParams{})
	require.NoError(t, err)
	require.NoError(t, mgr.RegisterRecorder(ctx, rec))
	require.NoError(t, rec.Start(ctx))
	time.Sleep(50 * time.Millisecond)
	require.True(t, rec.IsRecording(ctx))

	// Stop active recordings (simulating resize)
	stopped, err := svc.stopActiveRecordings(ctx)
	require.NoError(t, err)
	require.Len(t, stopped, 1)
	assert.Equal(t, "round-trip", stopped[0].id)

	// Old recorder should still be registered but stopped
	oldRec, exists := mgr.GetRecorder("round-trip")
	require.True(t, exists, "old recorder should remain registered")
	assert.False(t, oldRec.IsRecording(ctx), "old recorder should be stopped")

	// Start new segments
	svc.startNewRecordingSegments(ctx, stopped)

	// Old recorder should still be there
	oldRec2, exists := mgr.GetRecorder("round-trip")
	require.True(t, exists, "old recorder should still be registered after new segment starts")
	assert.False(t, oldRec2.IsRecording(ctx))

	// New recorder should be active with a different ID
	var newRec recorder.Recorder
	for _, r := range mgr.ListActiveRecorders(ctx) {
		if r.ID() != "round-trip" && r.IsRecording(ctx) {
			newRec = r
			break
		}
	}
	require.NotNil(t, newRec, "new segment recorder should exist")
	assert.Contains(t, newRec.ID(), "round-trip-", "new ID should be suffixed")
	assert.True(t, newRec.IsRecording(ctx))

	_ = newRec.Stop(ctx)
}

func TestContentsSizeRefused(t *testing.T) {
	cdpErr := &cdpclient.Error{Code: -32000, Message: "Restore window to normal state before setting content size"}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "success", err: nil, want: false},
		{name: "fullscreen", err: cdpclient.ErrWindowFullscreen, want: true},
		{name: "cdp error", err: fmt.Errorf("Browser.setContentsSize: %w", cdpErr), want: true},
		{name: "no page target", err: errors.New("no page target found"), want: false},
		{name: "context", err: fmt.Errorf("read: %w", context.DeadlineExceeded), want: false},
		{name: "connection", err: fmt.Errorf("read: %w", cdpclient.ErrOutcomeUnknown), want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, contentsSizeRefused(tc.err))
		})
	}
}

func TestResolveDisplayParams(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	rrPtr := func(v int) *oapi.PatchDisplayRequestRefreshRate {
		x := oapi.PatchDisplayRequestRefreshRate(v)
		return &x
	}

	cases := []struct {
		name                 string
		body                 *oapi.PatchDisplayJSONRequestBody
		curW, curH, curRR    int
		wantW, wantH, wantRR int
		wantChanged          bool
	}{
		{
			name: "matching dims, no refresh rate",
			body: &oapi.PatchDisplayJSONRequestBody{Width: intPtr(1920), Height: intPtr(1080)},
			curW: 1920, curH: 1080, curRR: 25,
			wantW: 1920, wantH: 1080, wantRR: 25,
			wantChanged: false,
		},
		{
			name: "matching dims and matching refresh rate",
			body: &oapi.PatchDisplayJSONRequestBody{Width: intPtr(1920), Height: intPtr(1080), RefreshRate: rrPtr(60)},
			curW: 1920, curH: 1080, curRR: 60,
			wantW: 1920, wantH: 1080, wantRR: 60,
			wantChanged: false,
		},
		{
			name: "different width",
			body: &oapi.PatchDisplayJSONRequestBody{Width: intPtr(1280), Height: intPtr(1080)},
			curW: 1920, curH: 1080, curRR: 25,
			wantW: 1280, wantH: 1080, wantRR: 25,
			wantChanged: true,
		},
		{
			name: "different refresh rate, matching dims",
			body: &oapi.PatchDisplayJSONRequestBody{Width: intPtr(1920), Height: intPtr(1080), RefreshRate: rrPtr(60)},
			curW: 1920, curH: 1080, curRR: 25,
			wantW: 1920, wantH: 1080, wantRR: 60,
			wantChanged: true,
		},
		{
			name: "only width supplied, matches current",
			body: &oapi.PatchDisplayJSONRequestBody{Width: intPtr(1920)},
			curW: 1920, curH: 1080, curRR: 25,
			wantW: 1920, wantH: 1080, wantRR: 25,
			wantChanged: false,
		},
		{
			name: "nil body",
			body: nil,
			curW: 1920, curH: 1080, curRR: 25,
			wantW: 1920, wantH: 1080, wantRR: 25,
			wantChanged: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, h, rr, changed := resolveDisplayParams(tc.body, tc.curW, tc.curH, tc.curRR)
			assert.Equal(t, tc.wantW, w)
			assert.Equal(t, tc.wantH, h)
			assert.Equal(t, tc.wantRR, rr)
			assert.Equal(t, tc.wantChanged, changed)
		})
	}
}

func TestChromiumRestartForDisplayChange(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }

	cases := []struct {
		name                  string
		fromW, fromH, fromRR  int
		toW, toH, toRR        int
		restartChromium       *bool
		wantRestart, wantSkip bool
	}{
		{name: "rate up at same size", fromW: 1920, fromH: 1080, fromRR: 25, toW: 1920, toH: 1080, toRR: 60, wantRestart: true},
		{name: "rate down at same size", fromW: 1920, fromH: 1080, fromRR: 60, toW: 1920, toH: 1080, toRR: 25, wantRestart: true},
		{name: "rate change with restart_chromium=true", fromW: 1920, fromH: 1080, fromRR: 25, toW: 1920, toH: 1080, toRR: 60, restartChromium: boolPtr(true), wantRestart: true},
		{name: "rate change with restart_chromium=false", fromW: 1920, fromH: 1080, fromRR: 25, toW: 1920, toH: 1080, toRR: 60, restartChromium: boolPtr(false), wantSkip: true},
		{name: "size only", fromW: 1920, fromH: 1080, fromRR: 25, toW: 1280, toH: 800, toRR: 25},
		{name: "size only with restart_chromium=true", fromW: 1920, fromH: 1080, fromRR: 25, toW: 1280, toH: 800, toRR: 25, restartChromium: boolPtr(true)},
		{name: "size and rate", fromW: 1920, fromH: 1080, fromRR: 25, toW: 1280, toH: 800, toRR: 60},
		{name: "no change", fromW: 1920, fromH: 1080, fromRR: 25, toW: 1920, toH: 1080, toRR: 25},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			restart, skipped := chromiumRestartForDisplayChange(tc.fromW, tc.fromH, tc.fromRR, tc.toW, tc.toH, tc.toRR, tc.restartChromium)
			assert.Equal(t, tc.wantRestart, restart)
			assert.Equal(t, tc.wantSkip, skipped)
		})
	}
}

func TestHeadlessRefreshRateSticky(t *testing.T) {
	t.Run("setViewportOverride records sticky rate", func(t *testing.T) {
		svc := &ApiService{}
		svc.setViewportOverride(1280, 720, 25)
		assert.Equal(t, 25, svc.lastHeadlessRefreshRate)
	})

	t.Run("clearViewportOverride preserves sticky rate", func(t *testing.T) {
		svc := &ApiService{}
		svc.setViewportOverride(1280, 720, 25)
		svc.clearViewportOverride()
		assert.Nil(t, svc.viewportOverride)
		assert.Equal(t, 25, svc.lastHeadlessRefreshRate)
	})

	t.Run("recordHeadlessRefreshRate ignores zero", func(t *testing.T) {
		svc := &ApiService{lastHeadlessRefreshRate: 30}
		svc.recordHeadlessRefreshRate(0)
		assert.Equal(t, 30, svc.lastHeadlessRefreshRate)
	})

	t.Run("recordHeadlessRefreshRate updates sticky rate", func(t *testing.T) {
		svc := &ApiService{lastHeadlessRefreshRate: 30}
		svc.recordHeadlessRefreshRate(75)
		assert.Equal(t, 75, svc.lastHeadlessRefreshRate)
	})
}

func TestProbeDisplayMode(t *testing.T) {
	t.Run("detects xvfb when config exists", func(t *testing.T) {
		svc := &ApiService{}
		dir := t.TempDir()
		confPath := filepath.Join(dir, "xvfb.conf")
		require.NoError(t, os.WriteFile(confPath, []byte("[program:xvfb]\n"), 0644))

		origPath := xvfbSupervisorConf
		xvfbSupervisorConf = confPath
		t.Cleanup(func() { xvfbSupervisorConf = origPath })

		result := svc.probeDisplayMode(context.Background())
		assert.Equal(t, "xvfb", result)
	})

	t.Run("detects xorg when config missing", func(t *testing.T) {
		svc := &ApiService{}
		origPath := xvfbSupervisorConf
		xvfbSupervisorConf = "/nonexistent/path/xvfb.conf"
		t.Cleanup(func() { xvfbSupervisorConf = origPath })

		result := svc.probeDisplayMode(context.Background())
		assert.Equal(t, "xorg", result)
	})
}

func BenchmarkProbeDisplayMode(b *testing.B) {
	svc := &ApiService{}
	ctx := logger.AddToContext(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)))

	b.Run("file_exists", func(b *testing.B) {
		dir := b.TempDir()
		confPath := filepath.Join(dir, "xvfb.conf")
		if err := os.WriteFile(confPath, []byte("[program:xvfb]\n"), 0644); err != nil {
			b.Fatal(err)
		}
		origPath := xvfbSupervisorConf
		xvfbSupervisorConf = confPath
		b.Cleanup(func() { xvfbSupervisorConf = origPath })

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			svc.probeDisplayMode(ctx)
		}
	})

	b.Run("file_missing", func(b *testing.B) {
		origPath := xvfbSupervisorConf
		xvfbSupervisorConf = "/nonexistent/path/xvfb.conf"
		b.Cleanup(func() { xvfbSupervisorConf = origPath })

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			svc.probeDisplayMode(ctx)
		}
	})
}

func TestAdjustParamsForRemainingBudget(t *testing.T) {
	log := slog.Default()

	t.Run("reduces MaxDurationInSeconds by elapsed time", func(t *testing.T) {
		maxDur := 60
		fr := 5
		disp := 0
		size := 500
		dir := t.TempDir()

		info := stoppedRecordingInfo{
			id: "dur-test",
			params: recorder.FFmpegRecordingParams{
				FrameRate:            &fr,
				DisplayNum:           &disp,
				MaxSizeInMB:          &size,
				MaxDurationInSeconds: &maxDur,
				OutputDir:            &dir,
			},
			metadata: &recorder.RecordingMetadata{
				StartTime: time.Now().Add(-25 * time.Second),
				EndTime:   time.Now(),
			},
		}

		adjusted := adjustParamsForRemainingBudget(log, info)
		require.NotNil(t, adjusted.MaxDurationInSeconds)
		assert.InDelta(t, 35, *adjusted.MaxDurationInSeconds, 2, "remaining duration should be ~35s")
		assert.Equal(t, 60, maxDur, "original param should not be mutated")
	})

	t.Run("clamps remaining duration to 1 when budget exhausted", func(t *testing.T) {
		maxDur := 10
		fr := 5
		disp := 0
		size := 500
		dir := t.TempDir()

		info := stoppedRecordingInfo{
			id: "exhausted-dur",
			params: recorder.FFmpegRecordingParams{
				FrameRate:            &fr,
				DisplayNum:           &disp,
				MaxSizeInMB:          &size,
				MaxDurationInSeconds: &maxDur,
				OutputDir:            &dir,
			},
			metadata: &recorder.RecordingMetadata{
				StartTime: time.Now().Add(-30 * time.Second),
				EndTime:   time.Now(),
			},
		}

		adjusted := adjustParamsForRemainingBudget(log, info)
		require.NotNil(t, adjusted.MaxDurationInSeconds)
		assert.Equal(t, 1, *adjusted.MaxDurationInSeconds)
	})

	t.Run("reduces MaxSizeInMB by consumed file size", func(t *testing.T) {
		maxSize := 10
		fr := 5
		disp := 0
		dir := t.TempDir()

		segmentFile := filepath.Join(dir, "size-test.mp4")
		data := make([]byte, 3*1024*1024) // 3 MB
		require.NoError(t, os.WriteFile(segmentFile, data, 0644))

		info := stoppedRecordingInfo{
			id: "size-test",
			params: recorder.FFmpegRecordingParams{
				FrameRate:   &fr,
				DisplayNum:  &disp,
				MaxSizeInMB: &maxSize,
				OutputDir:   &dir,
			},
			metadata: &recorder.RecordingMetadata{},
		}

		adjusted := adjustParamsForRemainingBudget(log, info)
		require.NotNil(t, adjusted.MaxSizeInMB)
		assert.Equal(t, 7, *adjusted.MaxSizeInMB)
		assert.Equal(t, 10, maxSize, "original param should not be mutated")
	})

	t.Run("clamps remaining size to 1 when budget exhausted", func(t *testing.T) {
		maxSize := 2
		fr := 5
		disp := 0
		dir := t.TempDir()

		segmentFile := filepath.Join(dir, "big-test.mp4")
		data := make([]byte, 5*1024*1024) // 5 MB > 2 MB limit
		require.NoError(t, os.WriteFile(segmentFile, data, 0644))

		info := stoppedRecordingInfo{
			id: "big-test",
			params: recorder.FFmpegRecordingParams{
				FrameRate:   &fr,
				DisplayNum:  &disp,
				MaxSizeInMB: &maxSize,
				OutputDir:   &dir,
			},
			metadata: &recorder.RecordingMetadata{},
		}

		adjusted := adjustParamsForRemainingBudget(log, info)
		require.NotNil(t, adjusted.MaxSizeInMB)
		assert.Equal(t, 1, *adjusted.MaxSizeInMB)
	})

	t.Run("rounds up fractional MB when computing consumed size", func(t *testing.T) {
		maxSize := 10
		fr := 5
		disp := 0
		dir := t.TempDir()

		segmentFile := filepath.Join(dir, "frac-test.mp4")
		data := make([]byte, 3*1024*1024+512*1024) // 3.5 MB → rounds up to 4 MB consumed
		require.NoError(t, os.WriteFile(segmentFile, data, 0644))

		info := stoppedRecordingInfo{
			id: "frac-test",
			params: recorder.FFmpegRecordingParams{
				FrameRate:   &fr,
				DisplayNum:  &disp,
				MaxSizeInMB: &maxSize,
				OutputDir:   &dir,
			},
			metadata: &recorder.RecordingMetadata{},
		}

		adjusted := adjustParamsForRemainingBudget(log, info)
		require.NotNil(t, adjusted.MaxSizeInMB)
		assert.Equal(t, 6, *adjusted.MaxSizeInMB) // 10 - 4 = 6
	})

	t.Run("no adjustment when limits are nil", func(t *testing.T) {
		fr := 5
		disp := 0
		size := 500
		dir := t.TempDir()

		info := stoppedRecordingInfo{
			id: "no-limits",
			params: recorder.FFmpegRecordingParams{
				FrameRate:   &fr,
				DisplayNum:  &disp,
				MaxSizeInMB: &size,
				OutputDir:   &dir,
			},
			metadata: &recorder.RecordingMetadata{
				StartTime: time.Now().Add(-10 * time.Second),
				EndTime:   time.Now(),
			},
		}

		adjusted := adjustParamsForRemainingBudget(log, info)
		assert.Nil(t, adjusted.MaxDurationInSeconds, "should remain nil when not set")
	})
}

func TestChromiumRunPatchDisplayDoesNotRelockChromiumConfig(t *testing.T) {
	s := &ApiService{}
	s.chromiumConfigMu.Lock()
	defer s.chromiumConfigMu.Unlock()

	done := make(chan oapi.ChromiumConfigureResponseObject, 1)
	go func() {
		done <- chromiumRunPatchDisplay(context.Background(), s, nil)
	}()

	select {
	case response := <-done:
		require.IsType(t, oapi.ChromiumConfigure400JSONResponse{}, response)
	case <-time.After(time.Second):
		t.Fatal("chromiumRunPatchDisplay tried to reacquire chromiumConfigMu")
	}
}

// newRejectingNekoDisplay points the service at a headful display whose Neko
// answers every screen change with screenStatus, and whose xrandr reports
// 1920x1080 at 25 Hz.
func newRejectingNekoDisplay(t *testing.T, screenStatus int) *ApiService {
	t.Helper()

	neko := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/login":
			_, _ = w.Write([]byte(`{"token":"t"}`))
		case "/api/room/screen":
			w.WriteHeader(screenStatus)
			_, _ = w.Write([]byte(`{"code":422,"message":"cannot set screen size"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(neko.Close)

	binDir := t.TempDir()
	xrandr := "#!/bin/sh\necho '   1920x1080_25.00  25.00*'\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "xrandr"), []byte(xrandr), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ENABLE_WEBRTC", "true")

	origConf := xvfbSupervisorConf
	xvfbSupervisorConf = filepath.Join(t.TempDir(), "absent.conf")
	t.Cleanup(func() { xvfbSupervisorConf = origConf })

	client, err := nekoclient.NewAuthClient(neko.URL, "admin", "admin")
	require.NoError(t, err)
	svc := newTestServiceWithFactory(t, newMockRecordManager(), newMockFactory())
	svc.nekoAuthClient = client
	return svc
}

func TestPatchDisplayNekoRejection(t *testing.T) {
	width, height := 1008, 384
	rate := oapi.PatchDisplayRequestRefreshRate(60)
	requireIdle := false
	req := oapi.PatchDisplayRequestObject{Body: &oapi.PatchDisplayJSONRequestBody{Width: &width, Height: &height, RefreshRate: &rate, RequireIdle: &requireIdle}}

	t.Run("422 is a client error", func(t *testing.T) {
		svc := newRejectingNekoDisplay(t, http.StatusUnprocessableEntity)
		resp, err := svc.PatchDisplay(context.Background(), req)
		require.NoError(t, err)
		require.IsType(t, oapi.PatchDisplay400JSONResponse{}, resp)
		assert.Equal(t, "the display cannot be set to 1008x384 at 60 Hz", resp.(oapi.PatchDisplay400JSONResponse).Message)
	})

	t.Run("500 stays a server error", func(t *testing.T) {
		svc := newRejectingNekoDisplay(t, http.StatusInternalServerError)
		resp, err := svc.PatchDisplay(context.Background(), req)
		require.NoError(t, err)
		require.IsType(t, oapi.PatchDisplay500JSONResponse{}, resp)
	})
}

func TestChromiumDisplayApplyWhileStoppedNekoRejection(t *testing.T) {
	plan := &chromiumDisplayPlan{width: 1008, height: 384, refreshRate: 60}

	t.Run("422 is a client error", func(t *testing.T) {
		svc := newRejectingNekoDisplay(t, http.StatusUnprocessableEntity)
		resp := chromiumDisplayApplyWhileStopped(context.Background(), svc, plan)
		require.IsType(t, oapi.ChromiumConfigure400JSONResponse{}, resp)
		assert.Equal(t, "the display cannot be set to 1008x384 at 60 Hz", resp.(oapi.ChromiumConfigure400JSONResponse).Message)
	})

	t.Run("500 stays a server error", func(t *testing.T) {
		svc := newRejectingNekoDisplay(t, http.StatusInternalServerError)
		resp := chromiumDisplayApplyWhileStopped(context.Background(), svc, plan)
		require.IsType(t, oapi.ChromiumConfigure500JSONResponse{}, resp)
	})
}

func TestGetCurrentResolutionFromXrandr_UsesPureGoX11OnXvfb(t *testing.T) {
	origConf := xvfbSupervisorConf
	confPath := filepath.Join(t.TempDir(), "xvfb.conf")
	require.NoError(t, os.WriteFile(confPath, []byte("[program:xvfb]\n"), 0o644))
	xvfbSupervisorConf = confPath
	t.Cleanup(func() { xvfbSupervisorConf = origConf })

	t.Setenv("ENABLE_WEBRTC", "")
	t.Setenv("DISPLAY_NUM", "1")

	t.Run("uses x11.RootSize without invoking xrandr", func(t *testing.T) {
		binDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "xrandr"), []byte("#!/bin/sh\necho should-not-run >&2\nexit 1\n"), 0o755))
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		origRootSize := x11RootSize
		var gotDisplay string
		x11RootSize = func(_ context.Context, display string) (int, int, bool) {
			gotDisplay = display
			return 1280, 720, true
		}
		t.Cleanup(func() { x11RootSize = origRootSize })

		svc := &ApiService{}
		w, h, rr, rateFromSource, err := svc.getCurrentResolutionFromXrandr(context.Background())
		require.NoError(t, err)
		assert.Equal(t, ":1", gotDisplay)
		assert.Equal(t, 1280, w)
		assert.Equal(t, 720, h)
		assert.Equal(t, 60, rr)
		assert.False(t, rateFromSource)
	})

	t.Run("falls back to xrandr when x11.RootSize fails", func(t *testing.T) {
		binDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "xrandr"), []byte("#!/bin/sh\necho '   1440x900  0.00*'\n"), 0o755))
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		origRootSize := x11RootSize
		x11RootSize = func(context.Context, string) (int, int, bool) { return 0, 0, false }
		t.Cleanup(func() { x11RootSize = origRootSize })

		svc := &ApiService{}
		w, h, rr, rateFromSource, err := svc.getCurrentResolutionFromXrandr(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 1440, w)
		assert.Equal(t, 900, h)
		assert.Equal(t, 60, rr)
		assert.False(t, rateFromSource)
	})

	t.Run("returns error immediately for canceled context", func(t *testing.T) {
		origRootSize := x11RootSize
		x11RootSize = func(context.Context, string) (int, int, bool) {
			t.Fatal("x11RootSize should not be called on a canceled context")
			return 0, 0, false
		}
		t.Cleanup(func() { x11RootSize = origRootSize })

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		svc := &ApiService{}
		_, _, _, _, err := svc.getCurrentResolutionFromXrandr(ctx)
		require.ErrorIs(t, err, context.Canceled)
	})
}
