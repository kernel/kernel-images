package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kernel/kernel-images/server/lib/browserlocation"
	"github.com/kernel/kernel-images/server/lib/cdpclient"
	"github.com/kernel/kernel-images/server/lib/logger"
	"github.com/kernel/kernel-images/server/lib/metrics"
	"github.com/kernel/kernel-images/server/lib/oapi"
)

const (
	browserLocationApplyTimeout = 5 * time.Second
	// browserLocationRoundTimeout bounds how long one attempt waits for
	// Chromium's acknowledgements before it sends the location again.
	browserLocationRoundTimeout = 1500 * time.Millisecond
	// browserLocationPendingRendererWait is how long a round waits for
	// renderers that haven't acknowledged before it counts them as pending:
	// blocked by a dialog or a long task, with the location queued for when
	// they resume.
	browserLocationPendingRendererWait = time.Second
	// browserLocationPendingPoll is how often an applied location's pending
	// renderers are checked until they acknowledge it.
	browserLocationPendingPoll = 500 * time.Millisecond
)

// setBrowserLocaltime is replaced in tests, which must not change the host's
// /etc/localtime.
var setBrowserLocaltime = browserlocation.SetLocaltime

var (
	errStaleBrowserLocation       = errors.New("browser location generation is stale")
	errConflictBrowserLocation    = errors.New("browser location generation conflicts with accepted payload")
	errBrowserLocationUnsupported = errors.New("this browser cannot change location")
	// errBrowserLocationNotRestored means Chromium restarted and is running,
	// but without the accepted location.
	errBrowserLocationNotRestored = errors.New("browser location was not restored after chromium restart")
)

func acceptedLocation(bundle oapi.BrowserLocationBundle) browserlocation.AcceptedLocation {
	return browserlocation.AcceptedLocation{
		Generation: bundle.Generation, Locale: bundle.Locale, TimeZone: bundle.Timezone, Languages: bundle.Languages,
	}
}

func validateBrowserLocationBundle(bundle oapi.BrowserLocationBundle) error {
	return acceptedLocation(bundle).Validate()
}

func (s *ApiService) acceptBrowserLocation(ctx context.Context, bundle oapi.BrowserLocationBundle) error {
	s.browserLocationApplyMu.Lock()
	defer s.browserLocationApplyMu.Unlock()
	s.browserLocationMu.Lock()
	defer s.browserLocationMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	current := s.browserLocation.accepted
	if current != nil {
		if bundle.Generation < current.Generation {
			s.browserLocation.stale.Add(1)
			return errStaleBrowserLocation
		}
		if bundle.Generation == current.Generation {
			if !browserLocationBundlesEqual(*current, bundle) {
				s.browserLocation.conflicts.Add(1)
				return errConflictBrowserLocation
			}
			// A resend confirms the location again, so a caller waiting on it
			// can't succeed on an earlier confirmation the browser has since lost.
			s.browserLocation.retries.Add(1)
			s.browserLocation.applied = nil
			s.browserLocation.components = oapi.BrowserLocationComponents{}
			s.notifyBrowserLocationLocked()
			s.startBrowserLocationReconcileLocked(bundle)
			return nil
		}
	}
	copy := bundle
	s.browserLocation.accepted = &copy
	s.browserLocation.chromiumGeneration = uint64(copy.Generation)
	s.browserLocation.applied = nil
	s.browserLocation.components = oapi.BrowserLocationComponents{}
	s.browserLocation.acceptedCount.Add(1)
	s.notifyBrowserLocationLocked()
	s.startBrowserLocationReconcileLocked(bundle)
	return nil
}

func (s *ApiService) notifyBrowserLocationLocked() {
	if s.browserLocation.notify != nil {
		close(s.browserLocation.notify)
		s.browserLocation.notify = nil
	}
}

func (s *ApiService) browserLocationChangedLocked() <-chan struct{} {
	if s.browserLocation.notify == nil {
		s.browserLocation.notify = make(chan struct{})
	}
	return s.browserLocation.notify
}

