// wrapper boots the chromium-headful and chromium-headless containers:
// prepares the environment, starts supervisord, brings services up in parallel
// where the dependency graph allows, and waits for CDP to be reachable through
// kernel-images-api.
//
// Replaces the legacy /wrapper.sh shipped in both images. Behavior parity is
// intentional — we still rely on supervisord, sysctl, dbus, etc. The only goal
// beyond parity is minimizing time-to-CDP-ready by removing serial dead time.
//
// The headful vs headless profile is detected at boot from supervisor's conf.d
// (xorg.conf → headful, xvfb.conf → headless), which keeps a single binary
// usable in both images without Dockerfile coordination.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kernel/kernel-images/server/lib/camera"
)

const (
	dbusSocket     = "/run/dbus/system_bus_socket"
	defaultDisplay = ":1"
	defaultIntPort = "9223"
	// pulseSocket must match the socket path created in shared/start-pulseaudio.sh
	// (the authority for the audio topology); the wrapper only waits on it here.
	pulseSocket = "/tmp/pulse/native"
)

type profile int

const (
	profileHeadful profile = iota
	profileHeadless
)

// detectProfile keys off whichever X server's supervisor conf is present.
// The image build is what writes these files, so this is deterministic.
func detectProfile() profile {
	if _, err := os.Stat(filepath.Join(supervisorConfD, "xvfb.conf")); err == nil {
		return profileHeadless
	}
	return profileHeadful
}

func profileName(p profile) string {
	if p == profileHeadless {
		return "headless"
	}
	return "headful"
}

