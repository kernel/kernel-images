package api

import "os"

// writeTarget is the subset of *os.File that prepareWriteTarget uses.
type writeTarget interface {
	Stat() (os.FileInfo, error)
	Chmod(os.FileMode) error
	Truncate(int64) error
}

// fileModeBits is the set of mode bits os.Chmod honors.
const fileModeBits = os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky

// prepareWriteTarget truncates f before its body is written and, when mode is
// non-nil, applies it exactly (regardless of umask). Only regular files are
// touched: devices, FIFOs and ttys reject ftruncate and must not be chmodded.
//
// Order matters. A chmod failure must happen before any content is lost, and the
// old content must never be visible under a looser mode than the one it was
// written with. So bits the new mode removes are dropped first (which also checks
// ownership), then the file is truncated, then bits the new mode adds are set.
func prepareWriteTarget(f writeTarget, mode *os.FileMode) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}

	cur := info.Mode() & fileModeBits
	var want os.FileMode
	if mode != nil {
		want = *mode & fileModeBits
	} else {
		want = cur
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