func (s *ApiService) startBrowserLocationReconcileLocked(bundle oapi.BrowserLocationBundle) {
	s.browserLocation.lastAttempt = time.Now()
	s.browserLocation.rejected = false
	// The error belongs to the attempt this one replaces.
	s.browserLocation.lastError = ""
	s.notifyBrowserLocationLocked()
	if s.browserLocation.cancel != nil {
		s.browserLocation.cancel()
	}
	if s.browserLocation.paused {
		return
	}
	ctx, cancel := context.WithCancel(s.lifecycleCtx)
	s.browserLocation.cancel = cancel
	reconcile := s.browserLocationReconcile
	if reconcile == nil {
		reconcile = s.reconcileBrowserLocation
	}
	go func() {
		reconcile(ctx, bundle)
		s.browserLocationMu.Lock()
		s.notifyBrowserLocationLocked()
		s.browserLocationMu.Unlock()
	}()
}

func (s *ApiService) reconcileBrowserLocation(ctx context.Context, bundle oapi.BrowserLocationBundle) {
	started := time.Now()
	err := s.convergeBrowserLocation(ctx, bundle, s.sendBrowserLocation)
	if err != nil {
		s.browserLocationMu.Lock()
		defer s.browserLocationMu.Unlock()
		if accepted := s.browserLocation.accepted; ctx.Err() == nil && accepted != nil && browserLocationBundlesEqual(*accepted, bundle) {
			s.browserLocation.lastError = err.Error()
			s.browserLocation.rejected = isCDPInvalidParams(err)
			s.browserLocation.failures.Add(1)
			s.notifyBrowserLocationLocked()
			logger.FromContext(ctx).Error("browser location did not converge", "error", err, "generation", bundle.Generation)
		}
		return
	}
	if s.confirmBrowserLocation(ctx, bundle, started) {
		s.watchPendingRenderers(ctx, bundle)
	}
}

func (s *ApiService) convergeBrowserLocation(ctx context.Context, bundle oapi.BrowserLocationBundle, send func(context.Context, oapi.BrowserLocationBundle) (uint64, error)) error {
	ctx, cancel := context.WithTimeout(ctx, browserLocationApplyTimeout)
	defer cancel()
	for ctx.Err() == nil {
		generation, err := send(ctx, bundle)
		if err == nil {
			err = s.waitBrowserLocation(ctx, bundle, generation, time.Now().Add(browserLocationRoundTimeout))
		}
		if err == nil || isCDPInvalidParams(err) || errors.Is(err, errBrowserLocationUnsupported) || errors.Is(err, errStaleBrowserLocation) || ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(50 * time.Millisecond):
			s.browserLocation.retries.Add(1)
		}
	}
	return ctx.Err()
}

// Commit only the still-current confirmation. A concurrent PUT or restart may
// have canceled this attempt after its final CDP reply.
func (s *ApiService) confirmBrowserLocation(ctx context.Context, bundle oapi.BrowserLocationBundle, started time.Time) bool {
	s.browserLocationMu.Lock()
	defer s.browserLocationMu.Unlock()
	accepted := s.browserLocation.accepted
	if ctx.Err() != nil || accepted == nil || !browserLocationBundlesEqual(*accepted, bundle) {
		return false
	}
	saved := locationBundle(browserlocation.LoadState(os.ReadFile).StartupLocation())
	if saved == nil || !browserLocationBundlesEqual(*saved, bundle) {
		location := acceptedLocation(bundle)
		if err := s.persistBrowserLocationState(browserlocation.State{Accepted: &location, Confirmed: true}); err != nil {
			s.browserLocation.lastError = err.Error()
			s.browserLocation.failures.Add(1)
			s.notifyBrowserLocationLocked()
			return false
		}
	}

	s.browserLocation.applied = &bundle
	s.browserLocation.lastError = ""
	s.browserLocation.appliedCount.Add(1)
	s.browserLocation.convergenceMs.Store(uint64(time.Since(started).Milliseconds()))
	s.notifyBrowserLocationLocked()
	return s.browserLocation.components.RenderersPending > 0
}

