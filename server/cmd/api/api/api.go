package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kernel/kernel-images/server/lib/cdpmonitor"
	"github.com/kernel/kernel-images/server/lib/devtoolsproxy"
	"github.com/kernel/kernel-images/server/lib/egresspolicy"
	"github.com/kernel/kernel-images/server/lib/events"
	"github.com/kernel/kernel-images/server/lib/extensionfetch"
	"github.com/kernel/kernel-images/server/lib/logger"
	"github.com/kernel/kernel-images/server/lib/nekoclient"
	oapi "github.com/kernel/kernel-images/server/lib/oapi"
	"github.com/kernel/kernel-images/server/lib/policy"
	"github.com/kernel/kernel-images/server/lib/recorder"
	"github.com/kernel/kernel-images/server/lib/scaletozero"
	"github.com/kernel/kernel-images/server/lib/telemetry"
	"github.com/kernel/kernel-images/server/lib/webauthnhook"
	"github.com/kernel/kernel-images/server/lib/webmcpclient"
	"github.com/kernel/kernel-images/server/lib/x11"
)

type cdpMonitorController interface {
	Start(ctx context.Context) error
	Stop()
	IsRunning() bool
	SetTelemetry(bool) error
	NetworkSnapshot() cdpmonitor.NetworkSnapshot
}

var _ cdpMonitorController = (*cdpmonitor.Monitor)(nil)

// OTLPExporter controls the optional OTLP export sink. Nil when no export
// endpoint is provisioned on the VM. Implemented by *events.OTLPExportController.
type OTLPExporter interface {
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	Running() bool
}

var _ OTLPExporter = (*events.OTLPExportController)(nil)

// S2Storage controls the optional storage sink, which writes to the VM's S2
// stream through the metro-api relay. Implemented by *events.S2StorageController.
type S2Storage interface {
	Start(ctx context.Context, afterSeq uint64) error
	Stop(ctx context.Context) error
	Running() bool
	EverStarted() bool
}

var _ S2Storage = (*events.S2StorageController)(nil)

type webMCPClient interface {
	Tools(ctx context.Context) ([]webmcpclient.Tool, error)
	CustomTool(ctx context.Context, toolRef string) (id, targetID string, err error)
	Invoke(ctx context.Context, toolRef string, input map[string]any) (webmcpclient.InvocationResult, error)
	Close() error
}

