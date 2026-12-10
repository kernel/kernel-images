package chromiumflags

import (
	"path/filepath"
	"strings"
)

const DefaultUserDataDir = "/home/kernel/user-data"

// UserDataDir follows Chromium's last switch before the -- terminator.
func UserDataDir(flags []string) string {
	dir := DefaultUserDataDir
	for _, f := range flags {
		if f == "--" {
			break
		}
		key, val, _ := strings.Cut(f, "=")
		if key == "--user-data-dir" || key == "-user-data-dir" {
			dir = val
		}
	}
	if dir != "" {
		return filepath.Clean(dir)
	}
	return dir
}