// watchPendingRenderers follows the renderers that were pending when bundle
// applied until they acknowledge it. If the browser then reports a component
// that didn't converge, the location is no longer applied and is sent again.
func (s *ApiService) watchPendingRenderers(ctx context.Context, bundle oapi.BrowserLocationBundle) {
	ticker := time.NewTicker(browserLocationPendingPoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		components, confirmed, err := s.browserLocationLive(ctx, bundle)
		if err != nil {
			continue
		}
		s.browserLocationMu.Lock()
		if accepted := s.browserLocation.accepted; ctx.Err() != nil || accepted == nil || !browserLocationBundlesEqual(*accepted, bundle) {
			s.browserLocationMu.Unlock()
			return
		}
		s.browserLocation.components = components
		if !confirmed {
			s.browserLocation.applied = nil
			s.startBrowserLocationReconcileLocked(bundle)
		}
		s.browserLocationMu.Unlock()
		if !confirmed || components.Renderers {
			return
		}
	}
}

// Change the host zone only after Chromium accepts the bundle. A rejected
// language must not leave the previous locale paired with a new zone.
func (s *ApiService) sendBrowserLocation(ctx context.Context, bundle oapi.BrowserLocationBundle) (uint64, error) {
	s.browserLocationApplyMu.Lock()
	defer s.browserLocationApplyMu.Unlock()
	if ctx.Err() != nil || !s.browserLocationCurrent(bundle) {
		return 0, errStaleBrowserLocation
	}
	return s.setLiveBrowserLocation(ctx, bundle)
}

func (s *ApiService) setLiveBrowserLocation(ctx context.Context, bundle oapi.BrowserLocationBundle) (uint64, error) {
	generation := s.chromiumGeneration(bundle)
	err := s.withCDPClientTimeout(ctx, time.Second, func(cdpCtx context.Context, client *cdpclient.Client) error {
		languages := strings.Join(bundle.Languages, ",")
		timezone := browserlocation.HostTimeZone(bundle.Timezone)
		err := client.SetBrowserLocation(cdpCtx, generation, bundle.Locale, languages, timezone)
		if isCDPMethodNotFound(err) {
			s.recordBrowserLocationSupport(false)
			return errBrowserLocationUnsupported
		}
		if !isCDPInvalidParams(err) {
			return err
		}
		// Chromium holds a generation the image did not send, or the same
		// generation with other values. Move above it.
		observed, getErr := client.GetBrowserLocation(cdpCtx)
		if getErr != nil {
			return getErr
		}
		if observed.Generation < generation || observed.Generation >= browserlocation.MaxGeneration {
			return err
		}
		generation = observed.Generation + 1
		s.setChromiumGeneration(bundle, generation)
		return client.SetBrowserLocation(cdpCtx, generation, bundle.Locale, languages, timezone)
	})
	if err != nil {
		return 0, err
	}
	return generation, setBrowserLocaltime(bundle.Timezone)
}

// waitBrowserLocation polls Chromium until every component acknowledges the
// bundle, or until deadline. Renderers that haven't acknowledged within
// browserLocationPendingRendererWait while Chromium reports them pending don't
// hold it back.
func (s *ApiService) waitBrowserLocation(ctx context.Context, bundle oapi.BrowserLocationBundle, generation uint64, deadline time.Time) error {
	started := time.Now()
	return s.withCDPClientTimeout(ctx, time.Until(deadline), func(cdpCtx context.Context, client *cdpclient.Client) error {
		for {
			observed, err := client.GetBrowserLocation(cdpCtx)
			if err != nil {
				if cdpCtx.Err() != nil {
					return fmt.Errorf("browser location components have not converged")
				}
				return err
			}
			if observed.Generation != generation {
				return fmt.Errorf("browser location generation %d is not current", bundle.Generation)
			}
			components := browserLocationComponents(observed, bundle)
			s.browserLocationMu.Lock()
			if accepted := s.browserLocation.accepted; ctx.Err() == nil && accepted != nil && browserLocationBundlesEqual(*accepted, bundle) {
				s.browserLocation.components = components
			}
			s.browserLocationMu.Unlock()
			if browserLocationConfirmed(components, time.Since(started) >= browserLocationPendingRendererWait) {
				return nil
			}
			select {
			case <-cdpCtx.Done():
				return fmt.Errorf("browser location components have not converged")
			case <-time.After(25 * time.Millisecond):
			}
		}
	})
}

