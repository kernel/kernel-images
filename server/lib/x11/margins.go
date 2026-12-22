package x11

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultOpenboxConfigPath is the system-wide Openbox config in headful images.
	DefaultOpenboxConfigPath = "/etc/xdg/openbox/rc.xml"
	// DesktopLayoutEnv overrides the desktop work-area margin preset ("gnome", "none").
	DesktopLayoutEnv = "KERNEL_DESKTOP_LAYOUT"
)

// Margins holds the pixel insets Openbox reserves around _NET_WORKAREA.
type Margins struct {
	Top    int
	Bottom int
	Left   int
	Right  int
}

// IsZero reports whether all four margins are zero.
func (m Margins) IsZero() bool {
	return m == Margins{}
}

// WorkArea returns the work-area rectangle (x, y, width, height) inside a root
// display of size rootW x rootH. If the margins would leave a non-positive
// work area, the full root rectangle is returned.
func (m Margins) WorkArea(rootW, rootH int) (x, y, w, h int) {
	if rootW <= 0 || rootH <= 0 {
		return 0, 0, 0, 0
	}
	w = rootW - m.Left - m.Right
	h = rootH - m.Top - m.Bottom
	if w <= 0 || h <= 0 {
		return 0, 0, rootW, rootH
	}
	return m.Left, m.Top, w, h
}

// DesktopMargins returns the Openbox work-area margins for a display of size
// width x height, honoring KERNEL_DESKTOP_LAYOUT from the process environment.
func DesktopMargins(width, height int) Margins {
	return DesktopMarginsForEnv(width, height, os.Getenv(DesktopLayoutEnv))
}

// DesktopMarginsForEnv is DesktopMargins with an explicit KERNEL_DESKTOP_LAYOUT value.
func DesktopMarginsForEnv(width, height int, layoutEnv string) Margins {
	layout := strings.ToLower(strings.TrimSpace(layoutEnv))
	switch layout {
	case "none", "0", "false", "off":
		return Margins{}
	case "", "linux", "gnome", "default":
	default:
		return Margins{}
	}

	if width < 1024 || height < 600 || width < height {
		return Margins{}
	}
	if width == 1920 && height == 1080 {
		return Margins{Top: 32, Bottom: 0, Left: 66, Right: 0}
	}
	return Margins{Top: 32, Bottom: 0, Left: 0, Right: 0}
}

// WorkArea reads the first desktop's _NET_WORKAREA (x, y, width, height) from
// xprop on display. Bounded by timeout so a wedged X server cannot stall the caller.
func WorkArea(display string, timeout time.Duration) (int, int, int, int, bool) {
	return WorkAreaContext(context.Background(), display, timeout)
}

// WorkAreaContext is WorkArea bounded by both ctx and timeout.
func WorkAreaContext(ctx context.Context, display string, timeout time.Duration) (int, int, int, int, bool) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	out, err := exec.CommandContext(ctx, "xprop", "-display", display, "-root", "_NET_WORKAREA").Output()
	if err != nil {
		return 0, 0, 0, 0, false
	}
	return parseNetWorkArea(string(out))
}

func parseNetWorkArea(out string) (int, int, int, int, bool) {
	_, values, ok := strings.Cut(out, "=")
	if !ok {
		return 0, 0, 0, 0, false
	}
	fields := strings.Split(values, ",")
	if len(fields) < 4 {
		return 0, 0, 0, 0, false
	}
	var area [4]int
	for i := range area {
		v, err := strconv.Atoi(strings.TrimSpace(fields[i]))
		if err != nil {
			return 0, 0, 0, 0, false
		}
		area[i] = v
	}
	if area[2] <= 0 || area[3] <= 0 {
		return 0, 0, 0, 0, false
	}
	return area[0], area[1], area[2], area[3], true
}

