package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/kernel/kernel-images/server/lib/browserlocation"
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

	gotWorkArea := withSeededRestoreWorkArea([]string{"--start-maximized"}, 66, 32, 1854, 1048)
	wantWorkArea := []string{"--start-maximized", "--window-size=1854,1048", "--window-position=66,32"}
	if !reflect.DeepEqual(gotWorkArea, wantWorkArea) {
		t.Fatalf("withSeededRestoreWorkArea() = %#v, want %#v", gotWorkArea, wantWorkArea)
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

func TestStartupTimezone(t *testing.T) {
	values := map[string]string{"TZ": "America/Chicago", "KERNEL_BROWSER_TIMEZONE": "Europe/Berlin"}
	getenv := func(key string) string { return values[key] }
	state := []byte(`{"confirmed":true,"accepted":{"generation":2,"locale":"en-SG","languages":["en-SG","en"],"timezone":"Asia/Singapore"}}`)
	accepted := browserlocation.LoadState(func(string) ([]byte, error) { return state, nil }).StartupLocation()
	noState := browserlocation.LoadState(func(string) ([]byte, error) { return nil, os.ErrNotExist }).StartupLocation()
	if got := startupTimezone(getenv, accepted); got != "Asia/Singapore" {
		t.Fatalf("restart must keep the accepted timezone, got %s", got)
	}
	if got := startupTimezone(getenv, noState); got != "Europe/Berlin" {
		t.Fatalf("unexpected timezone: %s", got)
	}
	delete(values, "KERNEL_BROWSER_TIMEZONE")
	if got := startupTimezone(getenv, noState); got != "America/Chicago" {
		t.Fatalf("unexpected fallback timezone: %s", got)
	}
	delete(values, "TZ")
	if got := startupTimezone(getenv, noState); got != "" {
		t.Fatalf("unexpected empty timezone: %s", got)
	}
}

func TestWithAcceptedLanguages(t *testing.T) {
	flags := []string{"--lang=en-GB", "--accept-lang=en-GB,en", "--hide-scrollbars"}
	accepted := &browserlocation.AcceptedLocation{TimeZone: "Europe/Berlin", Languages: []string{"de-DE", "de"}}

	got := withAcceptedLanguages(flags, accepted)
	want := []string{"--lang=en-GB", "--hide-scrollbars", "--accept-lang=de-DE,de"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("restart must start with the accepted languages, got %v", got)
	}
	if got := withAcceptedLanguages(flags, nil); !reflect.DeepEqual(got, flags) {
		t.Fatalf("flags must be unchanged before a location is accepted, got %v", got)
	}
}

func TestLaunchSeedUsesConfirmedRecordOnly(t *testing.T) {
	const loc = `"accepted":{"generation":4294967297,"locale":"en-GB","languages":["en-GB","en"],"timezone":"GMT"}`
	for _, tc := range []struct{ state, want string }{
		{"{" + loc + "}", ""},
		{`{"confirmed":`, ""},
		{`{"confirmed":true, "accepted":{"generation":1,"timezone":"Invalid/Zone","locale":"en-GB","languages":["en-GB"]}}`, ""},
		{`{"confirmed":true,` + loc + "}", `KERNEL_SESSION_LOCATION={"generation":4294967297,"locale":"en-GB","acceptLanguages":"en-GB,en","timezone":"Etc/GMT"}`},
	} {
		got := browserlocation.LoadState(func(string) ([]byte, error) { return []byte(tc.state), nil }).StartupLocation()
		seed, err := locationSeed(got)
		if err != nil || seed != tc.want {
			t.Errorf("seed = %q, %v; want %q", seed, err, tc.want)
		}
	}
}

func TestBuildKernelExecEnv(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"HOME=/root",
		"USER=root",
		"DISPLAY=:0",
		"TZ=UTC",
	}
	seed := `KERNEL_SESSION_LOCATION={"generation":1,"locale":"en-GB"}`
	got := buildKernelExecEnv(buildBaseExecEnv(base, seed))

	wantContains := []string{
		"PATH=/usr/bin",
		"HOME=/home/kernel",
		"USER=kernel",
		"LOGNAME=kernel",
		"DISPLAY=:1",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/dbus/system_bus_socket",
		"PULSE_SERVER=" + pulseServer,
		"PULSE_SINK=" + pulseSink,
		"XDG_CONFIG_HOME=/home/kernel/.config",
		"XDG_CACHE_HOME=/home/kernel/.cache",
		seed,
	}
	for _, want := range wantContains {
		found := false
		for _, entry := range got {
			if entry == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected env to contain %q, got %v", want, got)
		}
	}
	for _, stale := range []string{"HOME=/root", "USER=root", "DISPLAY=:0", "TZ=UTC"} {
		for _, entry := range got {
			if entry == stale {
				t.Errorf("expected stale env %q to be removed or overwritten, got %v", stale, got)
			}
		}
	}
}

func TestDropPrivilegesWith(t *testing.T) {
	t.Run("root drops groups, gid, then uid", func(t *testing.T) {
		var order []string
		ops := privOps{
			getuid:  func() int { return 0 },
			geteuid: func() int { return 0 },
			getgid:  func() int { return 0 },
			getegid: func() int { return 0 },
			setgroups: func(gids []int) error {
				order = append(order, "setgroups")
				if !reflect.DeepEqual(gids, []int{1000, 44}) {
					t.Fatalf("unexpected gids: %v", gids)
				}
				return nil
			},
			setgid: func(gid int) error {
				order = append(order, "setgid")
				if gid != 1000 {
					t.Fatalf("unexpected gid: %d", gid)
				}
				return nil
			},
			setuid: func(uid int) error {
				order = append(order, "setuid")
				if uid != 1000 {
					t.Fatalf("unexpected uid: %d", uid)
				}
				return nil
			},
		}
		if err := dropPrivilegesWith(ops, 1000, 1000, []int{1000, 44}); err != nil {
			t.Fatalf("dropPrivilegesWith failed: %v", err)
		}
		if !reflect.DeepEqual(order, []string{"setgroups", "setgid", "setuid"}) {
			t.Fatalf("unexpected call order: %v", order)
		}
	})

	t.Run("non-root already running as kernel succeeds without syscalls", func(t *testing.T) {
		ops := privOps{
			getuid:    func() int { return 1000 },
			geteuid:   func() int { return 1000 },
			getgid:    func() int { return 1000 },
			getegid:   func() int { return 1000 },
			setgroups: func([]int) error { t.Fatal("setgroups should not be called"); return nil },
			setgid:    func(int) error { t.Fatal("setgid should not be called"); return nil },
			setuid:    func(int) error { t.Fatal("setuid should not be called"); return nil },
		}
		if err := dropPrivilegesWith(ops, 1000, 1000, []int{1000}); err != nil {
			t.Fatalf("expected nil error when already kernel, got %v", err)
		}
	})

	t.Run("non-root running as another user fails", func(t *testing.T) {
		ops := privOps{
			getuid:    func() int { return 2000 },
			geteuid:   func() int { return 2000 },
			getgid:    func() int { return 2000 },
			getegid:   func() int { return 2000 },
			setgroups: func([]int) error { t.Fatal("setgroups should not be called"); return nil },
			setgid:    func(int) error { t.Fatal("setgid should not be called"); return nil },
			setuid:    func(int) error { t.Fatal("setuid should not be called"); return nil },
		}
		if err := dropPrivilegesWith(ops, 1000, 1000, []int{1000}); err == nil {
			t.Fatal("expected error when non-root user does not match kernel")
		}
	})
}