type ApiService struct {
	// defaultRecorderID is used whenever the caller doesn't specify an explicit ID.
	defaultRecorderID string

	recordManager recorder.RecordManager
	factory       recorder.FFmpegRecorderFactory
	// Filesystem watch management
	watchMu sync.RWMutex
	watches map[string]*fsWatch

	// Process management
	procMu        sync.RWMutex
	procs         map[string]*processHandle
	processOutput *processOutputBudget

	// Neko authenticated client
	nekoAuthClient *nekoclient.AuthClient

	// DevTools upstream manager (Chromium supervisord log tailer)
	upstreamMgr *devtoolsproxy.UpstreamManager
	stz         scaletozero.PinnedController

	// chromiumConfigMu serializes configuration changes that may restart Chromium
	// or mutate its runtime flags and policies.
	chromiumConfigMu sync.Mutex

	// profileStageSemOnce lazily initializes the 1-slot profile staging
	// semaphore so concurrent ChromiumConfigure calls never expand multiple
	// profiles onto disk at once, while still letting waiters abort on ctx.Done.
	// Always acquired before chromiumConfigMu when both are held.
	profileStageSemOnce sync.Once
	profileStageSem     chan struct{}

	// profileCleanupMu guards profileCleanupClosed and serializes WaitGroup.Add
	// calls against Shutdown so Add and Wait can never race.
	profileCleanupMu     sync.Mutex
	profileCleanupClosed bool
	profileCleanupWg     sync.WaitGroup

	browserLocationMu        sync.Mutex
	browserLocationApplyMu   sync.Mutex
	browserLocationReconcile func(context.Context, oapi.BrowserLocationBundle)
	browserLocation          struct {
		paused        bool // managed stop/start; accept requests but defer live reconciliation
		accepted      *oapi.BrowserLocationBundle
		applied       *oapi.BrowserLocationBundle
		components    oapi.BrowserLocationComponents
		lastError     string
		rejected      bool // invalid parameters after native generation recovery
		cancel        context.CancelFunc
		notify        chan struct{}
		acceptedCount atomic.Uint64
		appliedCount  atomic.Uint64
		retries       atomic.Uint64
		stale         atomic.Uint64
		conflicts     atomic.Uint64
		failures      atomic.Uint64
		convergenceMs atomic.Uint64
		lastAttempt   time.Time

		// chromiumGeneration is the generation Chromium holds accepted under.
		chromiumGeneration uint64
		// probedUpstream is the Chromium process supported describes.
		probedUpstream string
		supported      bool
		// upstream is the Chromium process the accepted location was last
		// applied to.
		upstream string
	}

	// inputMu serializes input-related operations (mouse, keyboard, screenshot)
	inputMu sync.Mutex

	// playwrightExecutors runs Playwright calls, each executor (including the
	// default one) in its own daemon process.
	playwrightExecutors *playwrightExecutorManager

	browserRepl *browserReplManager

	webmcp webMCPClient

	// policy management
	policy *policy.Policy

	// viewportOverride stores the last viewport dimensions set via CDP so
	// that getCurrentResolution can return consistent values even while
	// Xvfb is restarting in the background. lastHeadlessRefreshRate
	// persists across override clears because Xvfb does not surface the
	// refresh rate via xrandr — without it, repeat requests at the same
	// non-default rate would not be detected as no-ops.
	viewportMu              sync.RWMutex
	viewportOverride        *[3]int // [width, height, refreshRate] or nil
	lastHeadlessRefreshRate int

	// cachedDisplayMode caches the result of detectDisplayMode since the
	// display server type (xorg vs xvfb) does not change at runtime.
	displayModeOnce sync.Once
	displayModeVal  string

	// xvfbResizeMu serializes background Xvfb restarts to prevent races
	// when multiple CDP fast-path resizes fire in quick succession.
	xvfbResizeMu sync.Mutex

	// Telemetry event pipeline and CDP monitor.
	eventStream      *events.EventStream
	telemetrySession *telemetry.TelemetrySession
	cdpMonitor       cdpMonitorController
	otlpExport       OTLPExporter
	s2Storage        S2Storage
	monitorMu        sync.Mutex
	// exportMu serializes OTLP export reconciliation independently of monitorMu,
	// so a toggle-off drain (bounded by otlpStopTimeout) never blocks concurrent
	// telemetry reads/writes on monitorMu.
	exportMu sync.Mutex
	// storageMu serializes S2 storage reconciliation against telemetry commits.
	// Unlike exportMu it is also taken under monitorMu: PUT and PATCH hold it
	// from the storage-off check until the config is committed or rolled back,
	// so reconcileStorage only reads a settled config. reconcileStorage never
	// takes monitorMu, so the order is always monitorMu then storageMu.
	storageMu sync.Mutex

	// egressPolicy is what the control plane has told this VM about the
	// session's egress allowlist. Shared with the CDP proxy, which reads it to
	// decide whether to refuse a context that would set its own proxy.
	egressPolicy *egresspolicy.State

	// webauthnHook answers pages' WebAuthn calls over its own DevTools
	// connection; PUT /webauthn/hook turns it on and off.
	webauthnHook *webauthnhook.Hook

	// extensionFetcher downloads the extensions a configure request names
	// instead of carrying; nil fails such requests.
	extensionFetcher *extensionfetch.Fetcher

	// Desktop margin management and background repaint state (Xorg headful).
	openboxConfigPath        string
	applyOpenboxMarginsFn    func(ctx context.Context, display, configPath string, m x11.Margins, rootW, rootH int) (bool, error)
	convergeWindowWorkAreaFn func(ctx context.Context, prevWorkArea [4]int, wantX, wantY, wantW, wantH int, workAreaChanged, forceMaximize bool) error
	repaintBackgroundFn      func(display string) error
	convergedWorkArea        [4]int
	pendingWorkAreaSeed      bool
	pendingForceMaximize     bool
	pendingRefreshRestart    bool
	bgRepaintMu              sync.Mutex
	bgRepaintGen             atomic.Uint64
	bgRepaintFailed          atomic.Bool

	lifecycleCtx    context.Context
	lifecycleCancel context.CancelFunc
}

var _ oapi.StrictServerInterface = (*ApiService)(nil)

