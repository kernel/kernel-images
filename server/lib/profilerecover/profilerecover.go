// Package profilerecover coordinates atomic profile directory swaps and
// crash-recovery restoration of the Chromium user-data directory.
package profilerecover

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	DefaultUserDataDir = "/home/kernel/user-data"
	OldBackupPrefix    = ".user-data-old-"
	NewStagingPrefix   = ".user-data-new-"
)

// renameExchangeFn is a package variable so tests can exercise the two-rename
// fallback even on filesystems that support renameat2(RENAME_EXCHANGE).
var renameExchangeFn = renameExchange

// RestoreMissingProfile restores the newest .user-data-old-* directory back to
// userDataDir when userDataDir does not exist (for example after an abrupt
// crash between two-rename fallback steps). It returns the source path that
// was restored, or empty string if no restoration was needed.
func RestoreMissingProfile(userDataDir string) (string, error) {
	if _, err := os.Stat(userDataDir); err == nil {
		return "", nil
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("stat %s: %w", userDataDir, err)
	}

	parent := filepath.Dir(userDataDir)
	entries, err := os.ReadDir(parent)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("read %s: %w", parent, err)
	}

	var oldBackups []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), OldBackupPrefix) && entry.IsDir() {
			oldBackups = append(oldBackups, filepath.Join(parent, entry.Name()))
		}
	}
	if len(oldBackups) == 0 {
		return "", nil
	}

	newestPath := oldBackups[NewestBackupIndex(oldBackups)]
	if err := os.Rename(newestPath, userDataDir); err != nil {
		return "", fmt.Errorf("restore %s to %s: %w", newestPath, userDataDir, err)
	}
	return newestPath, nil
}

// SwapDir replaces liveDir with preparedDir and returns the displaced backup
// directory path (if liveDir existed). On Linux filesystems that support
// renameat2(RENAME_EXCHANGE), the swap happens atomically in a single syscall
// with no missing-liveDir window; otherwise it falls back to a two-step rename
// with best-effort rollback.
func SwapDir(preparedDir, liveDir string) (string, error) {
	if preparedDir == "" {
		return "", nil
	}
	parent := filepath.Dir(liveDir)
	backupDir := filepath.Join(parent, fmt.Sprintf("%s%d", OldBackupPrefix, time.Now().UnixNano()))

	if _, err := os.Stat(liveDir); err == nil {
		err = renameExchangeFn(preparedDir, liveDir)
		if err == nil {
			// liveDir now holds the new profile and preparedDir holds the old
			// profile. Rename preparedDir to backupDir so orphan reaping and
			// callers see the standard .user-data-old-* name.
			if rerr := os.Rename(preparedDir, backupDir); rerr != nil {
				return preparedDir, nil
			}
			return backupDir, nil
		}
		if !isRenameExchangeUnsupported(err) {
			return "", fmt.Errorf("exchange user-data: %w", err)
		}

		// Two-rename fallback for filesystems without RENAME_EXCHANGE.
		if err := os.Rename(liveDir, backupDir); err != nil {
			return "", fmt.Errorf("backup user-data: %w", err)
		}
		if err := os.Rename(preparedDir, liveDir); err != nil {
			_ = os.Rename(backupDir, liveDir)
			return "", fmt.Errorf("replace user-data: %w", err)
		}
		return backupDir, nil
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("stat user-data: %w", err)
	}

	if err := os.Rename(preparedDir, liveDir); err != nil {
		return "", fmt.Errorf("replace user-data: %w", err)
	}
	return "", nil
}

func isRenameExchangeUnsupported(err error) bool {
	return errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.EINVAL) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.EXDEV)
}

// NewestBackupIndex returns the index of the newest .user-data-old-* path,
// preferring the highest numeric UnixNano suffix and falling back to
// lexicographical order.
func NewestBackupIndex(paths []string) int {
	bestIdx := 0
	bestTS, bestHasTS := parseBackupTimestamp(paths[0])
	for i := 1; i < len(paths); i++ {
		ts, hasTS := parseBackupTimestamp(paths[i])
		if hasTS && (!bestHasTS || ts > bestTS) {
			bestIdx, bestTS, bestHasTS = i, ts, true
		} else if !hasTS && !bestHasTS && filepath.Base(paths[i]) > filepath.Base(paths[bestIdx]) {
			bestIdx = i
		}
	}
	return bestIdx
}

func parseBackupTimestamp(path string) (int64, bool) {
	suffix := strings.TrimPrefix(filepath.Base(path), OldBackupPrefix)
	ts, err := strconv.ParseInt(suffix, 10, 64)
	if err != nil {
		return 0, false
	}
	return ts, true
}
