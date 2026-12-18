package main

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/kernel/kernel-images/server/lib/x11"
)

// waitForX blocks until the X server is reachable on display :N. Logs a
// warning if the wait times out.
func waitForX(display string, timeout time.Duration) {
	if d := x11.WaitForDisplay(display, timeout); d >= timeout {
		logf("WARNING: X display %s not responsive after %s", display, timeout)
	}
}

// configureInitialOpenboxMargins prepares the initial Xorg resolution and writes
// the resolution margins into /etc/xdg/openbox/rc.xml before openbox and
// chromium start. On WebRTC headful images, the dummy DDX boots at its first
// listed mode (2560x1440) until neko starts; setting 1920x1080_25.00 up front
// ensures openbox, chromium-launcher, and the desktop background all observe
// the 1920x1080 work area from the start.
func configureInitialOpenboxMargins(webrtc bool) {
	if webrtc {
		output := strings.TrimSpace(os.Getenv("KERNEL_IMAGES_XRANDR_OUTPUT"))
		if output == "" {
			output = "DUMMY0"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = exec.CommandContext(ctx, "xrandr", "-display", defaultDisplay, "--output", output, "--mode", "1920x1080_25.00").Run()
		cancel()
	}
	w, h := 1920, 1080
	if rw, rh, ok := x11.RootSize(defaultDisplay, 2*time.Second); ok {
		w, h = rw, rh
	}
	margins := x11.DesktopMargins(w, h)
	if _, err := x11.WriteOpenboxMargins(x11.DefaultOpenboxConfigPath, margins); err != nil {
		logf("WARNING: openbox margins: %v", err)
	}
}
