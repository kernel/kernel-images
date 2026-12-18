package x11

import (
	"encoding/binary"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestSupportingWindowID(t *testing.T) {
	tests := []struct {
		name string
		out  string
		want string
		ok   bool
	}{
		{
			name: "property set by a running WM",
			out:  "_NET_SUPPORTING_WM_CHECK(WINDOW): window id # 0x20000e\n",
			want: "0x20000e",
			ok:   true,
		},
		{
			// xprop exits 0 in this case, so the exit code alone is not enough
			// to tell "no WM" from "WM present".
			name: "no window manager has claimed the display",
			out:  "_NET_SUPPORTING_WM_CHECK:  no such atom on any window.\n",
			ok:   false,
		},
		{
			name: "zero window ID",
			out:  "_NET_SUPPORTING_WM_CHECK(WINDOW): window id # 0x0\n",
			ok:   false,
		},
		{
			name: "empty output",
			out:  "",
			ok:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := supportingWindowID(tt.out)
			if got != tt.want || ok != tt.ok {
				t.Errorf("got (%q, %v), want (%q, %v) for %q", got, ok, tt.want, tt.ok, tt.out)
			}
		})
	}
}

func TestRootSize(t *testing.T) {
	tests := []struct {
		name   string
		out    string
		width  int
		height int
		ok     bool
	}{
		{
			name: "root dump",
			out: `xwininfo: Window id: 0x572 (the root window) (has no name)

  Absolute upper-left X:  0
  Absolute upper-left Y:  0
  Width: 1920
  Height: 1080
  Depth: 24
`,
			width:  1920,
			height: 1080,
			ok:     true,
		},
		{
			name: "xwininfo failure output",
			out:  "xwininfo: unable to open display :1\n",
			ok:   false,
		},
		{
			// Both dimensions must be present; a partial dump is not a size.
			name: "width without height",
			out: `  Width: 1920
`,
			ok: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, h, ok := rootSize(tt.out)
			if ok != tt.ok || (ok && (w != tt.width || h != tt.height)) {
				t.Errorf("got (%d, %d, %v), want (%d, %d, %v) for %q", w, h, ok, tt.width, tt.height, tt.ok, tt.out)
			}
		})
	}
}

type fakeX11Config struct {
	rootWindow uint32
	width      uint16
	height     uint16
	atom       uint32
	rootProp   uint32
	childProp  uint32
	childError bool
}

func startFakeX11Server(t *testing.T, displayNum string, cfg fakeX11Config) {
	t.Helper()
	dir := t.TempDir()
	prevDir := x11SocketDir
	x11SocketDir = dir
	t.Cleanup(func() { x11SocketDir = prevDir })

	ln, err := net.Listen("unix", filepath.Join(dir, "X"+displayNum))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go handleFakeX11Conn(conn, cfg)
		}
	}()
}