// chromiumGeneration is the generation Chromium holds the accepted bundle
// under. It is the bundle's own unless Chromium was already past it.
func (s *ApiService) chromiumGeneration(bundle oapi.BrowserLocationBundle) uint64 {
	s.browserLocationMu.Lock()
	defer s.browserLocationMu.Unlock()
	if accepted := s.browserLocation.accepted; accepted != nil && browserLocationBundlesEqual(*accepted, bundle) && s.browserLocation.chromiumGeneration > uint64(bundle.Generation) {
		return s.browserLocation.chromiumGeneration
	}
	return uint64(bundle.Generation)
}

func (s *ApiService) setChromiumGeneration(bundle oapi.BrowserLocationBundle, generation uint64) {
	s.browserLocationMu.Lock()
	defer s.browserLocationMu.Unlock()
	if accepted := s.browserLocation.accepted; accepted != nil && browserLocationBundlesEqual(*accepted, bundle) {
		s.browserLocation.chromiumGeneration = generation
	}
}

func isCDPMethodNotFound(err error) bool {
	var cdpErr *cdpclient.Error
	return errors.As(err, &cdpErr) && cdpErr.Code == -32601
}

func isCDPInvalidParams(err error) bool {
	var cdpErr *cdpclient.Error
	return errors.As(err, &cdpErr) && cdpErr.Code == -32602
}

// browserLocationSupported reports false once the running Chromium has
// answered that it lacks the location commands, and true otherwise. Each
// Chromium process is probed once.
func (s *ApiService) browserLocationSupported(ctx context.Context) bool {
	if s.upstreamMgr == nil {
		return true
	}
	upstream := s.upstreamMgr.Current()
	if upstream == "" {
		return true
	}
	s.browserLocationMu.Lock()
	probed, supported := s.browserLocation.probedUpstream == upstream, s.browserLocation.supported
	paused := s.browserLocation.paused
	s.browserLocationMu.Unlock()
	if probed {
		return supported
	}
	if paused {
		return true
	}
	err := s.withCDPClientTimeout(ctx, time.Second, func(cdpCtx context.Context, client *cdpclient.Client) error {
		_, err := client.GetBrowserLocation(cdpCtx)
		return err
	})
	if err != nil && !isCDPMethodNotFound(err) {
		return true
	}
	s.recordBrowserLocationSupport(err == nil)
	return err == nil
}

// recordBrowserLocationSupport records whether the running Chromium has the
// location commands.
func (s *ApiService) recordBrowserLocationSupport(supported bool) {
	if s.upstreamMgr == nil {
		return
	}
	upstream := s.upstreamMgr.Current()
	s.browserLocationMu.Lock()
	defer s.browserLocationMu.Unlock()
	s.browserLocation.probedUpstream = upstream
	s.browserLocation.supported = supported
}

// browserLocationCurrent reports whether bundle is still the accepted one.
func (s *ApiService) browserLocationCurrent(bundle oapi.BrowserLocationBundle) bool {
	s.browserLocationMu.Lock()
	defer s.browserLocationMu.Unlock()
	return s.browserLocation.accepted != nil && browserLocationBundlesEqual(*s.browserLocation.accepted, bundle)
}

func (s *ApiService) browserLocationStatePath() string {
	return browserlocation.StatePath()
}

func (s *ApiService) persistBrowserLocationState(state browserlocation.State) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	path := s.browserLocationStatePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create browser location state directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".browser-location-*")
	if err != nil {
		return fmt.Errorf("create browser location state: %w", err)
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("replace browser location state: %w", err)
	}
	return nil
}

func locationBundle(location *browserlocation.AcceptedLocation) *oapi.BrowserLocationBundle {
	if location == nil {
		return nil
	}
	return &oapi.BrowserLocationBundle{Generation: location.Generation, Timezone: location.TimeZone, Locale: location.Locale, Languages: location.Languages}
}

func (s *ApiService) initializeBrowserLocation() {
	state := browserlocation.LoadState(os.ReadFile)
	s.browserLocation.accepted = locationBundle(state.Accepted)
	if s.upstreamMgr != nil {
		go s.browserLocationLifecycleLoop()
	}
}

func (s *ApiService) browserLocationLifecycleLoop() {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.lifecycleCtx.Done():
			return
		case <-ticker.C:
			s.observeChromiumUpstream()
		}
	}
}

