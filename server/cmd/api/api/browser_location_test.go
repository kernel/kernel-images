package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/kernel/kernel-images/server/lib/browserlocation"
	"github.com/kernel/kernel-images/server/lib/devtoolsproxy"
	"github.com/kernel/kernel-images/server/lib/oapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateBrowserLocationBundle(t *testing.T) {
	zone := filepath.Join("/usr/share/zoneinfo", "America", "New_York")
	if _, err := os.Stat(zone); err != nil {
		t.Skip("zoneinfo unavailable")
	}

	for _, locale := range []string{"en-US", "de-DE", "pt-BR", "es-MX", "en-SG", "zh-TW"} {
		raw := fmt.Sprintf(`{"generation":2,"timezone":"America/New_York","locale":%q,"languages":[%q]}`, locale, locale)
		require.NoError(t, validateBrowserLocationBundle(decodeLocationBundle(t, raw)), locale)
	}
	require.NoError(t, validateBrowserLocationBundle(decodeLocationBundle(t, `{"generation":2,"timezone":"America/New_York","locale":"en-US","languages":["en-US","en"]}`)))

	for _, raw := range []string{
		`{"generation":2,"timezone":"../../etc/passwd","locale":"en-US","languages":["en-US"]}`,
		`{"generation":2,"timezone":"Mars/Olympus_Mons","locale":"en-US","languages":["en-US"]}`,
		`{"generation":2,"timezone":"America/New_York","locale":"en-us","languages":["en-us"]}`,
		`{"generation":2,"timezone":"America/New_York","locale":"en-QQ","languages":["en-QQ"]}`,
		`{"generation":2,"timezone":"America/New_York","locale":"en-US","languages":["de-DE"]}`,
		`{"generation":2,"timezone":"America/New_York","locale":"en-US","languages":["en-US","EN"]}`,
		`{"generation":0,"timezone":"America/New_York","locale":"en-US","languages":["en-US"]}`,
	} {
		assert.Error(t, validateBrowserLocationBundle(decodeLocationBundle(t, raw)), raw)
	}
}

func decodeLocationBundle(t *testing.T, raw string) oapi.BrowserLocationBundle {
	t.Helper()
	var bundle oapi.BrowserLocationBundle
	require.NoError(t, json.Unmarshal([]byte(raw), &bundle))
	return bundle
}

func TestBrowserLocationBundlesEqual(t *testing.T) {
	a := oapi.BrowserLocationBundle{Generation: 1, Timezone: "UTC", Locale: "en-US", Languages: []string{"en-US", "en"}}
	b := a
	b.Languages = append([]string(nil), a.Languages...)
	assert.True(t, browserLocationBundlesEqual(a, b))
	b.Generation++
	assert.False(t, browserLocationBundlesEqual(a, b))
}

func newBrowserLocationStateService(t *testing.T) *ApiService {
	t.Helper()
	t.Setenv("KERNEL_BROWSER_LOCATION_STATE_PATH", filepath.Join(t.TempDir(), "state.json"))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	service := &ApiService{lifecycleCtx: ctx}
	service.browserLocationReconcile = func(context.Context, oapi.BrowserLocationBundle) {}
	return service
}

func testLocationBundle(generation int64) oapi.BrowserLocationBundle {
	return oapi.BrowserLocationBundle{Generation: generation, Timezone: "UTC", Locale: "en-US", Languages: []string{"en-US", "en"}}
}

func TestBrowserLocationGenerationOrdering(t *testing.T) {
	service := newBrowserLocationStateService(t)
	g1 := testLocationBundle(1)
	require.NoError(t, service.acceptBrowserLocation(context.Background(), g1))
	g2 := testLocationBundle(2)
	require.NoError(t, service.acceptBrowserLocation(context.Background(), g2))

	assert.ErrorIs(t, service.acceptBrowserLocation(context.Background(), g1), errStaleBrowserLocation)
	require.NoError(t, service.acceptBrowserLocation(context.Background(), g2), "the accepted bundle can be resent to retry convergence")
	conflict := g2
	conflict.Locale = "de-DE"
	conflict.Languages = []string{"de-DE", "de"}
	assert.ErrorIs(t, service.acceptBrowserLocation(context.Background(), conflict), errConflictBrowserLocation)
	assert.Equal(t, g2, *service.browserLocationSnapshot().Accepted)
}

func TestBrowserLocationStateSurvivesAPIRestart(t *testing.T) {
	service := newBrowserLocationStateService(t)
	bundle := testLocationBundle(1)
	stubLocaltime(t)
	fakeLocationChromium(t, service, func() map[string]any { return map[string]any{"renderersConverged": true} })
	require.IsType(t, oapi.SetBrowserLocation200JSONResponse{}, service.applyBrowserLocation(context.Background(), bundle))

	restored := &ApiService{lifecycleCtx: service.lifecycleCtx}
	restored.browserLocationReconcile = func(context.Context, oapi.BrowserLocationBundle) {}
	restored.initializeBrowserLocation()
	status := restored.browserLocationSnapshot()
	require.NotNil(t, status.Accepted)
	assert.Equal(t, bundle, *status.Accepted)
}