func handleFakeX11Conn(conn net.Conn, cfg fakeX11Config) {
	defer conn.Close()
	var setup [12]byte
	if _, err := io.ReadFull(conn, setup[:]); err != nil {
		return
	}

	// Build minimal valid X11 setup reply: 32 fixed + 4 vendor ("test") + 0 formats + 40 screen.
	vendor := []byte("test")
	screen := make([]byte, 40)
	binary.LittleEndian.PutUint32(screen[0:4], cfg.rootWindow)
	binary.LittleEndian.PutUint16(screen[20:22], cfg.width)
	binary.LittleEndian.PutUint16(screen[22:24], cfg.height)

	body := make([]byte, 32+len(vendor)+len(screen))
	binary.LittleEndian.PutUint16(body[16:18], uint16(len(vendor)))
	body[20] = 1 // numScreens
	body[21] = 0 // numFormats
	copy(body[32:], vendor)
	copy(body[32+len(vendor):], screen)

	var hdr [8]byte
	hdr[0] = 1 // Success
	binary.LittleEndian.PutUint16(hdr[2:4], 11)
	binary.LittleEndian.PutUint16(hdr[6:8], uint16(len(body)/4))
	if _, err := conn.Write(append(hdr[:], body...)); err != nil {
		return
	}

	for {
		var reqHdr [4]byte
		if _, err := io.ReadFull(conn, reqHdr[:]); err != nil {
			return
		}
		opcode := reqHdr[0]
		reqWords := int(binary.LittleEndian.Uint16(reqHdr[2:4]))
		rest := make([]byte, (reqWords-1)*4)
		if _, err := io.ReadFull(conn, rest); err != nil {
			return
		}

		switch opcode {
		case 16: // InternAtom
			var reply [32]byte
			reply[0] = 1
			binary.LittleEndian.PutUint32(reply[8:12], cfg.atom)
			if _, err := conn.Write(reply[:]); err != nil {
				return
			}
		case 20: // GetProperty
			win := binary.LittleEndian.Uint32(rest[0:4])
			if win != cfg.rootWindow && cfg.childError {
				var errPkt [32]byte
				errPkt[0] = 0 // Error
				errPkt[1] = 3 // BadWindow
				if _, err := conn.Write(errPkt[:]); err != nil {
					return
				}
				continue
			}
			var val uint32
			if win == cfg.rootWindow {
				val = cfg.rootProp
			} else {
				val = cfg.childProp
			}
			var reply [32]byte
			reply[0] = 1
			if val == 0 {
				if _, err := conn.Write(reply[:]); err != nil {
					return
				}
				continue
			}
			reply[1] = 32                                  // format
			binary.LittleEndian.PutUint32(reply[4:8], 1)   // 1 extra 4-byte word
			binary.LittleEndian.PutUint32(reply[8:12], 33) // XA_WINDOW
			binary.LittleEndian.PutUint32(reply[16:20], 1) // valueLen
			var data [4]byte
			binary.LittleEndian.PutUint32(data[:], val)
			if _, err := conn.Write(append(reply[:], data[:]...)); err != nil {
				return
			}
		default:
			return
		}
	}
}

func TestRootSizeWireProtocol(t *testing.T) {
	startFakeX11Server(t, "9", fakeX11Config{
		rootWindow: 0x572,
		width:      1920,
		height:     1080,
	})
	w, h, ok := RootSize(":9", time.Second)
	if !ok || w != 1920 || h != 1080 {
		t.Fatalf("RootSize(:9) = (%d, %d, %v), want (1920, 1080, true)", w, h, ok)
	}
}

func TestWindowManagerReadyWireProtocol(t *testing.T) {
	t.Run("wm registered and supporting window matches", func(t *testing.T) {
		startFakeX11Server(t, "9", fakeX11Config{
			rootWindow: 0x572,
			width:      1920,
			height:     1080,
			atom:       300,
			rootProp:   0x20000e,
			childProp:  0x20000e,
		})
		t.Setenv("DISPLAY", ":9")
		if !windowManagerReady(time.Now().Add(time.Second)) {
			t.Fatal("expected windowManagerReady to be true")
		}
	})

	t.Run("atom missing returns false", func(t *testing.T) {
		startFakeX11Server(t, "9", fakeX11Config{
			rootWindow: 0x572,
			width:      1920,
			height:     1080,
			atom:       0,
		})
		t.Setenv("DISPLAY", ":9")
		if windowManagerReady(time.Now().Add(time.Second)) {
			t.Fatal("expected windowManagerReady to be false when atom is missing")
		}
	})

	t.Run("stale supporting window BadWindow returns false", func(t *testing.T) {
		startFakeX11Server(t, "9", fakeX11Config{
			rootWindow: 0x572,
			width:      1920,
			height:     1080,
			atom:       300,
			rootProp:   0x20000e,
			childError: true,
		})
		t.Setenv("DISPLAY", ":9")
		if windowManagerReady(time.Now().Add(time.Second)) {
			t.Fatal("expected windowManagerReady to be false on BadWindow")
		}
	})

	t.Run("mismatched child supporting window returns false", func(t *testing.T) {
		startFakeX11Server(t, "9", fakeX11Config{
			rootWindow: 0x572,
			width:      1920,
			height:     1080,
			atom:       300,
			rootProp:   0x20000e,
			childProp:  0x999999,
		})
		t.Setenv("DISPLAY", ":9")
		if windowManagerReady(time.Now().Add(time.Second)) {
			t.Fatal("expected windowManagerReady to be false when child property mismatches")
		}
	})
}
