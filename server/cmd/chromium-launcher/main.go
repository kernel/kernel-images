package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kernel/kernel-images/server/lib/browserlocation"
	"github.com/kernel/kernel-images/server/lib/chromiumflags"
	"github.com/kernel/kernel-images/server/lib/policy"
	"github.com/kernel/kernel-images/server/lib/x11"
)

// shared/start-pulseaudio.sh is the authority for the audio topology. These are
// the fixed contract values it creates, not overridable defaults: chromium must
// connect to the same socket and play into the same sink the daemon sets up.
// Keep them in sync with start-pulseaudio.sh.
const (
	// pulseServer is the PulseAudio socket the recorder and chromium share.
	pulseServer = "unix:/tmp/pulse/native"
	// pulseSink is the null sink chromium plays into; the recorder captures
	// its .monitor source.
	pulseSink = "KernelOutput"

	defaultPrivateNetworkBypassFlag = "--proxy-bypass-list=10.0.0.0/8;172.16.0.0/12;192.168.0.0/16;100.64.0.0/10;fc00::/7"
)

func main() {
	headless := flag.Bool("headless", false, "Run Chromium with headless flags")
	chromiumPath := flag.String("chromium", "chromium", "Chromium binary path (default: chromium)")
	runtimeFlagsPath := flag.String("runtime-flags", "/chromium/flags", "Path to runtime flags overlay file")
	flag.Parse()

	// Clean up stale lock file from previous SIGKILL termination
	// Chromium creates this lock and doesn't clean it up when killed
	_ = os.Remove("/home/kernel/user-data/SingletonLock")
	_ = os.Remove("/home/kernel/user-data/SingletonSocket")
	_ = os.Remove("/home/kernel/user-data/SingletonCookie")

	// Kill any existing chromium processes to ensure clean restart.
	// This is necessary because supervisord's stopwaitsecs=0 doesn't wait for
	// the old process to fully die before starting the new one, which can cause
	// the new process to fall back to IPv6 while the old one holds IPv4.
	killExistingChromium()

	// Inputs
	internalPort := strings.TrimSpace(os.Getenv("INTERNAL_PORT"))
	if internalPort == "" {
		internalPort = "9223"
	}

	if err := (&policy.Policy{}).ApplyURLBlocklistGuard(policy.RecursionGuardURLBlocklistFromEnv()); err != nil {
		fmt.Fprintf(os.Stderr, "failed applying chromium recursion guard policy: %v\n", err)
		os.Exit(1)
	}

	// Wait for devtools port to be available (handles SIGKILL socket cleanup delay)
	waitForPort(internalPort, 5*time.Second)

	// Wait for the X server. The wrapper starts chromium in parallel with
	// xorg/xvfb, so the display socket may not be ready yet — without this
	// gate chromium would fail on connect and supervisord would restart us.
	if d := x11.WaitForDisplay(":1", 20*time.Second); d >= 20*time.Second {
		fmt.Fprintf(os.Stderr, "warning: X display :1 not responsive after %s\n", d)
	}

	// Headful: wait for the window manager to register before exec'ing
	// chromium. If chromium maps its window with no WM present, the CSD hint
	// it sends has no listener; the WM starts later, reparents the existing
	// window, and applies default SSD — i.e., the titlebar with the close X.
	// Headless has no WM, so skip.
	if !*headless {
		if d := x11.WaitForWindowManager(20 * time.Second); d >= 20*time.Second {
			fmt.Fprintf(os.Stderr, "warning: no window manager registered after %s\n", d)
		}
	}

	baseFlags := os.Getenv("CHROMIUM_FLAGS")
	runtimeTokens, err := chromiumflags.ReadOptionalFlagFile(*runtimeFlagsPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed reading runtime flags: %v\n", err)
		os.Exit(1)
	}
	final := chromiumflags.MergeFlagsWithRuntimeTokens(baseFlags, runtimeTokens)
	final = chromiumflags.TranslateKernelDisableFeatures(final)
	final = withDefaultPrivateNetworkBypass(final)
	accepted := browserlocation.LoadState(os.ReadFile).StartupLocation()
	if err := applyStartupTimezone(startupTimezone(os.Getenv, accepted)); err != nil {
		fmt.Fprintf(os.Stderr, "failed to initialize browser timezone: %v\n", err)
		os.Exit(1)
	}
	final = withAcceptedLanguages(final, accepted)
	if !*headless {
		if w, h, ok := x11.RootSize(":1", 2*time.Second); ok {
			final = withSeededRestoreBounds(final, w, h)
		}
	}

	// Diagnostics for parity with previous scripts
	fmt.Printf("BASE_FLAGS: %s\n", baseFlags)
	fmt.Printf("RUNTIME_FLAGS: %s\n", strings.Join(runtimeTokens, " "))
	fmt.Printf("FINAL_FLAGS: %s\n", strings.Join(final, " "))

	// flags we send no matter what
	chromiumArgs := []string{
		fmt.Sprintf("--remote-debugging-port=%s", internalPort),
		"--remote-allow-origins=*",
		"--user-data-dir=/home/kernel/user-data",
		"--password-store=basic",
		"--no-first-run",
	}
	if *headless {
		chromiumArgs = append([]string{"--headless=new"}, chromiumArgs...)
	}
	chromiumArgs = append(chromiumArgs, final...)

	runAsRoot := strings.EqualFold(strings.TrimSpace(os.Getenv("RUN_AS_ROOT")), "true")

	// Prepare environment. PULSE_SERVER/PULSE_SINK route chromium's audio into the
	// recorder's sink.
	seed, err := locationSeed(accepted)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	env := buildBaseExecEnv(os.Environ(), seed)

	chromiumBin, err := execLookPath(*chromiumPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "chromium binary not found: %v\n", err)
		os.Exit(1)
	}
	argv := append([]string{filepath.Base(chromiumBin)}, chromiumArgs...)

	// Set this explicitly before dropping privileges so exec doesn't restore a low soft limit.
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		fmt.Fprintf(os.Stderr, "warning: reading open file limit: %v\n", err)
	} else {
		limit.Cur = max(limit.Cur, 65536)
		limit.Max = max(limit.Max, limit.Cur)
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
			fmt.Fprintf(os.Stderr, "warning: raising open file limit: %v\n", err)
		}
	}

	if runAsRoot {
		if err := syscall.Exec(chromiumBin, argv, env); err != nil {
			fmt.Fprintf(os.Stderr, "exec chromium failed: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// Drop privileges directly to the `kernel` user and exec Chromium without
	// spawning `runuser` (PAM) + `env`.
	uid, gid, gids, err := lookupKernelUser()
	if err != nil {
		fmt.Fprintf(os.Stderr, "lookup kernel user failed: %v\n", err)
		os.Exit(1)
	}
	kernelEnv := buildKernelExecEnv(env)
	if err := dropPrivileges(uid, gid, gids); err != nil {
		fmt.Fprintf(os.Stderr, "drop privileges to kernel user failed: %v\n", err)
		os.Exit(1)
	}
	if err := syscall.Exec(chromiumBin, argv, kernelEnv); err != nil {
		fmt.Fprintf(os.Stderr, "exec chromium failed: %v\n", err)
		os.Exit(1)
	}
}

func withDefaultPrivateNetworkBypass(flags []string) []string {
	for _, flag := range flags {
		if flag == "--proxy-bypass-list" || strings.HasPrefix(flag, "--proxy-bypass-list=") {
			return flags
		}
	}
	return append(flags, defaultPrivateNetworkBypassFlag)
}

// withSeededRestoreBounds appends --window-size/--window-position sized to the
// X root when the caller asked for --start-maximized. A window that boots
// maximized never records a normal-state geometry of its own: the first
// transition out of maximized (CDP Browser.setWindowBounds, a viewport resize
// that demotes the window, a WM restore) falls back to chromium's tiny default
// initial bounds, which on a 1920x1080 root is a ~1050x1080 sliver with the
// desktop background showing beside it. Seeding the startup bounds gives the
// window manager a sane geometry to restore to — un-maximizing then lands on a
// root-sized window instead of the default sliver.
//
// Explicit --window-size/--window-position in the merged flags keep their own
// geometry, and --kiosk is left alone: kiosk runs fullscreen and must never
// receive normal-state bounds.
func withSeededRestoreBounds(flags []string, width, height int) []string {
	if width <= 0 || height <= 0 {
		return flags
	}
	maximized, explicitGeometry, kiosk := false, false, false
	for _, flag := range flags {
		switch {
		case flag == "--start-maximized":
			maximized = true
		case flag == "--kiosk":
			kiosk = true
		case flag == "--window-size" || strings.HasPrefix(flag, "--window-size=") ||
			flag == "--window-position" || strings.HasPrefix(flag, "--window-position="):
			explicitGeometry = true
		}
	}
	if !maximized || kiosk || explicitGeometry {
		return flags
	}
	return append(flags,
		fmt.Sprintf("--window-size=%d,%d", width, height),
		"--window-position=0,0",
	)
}

// execLookPath helps satisfy syscall.Exec's requirement to pass an absolute path.
func execLookPath(file string) (string, error) {
	if strings.ContainsRune(file, os.PathSeparator) {
		return file, nil
	}
	return exec.LookPath(file)
}

// waitForPort waits until the devtools port can be bound on IPv4. After SIGKILL
// the old listener may linger briefly; this loop waits for that to clear.
// Go's net.Listen sets SO_REUSEADDR, matching chromium's DevTools bind — so
// TIME_WAIT sockets from prior CDP client connections do not block the probe.
// Only IPv4 is checked because IPv6 is disabled at the kernel level in the VM.
func waitForPort(port string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	addr := "127.0.0.1:" + port

	for time.Now().Before(deadline) {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			ln.Close()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Timeout reached, proceed anyway and let chromium report the error
}

func lookupKernelUser() (uid, gid int, gids []int, err error) {
	u, err := user.Lookup("kernel")
	if err != nil {
		return 0, 0, nil, err
	}
	uid64, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("invalid uid %q: %w", u.Uid, err)
	}
	gid64, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("invalid gid %q: %w", u.Gid, err)
	}
	groupIDStrs, err := u.GroupIds()
	if err != nil {
		return 0, 0, nil, err
	}
	gids = make([]int, 0, len(groupIDStrs))
	for _, s := range groupIDStrs {
		id, err := strconv.ParseUint(s, 10, 32)
		if err != nil {
			return 0, 0, nil, fmt.Errorf("invalid group id %q: %w", s, err)
		}
		gids = append(gids, int(id))
	}
	return int(uid64), int(gid64), gids, nil
}

type privOps struct {
	getuid    func() int
	geteuid   func() int
	getgid    func() int
	getegid   func() int
	setgroups func([]int) error
	setgid    func(int) error
	setuid    func(int) error
}

var defaultPrivOps = privOps{
	getuid:    os.Getuid,
	geteuid:   os.Geteuid,
	getgid:    os.Getgid,
	getegid:   os.Getegid,
	setgroups: syscall.Setgroups,
	setgid:    syscall.Setgid,
	setuid:    syscall.Setuid,
}

func dropPrivileges(uid, gid int, gids []int) error {
	return dropPrivilegesWith(defaultPrivOps, uid, gid, gids)
}

func dropPrivilegesWith(ops privOps, uid, gid int, gids []int) error {
	ruid, euid := ops.getuid(), ops.geteuid()
	rgid, egid := ops.getgid(), ops.getegid()
	if euid != 0 {
		if ruid == uid && euid == uid && rgid == gid && egid == gid {
			return nil
		}
		return fmt.Errorf("cannot switch to kernel user (uid=%d, gid=%d) from uid=%d/%d gid=%d/%d without root", uid, gid, ruid, euid, rgid, egid)
	}
	if err := ops.setgroups(gids); err != nil {
		return fmt.Errorf("setgroups: %w", err)
	}
	if err := ops.setgid(gid); err != nil {
		return fmt.Errorf("setgid: %w", err)
	}
	if err := ops.setuid(uid); err != nil {
		return fmt.Errorf("setuid: %w", err)
	}
	return nil
}

func setEnvVars(base []string, overrides ...string) []string {
	out := make([]string, len(base))
	copy(out, base)
	for _, kv := range overrides {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		prefix := key + "="
		replaced := false
		for idx, existing := range out {
			if strings.HasPrefix(existing, prefix) {
				out[idx] = kv
				replaced = true
			}
		}
		if !replaced {
			out = append(out, kv)
		}
	}
	return out
}

func buildBaseExecEnv(environ []string, seed string) []string {
	env := withoutEnvironmentVariable(withoutEnvironmentVariable(environ, "TZ"), locationSeedEnv)
	overrides := []string{
		"DISPLAY=:1",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/dbus/system_bus_socket",
		"PULSE_SERVER=" + pulseServer,
		"PULSE_SINK=" + pulseSink,
	}
	if seed != "" {
		overrides = append(overrides, seed)
	}
	return setEnvVars(env, overrides...)
}

func buildKernelExecEnv(base []string) []string {
	return setEnvVars(base,
		"XDG_CONFIG_HOME=/home/kernel/.config",
		"XDG_CACHE_HOME=/home/kernel/.cache",
		"HOME=/home/kernel",
		"USER=kernel",
		"LOGNAME=kernel",
	)
}

func applyStartupTimezone(timezone string) error {
	timezone = strings.TrimSpace(timezone)
	if timezone == "" {
		return nil
	}
	return browserlocation.SetLocaltime(timezone)
}

func withoutEnvironmentVariable(env []string, key string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env))
	for _, value := range env {
		if !strings.HasPrefix(value, prefix) {
			out = append(out, value)
		}
	}
	return out
}