func TestBrowserLocationReconcilesAfterChromiumRestart(t *testing.T) {
	service := newBrowserLocationStateService(t)
	logPath := filepath.Join(t.TempDir(), "chromium.log")
	require.NoError(t, os.WriteFile(logPath, nil, 0o600))
	manager := devtoolsproxy.NewUpstreamManager(logPath, slog.New(slog.DiscardHandler))
	manager.Start(service.lifecycleCtx)
	service.upstreamMgr = manager

	reconciled := make(chan oapi.BrowserLocationBundle, 4)
	service.browserLocationReconcile = func(_ context.Context, bundle oapi.BrowserLocationBundle) { reconciled <- bundle }
	bundle := testLocationBundle(1)
	require.NoError(t, service.acceptBrowserLocation(context.Background(), bundle))
	<-reconciled
	go service.browserLocationLifecycleLoop()

	file, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	defer file.Close()
	_, err = file.WriteString("DevTools listening on ws://127.0.0.1:9222/devtools/browser/a\n")
	require.NoError(t, err)
	select {
	case got := <-reconciled:
		assert.Equal(t, bundle, got)
	case <-time.After(3 * time.Second):
		t.Fatal("location was not reconciled after Chromium became ready")
	}
	service.browserLocationMu.Lock()
	applied := bundle
	service.browserLocation.applied = &applied
	service.browserLocation.components = oapi.BrowserLocationComponents{Timezone: true, Browser: true, Renderers: true, NetworkContexts: true}
	service.browserLocationMu.Unlock()
	_, err = file.WriteString("DevTools listening on ws://127.0.0.1:9222/devtools/browser/b\n")
	require.NoError(t, err)
	select {
	case got := <-reconciled:
		assert.Equal(t, bundle, got)
	case <-time.After(3 * time.Second):
		t.Fatal("location was not reconciled after Chromium restart")
	}
	status := service.browserLocationSnapshot()
	assert.Nil(t, status.Applied, "a restarted Chromium must acknowledge the bundle again")
	assert.Equal(t, oapi.BrowserLocationComponents{}, status.Components)
}

func TestOnlyCurrentConfirmationChangesLocationFile(t *testing.T) {
	service := newBrowserLocationStateService(t)
	one, two := testLocationBundle(1), testLocationBundle(2)
	require.NoError(t, service.acceptBrowserLocation(context.Background(), one))
	_, err := os.Stat(service.browserLocationStatePath())
	require.ErrorIs(t, err, os.ErrNotExist)
	service.confirmBrowserLocation(context.Background(), one, time.Now())
	read := func() browserlocation.State {
		t.Helper()
		data, err := os.ReadFile(service.browserLocationStatePath())
		require.NoError(t, err)
		var saved browserlocation.State
		require.NoError(t, json.Unmarshal(data, &saved))
		return saved
	}
	require.True(t, read().Confirmed)
	require.Equal(t, &one, locationBundle(read().Accepted))
	require.NoError(t, service.acceptBrowserLocation(context.Background(), two))
	require.Equal(t, &one, locationBundle(read().Accepted))
	service.confirmBrowserLocation(context.Background(), two, time.Now())
	service.confirmBrowserLocation(context.Background(), one, time.Now())
	require.Equal(t, &two, locationBundle(read().Accepted))
}

func TestPauseDiscardsConfirmationFromStoppingChromium(t *testing.T) {
	service := newBrowserLocationStateService(t)
	started := make(chan context.Context, 1)
	service.browserLocationReconcile = func(ctx context.Context, _ oapi.BrowserLocationBundle) { started <- ctx }
	b := testLocationBundle(1)
	require.NoError(t, service.acceptBrowserLocation(context.Background(), b))
	attempt := <-started
	service.pauseLocationForChromiumRestart()
	service.confirmBrowserLocation(attempt, b, time.Now())
	require.Nil(t, service.browserLocationSnapshot().Applied)
	require.NoFileExists(t, service.browserLocationStatePath())
}