func New(
	recordManager recorder.RecordManager,
	factory recorder.FFmpegRecorderFactory,
	upstreamMgr *devtoolsproxy.UpstreamManager,
	stz scaletozero.PinnedController,
	nekoAuthClient *nekoclient.AuthClient,
	telemetrySession *telemetry.TelemetrySession,
	eventStream *events.EventStream,
	displayNum int,
	otlpExport OTLPExporter,
	s2Storage S2Storage,
	egressPolicy *egresspolicy.State,
	webauthnHook *webauthnhook.Hook,
	extensionFetcher *extensionfetch.Fetcher,
	processOutputConfig ProcessOutputConfig,
) (*ApiService, error) {
	switch {
	case recordManager == nil:
		return nil, fmt.Errorf("recordManager cannot be nil")
	case factory == nil:
		return nil, fmt.Errorf("factory cannot be nil")
	case upstreamMgr == nil:
		return nil, fmt.Errorf("upstreamMgr cannot be nil")
	case nekoAuthClient == nil:
		return nil, fmt.Errorf("nekoAuthClient cannot be nil")
	case telemetrySession == nil:
		return nil, fmt.Errorf("telemetrySession cannot be nil")
	case eventStream == nil:
		return nil, fmt.Errorf("eventStream cannot be nil")
	case egressPolicy == nil:
		return nil, fmt.Errorf("egressPolicy cannot be nil")
	case webauthnHook == nil:
		return nil, fmt.Errorf("webauthnHook cannot be nil")
	}

	outputBudget, err := newProcessOutputBudget(processOutputConfig)
	if err != nil {
		return nil, err
	}
	screenshotEnabled := func() bool { return telemetrySession.CategoryEnabled(events.Screenshot) }
	mon := cdpmonitor.New(upstreamMgr, telemetrySession.Publish, displayNum, slog.Default(), screenshotEnabled)
	_ = mon.SetTelemetry(false)
	ctx, cancel := context.WithCancel(context.Background())

	s := &ApiService{
		recordManager:     recordManager,
		factory:           factory,
		defaultRecorderID: "default",
		watches:           make(map[string]*fsWatch),
		procs:             make(map[string]*processHandle),
		processOutput:     outputBudget,
		upstreamMgr:       upstreamMgr,
		stz:               stz,
		nekoAuthClient:    nekoAuthClient,
		policy:            &policy.Policy{},
		eventStream:       eventStream,
		telemetrySession:  telemetrySession,
		cdpMonitor:        mon,
		otlpExport:        otlpExport,
		s2Storage:         s2Storage,
		egressPolicy:      egressPolicy,
		webauthnHook:      webauthnHook,
		extensionFetcher:  extensionFetcher,
		webmcp:            webmcpclient.NewManager(upstreamMgr),
		browserRepl:       newBrowserReplManager(),
		lifecycleCtx:      ctx,
		lifecycleCancel:   cancel,
	}
	s.playwrightExecutors = newPlaywrightExecutorManager(cdpPlaywrightExecutorTabs{withCDP: s.withCDPClient})
	s.initializeBrowserLocation()
	s.reapOrphanedProfileDirs()
	return s, nil
}