func main() {
	t0 := time.Now()
	prof := detectProfile()
	stzManaged := scaleToZeroManaged()
	logf("starting wrapper (profile=%s stz=%s)", profileName(prof), stzMode(stzManaged))
	forkIdentityWait, err := forkIdentityWaitEnabled()
	if err != nil {
		fatalf("fork identity config: %v", err)
	}

	// Register signal handling early so a SIGTERM/SIGINT during the
	// seconds-long startup window queues into the channel instead of
	// triggering Go's default exit-immediately behavior. The handler
	// goroutine is installed below, once supervisord is running.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	startupCtx, cancelStartup := context.WithCancel(context.Background())
	defer cancelStartup()

	// /dev/shm: only mount when not running under Docker (Docker manages it).
	if os.Getenv("WITHDOCKER") == "" {
		_ = os.MkdirAll("/dev/shm", 0o1777)
		_ = os.Chmod("/dev/shm", 0o1777)
		_ = exec.Command("mount", "-t", "tmpfs", "tmpfs", "/dev/shm").Run()
	}

	// Disable scale-to-zero for the duration of startup. When ENABLE_STZ is
	// false/0 the caller wants STZ off permanently, so we don't re-enable on
	// exit or once the hot path is up.
	disableScaleToZero()
	if stzManaged {
		defer enableScaleToZero()
	}

	// Headless ships a default CHROMIUM_FLAGS list (headless+stealth flags)
	// when callers don't set one. Headful's defaults are caller-supplied.
	if prof == profileHeadless {
		applyHeadlessDefaultFlags()
	}

	// Hostname: some envs boot with empty/(none); pick a friendly default.
	if h, err := os.ReadFile("/proc/sys/kernel/hostname"); err == nil {
		if v := strings.TrimSpace(string(h)); v == "" || v == "(none)" {
			_ = exec.Command("hostname", "kernel-vm").Run()
			_ = os.WriteFile("/proc/sys/kernel/hostname", []byte("kernel-vm"), 0o644)
		}
	}
	if os.Getenv("HOSTNAME") == "" {
		_ = os.Setenv("HOSTNAME", "kernel-vm")
	}

	// Disable IPv6 — Chromium DOH wastes connection slots on unreachable v6 endpoints.
	_ = os.WriteFile("/proc/sys/net/ipv6/conf/all/disable_ipv6", []byte("1"), 0o644)
	_ = os.WriteFile("/proc/sys/net/ipv6/conf/default/disable_ipv6", []byte("1"), 0o644)

	// Pre-create per-user dirs so chromium subsystems don't error.
	prepareUserDirs(os.Getenv("RUN_AS_ROOT") == "true")

	// Tail aggregator for service logs.
	startLogAggregator()

	// Default env that downstream services expect.
	_ = os.Setenv("DISPLAY", defaultDisplay)
	if os.Getenv("INTERNAL_PORT") == "" {
		_ = os.Setenv("INTERNAL_PORT", defaultIntPort)
	}
	if os.Getenv("CHROME_PORT") == "" {
		_ = os.Setenv("CHROME_PORT", "9222")
	}
	// Point dbus clients at the system bus socket. Set before supervisord
	// starts so it captures the env for child services (notably chromium,
	// which would otherwise spam autolaunch errors).
	_ = os.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+dbusSocket)

	// Camera passthrough rides on live view, so it requires the headful WebRTC
	// path. When enabled, point neko's webcam capture at camerad's ingest
	// device so the viewer's shared camera lands there; camerad mixes it onto
	// the browser-facing device. neko reads these from its environment, which
	// it inherits from supervisord, which inherits ours — so, like the dbus var
	// above, they MUST be set before supervisord starts (line ~145) or the
	// forked neko never sees them. Always set ENABLED explicitly so this
	// wrapper is the gate: a stray true from elsewhere can't enable capture
	// with camerad down.
	cameraEnabled := prof == profileHeadful &&
		os.Getenv("ENABLE_WEBRTC") == "true" &&
		os.Getenv("KERNEL_ENABLE_CAMERA") == "true"
	if cameraEnabled {
		_ = os.Setenv("NEKO_CAPTURE_WEBCAM_ENABLED", "true")
		if os.Getenv("NEKO_CAPTURE_WEBCAM_DEVICE") == "" {
			_ = os.Setenv("NEKO_CAPTURE_WEBCAM_DEVICE", camera.DefaultIngestDevice)
		}
	} else {
		_ = os.Setenv("NEKO_CAPTURE_WEBCAM_ENABLED", "false")
	}

	// Stale X locks from prior runs.
	_ = os.Remove("/tmp/.X1-lock")
	_ = os.Remove("/tmp/.X11-unix/X1")

	// supervisord — start in nodaemon mode so we own its lifecycle.
	// Without -n it forks and the parent exits with code 0, which would
	// drop us out of supCmd.Wait() and the container would stop.
	logf("starting supervisord")
	supCmd := exec.Command("supervisord", "-n", "-c", supervisorConf)
	supCmd.Stdout = os.Stdout
	supCmd.Stderr = os.Stderr
	if err := supCmd.Start(); err != nil {
		fatalf("supervisord start: %v", err)
	}
	// Install the shutdown goroutine now so it can clean up if a signal
	// arrives during the readiness window. Any signal queued in `sigs`
	// before this point gets picked up on the first iteration.
	go func() {
		<-sigs
		cancelStartup()
		logf("shutdown: stopping services")
		_ = exec.Command("supervisorctl", "-c", supervisorConf, "stop", "all").Run()
		_ = supCmd.Process.Signal(syscall.SIGTERM)
	}()
	waitForSocket(supervisorSock, 10*time.Second)

	// Browser phase: identity-free services. Chromium itself doesn't read
	// any per-instance identity envs — it just needs the envoy CA cert
	// (baked into the image at build time, see shared/envoy/bake-certs.sh)
	// so it trusts the forward proxy on first start with no runtime cert
	// work to wait on. chromium-launcher internally waits for the X server
	// and (headful) for the window manager before exec'ing chromium, so we
	// start it in parallel with the X server to overlap chromium-launcher's
	// preamble with display startup. chromedriver listens on 9225 immediately
	// and only attaches to chromium on session creation, so it can come up
	// alongside everything. openbox has no internal X-wait, so it's started
	// as soon as the X server is confirmed up — chromium-launcher gates on
	// it so chrome can negotiate CSD with the WM before mapping its window
	// (without it, the WM reparents the existing window with default SSD
	// and a titlebar appears). neko reads the active display mode at start,
	// so it's deferred until after the dbus wait on the WebRTC path.
	xServer := "xorg"
	if prof == profileHeadless {
		xServer = "xvfb"
	}
	webrtc := prof == profileHeadful && os.Getenv("ENABLE_WEBRTC") == "true"

	// Pre-touch chromium's supervisord log so kernel-images-api's `tail -f`
	// doesn't bail out and enter its 250ms retry backoff when started in
	// parallel with chromium.
	_ = os.WriteFile(filepath.Join(supervisordLogD, "chromium"), nil, 0o644)

	browserStart := time.Now()
	startAll(xServer, "dbus", "chromedriver", "pulseaudio")
	waitForX(defaultDisplay, 20*time.Second)
	if prof == profileHeadful {
		setDesktopBackground()
		startAll("openbox")
	}
	waitForSocket(pulseSocket, 10*time.Second)
	if cameraEnabled {
		// camerad owns the browser-facing device, so it must exist and have
		// its boot format before Chromium can open it.
		startAll("camerad")
		waitForHTTPHealthProbe("camerad", "http://127.0.0.1:10004/healthz", 15*time.Second)
	}
	startAll("chromium")
	if forkIdentityWait {
		waitForHTTPProbe("chromium devtools", "http://127.0.0.1:"+os.Getenv("INTERNAL_PORT")+"/json/version", 30*time.Second)
		if err := prepareSnapshotStartPage(startupCtx, os.Getenv("INTERNAL_PORT")); err != nil {
			if errors.Is(err, context.Canceled) {
				logf("snapshot start page preparation canceled")
				if err := supCmd.Wait(); err != nil {
					logf("supervisord exited: %v", err)
				}
				return
			}
			fatalf("prepare snapshot start page: %v", err)
		}
		armForkIdentityWait(true)
		startAll("kernel-images-api")
	}
	waitForSocket(dbusSocket, 10*time.Second)
	if prof == profileHeadful && webrtc {
		startAll("neko")
	}
	if forkIdentityWait {
		waitForHTTPProbe("public cdp", "http://127.0.0.1:"+os.Getenv("CHROME_PORT")+"/json/version", 30*time.Second)
	}
	browserDone := time.Now()

	forkIdentity, identityDeadline, ok := waitForForkIdentityIfEnabled(startupCtx, forkIdentityWait)
	if !ok {
		if err := supCmd.Wait(); err != nil {
			logf("supervisord exited: %v", err)
		}
		return
	}

	// Identity phase: render envoy bootstrap with INST_NAME/JWT/etc. In fork
	// identity wait mode, kernel-images-api was started early and is not
	// restarted here.
	identityStart := time.Now()
	if isExecutable("/usr/local/bin/init-envoy.sh") {
		runStreamFatal("envoy-init", "/usr/local/bin/init-envoy.sh")
	}
	if !forkIdentityWait {
		restartAll("kernel-images-api")
	}
	identityDone := time.Now()

	// Wait for the union of caller-visible ready signals. Each probe runs
	// concurrently and logs as soon as its target is reachable.
	readyTimeout := 60 * time.Second
	if forkIdentityWait {
		readyTimeout = time.Until(identityDeadline)
		if readyTimeout <= 0 {
			fatalf("fork identity readiness deadline exceeded during identity startup")
		}
	}
	probeDurations, allReady := waitAllReady(t0, webrtc, readyTimeout)
	if forkIdentityWait {
		if err := writeForkIdentityAppliedMarker(forkIdentity.InstanceName(), allReady); err != nil {
			fatalf("fork identity readiness: %v", err)
		}
		logf("fork identity ready instance=%s", forkIdentity.InstanceName())
	}
	logf("ready in %s (browser=%s identity=%s; %s)",
		since(t0),
		browserDone.Sub(browserStart).Truncate(time.Millisecond),
		identityDone.Sub(identityStart).Truncate(time.Millisecond),
		formatProbeDurations(probeDurations))

	// Re-enable scale-to-zero now that the hot path is up — unless the caller
	// asked to keep it disabled via ENABLE_STZ=false/0.
	if stzManaged {
		enableScaleToZero()
	}

	// Block on supervisord; container exits when it does.
	if err := supCmd.Wait(); err != nil {
		logf("supervisord exited: %v", err)
	}
}