func TestLocationPUTDuringRestartKeepsLatestGenerationAfterCallerTimeout(t *testing.T) {
	service := newBrowserLocationStateService(t)
	stubLocaltime(t)
	sets := fakeLocationChromium(t, service, func() map[string]any { return map[string]any{"renderersConverged": true} })
	saved, first, last := testLocationBundle(1), testLocationBundle(2), testLocationBundle(3)
	require.IsType(t, oapi.SetBrowserLocation200JSONResponse{}, service.applyBrowserLocation(context.Background(), saved))
	service.pauseLocationForChromiumRestart()
	before := sets.Load()
	result := make(chan oapi.SetBrowserLocationResponseObject, 1)
	go func() {
		resp, _ := service.SetBrowserLocation(context.Background(), oapi.SetBrowserLocationRequestObject{Body: &first})
		result <- resp
	}()
	require.Eventually(t, func() bool { return service.browserLocationCurrent(first) }, time.Second, 5*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	resp, err := service.SetBrowserLocation(ctx, oapi.SetBrowserLocationRequestObject{Body: &last})
	require.NoError(t, err)
	require.IsType(t, oapi.SetBrowserLocation500JSONResponse{}, resp)
	require.IsType(t, oapi.SetBrowserLocation409JSONResponse{}, <-result)
	require.True(t, service.browserLocationCurrent(last))
	require.Nil(t, service.browserLocationSnapshot().Applied)
	require.Equal(t, before, sets.Load())
	require.Equal(t, &saved, locationBundle(browserlocation.LoadState(os.ReadFile).StartupLocation()))
	require.NoError(t, service.reapplyBrowserLocation(context.Background()))
	service.resumeLocationAfterChromiumRestart()
	require.Eventually(t, func() bool { return service.browserLocationSnapshot().Applied != nil }, time.Second, 10*time.Millisecond)
	require.Equal(t, &last, locationBundle(browserlocation.LoadState(os.ReadFile).StartupLocation()))
}

func TestSetBrowserLocationPersistenceFailure(t *testing.T) {
	stubLocaltime(t)
	service := newBrowserLocationStateService(t)
	fakeLocationChromium(t, service, func() map[string]any { return map[string]any{"renderersConverged": true} })
	t.Setenv("KERNEL_BROWSER_LOCATION_STATE_PATH", "/proc/kernel-browser-location-state")
	require.IsType(t, oapi.SetBrowserLocation500JSONResponse{}, service.applyBrowserLocation(context.Background(), testLocationBundle(1)))
	require.Nil(t, service.browserLocationSnapshot().Applied)
	require.Contains(t, snapshotError(service), "browser location state")
}

// The API retries after a 409, so stale and conflicting bundles must report it.
func TestSetBrowserLocationRejectsStaleGeneration(t *testing.T) {
	service := newBrowserLocationStateService(t)
	require.NoError(t, service.acceptBrowserLocation(context.Background(), testLocationBundle(2)))
	stale := testLocationBundle(1)

	resp := service.applyBrowserLocation(context.Background(), stale)

	require.IsType(t, oapi.SetBrowserLocation409JSONResponse{}, resp)
}

// The request returns only once the running browser confirmed the location.
func TestSetBrowserLocationWaitsForApply(t *testing.T) {
	service := newBrowserLocationStateService(t)
	service.browserLocationReconcile = func(_ context.Context, bundle oapi.BrowserLocationBundle) {
		time.Sleep(150 * time.Millisecond)
		service.browserLocationMu.Lock()
		defer service.browserLocationMu.Unlock()
		applied := bundle
		service.browserLocation.applied = &applied
	}
	bundle := testLocationBundle(1)

	started := time.Now()
	resp := service.applyBrowserLocation(context.Background(), bundle)

	require.IsType(t, oapi.SetBrowserLocation200JSONResponse{}, resp)
	assert.GreaterOrEqual(t, time.Since(started), 150*time.Millisecond)
	assert.Equal(t, &bundle, service.browserLocationSnapshot().Applied)
}

// A location the browser doesn't confirm fails the request and stays
// accepted, so a resend retries it.
func TestSetBrowserLocationReportsApplyFailure(t *testing.T) {
	service := newBrowserLocationStateService(t)
	service.browserLocationReconcile = func(context.Context, oapi.BrowserLocationBundle) {
		service.browserLocationMu.Lock()
		defer service.browserLocationMu.Unlock()
		service.browserLocation.lastError = "browser location components have not converged"
	}
	bundle := testLocationBundle(1)

	resp := service.applyBrowserLocation(context.Background(), bundle)

	require.IsType(t, oapi.SetBrowserLocation500JSONResponse{}, resp)
	assert.Equal(t, &bundle, service.browserLocationSnapshot().Accepted)
}

// A browser found unsupported only after the location was accepted keeps it
// accepted, so the request fails with 500 rather than 501.
func TestSetBrowserLocationReportsLateUnsupportedBrowser(t *testing.T) {
	service := newBrowserLocationStateService(t)
	service.browserLocationReconcile = func(context.Context, oapi.BrowserLocationBundle) {
		service.browserLocationMu.Lock()
		defer service.browserLocationMu.Unlock()
		service.browserLocation.lastError = errBrowserLocationUnsupported.Error()
	}
	bundle := testLocationBundle(1)

	resp := service.applyBrowserLocation(context.Background(), bundle)

	require.IsType(t, oapi.SetBrowserLocation500JSONResponse{}, resp)
	assert.Equal(t, &bundle, service.browserLocationSnapshot().Accepted)
}

// Resending an applied location waits for the browser to confirm it again
// rather than trusting the earlier confirmation.
func TestSetBrowserLocationResendConfirmsAgain(t *testing.T) {
	service := newBrowserLocationStateService(t)
	service.browserLocationReconcile = func(_ context.Context, bundle oapi.BrowserLocationBundle) {
		service.browserLocationMu.Lock()
		defer service.browserLocationMu.Unlock()
		applied := bundle
		service.browserLocation.applied = &applied
	}
	bundle := testLocationBundle(1)
	require.IsType(t, oapi.SetBrowserLocation200JSONResponse{}, service.applyBrowserLocation(context.Background(), bundle))

	// The browser lost the location and the resend can't apply it.
	service.browserLocationReconcile = func(context.Context, oapi.BrowserLocationBundle) {
		service.browserLocationMu.Lock()
		defer service.browserLocationMu.Unlock()
		service.browserLocation.lastError = "browser location components have not converged"
	}
	resp := service.applyBrowserLocation(context.Background(), bundle)

	require.IsType(t, oapi.SetBrowserLocation500JSONResponse{}, resp)
	assert.Nil(t, service.browserLocationSnapshot().Applied)
}

// A newer location accepted while the request waits replaces this one, which
// the caller must learn about as a conflict.
func TestSetBrowserLocationReportsReplacedLocation(t *testing.T) {
	service := newBrowserLocationStateService(t)
	newer := testLocationBundle(2)
	service.browserLocationReconcile = func(_ context.Context, bundle oapi.BrowserLocationBundle) {
		if bundle.Generation == 1 {
			go func() { _ = service.acceptBrowserLocation(context.Background(), newer) }()
		}
	}
	bundle := testLocationBundle(1)

	resp := service.applyBrowserLocation(context.Background(), bundle)

	require.IsType(t, oapi.SetBrowserLocation409JSONResponse{}, resp)
}

func TestGetBrowserLocationConfirmsAppliedWithChromium(t *testing.T) {
	service := newBrowserLocationStateService(t)
	bundle := testLocationBundle(1)
	require.NoError(t, service.acceptBrowserLocation(context.Background(), bundle))
	service.browserLocationMu.Lock()
	applied := bundle
	service.browserLocation.applied = &applied
	service.browserLocation.components = oapi.BrowserLocationComponents{Timezone: true, Browser: true, Renderers: true, NetworkContexts: true}
	service.browserLocationMu.Unlock()

	// Chromium reports this generation until it restarts and reports none.
	var chromiumGeneration atomic.Uint64
	chromiumGeneration.Store(uint64(bundle.Generation))
	fakeChromium(t, service, func(method string, _ map[string]any) map[string]any {
		return map[string]any{"result": map[string]any{
			"generation": chromiumGeneration.Load(), "locale": "en-US", "acceptLanguages": "en-US,en", "timezone": "UTC",
			"renderersConverged": true, "timezoneConverged": true, "networkContextsConverged": true,
		}}
	})

	got := getBrowserLocationStatus(t, service)
	require.NotNil(t, got.Applied)
	assert.True(t, got.Components.Renderers)

	chromiumGeneration.Store(0)
	got = getBrowserLocationStatus(t, service)
	assert.Nil(t, got.Applied, "a restarted Chromium must not be reported as applied")
	assert.Equal(t, oapi.BrowserLocationComponents{}, got.Components)
}

// fakeChromium serves CDP at a DevTools URL the service's upstream manager
// reports. respond returns the "result" or "error" member for each command.
func fakeChromium(t *testing.T, service *ApiService, respond func(method string, params map[string]any) map[string]any) {
	t.Helper()
	chromium := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			var command struct {
				ID     int            `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if wsjson.Read(r.Context(), conn, &command) != nil {
				return
			}
			response := respond(command.Method, command.Params)
			response["id"] = command.ID
			_ = wsjson.Write(r.Context(), conn, response)
		}
	}))
	t.Cleanup(chromium.Close)

	logPath := filepath.Join(t.TempDir(), "chromium.log")
	wsURL := "ws" + strings.TrimPrefix(chromium.URL, "http") + "/devtools/browser/a"
	require.NoError(t, os.WriteFile(logPath, []byte("DevTools listening on "+wsURL+"\n"), 0o600))
	manager := devtoolsproxy.NewUpstreamManager(logPath, slog.New(slog.DiscardHandler))
	manager.Start(service.lifecycleCtx)
	service.upstreamMgr = manager
	require.Eventually(t, func() bool { return manager.Current() == wsURL }, 3*time.Second, 10*time.Millisecond)
}

func getBrowserLocationStatus(t *testing.T, service *ApiService) oapi.BrowserLocationStatus {
	t.Helper()
	resp, err := service.GetBrowserLocation(context.Background(), oapi.GetBrowserLocationRequestObject{})
	require.NoError(t, err)
	status, ok := resp.(oapi.GetBrowserLocation200JSONResponse)
	require.True(t, ok, "expected 200, got %T", resp)
	return oapi.BrowserLocationStatus(status)
}

func snapshotError(service *ApiService) string {
	if message := service.browserLocationSnapshot().Error; message != nil {
		return *message
	}
	return ""
}

// stubLocaltime keeps reconciles from replacing the host's /etc/localtime.
func stubLocaltime(t *testing.T) {
	t.Helper()
	previous := setBrowserLocaltime
	setBrowserLocaltime = func(string) error { return nil }
	t.Cleanup(func() { setBrowserLocaltime = previous })
}

// A Chromium without the location commands must be reported as unsupported,
// refuse the location without accepting anything and never be retried.
func TestBrowserLocationReportsChromiumWithoutLocationCommands(t *testing.T) {
	stubLocaltime(t)
	service := newBrowserLocationStateService(t)
	var commands atomic.Int32
	fakeChromium(t, service, func(method string, _ map[string]any) map[string]any {
		commands.Add(1)
		return map[string]any{"error": map[string]any{"code": -32601, "message": "'" + method + "' wasn't found"}}
	})

	resp501, err := service.GetBrowserLocation(context.Background(), oapi.GetBrowserLocationRequestObject{})
	require.NoError(t, err)
	assert.IsType(t, oapi.GetBrowserLocation501JSONResponse{}, resp501)

	bundle := testLocationBundle(1)
	resp := service.applyBrowserLocation(context.Background(), bundle)
	require.IsType(t, oapi.SetBrowserLocation501JSONResponse{}, resp)
	assert.Nil(t, service.browserLocationSnapshot().Accepted)
	assert.Equal(t, int32(1), commands.Load(), "each Chromium process is probed once")

	// A bundle accepted before the probe, for example from the persisted
	// state, fails once without retrying.
	service.browserLocation.probedUpstream = ""
	service.browserLocationReconcile = nil
	require.NoError(t, service.acceptBrowserLocation(context.Background(), bundle))
	require.Eventually(t, func() bool { return snapshotError(service) != "" }, 3*time.Second, 10*time.Millisecond)
	assert.Equal(t, errBrowserLocationUnsupported.Error(), snapshotError(service))
	attempts := commands.Load()
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, attempts, commands.Load(), "an unsupported browser must not be retried")
}

// Resending the accepted bundle after a failure retries it, and the failure
// must not be reported while the retry runs.
func TestBrowserLocationRetryClearsPreviousError(t *testing.T) {
	service := newBrowserLocationStateService(t)
	bundle := testLocationBundle(1)
	require.NoError(t, service.acceptBrowserLocation(context.Background(), bundle))
	service.browserLocationMu.Lock()
	service.browserLocation.lastError = "browser location components have not converged"
	service.browserLocationMu.Unlock()

	require.NoError(t, service.acceptBrowserLocation(context.Background(), bundle))
	assert.Empty(t, snapshotError(service))
}

// Chromium can hold a generation the image never sent, for example after a
// client reached it directly. The image must move above it rather than retry
// a stale generation until it times out.
func TestBrowserLocationMovesAboveChromiumGeneration(t *testing.T) {
	stubLocaltime(t)
	service := newBrowserLocationStateService(t)
	var mu sync.Mutex
	held := map[string]any{"generation": float64(7), "locale": "fr-FR", "acceptLanguages": "fr-FR,fr", "timezone": "UTC"}
	fakeChromium(t, service, func(method string, params map[string]any) map[string]any {
		mu.Lock()
		defer mu.Unlock()
		switch method {
		case "Browser.setKernelBrowserLocation":
			if params["generation"].(float64) <= held["generation"].(float64) {
				return map[string]any{"error": map[string]any{"code": -32602, "message": "generation is stale"}}
			}
			held = map[string]any{"generation": params["generation"], "locale": params["locale"], "acceptLanguages": params["acceptLanguages"], "timezone": params["timezone"]}
			return map[string]any{"result": map[string]any{}}
		default:
			result := map[string]any{"renderersConverged": true, "timezoneConverged": true, "networkContextsConverged": true}
			for key, value := range held {
				result[key] = value
			}
			return map[string]any{"result": result}
		}
	})
	service.browserLocationReconcile = nil

	bundle := testLocationBundle(2)
	require.NoError(t, service.acceptBrowserLocation(context.Background(), bundle))
	require.Eventually(t, func() bool { return getBrowserLocationStatus(t, service).Applied != nil }, 3*time.Second, 10*time.Millisecond)
	mu.Lock()
	assert.Equal(t, float64(8), held["generation"])
	mu.Unlock()
	assert.Nil(t, getBrowserLocationStatus(t, service).Error)
}

// fakeLocationChromium holds the last location set on it and reports it with
// the acknowledgements acks returns.
func fakeLocationChromium(t *testing.T, service *ApiService, acks func() map[string]any) *atomic.Int32 {
	t.Helper()
	var mu sync.Mutex
	var sets atomic.Int32
	held := map[string]any{"generation": float64(0), "locale": "", "acceptLanguages": "", "timezone": "UTC"}
	fakeChromium(t, service, func(method string, params map[string]any) map[string]any {
		mu.Lock()
		defer mu.Unlock()
		if method == "Browser.setKernelBrowserLocation" {
			sets.Add(1)
			held = map[string]any{"generation": params["generation"], "locale": params["locale"], "acceptLanguages": params["acceptLanguages"], "timezone": params["timezone"]}
			return map[string]any{"result": map[string]any{}}
		}
		result := map[string]any{"timezoneConverged": true, "networkContextsConverged": true}
		for key, value := range held {
			result[key] = value
		}
		for key, value := range acks() {
			result[key] = value
		}
		return map[string]any{"result": result}
	})
	service.browserLocationReconcile = nil
	return &sets
}

// A renderer blocked by a dialog or a long task has the location queued and
// applies it when it resumes, so it doesn't fail the request.
func TestSetBrowserLocationAllowsPendingRenderers(t *testing.T) {
	stubLocaltime(t)
	service := newBrowserLocationStateService(t)
	fakeLocationChromium(t, service, func() map[string]any {
		return map[string]any{"renderersConverged": false, "renderersPending": 1}
	})
	bundle := testLocationBundle(1)

	started := time.Now()
	resp := service.applyBrowserLocation(context.Background(), bundle)

	require.IsType(t, oapi.SetBrowserLocation200JSONResponse{}, resp)
	assert.GreaterOrEqual(t, time.Since(started), browserLocationPendingRendererWait, "renderers get a chance to acknowledge first")
	status := getBrowserLocationStatus(t, service)
	require.NotNil(t, status.Applied)
	assert.False(t, status.Components.Renderers)
	assert.Equal(t, 1, status.Components.RenderersPending)
}

func TestBrowserLocationConfirmed(t *testing.T) {
	converged := oapi.BrowserLocationComponents{Browser: true, Timezone: true, Renderers: true, NetworkContexts: true}
	pending := converged
	pending.Renderers = false
	pending.RenderersPending = 2
	unacknowledged := pending
	unacknowledged.RenderersPending = 0
	network := converged
	network.NetworkContexts = false

	assert.True(t, browserLocationConfirmed(converged, false))
	assert.False(t, browserLocationConfirmed(pending, false))
	assert.True(t, browserLocationConfirmed(pending, true))
	assert.False(t, browserLocationConfirmed(unacknowledged, true), "a Chromium that reports no pending count has not confirmed")
	assert.False(t, browserLocationConfirmed(network, true))
}

// A restart the image performs applies the accepted location to the new
// Chromium before it completes, rather than trusting the previous Chromium's
// confirmation.
func TestReapplyBrowserLocationAfterRestart(t *testing.T) {
	stubLocaltime(t)
	service := newBrowserLocationStateService(t)
	sets := fakeLocationChromium(t, service, func() map[string]any {
		return map[string]any{"renderersConverged": true, "renderersPending": 0}
	})

	require.NoError(t, service.reapplyBrowserLocation(context.Background()))
	assert.Zero(t, sets.Load(), "nothing to apply before a location is accepted")

	bundle := testLocationBundle(1)
	require.IsType(t, oapi.SetBrowserLocation200JSONResponse{}, service.applyBrowserLocation(context.Background(), bundle))
	service.pauseLocationForChromiumRestart()
	before, err := os.Stat(service.browserLocationStatePath())
	require.NoError(t, err)
	sent := sets.Load()

	require.NoError(t, service.reapplyBrowserLocation(context.Background()))

	after, err := os.Stat(service.browserLocationStatePath())
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after), "restart must not replace the confirmed record")
	assert.Greater(t, sets.Load(), sent, "the new Chromium must be sent the location")
	assert.Equal(t, &bundle, service.browserLocationSnapshot().Applied)

	service.resumeLocationAfterChromiumRestart()
	// The lifecycle loop then sees the Chromium the location was applied to.
	service.observeChromiumUpstream()
	assert.Equal(t, &bundle, service.browserLocationSnapshot().Applied, "a re-applied location must stay applied")
}

// A restarted Chromium that doesn't confirm the accepted location fails the
// restart, so the operation that restarted it doesn't report success or
// navigate: Chromium alone starts with the region's Intl locale.
func TestReapplyBrowserLocationReportsFailure(t *testing.T) {
	service := newBrowserLocationStateService(t)
	bundle := testLocationBundle(1)
	require.NoError(t, service.acceptBrowserLocation(context.Background(), bundle))
	service.confirmBrowserLocation(context.Background(), bundle, time.Now())
	stubLocaltime(t)
	fakeLocationChromium(t, service, func() map[string]any { return map[string]any{"renderersConverged": false} })
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, service.reapplyBrowserLocation(ctx), errBrowserLocationNotRestored)
}

// A renderer pending when the location applied that then reports it didn't
// converge makes the location unapplied and sends it again.
func TestBrowserLocationRetriesRendererThatFailsAfterApplying(t *testing.T) {
	stubLocaltime(t)
	service := newBrowserLocationStateService(t)
	var mu sync.Mutex
	acks := map[string]any{"renderersConverged": false, "renderersPending": 1}
	setAcks := func(next map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		acks = next
	}
	sets := fakeLocationChromium(t, service, func() map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return acks
	})
	bundle := testLocationBundle(1)
	require.IsType(t, oapi.SetBrowserLocation200JSONResponse{}, service.applyBrowserLocation(context.Background(), bundle))
	sent := sets.Load()

	// The pending renderer resumes but doesn't observe the timezone.
	setAcks(map[string]any{"renderersConverged": true, "renderersPending": 0, "timezoneConverged": false})
	require.Eventually(t, func() bool { return sets.Load() > sent }, 3*time.Second, 25*time.Millisecond, "the location must be sent again")
	assert.Nil(t, service.browserLocationSnapshot().Applied)

	setAcks(map[string]any{"renderersConverged": true, "renderersPending": 0})
	require.Eventually(t, func() bool { return service.browserLocationSnapshot().Applied != nil }, 6*time.Second, 25*time.Millisecond)
}

// Once the pending renderers acknowledge, the watch records it and stops.
func TestBrowserLocationRecordsPendingRenderersAcknowledging(t *testing.T) {
	stubLocaltime(t)
	service := newBrowserLocationStateService(t)
	var pending atomic.Bool
	pending.Store(true)
	sets := fakeLocationChromium(t, service, func() map[string]any {
		if pending.Load() {
			return map[string]any{"renderersConverged": false, "renderersPending": 1}
		}
		return map[string]any{"renderersConverged": true, "renderersPending": 0}
	})
	require.IsType(t, oapi.SetBrowserLocation200JSONResponse{}, service.applyBrowserLocation(context.Background(), testLocationBundle(1)))
	sent := sets.Load()

	pending.Store(false)
	require.Eventually(t, func() bool {
		snapshot := service.browserLocationSnapshot()
		return snapshot.Applied != nil && snapshot.Components.Renderers && snapshot.Components.RenderersPending == 0
	}, 3*time.Second, 25*time.Millisecond)
	assert.Equal(t, sent, sets.Load(), "acknowledging renderers need no resend")
}

func TestValidateBrowserLocationBundleCapsGeneration(t *testing.T) {
	if _, err := os.Stat("/usr/share/zoneinfo/Etc/UTC"); err != nil {
		t.Skip("zoneinfo unavailable")
	}
	require.NoError(t, validateBrowserLocationBundle(decodeLocationBundle(t, fmt.Sprintf(`{"generation":%d,"timezone":"Etc/UTC","locale":"en-US","languages":["en-US"]}`, uint64(browserlocation.MaxGeneration)))))
	assert.Error(t, validateBrowserLocationBundle(decodeLocationBundle(t, fmt.Sprintf(`{"generation":%d,"timezone":"Etc/UTC","locale":"en-US","languages":["en-US"]}`, uint64(browserlocation.MaxGeneration)+1))))
}

func TestInvalidLocationRecordDoesNotPreventAPIStartup(t *testing.T) {
	for _, data := range []string{`{"confirmed":`, `{"confirmed":true,"accepted":{"generation":1,"locale":"en-GB","languages":[],"timezone":"UTC"}}`} {
		service := newBrowserLocationStateService(t)
		require.NoError(t, os.WriteFile(service.browserLocationStatePath(), []byte(data), 0600))
		service.initializeBrowserLocation()
		require.Nil(t, service.browserLocationSnapshot().Accepted)
		require.NoError(t, service.reapplyBrowserLocation(context.Background()))
	}
}

func TestRestartConfirmsSavedLocationWithoutCompletingPendingPUT(t *testing.T) {
	stubLocaltime(t)
	service := newBrowserLocationStateService(t)
	saved, pending := testLocationBundle(1), testLocationBundle(2)
	var loseGeneration atomic.Bool
	sets := fakeLocationChromium(t, service, func() map[string]any {
		if loseGeneration.Swap(false) {
			return map[string]any{"generation": 0}
		}
		return map[string]any{"renderersConverged": true}
	})
	require.IsType(t, oapi.SetBrowserLocation200JSONResponse{}, service.applyBrowserLocation(context.Background(), saved))
	service.browserLocationReconcile = func(context.Context, oapi.BrowserLocationBundle) {}
	require.NoError(t, service.acceptBrowserLocation(context.Background(), pending))
	service.pauseLocationForChromiumRestart()
	service.observeChromiumUpstream()
	sent := sets.Load()
	loseGeneration.Store(true)
	require.NoError(t, service.reapplyBrowserLocation(context.Background()))
	require.GreaterOrEqual(t, sets.Load()-sent, int32(2), "startup confirmation did not retry")
	status := service.browserLocationSnapshot()
	require.Equal(t, &pending, status.Accepted)
	require.Nil(t, status.Applied)
	require.Equal(t, &saved, locationBundle(browserlocation.LoadState(os.ReadFile).StartupLocation()))
	service.browserLocationReconcile = nil
	service.resumeLocationAfterChromiumRestart()
	require.Eventually(t, func() bool { return service.browserLocationSnapshot().Applied != nil }, time.Second, 10*time.Millisecond)
	require.Equal(t, &pending, locationBundle(browserlocation.LoadState(os.ReadFile).StartupLocation()))
}

func TestExpiredLocationPutDoesNotAccept(t *testing.T) {
	service := newBrowserLocationStateService(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	bundle := testLocationBundle(1)
	resp, err := service.SetBrowserLocation(ctx, oapi.SetBrowserLocationRequestObject{Body: &bundle})
	require.NoError(t, err)
	require.IsType(t, oapi.SetBrowserLocation500JSONResponse{}, resp)
	require.Nil(t, service.browserLocationSnapshot().Accepted)
}

func TestLocationDeadlineDuringSupportProbeDoesNotAccept(t *testing.T) {
	service := newBrowserLocationStateService(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fakeChromium(t, service, func(string, map[string]any) map[string]any {
		cancel()
		return map[string]any{"result": map[string]any{}}
	})
	bundle := testLocationBundle(1)
	resp, err := service.SetBrowserLocation(ctx, oapi.SetBrowserLocationRequestObject{Body: &bundle})
	require.NoError(t, err)
	require.IsType(t, oapi.SetBrowserLocation500JSONResponse{}, resp)
	require.Nil(t, service.browserLocationSnapshot().Accepted)
}

func TestAlreadyConfirmedLocationDoesNotNeedAnotherWrite(t *testing.T) {
	service := newBrowserLocationStateService(t)
	b := testLocationBundle(1)
	require.NoError(t, service.acceptBrowserLocation(context.Background(), b))
	service.confirmBrowserLocation(context.Background(), b, time.Now())
	before, err := os.Stat(service.browserLocationStatePath())
	require.NoError(t, err)
	restored := &ApiService{lifecycleCtx: service.lifecycleCtx}
	restored.initializeBrowserLocation()
	stubLocaltime(t)
	fakeLocationChromium(t, restored, func() map[string]any { return map[string]any{"renderersConverged": true} })
	restored.observeChromiumUpstream()
	require.Eventually(t, func() bool { return restored.browserLocationSnapshot().Applied != nil }, time.Second, 10*time.Millisecond)
	after, err := os.Stat(service.browserLocationStatePath())
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after))
}

func TestNativeRejectionWaitsForAnotherPUTOrNewBrowser(t *testing.T) {
	service := newBrowserLocationStateService(t)
	var sets atomic.Int32
	fakeChromium(t, service, func(method string, _ map[string]any) map[string]any {
		if method == "Browser.setKernelBrowserLocation" {
			sets.Add(1)
			return map[string]any{"error": map[string]any{"code": -32602, "message": "unsupported locale"}}
		}
		return map[string]any{"result": map[string]any{"generation": 0}}
	})
	service.browserLocationReconcile = nil
	service.observeChromiumUpstream()
	b := testLocationBundle(1)
	require.IsType(t, oapi.SetBrowserLocation500JSONResponse{}, service.applyBrowserLocation(context.Background(), b))
	require.EqualValues(t, 1, sets.Load())
	service.browserLocationMu.Lock()
	service.browserLocation.lastAttempt = time.Now().Add(-time.Hour)
	service.browserLocationMu.Unlock()
	service.observeChromiumUpstream()
	require.Contains(t, snapshotError(service), "unsupported locale")
	require.IsType(t, oapi.SetBrowserLocation500JSONResponse{}, service.applyBrowserLocation(context.Background(), b))
	require.EqualValues(t, 2, sets.Load())
}

func TestWaitBrowserLocationApplied_WakesImmediatelyViaChannel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := newBrowserLocationStateService(t)
		bundle := testLocationBundle(1)

		unblock := make(chan struct{})
		service.browserLocationReconcile = func(_ context.Context, b oapi.BrowserLocationBundle) {
			<-unblock
			service.browserLocationMu.Lock()
			applied := b
			service.browserLocation.applied = &applied
			service.notifyBrowserLocationLocked()
			service.browserLocationMu.Unlock()
		}

		require.NoError(t, service.acceptBrowserLocation(context.Background(), bundle))

		done := make(chan error, 1)
		go func() {
			_, err := service.waitBrowserLocationApplied(context.Background(), bundle)
			done <- err
		}()

		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("waitBrowserLocationApplied returned before reconciliation finished: %v", err)
		default:
		}

		released := time.Now()
		close(unblock)
		synctest.Wait()

		select {
		case err := <-done:
			require.NoError(t, err)
		default:
			t.Fatal("waitBrowserLocationApplied did not wake immediately after notification")
		}
		assert.Zero(t, time.Since(released), "waitBrowserLocationApplied should wake via channel without advancing the clock")
	})
}

func TestAfterChromiumStart_RunsViewportAndLocationConcurrently(t *testing.T) {
	service := newBrowserLocationStateService(t)
	stubLocaltime(t)
	bundle := testLocationBundle(1)
	loc := acceptedLocation(bundle)
	require.NoError(t, service.persistBrowserLocationState(browserlocation.State{Accepted: &loc, Confirmed: true}))

	origConf := xvfbSupervisorConf
	confPath := filepath.Join(t.TempDir(), "xvfb.conf")
	require.NoError(t, os.WriteFile(confPath, []byte("[program:xvfb]\n"), 0o644))
	xvfbSupervisorConf = confPath
	t.Cleanup(func() { xvfbSupervisorConf = origConf })
	t.Setenv("ENABLE_WEBRTC", "")
	t.Setenv("DISPLAY_NUM", "1")
	service.viewportOverride = &[3]int{1280, 720, 60}

	const delay = 80 * time.Millisecond
	var active, maxConcurrent atomic.Int32
	trackOverlap := func() func() {
		cur := active.Add(1)
		for {
			prev := maxConcurrent.Load()
			if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
				break
			}
		}
		return func() { active.Add(-1) }
	}

	fakeChromium(t, service, func(method string, params map[string]any) map[string]any {
		switch method {
		case "Target.getTargets":
			return map[string]any{"result": map[string]any{"targetInfos": []any{
				map[string]any{"targetId": "p1", "type": "page", "url": "about:blank"},
			}}}
		case "Browser.getWindowForTarget":
			return map[string]any{"result": map[string]any{"windowId": 1, "bounds": map[string]any{"windowState": "normal"}}}
		case "Browser.setContentsSize":
			defer trackOverlap()()
			time.Sleep(delay)
			return map[string]any{"result": map[string]any{}}
		case "Browser.setKernelBrowserLocation":
			defer trackOverlap()()
			time.Sleep(delay)
			return map[string]any{"result": map[string]any{}}
		case "Browser.getKernelBrowserLocation":
			return map[string]any{"result": map[string]any{
				"generation":               bundle.Generation,
				"locale":                   bundle.Locale,
				"acceptLanguages":          strings.Join(bundle.Languages, ","),
				"timeZone":                 browserlocation.HostTimeZone(bundle.Timezone),
				"timeZoneConverged":        true,
				"renderersConverged":       true,
				"renderersPending":         0,
				"networkContextsConverged": true,
			}}
		default:
			return map[string]any{"result": map[string]any{}}
		}
	})

	require.NoError(t, service.afterChromiumStart(context.Background()))

	assert.Equal(t, int32(2), maxConcurrent.Load(), "viewport restore and location reapply should run concurrently")
}
