package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRestoreInterruptedProfileSwapBeforeUserDirSetup(t *testing.T) {
	parent := t.TempDir()
	userDataDir := filepath.Join(parent, "user-data")
	backupDir := filepath.Join(parent, ".user-data-old-123456789")
	stagingDir := filepath.Join(parent, ".user-data-new-987654321")

	require.NoError(t, os.MkdirAll(backupDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(backupDir, "Local State"), []byte("previous"), 0o644))
	require.NoError(t, os.MkdirAll(stagingDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stagingDir, "Local State"), []byte("incoming"), 0o644))

	// Wrapper restores the missing user-data directory before prepareUserDirs /
	// Chromium start can create an empty directory in its place.
	restoreInterruptedProfileSwap(userDataDir)
	require.NoError(t, os.MkdirAll(userDataDir, 0o755))

	got, err := os.ReadFile(filepath.Join(userDataDir, "Local State"))
	require.NoError(t, err)
	require.Equal(t, "previous", string(got))

	_, err = os.Stat(backupDir)
	require.True(t, os.IsNotExist(err))
}