// waitAllReady gates on all caller-visible ready signals concurrently:
//   - cdp          : HTTP /json/version on the public CDP port (proves api proxy is
//     wired through to chromium's DevTools server)
//   - chromedriver : TCP on chromedriver's internal port 9225 (api on 9224 is bound
//     when api itself is up, which CDP readiness already implies)
//   - neko         : TCP on neko's HTTP port (8080), only when ENABLE_WEBRTC=true
//   - envoy        : TCP on envoy's listener (3128), only when envoy is enabled
func waitAllReady(t0 time.Time, webrtc bool, timeout time.Duration) (map[string]time.Duration, bool) {
	chromePort := os.Getenv("CHROME_PORT")
	probes := []probe{
		{"cdp", func() bool { return httpProbeOK("http://127.0.0.1:" + chromePort + "/json/version") }},
		{"chromedriver", func() bool { return tcpOK("127.0.0.1", "9225") }},
	}
	if webrtc {
		probes = append(probes, probe{"neko", func() bool { return tcpOK("127.0.0.1", "8080") }})
	}
	if envoyEnabled() {
		probes = append(probes, probe{"envoy", func() bool { return tcpOK("127.0.0.1", "3128") }})
	}

	return waitProbesReady(t0, probes, timeout)
}

func waitProbesReady(t0 time.Time, probes []probe, timeout time.Duration) (map[string]time.Duration, bool) {
	type result struct {
		name string
		dur  time.Duration
		ok   bool
	}
	done := make(chan result, len(probes))
	for _, p := range probes {
		go func(name string, fn func() bool) {
			start := time.Now()
			deadline := start.Add(timeout)
			for time.Now().Before(deadline) {
				if fn() {
					d := since(t0)
					logf("[ready] %s in %s", name, d)
					done <- result{name, d, true}
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			logf("[ready] WARNING: %s never became ready after %s", name, timeout)
			done <- result{name, since(t0), false}
		}(p.name, p.fn)
	}
	durations := make(map[string]time.Duration, len(probes))
	allReady := true
	for range probes {
		r := <-done
		if r.ok {
			durations[r.name] = r.dur
		} else {
			allReady = false
		}
	}
	return durations, allReady
}

func waitForHTTPProbe(name, url string, timeout time.Duration) {
	waitForProbe(name, timeout, func() bool { return httpProbeOK(url) })
}

func waitForHTTPHealthProbe(name, url string, timeout time.Duration) {
	waitForProbe(name, timeout, func() bool { return httpHealthOK(url) })
}

func waitForProbe(name string, timeout time.Duration, probe func() bool) {
	start := time.Now()
	deadline := start.Add(timeout)
	for time.Now().Before(deadline) {
		if probe() {
			logf("%s ready in %s", name, since(start))
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	fatalf("%s unavailable after %s", name, timeout)
}

type probe struct {
	name string
	fn   func() bool
}

// formatProbeDurations renders waitAllReady's per-probe ready times in a stable
// order so log lines diff cleanly across runs. Probes that never succeeded are
// omitted (they'd already have logged a WARNING separately).
func formatProbeDurations(d map[string]time.Duration) string {
	order := []string{"cdp", "chromedriver", "neko", "envoy"}
	parts := make([]string, 0, len(d))
	for _, name := range order {
		if v, ok := d[name]; ok {
			parts = append(parts, fmt.Sprintf("%s=%s", name, v.Truncate(time.Millisecond)))
		}
	}
	return strings.Join(parts, " ")
}

// timestamped wrapper log; prefix mirrors the bash script's [wrapper] tag.
func logf(format string, args ...any) {
	fmt.Fprintf(os.Stdout, "[wrapper] "+format+"\n", args...)
}

func since(t time.Time) time.Duration {
	return time.Since(t).Truncate(time.Millisecond)
}

func fatalf(format string, args ...any) {
	logf(format, args...)
	os.Exit(1)
}

// setDesktopBackground paints the X root window before the WM starts.
// Best-effort: a failed paint only leaves the root at its fallback color.
func setDesktopBackground() {
	if !isExecutable("/usr/local/bin/set-desktop-background.sh") {
		return
	}
	if err := runStream("set-desktop-background", "/usr/local/bin/set-desktop-background.sh"); err != nil {
		logf("WARNING: desktop background: %v", err)
	}
}