// observeChromiumUpstream applies the accepted location to a Chromium process
// it hasn't been applied to, and retries a failed apply.
func (s *ApiService) observeChromiumUpstream() {
	s.browserLocationMu.Lock()
	defer s.browserLocationMu.Unlock()
	if s.browserLocation.paused {
		return
	}
	upstream := s.upstreamMgr.Current()
	if upstream == "" {
		return
	}
	upstreamChanged := upstream != s.browserLocation.upstream
	if upstreamChanged {
		s.browserLocation.upstream = upstream
		// A new Chromium process has not acknowledged anything yet.
		s.browserLocation.applied = nil
		s.browserLocation.components = oapi.BrowserLocationComponents{}
	}
	unsupported := s.browserLocation.probedUpstream == upstream && !s.browserLocation.supported
	needsRetry := s.browserLocation.accepted != nil && s.browserLocation.applied == nil && s.browserLocation.lastError != "" && !unsupported && !s.browserLocation.rejected && time.Since(s.browserLocation.lastAttempt) >= browserLocationApplyTimeout
	if s.browserLocation.accepted != nil && (upstreamChanged || needsRetry) {
		s.startBrowserLocationReconcileLocked(*s.browserLocation.accepted)
	}
}

func (s *ApiService) browserLocationSnapshot() oapi.BrowserLocationStatus {
	s.browserLocationMu.Lock()
	defer s.browserLocationMu.Unlock()
	return s.browserLocationSnapshotLocked()
}

func (s *ApiService) browserLocationSnapshotLocked() oapi.BrowserLocationStatus {
	return oapi.BrowserLocationStatus{
		Accepted:            s.browserLocation.accepted,
		Applied:             s.browserLocation.applied,
		Components:          s.browserLocation.components,
		Error:               browserLocationError(s.browserLocation.lastError),
		CapabilitiesVersion: browserlocation.Current().Version,
	}
}

func (s *ApiService) BrowserLocationMetrics() metrics.BrowserLocationSnapshot {
	s.browserLocationMu.Lock()
	components := s.browserLocation.components
	converged := s.browserLocation.applied != nil && s.browserLocation.accepted != nil && browserLocationBundlesEqual(*s.browserLocation.applied, *s.browserLocation.accepted)
	s.browserLocationMu.Unlock()
	return metrics.BrowserLocationSnapshot{
		Accepted:           s.browserLocation.acceptedCount.Load(),
		Applied:            s.browserLocation.appliedCount.Load(),
		Retries:            s.browserLocation.retries.Load(),
		Stale:              s.browserLocation.stale.Load(),
		Conflicts:          s.browserLocation.conflicts.Load(),
		Failures:           s.browserLocation.failures.Load(),
		ConvergenceMs:      s.browserLocation.convergenceMs.Load(),
		Converged:          converged,
		TimeZoneConverged:  components.Timezone,
		BrowserConverged:   components.Browser,
		RenderersConverged: components.Renderers,
		NetworkConverged:   components.NetworkContexts,
	}
}

// GetBrowserLocation reports accepted and applied component state. Applied and
// its components are read from the running Chromium, so a restarted or
// unreachable browser is never reported as applied.
func (s *ApiService) GetBrowserLocation(ctx context.Context, _ oapi.GetBrowserLocationRequestObject) (oapi.GetBrowserLocationResponseObject, error) {
	if !s.browserLocationSupported(ctx) {
		return oapi.GetBrowserLocation501JSONResponse{Message: errBrowserLocationUnsupported.Error()}, nil
	}
	status := s.browserLocationSnapshot()
	if status.Applied != nil {
		components, live, err := s.browserLocationLive(ctx, *status.Applied)
		if err != nil || !s.browserLocationCurrent(*status.Applied) || !live {
			status.Applied = nil
			status.Components = oapi.BrowserLocationComponents{}
		} else {
			status.Components = components
		}
	}
	return oapi.GetBrowserLocation200JSONResponse(status), nil
}

