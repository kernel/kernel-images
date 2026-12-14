package x11

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDesktopMarginsForEnv(t *testing.T) {
	tests := []struct {
		name      string
		width     int
		height    int
		layoutEnv string
		want      Margins
	}{
		{
			name:   "1920x1080 default uses GNOME top bar and left dock",
			width:  1920,
			height: 1080,
			want:   Margins{Top: 32, Bottom: 0, Left: 66, Right: 0},
		},
		{
			name:   "non-1920x1080 desktop uses top bar only",
			width:  1440,
			height: 900,
			want:   Margins{Top: 32, Bottom: 0, Left: 0, Right: 0},
		},
		{
			name:      "layout env none disables margins",
			width:     1920,
			height:    1080,
			layoutEnv: "none",
			want:      Margins{},
		},
		{
			name:   "small viewport has no margins",
			width:  800,
			height: 600,
			want:   Margins{},
		},
		{
			name:   "portrait mobile viewport has no margins",
			width:  390,
			height: 844,
			want:   Margins{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := DesktopMarginsForEnv(tt.width, tt.height, tt.layoutEnv)
			if got != tt.want {
				t.Fatalf("DesktopMarginsForEnv(%d, %d, %q) = %+v, want %+v",
					tt.width, tt.height, tt.layoutEnv, got, tt.want)
			}
		})
	}
}

func TestMarginsWorkArea(t *testing.T) {
	m := Margins{Top: 32, Bottom: 0, Left: 66, Right: 0}
	x, y, w, h := m.WorkArea(1920, 1080)
	if x != 66 || y != 32 || w != 1854 || h != 1048 {
		t.Fatalf("1920x1080 work area = (%d, %d, %d, %d), want (66, 32, 1854, 1048)", x, y, w, h)
	}
}

func TestParseNetWorkArea(t *testing.T) {
	tests := []struct {
		name string
		out  string
		want [4]int
		ok   bool
	}{
		{
			name: "gnome workarea",
			out:  "_NET_WORKAREA(CARDINAL) = 66, 32, 1854, 1048, 66, 32, 1854, 1048\n",
			want: [4]int{66, 32, 1854, 1048},
			ok:   true,
		},
		{
			name: "missing property",
			out:  "_NET_WORKAREA:  not found.\n",
			ok:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			x, y, w, h, ok := parseNetWorkArea(tt.out)
			if ok != tt.ok {
				t.Fatalf("ok = %t, want %t", ok, tt.ok)
			}
			if ok && [4]int{x, y, w, h} != tt.want {
				t.Fatalf("got %v, want %v", [4]int{x, y, w, h}, tt.want)
			}
		})
	}
}

func TestRenderAndWriteOpenboxMargins(t *testing.T) {
	const baseXML = `<?xml version="1.0" encoding="UTF-8"?>
<openbox_config xmlns="http://openbox.org/3.4/rc">
  <!-- <margins><top>999</top></margins> -->
  <dock>
    <noStrut>yes</noStrut>
  </dock>
</openbox_config>
`
	dir := t.TempDir()
	cfg := filepath.Join(dir, "rc.xml")
	if err := os.WriteFile(cfg, []byte(baseXML), 0o644); err != nil {
		t.Fatal(err)
	}

	m := Margins{Top: 32, Bottom: 0, Left: 66, Right: 0}
	changed, err := WriteOpenboxMargins(cfg, m)
	if err != nil || !changed {
		t.Fatalf("first WriteOpenboxMargins: changed=%t err=%v", changed, err)
	}
	raw, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "<!-- <margins><top>999</top></margins> -->") {
		t.Fatalf("commented margins block was mutated:\n%s", string(raw))
	}
	if !strings.Contains(string(raw), "<top>32</top>") || !strings.Contains(string(raw), "<left>66</left>") {
		t.Fatalf("missing margins in:\n%s", string(raw))
	}

	changed, err = WriteOpenboxMargins(cfg, m)
	if err != nil || changed {
		t.Fatalf("idempotent WriteOpenboxMargins: changed=%t err=%v", changed, err)
	}
}

func TestApplyOpenboxMarginsNoopWhenAlreadyConverged(t *testing.T) {
	const baseXML = `<?xml version="1.0" encoding="UTF-8"?>
<openbox_config xmlns="http://openbox.org/3.4/rc">
  <margins>
    <top>32</top>
    <bottom>0</bottom>
    <left>66</left>
    <right>0</right>
  </margins>
</openbox_config>
`
	dir := t.TempDir()
	cfg := filepath.Join(dir, "rc.xml")
	if err := os.WriteFile(cfg, []byte(baseXML), 0o644); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	reconfMarker := filepath.Join(dir, "reconfigured")
	if err := os.WriteFile(filepath.Join(binDir, "xprop"), []byte("#!/bin/sh\necho '_NET_WORKAREA(CARDINAL) = 66, 32, 1854, 1048'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "openbox"), []byte("#!/bin/sh\ntouch "+reconfMarker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	m := Margins{Top: 32, Bottom: 0, Left: 66, Right: 0}
	changed, err := ApplyOpenboxMargins(context.Background(), ":1", cfg, m, 1920, 1080)
	if err != nil {
		t.Fatalf("ApplyOpenboxMargins error: %v", err)
	}
	if changed {
		t.Fatalf("expected changed=false when rc.xml and _NET_WORKAREA already match")
	}
	if _, err := os.Stat(reconfMarker); !os.IsNotExist(err) {
		t.Fatalf("openbox --reconfigure should not have been called when already converged")
	}
}
