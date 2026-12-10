package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/kernel/kernel-images/server/lib/chromiumflags"
)

func TestWithSeededRestoreBounds(t *testing.T) {
	tests := []struct {
		name   string
		flags  []string
		width  int
		height int
		want   []string
	}{
		{
			name:   "start-maximized gets root-sized bounds",
			flags:  []string{"--start-maximized", "--test-type"},
			width:  1920,
			height: 1080,
			want:   []string{"--start-maximized", "--test-type", "--window-size=1920,1080", "--window-position=0,0"},
		},
		{
			name:   "not maximized keeps chromium's own startup geometry",
			flags:  []string{"--test-type"},
			width:  1920,
			height: 1080,
			want:   []string{"--test-type"},
		},
		{
			name:   "kiosk is left alone",
			flags:  []string{"--kiosk", "--start-maximized"},
			width:  1920,
			height: 1080,
			want:   []string{"--kiosk", "--start-maximized"},
		},
		{
			name:   "explicit window-size keeps its geometry",
			flags:  []string{"--start-maximized", "--window-size=1440,900"},
			width:  1920,
			height: 1080,
			want:   []string{"--start-maximized", "--window-size=1440,900"},
		},
		{
			name:   "explicit window-position keeps its geometry",
			flags:  []string{"--start-maximized", "--window-position=100,50"},
			width:  1920,
			height: 1080,
			want:   []string{"--start-maximized", "--window-position=100,50"},
		},
		{
			name:   "unreadable root size skips seeding",
			flags:  []string{"--start-maximized"},
			width:  0,
			height: 0,
			want:   []string{"--start-maximized"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := withSeededRestoreBounds(tt.flags, tt.width, tt.height)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("withSeededRestoreBounds() mismatch:\n got: %#v\nwant: %#v", got, tt.want)
			}
		})
	}
}

func TestWithDefaultPrivateNetworkBypass(t *testing.T) {
	tests := []struct {
		name  string
		flags []string
		want  []string
	}{
		{
			name: "image default",
			want: []string{defaultPrivateNetworkBypassFlag},
		},
		{
			name:  "default follows unrelated flags",
			flags: []string{"--kiosk"},
			want:  []string{"--kiosk", defaultPrivateNetworkBypassFlag},
		},
		{
			name:  "custom list replaces image default",
			flags: []string{"--proxy-bypass-list=preview.internal"},
			want:  []string{"--proxy-bypass-list=preview.internal"},
		},
		{
			name:  "explicit empty list clears image default",
			flags: []string{"--proxy-bypass-list="},
			want:  []string{"--proxy-bypass-list="},
		},
		{
			name:  "bare empty list clears image default",
			flags: []string{"--proxy-bypass-list"},
			want:  []string{"--proxy-bypass-list"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := withDefaultPrivateNetworkBypass(tt.flags)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("withDefaultPrivateNetworkBypass() mismatch:\n got: %#v\nwant: %#v", got, tt.want)
			}
		})
	}
}

func TestDefaultPrivateNetworkBypassPreservesRuntimePrecedence(t *testing.T) {
	configured := chromiumflags.MergeFlagsWithRuntimeTokens(
		"--proxy-bypass-list=preview.internal",
		[]string{defaultPrivateNetworkBypassFlag},
	)
	got := withDefaultPrivateNetworkBypass(configured)
	want := []string{
		"--proxy-bypass-list=preview.internal",
		defaultPrivateNetworkBypassFlag,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("runtime precedence changed:\n got: %#v\nwant: %#v", got, want)
	}
}

func TestExecLookPath(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "mybin")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write bin: %v", err)
	}
	oldPath := os.Getenv("PATH")
	defer func() { _ = os.Setenv("PATH", oldPath) }()
	if err := os.Setenv("PATH", dir); err != nil {
		t.Fatalf("set PATH: %v", err)
	}

	// lookPath should find by PATH
	if p, err := exec.LookPath("mybin"); err != nil || p != bin {
		t.Fatalf("lookPath failed: p=%q err=%v", p, err)
	}

	// execLookPath should return input when absolute
	if p, err := execLookPath(bin); err != nil || p != bin {
		t.Fatalf("execLookPath absolute failed: p=%q err=%v", p, err)
	}

	// execLookPath should resolve by PATH for bare names
	if p, err := execLookPath("mybin"); err != nil || p != bin {
		t.Fatalf("execLookPath PATH search failed: p=%q err=%v", p, err)
	}
}

func TestWithoutEnvironmentVariable(t *testing.T) {
	got := withoutEnvironmentVariable([]string{"A=1", "TZ=", "B=2"}, "TZ")
	if !reflect.DeepEqual(got, []string{"A=1", "B=2"}) {
		t.Fatalf("unexpected env: %v", got)
	}
}