// SetBrowserLocation accepts a location and returns once the running browser
// confirms it.
func (s *ApiService) SetBrowserLocation(ctx context.Context, request oapi.SetBrowserLocationRequestObject) (oapi.SetBrowserLocationResponseObject, error) {
	if request.Body == nil {
		return oapi.SetBrowserLocation400JSONResponse{BadRequestErrorJSONResponse: oapi.BadRequestErrorJSONResponse{Message: "request body is required"}}, nil
	}
	bundle := *request.Body
	if err := validateBrowserLocationBundle(bundle); err != nil {
		return oapi.SetBrowserLocation400JSONResponse{BadRequestErrorJSONResponse: oapi.BadRequestErrorJSONResponse{Message: err.Error()}}, nil
	}
	return s.applyBrowserLocation(ctx, bundle), nil
}

// applyBrowserLocation accepts a validated bundle and waits until the running
// browser confirms it.
func (s *ApiService) applyBrowserLocation(ctx context.Context, bundle oapi.BrowserLocationBundle) oapi.SetBrowserLocationResponseObject {
	if !s.browserLocationSupported(ctx) {
		return oapi.SetBrowserLocation501JSONResponse{Message: errBrowserLocationUnsupported.Error()}
	}
	var status oapi.BrowserLocationStatus
	err := s.acceptBrowserLocation(ctx, bundle)
	if err == nil {
		status, err = s.waitBrowserLocationApplied(ctx, bundle)
	}
	switch {
	case err == nil:
		return oapi.SetBrowserLocation200JSONResponse(status)
	case errors.Is(err, errStaleBrowserLocation), errors.Is(err, errConflictBrowserLocation):
		return oapi.SetBrowserLocation409JSONResponse{Message: err.Error()}
	}
	// Includes a browser found unsupported after the location was accepted,
	// which keeps it accepted.
	logger.FromContext(ctx).Error("browser location did not apply", "error", err, "generation", bundle.Generation)
	return oapi.SetBrowserLocation500JSONResponse{Message: err.Error()}
}

// Drain old-process sends before stopping Chromium. PUTs continue to update
// accepted, but cannot change the saved seed until the new process is ready.
func (s *ApiService) pauseLocationForChromiumRestart() {
	s.browserLocationApplyMu.Lock()
	defer s.browserLocationApplyMu.Unlock()
	s.browserLocationMu.Lock()
	defer s.browserLocationMu.Unlock()
	s.browserLocation.paused = true
	if s.browserLocation.cancel != nil {
		s.browserLocation.cancel()
	}
	s.browserLocation.applied = nil
	s.browserLocation.components = oapi.BrowserLocationComponents{}
	s.browserLocation.lastError = ""
	s.notifyBrowserLocationLocked()
}

func (s *ApiService) resumeLocationAfterChromiumRestart() {
	s.browserLocationMu.Lock()
	defer s.browserLocationMu.Unlock()
	if !s.browserLocation.paused {
		return
	}
	s.browserLocation.paused = false
	if s.upstreamMgr != nil {
		s.browserLocation.upstream = s.upstreamMgr.Current()
	}
	if s.browserLocation.accepted != nil && s.browserLocation.applied == nil {
		s.startBrowserLocationReconcileLocked(*s.browserLocation.accepted)
	}
}

// Startup receives the last confirmed selection, not the old process's
// acknowledgements. Verify the new browser before configure completes.
func (s *ApiService) reapplyBrowserLocation(ctx context.Context) error {
	seed := locationBundle(browserlocation.LoadState(os.ReadFile).StartupLocation())
	if seed == nil {
		return nil
	}
	// The record has already been saved. Verify it without writing it again
	// or completing a different request that is still pending.
	if err := s.convergeBrowserLocation(ctx, *seed, s.setLiveBrowserLocation); err != nil {
		return fmt.Errorf("%w: %v", errBrowserLocationNotRestored, err)
	}
	s.browserLocationMu.Lock()
	defer s.browserLocationMu.Unlock()
	// A PUT for the same bundle may have reset its acknowledgements after the
	// final GET. Leave that request pending for resume rather than returning 200.
	if accepted := s.browserLocation.accepted; accepted != nil && browserLocationBundlesEqual(*seed, *accepted) && browserLocationConfirmed(s.browserLocation.components, true) {
		s.browserLocation.applied = seed
		s.browserLocation.lastError = ""
		s.notifyBrowserLocationLocked()
		if s.browserLocation.components.RenderersPending > 0 {
			watchCtx, cancel := context.WithCancel(s.lifecycleCtx)
			s.browserLocation.cancel = cancel
			go s.watchPendingRenderers(watchCtx, *seed)
		}
	}
	return nil
}

