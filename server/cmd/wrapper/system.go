package main

import (
	"os"
	"os/exec"

	"github.com/kernel/kernel-images/server/lib/profilerecover"
)

const scaleToZeroFile = "/uk/libukp/scale_to_zero_disable"

func disableScaleToZero() { writeScaleToZero("+") }
func enableScaleToZero()  { writeScaleToZero("-") }

func writeScaleToZero(c string) {
	if _, err := os.Stat(scaleToZeroFile); err != nil {
		return // not running on Unikraft Cloud
	}
	_ = os.WriteFile(scaleToZeroFile, []byte(c), 0o644)
}

// scaleToZeroManaged reports whether the wrapper should re-enable scale-to-zero
// once boot completes. Default is true (preserves the previous behavior); set
// ENABLE_STZ=false or 0 to keep STZ disabled for the lifetime of the container.
func scaleToZeroManaged() bool {
	v := os.Getenv("ENABLE_STZ")
	return v != "false" && v != "0"
}

func stzMode(managed bool) string {
	if managed {
		return "managed"
	}
	return "off"
}

func restoreInterruptedProfileSwap(userDataDir string) {
	restoredFrom, err := profilerecover.RestoreMissingProfile(userDataDir)
	if err != nil {
		logf("warning: failed to restore interrupted profile swap for %s: %v", userDataDir, err)
		return
	}
	if restoredFrom != "" {
		logf("restored interrupted profile backup %s -> %s", restoredFrom, userDataDir)
	}
}

func prepareUserDirs(asRoot bool) {
	if asRoot {
		for _, d := range []string{"/tmp", "/var/log", supervisordLogD, "/home/kernel", "/home/kernel/user-data"} {
			_ = os.MkdirAll(d, 0o755)
		}
		return
	}
	dirs := []string{
		"/home/kernel/user-data",
		"/home/kernel/.config/chromium",
		"/home/kernel/.pki/nssdb",
		"/home/kernel/.cache/dconf",
		"/tmp",
		"/var/log",
		supervisordLogD,
	}
	for _, d := range dirs {
		_ = os.MkdirAll(d, 0o755)
	}
	_ = exec.Command("chown", "-R", "kernel:kernel",
		"/home/kernel", "/home/kernel/user-data", "/home/kernel/.config",
		"/home/kernel/.pki", "/home/kernel/.cache").Run()
	_ = exec.Command("chown", "-R", "kernel:kernel", "/etc/chromium/policies").Run()
}
