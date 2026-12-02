package api

import "os"

// writeTarget is the subset of *os.File that prepareWriteTarget uses. It exists so tests
// can record the order of calls and inject failures that a real file cannot show.
type writeTarget interface {
	Stat() (os.FileInfo, error)
	Chmod(os.FileMode) error
	Truncate(int64) error
}

// fileModeBits is the set of mode bits os.Chmod honors.
const fileModeBits = os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky

// prepareWriteTarget truncates f before its body is written and, when mode is non-nil,
// sets its permission bits to mode regardless of umask. That also clears setuid, setgid
// and sticky, which fileModeBits includes and mode never carries. Only regular files are
// touched: devices, FIFOs and ttys reject ftruncate and must not be chmodded.
//
// Order matters. Bits the new mode removes are dropped first, which also checks
// ownership, so a chmod that is going to fail normally fails before any content is lost.
// The file is then truncated, and bits the new mode adds are set last, so old content is
// never visible under a looser mode than it had. If that final chmod fails, the file is
// left empty with the tightened mode and the caller must not write the body.
//
// The current mode is read once and not locked: concurrent writers to the same path with
// different modes can race, as their truncates and writes already can.
func prepareWriteTarget(f writeTarget, mode *os.FileMode) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}

	cur := info.Mode() & fileModeBits
	want := cur
	if mode != nil {
		want = *mode & fileModeBits
	}

	if want != cur {
		if err := f.Chmod(cur & want); err != nil {
			return err
		}
	}
	if err := f.Truncate(0); err != nil {
		return err
	}
	if cur&want != want {
		return f.Chmod(want)
	}
	return nil
}