func browserLocationError(message string) *string {
	if message == "" {
		return nil
	}
	return &message
}

// waitBrowserLocationApplied waits until the running browser confirms bundle,
// or reports why it didn't.
func (s *ApiService) waitBrowserLocationApplied(ctx context.Context, bundle oapi.BrowserLocationBundle) (oapi.BrowserLocationStatus, error) {
	// A queued request may span a restart. Live reconciliation has its own
	// shorter timeout; the caller can give up without dropping accepted intent.
	ctx, cancel := context.WithTimeout(ctx, chromiumDevToolsReadyTimeout+browserLocationApplyTimeout)
	defer cancel()
	for {
		s.browserLocationMu.Lock()
		status := s.browserLocationSnapshotLocked()
		var waitCh <-chan struct{}
		switch {
		case status.Accepted == nil || !browserLocationBundlesEqual(*status.Accepted, bundle):
			s.browserLocationMu.Unlock()
			return status, errConflictBrowserLocation
		case status.Applied != nil && browserLocationBundlesEqual(*status.Applied, bundle):
			s.browserLocationMu.Unlock()
			return status, nil
		case status.Error != nil:
			s.browserLocationMu.Unlock()
			return status, errors.New(*status.Error)
		default:
			waitCh = s.browserLocationChangedLocked()
			s.browserLocationMu.Unlock()
		}
		select {
		case <-ctx.Done():
			return s.browserLocationSnapshot(), fmt.Errorf("browser location did not apply: %w", ctx.Err())
		case <-waitCh:
		}
	}
}

// browserLocationLive returns the running Chromium's components for bundle,
// and whether it holds bundle with every component confirmed. Pending
// renderers have it queued, so they don't count against it. An error means
// Chromium couldn't be asked.
func (s *ApiService) browserLocationLive(ctx context.Context, bundle oapi.BrowserLocationBundle) (oapi.BrowserLocationComponents, bool, error) {
	if s.upstreamMgr == nil {
		return oapi.BrowserLocationComponents{}, false, errors.New("chromium is not running")
	}
	var observed cdpclient.BrowserLocation
	err := s.withCDPClientTimeout(ctx, 500*time.Millisecond, func(cdpCtx context.Context, client *cdpclient.Client) error {
		var err error
		observed, err = client.GetBrowserLocation(cdpCtx)
		return err
	})
	if err != nil {
		return oapi.BrowserLocationComponents{}, false, err
	}
	if observed.Generation != s.chromiumGeneration(bundle) {
		return oapi.BrowserLocationComponents{}, false, nil
	}
	components := browserLocationComponents(observed, bundle)
	return components, browserLocationConfirmed(components, true), nil
}

// browserLocationComponents compares what Chromium reports for the generation
// it holds bundle under with bundle.
func browserLocationComponents(observed cdpclient.BrowserLocation, bundle oapi.BrowserLocationBundle) oapi.BrowserLocationComponents {
	return oapi.BrowserLocationComponents{
		Browser:          observed.Locale == bundle.Locale && observed.AcceptLanguages == strings.Join(bundle.Languages, ","),
		Timezone:         observed.TimeZone == browserlocation.HostTimeZone(bundle.Timezone) && observed.TimeZoneConverged,
		Renderers:        observed.RenderersConverged,
		RenderersPending: observed.RenderersPending,
		NetworkContexts:  observed.NetworkContextsConverged,
	}
}

// browserLocationConfirmed reports whether every component confirmed the
// location, allowing renderers Chromium reports pending when allowPending.
func browserLocationConfirmed(c oapi.BrowserLocationComponents, allowPending bool) bool {
	if !c.Browser || !c.Timezone || !c.NetworkContexts {
		return false
	}
	return c.Renderers || (allowPending && c.RenderersPending > 0)
}

func browserLocationBundlesEqual(a, b oapi.BrowserLocationBundle) bool {
	return a.Generation == b.Generation && a.Timezone == b.Timezone && a.Locale == b.Locale && slices.Equal(a.Languages, b.Languages)
}