func (s *ApiService) StartRecording(ctx context.Context, req oapi.StartRecordingRequestObject) (oapi.StartRecordingResponseObject, error) {
	log := logger.FromContext(ctx)

	var params recorder.FFmpegRecordingParams
	if req.Body != nil {
		params.FrameRate = req.Body.Framerate
		params.MaxSizeInMB = req.Body.MaxFileSizeInMB
		params.MaxDurationInSeconds = req.Body.MaxDurationInSeconds
		params.RecordAudio = req.Body.RecordAudio
	}

	// Determine recorder ID (use default if none provided)
	recorderID := s.defaultRecorderID
	if req.Body != nil && req.Body.Id != nil && *req.Body.Id != "" {
		recorderID = *req.Body.Id
	}

	// Create, register, and start a new recorder
	rec, err := s.factory(recorderID, params)
	if err != nil {
		if errors.Is(err, recorder.ErrInvalidParams) {
			log.Warn("invalid recording parameters", "err", err, "recorder_id", recorderID)
			return oapi.StartRecording400JSONResponse{BadRequestErrorJSONResponse: oapi.BadRequestErrorJSONResponse{Message: err.Error()}}, nil
		}
		log.Error("failed to create recorder", "err", err, "recorder_id", recorderID)
		return oapi.StartRecording500JSONResponse{InternalErrorJSONResponse: oapi.InternalErrorJSONResponse{Message: "failed to create recording"}}, nil
	}
	if err := s.recordManager.RegisterRecorder(ctx, rec); err != nil {
		if rec, exists := s.recordManager.GetRecorder(recorderID); exists {
			if rec.IsRecording(ctx) {
				log.Error("attempted to start recording while one is already active", "recorder_id", recorderID)
				return oapi.StartRecording409JSONResponse{ConflictErrorJSONResponse: oapi.ConflictErrorJSONResponse{Message: "recording already in progress"}}, nil
			} else {
				log.Error("attempted to restart recording", "recorder_id", recorderID)
				return oapi.StartRecording400JSONResponse{BadRequestErrorJSONResponse: oapi.BadRequestErrorJSONResponse{Message: "recording already completed"}}, nil
			}
		}
		log.Error("failed to register recorder", "err", err, "recorder_id", recorderID)
		return oapi.StartRecording500JSONResponse{InternalErrorJSONResponse: oapi.InternalErrorJSONResponse{Message: "failed to register recording"}}, nil
	}

	if err := rec.Start(ctx); err != nil {
		log.Error("failed to start recording", "err", err, "recorder_id", recorderID)
		// ensure the recorder is deregistered
		defer s.recordManager.DeregisterRecorder(ctx, rec)
		return oapi.StartRecording500JSONResponse{InternalErrorJSONResponse: oapi.InternalErrorJSONResponse{Message: "failed to start recording"}}, nil
	}

	return oapi.StartRecording201Response{}, nil
}

func (s *ApiService) StopRecording(ctx context.Context, req oapi.StopRecordingRequestObject) (oapi.StopRecordingResponseObject, error) {
	log := logger.FromContext(ctx)

	// Determine recorder ID
	recorderID := s.defaultRecorderID
	if req.Body != nil && req.Body.Id != nil && *req.Body.Id != "" {
		recorderID = *req.Body.Id
	}

	rec, exists := s.recordManager.GetRecorder(recorderID)
	if !exists {
		log.Error("attempted to stop recording when none is active", "recorder_id", recorderID)
		return oapi.StopRecording400JSONResponse{BadRequestErrorJSONResponse: oapi.BadRequestErrorJSONResponse{Message: "no active recording to stop"}}, nil
	}
	// Always call Stop() even if IsRecording() is false. Recordings that exit naturally
	// (max duration, max file size, etc.) finalize automatically, but Stop() is still
	// needed to update scale-to-zero state and ensure clean shutdown.

	// Check if force stop is requested
	forceStop := false
	if req.Body != nil && req.Body.ForceStop != nil {
		forceStop = *req.Body.ForceStop
	}

	var err error
	if forceStop {
		log.Info("force stopping recording", "recorder_id", recorderID)
		err = rec.ForceStop(ctx)
	} else {
		log.Info("gracefully stopping recording", "recorder_id", recorderID)
		err = rec.Stop(ctx)
	}

	if err != nil {
		log.Error("error occurred while stopping recording", "err", err, "force", forceStop, "recorder_id", recorderID)
	}

	return oapi.StopRecording200Response{}, nil
}

func (s *ApiService) MarkRecording(ctx context.Context, req oapi.MarkRecordingRequestObject) (oapi.MarkRecordingResponseObject, error) {
	log := logger.FromContext(ctx)

	if req.Body == nil {
		return oapi.MarkRecording400JSONResponse{BadRequestErrorJSONResponse: oapi.BadRequestErrorJSONResponse{Message: "request body is required"}}, nil
	}

	recorderID := s.defaultRecorderID
	if req.Body.Id != nil && *req.Body.Id != "" {
		recorderID = *req.Body.Id
	}

	rec, exists := s.recordManager.GetRecorder(recorderID)
	if !exists {
		log.Warn("attempted to mark non-existent recording session", "recorder_id", recorderID)
		return oapi.MarkRecording404JSONResponse{NotFoundErrorJSONResponse: oapi.NotFoundErrorJSONResponse{Message: "no such recording session"}}, nil
	}

	name, offsetMs, err := rec.Mark(req.Body.Name)
	if err != nil {
		switch {
		case errors.Is(err, recorder.ErrNotRecording):
			log.Warn("attempted to mark recording session that is not recording", "recorder_id", recorderID)
			return oapi.MarkRecording409JSONResponse{ConflictErrorJSONResponse: oapi.ConflictErrorJSONResponse{Message: "recording session is not active"}}, nil
		case errors.Is(err, recorder.ErrInvalidMarkerName):
			log.Warn("invalid marker name", "recorder_id", recorderID)
			return oapi.MarkRecording400JSONResponse{BadRequestErrorJSONResponse: oapi.BadRequestErrorJSONResponse{Message: "marker name must be non-empty and at most 200 characters"}}, nil
		default:
			log.Error("failed to mark recording", "err", err, "recorder_id", recorderID)
			return oapi.MarkRecording500JSONResponse{InternalErrorJSONResponse: oapi.InternalErrorJSONResponse{Message: "failed to mark recording"}}, nil
		}
	}

	return oapi.MarkRecording201JSONResponse{Name: name, OffsetMs: offsetMs}, nil
}