var (
	xmlCommentPattern   = regexp.MustCompile(`(?s)<!--.*?-->`)
	marginsBlockPattern = regexp.MustCompile(`(?s)<margins>\s*.*?</margins>`)
)

func formatMarginsXML(m Margins) string {
	return fmt.Sprintf("<margins>\n    <top>%d</top>\n    <bottom>%d</bottom>\n    <left>%d</left>\n    <right>%d</right>\n  </margins>",
		m.Top, m.Bottom, m.Left, m.Right)
}

// RenderOpenboxMargins returns rcXML with its active (non-commented) <margins>
// block set to m. If rcXML has no active <margins> block, one is inserted
// before </openbox_config>.
func RenderOpenboxMargins(rcXML string, m Margins) (string, error) {
	block := formatMarginsXML(m)
	masked := xmlCommentPattern.ReplaceAllStringFunc(rcXML, func(comment string) string {
		return strings.Repeat(" ", len(comment))
	})
	if loc := marginsBlockPattern.FindStringIndex(masked); loc != nil {
		return rcXML[:loc[0]] + block + rcXML[loc[1]:], nil
	}
	const closeTag = "</openbox_config>"
	idx := strings.LastIndex(masked, closeTag)
	if idx < 0 {
		return "", errors.New("openbox config missing </openbox_config>")
	}
	return rcXML[:idx] + "  " + block + "\n" + rcXML[idx:], nil
}

// WriteOpenboxMargins updates the <margins> section in configPath if it differs
// from m. Returns true when the file was modified.
func WriteOpenboxMargins(configPath string, m Margins) (bool, error) {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return false, err
	}
	updated, err := RenderOpenboxMargins(string(raw), m)
	if err != nil {
		return false, err
	}
	if updated == string(raw) {
		return false, nil
	}
	dir := filepath.Dir(configPath)
	tmp, err := os.CreateTemp(dir, ".rc.xml.*")
	if err != nil {
		return false, err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if _, err := tmp.WriteString(updated); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(tmpPath, configPath); err != nil {
		return false, err
	}
	return true, nil
}

// ApplyOpenboxMargins ensures configPath contains m and that the running
// Openbox on display publishes the corresponding _NET_WORKAREA for a rootW x
// rootH screen. When configPath already matches m and _NET_WORKAREA already
// equals the target rectangle, openbox --reconfigure is skipped and changed is
// false.
func ApplyOpenboxMargins(ctx context.Context, display, configPath string, m Margins, rootW, rootH int) (bool, error) {
	fileChanged, err := WriteOpenboxMargins(configPath, m)
	if err != nil {
		return false, fmt.Errorf("write openbox margins: %w", err)
	}
	wantX, wantY, wantW, wantH := m.WorkArea(rootW, rootH)
	if !fileChanged && rootW > 0 && rootH > 0 {
		if gotX, gotY, gotW, gotH, ok := WorkAreaContext(ctx, display, 500*time.Millisecond); ok &&
			gotX == wantX && gotY == wantY && gotW == wantW && gotH == wantH {
			return false, nil
		}
	}

	reconfCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(reconfCtx, "openbox", "--reconfigure")
	cmd.Env = append(os.Environ(), "DISPLAY="+display)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fileChanged, fmt.Errorf("openbox --reconfigure: %w (out=%q)", err, strings.TrimSpace(string(out)))
	}
	if rootW <= 0 || rootH <= 0 {
		return true, nil
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		gotX, gotY, gotW, gotH, ok := WorkAreaContext(ctx, display, 500*time.Millisecond)
		if ok && gotX == wantX && gotY == wantY && gotW == wantW && gotH == wantH {
			return true, nil
		}
		if time.Now().After(deadline) {
			return true, fmt.Errorf("_NET_WORKAREA did not converge to %d,%d,%d,%d (last=%d,%d,%d,%d ok=%t)",
				wantX, wantY, wantW, wantH, gotX, gotY, gotW, gotH, ok)
		}
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}
