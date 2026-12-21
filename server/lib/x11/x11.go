// Package x11 provides helpers for talking to a local X server.
package x11

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	x11MaxSetupBytes    = 256 << 10
	x11MaxPropertyBytes = 64 << 10

	x11ErrBadWindow = 3
	x11AtomWindow   = 33 // XA_WINDOW
)

// x11SocketDir is the directory containing X11 Unix domain sockets.
// It is a variable so tests can serve a fake X11 socket in a temp dir.
var x11SocketDir = "/tmp/.X11-unix"

func displayNumber(display string) (string, bool) {
	display = strings.TrimSpace(display)
	if display == "" {
		return "", false
	}
	if strings.HasPrefix(display, "unix:") {
		display = strings.TrimPrefix(display, "unix")
	}
	if !strings.HasPrefix(display, ":") {
		return "", false
	}
	rest := strings.TrimPrefix(display, ":")
	num, screen, hasScreen := strings.Cut(rest, ".")
	if num == "" || (hasScreen && screen != "0") {
		return "", false
	}
	for i := 0; i < len(num); i++ {
		if num[i] < '0' || num[i] > '9' {
			return "", false
		}
	}
	return num, true
}

func dialDisplayContext(ctx context.Context, display string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	num, ok := displayNumber(display)
	if !ok {
		return nil, fmt.Errorf("unsupported display %q", display)
	}
	var d net.Dialer
	named := x11SocketDir + "/X" + num
	if c, err := d.DialContext(ctx, "unix", named); err == nil {
		return c, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Linux abstract namespace socket (only meaningful for the default dir).
	if x11SocketDir == "/tmp/.X11-unix" {
		abstract := "@/tmp/.X11-unix/X" + num
		if c, err := d.DialContext(ctx, "unix", abstract); err == nil {
			return c, nil
		}
	}
	return nil, fmt.Errorf("cannot connect to display %q", display)
}

func pad4(n int) int {
	return (n + 3) &^ 3
}

type x11Conn struct {
	conn       net.Conn
	stopCancel func() bool
	rootWindow uint32
	width      int
	height     int
}

func openX11(ctx context.Context, display string) (*x11Conn, error) {
	c, err := dialDisplayContext(ctx, display)
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := c.SetDeadline(deadline); err != nil {
			_ = c.Close()
			return nil, err
		}
	}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = c.SetDeadline(time.Now())
	})
	fail := func(err error) (*x11Conn, error) {
		stopCancel()
		_ = c.Close()
		return nil, err
	}

	// Little-endian X11R11 connection setup with no auth.
	setupReq := [12]byte{'l', 0, 11, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	if _, err := c.Write(setupReq[:]); err != nil {
		return fail(err)
	}

	var hdr [8]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		return fail(err)
	}
	if hdr[0] != 1 {
		return fail(fmt.Errorf("x11 setup status %d", hdr[0]))
	}
	extraBytes := int(binary.LittleEndian.Uint16(hdr[6:8])) * 4
	if extraBytes < 32 || extraBytes > x11MaxSetupBytes {
		return fail(fmt.Errorf("invalid x11 setup reply length %d", extraBytes))
	}
	body := make([]byte, extraBytes)
	if _, err := io.ReadFull(c, body); err != nil {
		return fail(err)
	}

	vendorLen := int(binary.LittleEndian.Uint16(body[16:18]))
	numScreens := int(body[20])
	numFormats := int(body[21])
	screenOff := 32 + pad4(vendorLen) + numFormats*8
	if numScreens < 1 || len(body) < screenOff+24 {
		return fail(errors.New("x11 setup reply missing root screen"))
	}

	return &x11Conn{
		conn:       c,
		stopCancel: stopCancel,
		rootWindow: binary.LittleEndian.Uint32(body[screenOff : screenOff+4]),
		width:      int(binary.LittleEndian.Uint16(body[screenOff+20 : screenOff+22])),
		height:     int(binary.LittleEndian.Uint16(body[screenOff+22 : screenOff+24])),
	}, nil
}

func (x *x11Conn) Close() error {
	if x.stopCancel != nil {
		x.stopCancel()
	}
	return x.conn.Close()
}