const (
	minRecordingSizeInBytes = 100
)

func (s *ApiService) DownloadRecording(ctx context.Context, req oapi.DownloadRecordingRequestObject) (oapi.DownloadRecordingResponseObject, error) {
	log := logger.FromContext(ctx)

	// Determine recorder ID
	recorderID := s.defaultRecorderID
	if req.Params.Id != nil && *req.Params.Id != "" {
		recorderID = *req.Params.Id
	}

	// Get the recorder to access its output path
	rec, exists := s.recordManager.GetRecorder(recorderID)
	if !exists {
		log.Error("attempted to download non-existent recording", "recorder_id", recorderID)
		return oapi.DownloadRecording404JSONResponse{NotFoundErrorJSONResponse: oapi.NotFoundErrorJSONResponse{Message: "no recording found"}}, nil
	}
	if rec.IsDeleted(ctx) {
		log.Error("attempted to download deleted recording", "recorder_id", recorderID)
		return oapi.DownloadRecording400JSONResponse{BadRequestErrorJSONResponse: oapi.BadRequestErrorJSONResponse{Message: "requested recording has been deleted"}}, nil
	}

	out, meta, err := rec.Recording(ctx)
	if err != nil {
		if errors.Is(err, recorder.ErrRecordingFinalizing) {
			// Wait for finalization to complete instead of asking client to retry
			log.Info("waiting for recording finalization", "recorder_id", recorderID)
			ffmpegRec, ok := rec.(*recorder.FFmpegRecorder)
			if !ok {
				log.Error("failed to cast recorder to FFmpegRecorder", "recorder_id", recorderID)
				return oapi.DownloadRecording500JSONResponse{InternalErrorJSONResponse: oapi.InternalErrorJSONResponse{Message: "internal error"}}, nil
			}
			// WaitForFinalization blocks until finalization completes and returns the result
			if finalizeErr := ffmpegRec.WaitForFinalization(ctx); finalizeErr != nil {
				log.Error("finalization failed", "err", finalizeErr, "recorder_id", recorderID)
				return oapi.DownloadRecording500JSONResponse{InternalErrorJSONResponse: oapi.InternalErrorJSONResponse{Message: "failed to finalize recording"}}, nil
			}
			// Finalization complete, retry getting the recording
			out, meta, err = rec.Recording(ctx)
			if err != nil {
				log.Error("failed to get recording after finalization", "err", err, "recorder_id", recorderID)
				return oapi.DownloadRecording500JSONResponse{InternalErrorJSONResponse: oapi.InternalErrorJSONResponse{Message: "failed to get recording"}}, nil
			}
		} else {
			log.Error("failed to get recording", "err", err, "recorder_id", recorderID)
			return oapi.DownloadRecording500JSONResponse{InternalErrorJSONResponse: oapi.InternalErrorJSONResponse{Message: "failed to get recording"}}, nil
		}
	}

	// short-circuit if the recording is still in progress and the file is arbitrary small
	if rec.IsRecording(ctx) && meta.Size <= minRecordingSizeInBytes {
		out.Close() // Close the file handle to prevent descriptor leak
		return oapi.DownloadRecording202Response{
			Headers: oapi.DownloadRecording202ResponseHeaders{
				RetryAfter: 300,
			},
		}, nil
	}

	log.Info("serving recording file for download", "size", meta.Size, "recorder_id", recorderID)
	return oapi.DownloadRecording200Videomp4Response{
		Body: out,
		Headers: oapi.DownloadRecording200ResponseHeaders{
			XRecordingStartedAt:  meta.StartTime.Format(time.RFC3339),
			XRecordingFinishedAt: meta.EndTime.Format(time.RFC3339),
		},
		ContentLength: meta.Size,
	}, nil
}