const locationSeedEnv = "KERNEL_SESSION_LOCATION"

func locationSeed(location *browserlocation.AcceptedLocation) (string, error) {
	if location == nil {
		return "", nil
	}
	data, err := json.Marshal(struct {
		Generation      int64  `json:"generation"`
		Locale          string `json:"locale"`
		AcceptLanguages string `json:"acceptLanguages"`
		Timezone        string `json:"timezone"`
	}{location.Generation, location.Locale, strings.Join(location.Languages, ","), browserlocation.HostTimeZone(location.TimeZone)})
	return locationSeedEnv + "=" + string(data), err
}

// startupTimezone prefers the bundle the image API accepted, so a restarted
// Chromium starts in the session's current timezone rather than the VM's.
func startupTimezone(getenv func(string) string, accepted *browserlocation.AcceptedLocation) string {
	if accepted != nil && accepted.TimeZone != "" {
		return accepted.TimeZone
	}
	if timezone := getenv("KERNEL_BROWSER_TIMEZONE"); timezone != "" {
		return timezone
	}
	return getenv("TZ")
}

// withAcceptedLanguages replaces the languages flag with the accepted
// location's, so a restarted Chromium sends the session's Accept-Language and
// navigator.languages from its first request.
func withAcceptedLanguages(flags []string, accepted *browserlocation.AcceptedLocation) []string {
	if accepted == nil || len(accepted.Languages) == 0 {
		return flags
	}
	out := make([]string, 0, len(flags)+1)
	for _, flag := range flags {
		if !strings.HasPrefix(flag, "--accept-lang=") {
			out = append(out, flag)
		}
	}
	return append(out, "--accept-lang="+strings.Join(accepted.Languages, ","))
}
