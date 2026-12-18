package zstdutil

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// UntarZstdOwned extracts into an empty, private staging directory on Linux.
// The caller must discard the directory on error. Keep the root private until
// every entry is written, even when the archive contains writable directories.
func UntarZstdOwned(r io.Reader, destDir string, stripComponents, uid, gid int) error {
	root, err := os.OpenFile(destDir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer root.Close()
	var stat unix.Stat_t
	if err := unix.Fstat(int(root.Fd()), &stat); err != nil {
		return err
	}
	if stat.Mode&0077 != 0 || int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("expected private staging directory: %s", destDir)
	}
	if _, err := root.Readdirnames(1); err != io.EOF {
		if err != nil {
			return err
		}
		return fmt.Errorf("expected empty staging directory: %s", destDir)
	}

	// Pin the staging directory even if its parent is writable by another user.
	base := fmt.Sprintf("/proc/self/fd/%d", root.Fd())
	owner := &archiveOwner{uid: uid, gid: gid, dirs: map[string]bool{base: true}}
	if err := untarZstd(r, base, stripComponents, owner); err != nil {
		return err
	}
	return root.Chown(uid, gid)
}

type archiveOwner struct {
	uid, gid int
	dirs     map[string]bool
}

// Only reuse directories created by this extraction. Mkdir (not MkdirAll)
// rejects an existing symlink at any component. As with MkdirAll, the first
// entry to create a directory determines its mode, including implicit parents.
func (o *archiveOwner) mkdirAll(path string, mode os.FileMode) error {
	if o == nil {
		return os.MkdirAll(path, mode)
	}
	if len(path) >= unix.PathMax {
		return &os.PathError{Op: "mkdir", Path: path, Err: unix.ENAMETOOLONG}
	}
	if o.dirs[path] {
		return nil
	}
	if err := o.mkdirAll(filepath.Dir(path), mode); err != nil {
		return err
	}
	if err := os.Mkdir(path, mode); err != nil {
		return err
	}
	o.dirs[path] = true
	return os.Lchown(path, o.uid, o.gid)
}

func (o *archiveOwner) remove(path string) {
	if os.Remove(path) == nil && o != nil {
		delete(o.dirs, path)
	}
}
