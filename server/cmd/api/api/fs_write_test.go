package api

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"
)

type fakeInfo struct{ mode os.FileMode }

func (i fakeInfo) Name() string       { return "f" }
func (i fakeInfo) Size() int64        { return 0 }
func (i fakeInfo) Mode() os.FileMode  { return i.mode }
func (i fakeInfo) ModTime() time.Time { return time.Time{} }
func (i fakeInfo) IsDir() bool        { return i.mode.IsDir() }
func (i fakeInfo) Sys() any           { return nil }

// fakeTarget records the calls prepareWriteTarget makes, and can fail one of them.
type fakeTarget struct {
	mode        os.FileMode
	calls       []string
	failChmod   int // fail the nth chmod call (1-based), 0 for never
	failTrunc   bool
	failStat    bool
	chmodsSoFar int
}

func (f *fakeTarget) Stat() (os.FileInfo, error) {
	if f.failStat {
		return nil, errors.New("stat failed")
	}
	return fakeInfo{f.mode}, nil
}

func (f *fakeTarget) Chmod(m os.FileMode) error {
	f.calls = append(f.calls, fmt.Sprintf("chmod %v", m))
	f.chmodsSoFar++
	if f.failChmod == f.chmodsSoFar {
		return errors.New("chmod failed")
	}
	return nil
}

func (f *fakeTarget) Truncate(int64) error {
	f.calls = append(f.calls, "truncate")
	if f.failTrunc {
		return errors.New("truncate failed")
	}
	return nil
}

// TestPrepareWriteTargetOrder pins the order of chmod and truncate: bits the new mode
// removes are dropped before the content is truncated (so a chmod that removes bits, or only
// checks ownership, fails before any content is lost, and old content is never visible under a
// looser mode), and bits it adds are set afterwards.
func TestPrepareWriteTargetOrder(t *testing.T) {
	t.Parallel()

	mode := func(m os.FileMode) *os.FileMode { return &m }
	tests := []struct {
		name string
		cur  os.FileMode
		want *os.FileMode
		// calls is the expected call sequence
		calls []string
	}{
		{"no mode truncates only", 0o644, nil, []string{"truncate"}},
		{"same mode skips chmod", 0o644, mode(0o644), []string{"truncate"}},
		{"tighten chmods before truncate", 0o644, mode(0o600), []string{"chmod -rw-------", "truncate"}},
		{"widen checks ownership, truncates, then widens", 0o600, mode(0o644), []string{"chmod -rw-------", "truncate", "chmod -rw-r--r--"}},
		{"mixed drops then adds", 0o640, mode(0o604), []string{"chmod -rw-------", "truncate", "chmod -rw----r--"}},
		{"clears special bits before truncate", os.ModeSetuid | 0o755, mode(0o755), []string{"chmod -rwxr-xr-x", "truncate"}},
		{"special bits are kept without a mode", os.ModeSetuid | 0o755, nil, []string{"truncate"}},
		{"bits outside the chmod mask are ignored", 0o755, mode(0o1755), []string{"truncate"}},
		{"umask-masked create is widened", 0o755, mode(0o777), []string{"chmod -rwxr-xr-x", "truncate", "chmod -rwxrwxrwx"}},
		{"device is left alone with a mode", os.ModeDevice | os.ModeCharDevice | 0o666, mode(0o600), nil},
		{"device is left alone without a mode", os.ModeNamedPipe | 0o666, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeTarget{mode: tt.cur}
			if err := prepareWriteTarget(f, tt.want); err != nil {
				t.Fatalf("prepareWriteTarget: %v", err)
			}
			if !reflect.DeepEqual(f.calls, tt.calls) {
				t.Fatalf("calls = %q, want %q", f.calls, tt.calls)
			}
		})
	}
}

// TestPrepareWriteTargetFailures verifies that a chmod that fails before the truncate leaves
// the content alone, that a failing final chmod happens after it, and that every failure is
// reported.
func TestPrepareWriteTargetFailures(t *testing.T) {
	t.Parallel()

	mode := func(m os.FileMode) *os.FileMode { return &m }
	t.Run("first chmod fails before truncate", func(t *testing.T) {
		t.Parallel()
		f := &fakeTarget{mode: 0o600, failChmod: 1}
		if err := prepareWriteTarget(f, mode(0o644)); err == nil {
			t.Fatal("expected an error")
		}
		if want := []string{"chmod -rw-------"}; !reflect.DeepEqual(f.calls, want) {
			t.Fatalf("calls = %q, want %q (no truncate after a failed chmod)", f.calls, want)
		}
	})
	t.Run("truncate fails", func(t *testing.T) {
		t.Parallel()
		f := &fakeTarget{mode: 0o644, failTrunc: true}
		if err := prepareWriteTarget(f, mode(0o600)); err == nil {
			t.Fatal("expected an error")
		}
		if want := []string{"chmod -rw-------", "truncate"}; !reflect.DeepEqual(f.calls, want) {
			t.Fatalf("calls = %q, want %q", f.calls, want)
		}
	})
	t.Run("final chmod fails after the file is emptied", func(t *testing.T) {
		t.Parallel()
		f := &fakeTarget{mode: 0o600, failChmod: 2}
		if err := prepareWriteTarget(f, mode(0o644)); err == nil {
			t.Fatal("expected an error")
		}
		if want := []string{"chmod -rw-------", "truncate", "chmod -rw-r--r--"}; !reflect.DeepEqual(f.calls, want) {
			t.Fatalf("calls = %q, want %q", f.calls, want)
		}
	})
	t.Run("stat fails before anything is changed", func(t *testing.T) {
		t.Parallel()
		f := &fakeTarget{mode: 0o644, failStat: true}
		if err := prepareWriteTarget(f, mode(0o600)); err == nil {
			t.Fatal("expected an error")
		}
		if len(f.calls) != 0 {
			t.Fatalf("calls = %q, want none", f.calls)
		}
	})
}