func (x *x11Conn) internAtom(name string, onlyIfExists bool) (uint32, error) {
	padded := pad4(len(name))
	req := make([]byte, 8+padded)
	req[0] = 16 // InternAtom
	if onlyIfExists {
		req[1] = 1
	}
	binary.LittleEndian.PutUint16(req[2:4], uint16(len(req)/4))
	binary.LittleEndian.PutUint16(req[4:6], uint16(len(name)))
	copy(req[8:], name)

	if _, err := x.conn.Write(req); err != nil {
		return 0, err
	}
	var reply [32]byte
	if _, err := io.ReadFull(x.conn, reply[:]); err != nil {
		return 0, err
	}
	if reply[0] == 0 {
		return 0, fmt.Errorf("x11 InternAtom error code %d", reply[1])
	}
	if reply[0] != 1 {
		return 0, fmt.Errorf("unexpected InternAtom reply type %d", reply[0])
	}
	return binary.LittleEndian.Uint32(reply[8:12]), nil
}

// getWindowProperty reads a single 32-bit window ID property from window.
// Returns (0, false, nil) when the property is unset or window returns BadWindow.
func (x *x11Conn) getWindowProperty(window, atom uint32) (uint32, bool, error) {
	var req [24]byte
	req[0] = 20 // GetProperty
	req[1] = 0  // delete = false
	binary.LittleEndian.PutUint16(req[2:4], 6)
	binary.LittleEndian.PutUint32(req[4:8], window)
	binary.LittleEndian.PutUint32(req[8:12], atom)
	binary.LittleEndian.PutUint32(req[12:16], 0) // AnyPropertyType
	binary.LittleEndian.PutUint32(req[16:20], 0) // long-offset
	binary.LittleEndian.PutUint32(req[20:24], 1) // long-length (1 x 32-bit word)

	if _, err := x.conn.Write(req[:]); err != nil {
		return 0, false, err
	}
	var reply [32]byte
	if _, err := io.ReadFull(x.conn, reply[:]); err != nil {
		return 0, false, err
	}
	if reply[0] == 0 {
		if reply[1] == x11ErrBadWindow {
			// Stale supporting WM window that no longer exists.
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("x11 GetProperty error code %d", reply[1])
	}
	if reply[0] != 1 {
		return 0, false, fmt.Errorf("unexpected GetProperty reply type %d", reply[0])
	}
	format := reply[1]
	extraBytes := int(binary.LittleEndian.Uint32(reply[4:8])) * 4
	if extraBytes > x11MaxPropertyBytes {
		return 0, false, fmt.Errorf("unexpected GetProperty reply size %d", extraBytes)
	}
	var payload []byte
	if extraBytes > 0 {
		payload = make([]byte, extraBytes)
		if _, err := io.ReadFull(x.conn, payload); err != nil {
			return 0, false, err
		}
	}
	propType := binary.LittleEndian.Uint32(reply[8:12])
	valueLen := binary.LittleEndian.Uint32(reply[16:20])
	if propType != x11AtomWindow || format != 32 || valueLen < 1 || len(payload) < 4 {
		return 0, false, nil
	}
	winID := binary.LittleEndian.Uint32(payload[0:4])
	if winID == 0 {
		return 0, false, nil
	}
	return winID, true, nil
}

// WaitForDisplay blocks until the X server is reachable on display :N, returning
// the time spent waiting. It tries both the filesystem and abstract Unix
// sockets instead of spawning xdpyinfo in a loop.
//
// If the deadline elapses, WaitForDisplay still returns; callers can compare
// the returned duration against timeout to detect a miss.
func WaitForDisplay(display string, timeout time.Duration) time.Duration {
	start := time.Now()
	deadline := start.Add(timeout)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		c, err := dialDisplayContext(ctx, display)
		cancel()
		if err == nil {
			_ = c.Close()
			return time.Since(start)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return time.Since(start)
}

// RootSize reads the root window geometry over a direct X11 Unix-socket
// handshake, falling back to xwininfo if direct X11 connection fails (for
// example when X11 auth cookies or a remote DISPLAY are in use).
func RootSize(display string, timeout time.Duration) (int, int, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return RootSizeContext(ctx, display)
}

// RootSizeContext is like RootSize but honors cancellation and deadline from ctx.
func RootSizeContext(ctx context.Context, display string) (int, int, bool) {
	if ctx.Err() != nil {
		return 0, 0, false
	}
	if x, err := openX11(ctx, display); err == nil {
		w, h := x.width, x.height
		_ = x.Close()
		if w > 0 && h > 0 {
			return w, h, true
		}
	}
	if ctx.Err() != nil {
		return 0, 0, false
	}

	out, err := exec.CommandContext(ctx, "xwininfo", "-display", display, "-root").Output()
	if err != nil {
		return 0, 0, false
	}
	return rootSize(string(out))
}

// rootSize parses the "  Width:  W" / "  Height: H" lines from xwininfo's
// root-window dump. Both lines must parse for the size to be reported.
func rootSize(out string) (int, int, bool) {
	width, height := 0, 0
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := leadingInt(line, "Width:"); ok {
			width = v
		}
		if v, ok := leadingInt(line, "Height:"); ok {
			height = v
		}
	}
	if width <= 0 || height <= 0 {
		return 0, 0, false
	}
	return width, height, true
}

// leadingInt parses the integer after prefix in line, e.g. "Width: 1920".
func leadingInt(line, prefix string) (int, bool) {
	rest, ok := strings.CutPrefix(line, prefix)
	if !ok {
		return 0, false
	}
	v, err := strconv.Atoi(strings.TrimSpace(rest))
	if err != nil {
		return 0, false
	}
	return v, true
}

// WaitForWindowManager blocks until an EWMH-compliant window manager has
// registered with the X server, returning time spent waiting. Chromium
// negotiates CSD (no WM titlebar) at window-map time; if the WM isn't up yet,
// it later reparents the already-mapped window with default SSD decoration and
// a titlebar appears.
//
// If the deadline elapses, WaitForWindowManager still returns; callers can
// compare the returned duration against timeout to detect a miss.
func WaitForWindowManager(timeout time.Duration) time.Duration {
	start := time.Now()
	deadline := start.Add(timeout)
	for time.Now().Before(deadline) {
		if windowManagerReady(deadline) {
			return time.Since(start)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return time.Since(start)
}

// windowManagerReady reports whether a window manager owns the display, by
// reading the _NET_SUPPORTING_WM_CHECK property EWMH requires every conforming
// WM to set on the root window. Both probes draw from the caller's deadline.
//
// This is deliberately WM-agnostic. Searching for a specific WM process by name
// turns into a full-timeout stall the moment the image ships a different WM.
// _NET_ACTIVE_WINDOW is not usable here: it only exists once a client window
// has mapped, which is after the interval this check has to cover.
func windowManagerReady(deadline time.Time) bool {
	display := strings.TrimSpace(os.Getenv("DISPLAY"))
	if display == "" {
		display = ":1"
	}
	if ready, err := windowManagerReadyWire(display, deadline); err == nil {
		return ready
	}

	id, ok := readSupportingWindowID(deadline, "-root")
	if !ok {
		return false
	}

	// EWMH requires the supporting window to carry the same property. Checking
	// the window itself rejects the stale root property left after a WM exits.
	childID, ok := readSupportingWindowID(deadline, "-id", id)
	return ok && childID == id
}

func windowManagerReadyWire(display string, deadline time.Time) (bool, error) {
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	x, err := openX11(ctx, display)
	if err != nil {
		return false, err
	}
	defer x.Close()

	atom, err := x.internAtom("_NET_SUPPORTING_WM_CHECK", true)
	if err != nil {
		return false, err
	}
	if atom == 0 {
		return false, nil
	}

	winID, ok, err := x.getWindowProperty(x.rootWindow, atom)
	if err != nil || !ok {
		return false, err
	}

	childID, ok, err := x.getWindowProperty(winID, atom)
	if err != nil || !ok {
		return false, err
	}
	return childID == winID, nil
}

func readSupportingWindowID(deadline time.Time, args ...string) (string, bool) {
	args = append(args, "_NET_SUPPORTING_WM_CHECK")
	// Bound each probe so a wedged X server can't stall the poll past the
	// caller's deadline.
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	out, err := exec.CommandContext(ctx, "xprop", args...).Output()
	if err != nil {
		return "", false
	}
	return supportingWindowID(string(out))
}

// supportingWindowID extracts the window ID from `xprop
// _NET_SUPPORTING_WM_CHECK`. A set property prints `...: window id # 0x...`;
// an unset one prints `no such atom on any window.` and still exits 0, so the
// output has to be read rather than the exit code.
func supportingWindowID(out string) (string, bool) {
	_, id, found := strings.Cut(out, "window id # ")
	if !found {
		return "", false
	}
	id = strings.TrimSpace(id)
	if id == "" || id == "0x0" {
		return "", false
	}
	return id, true
}