func (s *ApiService) DeleteRecording(ctx context.Context, req oapi.DeleteRecordingRequestObject) (oapi.DeleteRecordingResponseObject, error) {
	log := logger.FromContext(ctx)

	recorderID := s.defaultRecorderID
	if req.Body != nil && req.Body.Id != nil && *req.Body.Id != "" {
		recorderID = *req.Body.Id
	}
	rec, exists := s.recordManager.GetRecorder(recorderID)
	if !exists {
		log.Error("attempted to delete non-existent recording", "recorder_id", recorderID)
		return oapi.DeleteRecording404JSONResponse{NotFoundErrorJSONResponse: oapi.NotFoundErrorJSONResponse{Message: "no recording found"}}, nil
	}

	if rec.IsRecording(ctx) {
		log.Error("attempted to delete recording while still in progress", "recorder_id", recorderID)
		return oapi.DeleteRecording400JSONResponse{BadRequestErrorJSONResponse: oapi.BadRequestErrorJSONResponse{Message: "recording must be stopped first"}}, nil
	}

	if err := rec.Delete(ctx); err != nil {
		if errors.Is(err, recorder.ErrRecordingFinalizing) {
			log.Info("recording is being finalized, client should retry", "recorder_id", recorderID)
			return oapi.DeleteRecording409JSONResponse{ConflictErrorJSONResponse: oapi.ConflictErrorJSONResponse{Message: "recording is being finalized, please retry in a few seconds"}}, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			log.Error("failed to delete recording", "err", err, "recorder_id", recorderID)
			return oapi.DeleteRecording500JSONResponse{InternalErrorJSONResponse: oapi.InternalErrorJSONResponse{Message: "failed to delete recording"}}, nil
		}
	}

	log.Info("recording deleted", "recorder_id", recorderID)
	return oapi.DeleteRecording200Response{}, nil
}

// ListRecorders returns a list of all registered recorders and whether each one is currently recording.
func (s *ApiService) ListRecorders(ctx context.Context, _ oapi.ListRecordersRequestObject) (oapi.ListRecordersResponseObject, error) {
	infos := []oapi.RecorderInfo{}

	timeOrNil := func(t time.Time) *time.Time {
		if t.IsZero() {
			return nil
		}
		return &t
	}

	recs := s.recordManager.ListActiveRecorders(ctx)
	for _, r := range recs {
		m := r.Metadata()
		infos = append(infos, oapi.RecorderInfo{
			Id:          r.ID(),
			IsRecording: r.IsRecording(ctx),
			StartedAt:   timeOrNil(m.StartTime),
			FinishedAt:  timeOrNil(m.EndTime),
		})
	}
	return oapi.ListRecorders200JSONResponse(infos), nil
}

// StartNetworkMonitor starts process-lifetime capture, independently of customer telemetry.
func (s *ApiService) StartNetworkMonitor() error {
	s.monitorMu.Lock()
	defer s.monitorMu.Unlock()
	return s.cdpMonitor.Start(s.lifecycleCtx)
}

func (s *ApiService) NetworkMetrics() (resets, completed uint64, up bool) {
	snapshot := s.cdpMonitor.NetworkSnapshot()
	return snapshot.Resets, snapshot.Completed, snapshot.Up
}

func (s *ApiService) Shutdown(ctx context.Context) error {
	s.lifecycleCancel()
	replErr := s.browserRepl.Shutdown(ctx)
	s.playwrightExecutors.Shutdown(ctx)

	_ = s.webmcp.Close()
	s.webauthnHook.Stop()
	s.monitorMu.Lock()
	s.cdpMonitor.Stop()
	s.telemetrySession.Stop()
	s.monitorMu.Unlock()
	// The OTLP export sink is stopped by main after the servers drain, so any
	// events they emit on the way down are still exported (mirrors s2Writer).
	stopErr := s.recordManager.StopAll(ctx)
	s.closeProfileCleanups(ctx)
	return errors.Join(replErr, stopErr)
}
