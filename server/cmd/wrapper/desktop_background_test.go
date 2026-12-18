package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSetDesktopBackgroundStalledProbe guards the boot path: the background
// script runs synchronously between the X server coming up and openbox
// starting, so a stalled geometry probe must fall back within its advertised
// budget instead of blocking wrapper startup indefinitely.
func TestSetDesktopBackgroundStalledProbe(t *testing.T) {
	script := filepath.Join("..", "..", "..", "shared", "set-desktop-background.sh")
	if _, err := os.Stat(script); err != nil {
		t.Fatalf("script not found: %v", err)
	}

	fake := t.TempDir()
	bin := filepath.Join(fake, "xwininfo")
	// A geometry probe that hangs forever: without the per-stage bound the
	// script would block for the full sleep instead of reaching the fallback.
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("bash", script)
	cmd.Env = append(os.Environ(),
		"PATH="+fake+string(os.PathListSeparator)+os.Getenv("PATH"),
		"BG_TIMEOUT=2",
		"DISPLAY=",
	)

	start := time.Now()
	err := cmd.Run()
	elapsed := time.Since(start)

	if elapsed > 8*time.Second {
		t.Fatalf("script ran for %v with a stalled probe; the per-stage timeout did not bound it", elapsed)
	}
	t.Logf("script fell back in %v (stalled probe bounded)", elapsed)
	_ = err // exit code is not asserted: the fallback chain fails without a display
}

func TestSetDesktopBackgroundPaintsOpenboxMargins(t *testing.T) {
	script := filepath.Join("..", "..", "..", "shared", "set-desktop-background.sh")
	fake := t.TempDir()
	argsFile := filepath.Join(fake, "convert.args")
	solidMarker := filepath.Join(fake, "xsetroot.called")

	writeFake := func(name, body string) {
		if err := os.WriteFile(filepath.Join(fake, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFake("xsetroot", "#!/bin/sh\ntouch "+solidMarker+"\nexit 0\n")
	writeFake("xwininfo", "#!/bin/sh\nprintf '  Width: 1920\\n  Height: 1080\\n'\n")
	writeFake("convert", "#!/bin/sh\nprintf '%s\\n' \"$@\" > "+argsFile+"\nexit 0\n")
	writeFake("display", "#!/bin/sh\nexit 0\n")

	rcXML := filepath.Join(fake, "rc.xml")
	if err := os.WriteFile(rcXML, []byte("<!--\n  comment paragraph 1\n\n  comment paragraph 2 with <margins><top>999</top></margins>\n-->\n<openbox_config>\n  <margins><top>32</top><bottom>0</bottom><left>66</left><right>0</right></margins>\n</openbox_config>\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("bash", script)
	cmd.Env = append(os.Environ(),
		"PATH="+fake+string(os.PathListSeparator)+os.Getenv("PATH"),
		"OPENBOX_RC_XML="+rcXML,
		"SKIP_SOLID_BASE=1",
		"BG_TIMEOUT=5",
	)
	if err := cmd.Run(); err != nil {
		t.Fatalf("script failed: %v", err)
	}

	if _, err := os.Stat(solidMarker); !os.IsNotExist(err) {
		t.Fatalf("expected SKIP_SOLID_BASE=1 to skip upfront xsetroot when convert succeeds")
	}

	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read convert args: %v", err)
	}
	got := string(raw)
	if !strings.Contains(got, "rectangle 0,0 1919,31") || !strings.Contains(got, "rectangle 0,32 65,1079") {
		t.Fatalf("unexpected convert args:\n%s", got)
	}
}
