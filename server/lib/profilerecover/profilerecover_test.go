package profilerecover

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSwapDir(t *testing.T) {
	cases := []struct {
		name        string
		exchangeErr error
	}{
		{name: "atomic_exchange"},
		{name: "two_rename_fallback_enosys", exchangeErr: syscall.ENOSYS},
		{name: "two_rename_fallback_other_errno", exchangeErr: syscall.EPERM},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.exchangeErr != nil {
				prev := renameExchangeFn
				renameExchangeFn = func(_, _ string) error { return tc.exchangeErr }
				t.Cleanup(func() { renameExchangeFn = prev })
			}

			parent := t.TempDir()
			liveDir := filepath.Join(parent, "user-data")
			preparedDir := filepath.Join(parent, ".user-data-new-1")

			require.NoError(t, os.MkdirAll(liveDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(liveDir, "Local State"), []byte("previous"), 0o644))
			require.NoError(t, os.MkdirAll(preparedDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(preparedDir, "Local State"), []byte("incoming"), 0o644))

			backupDir, err := SwapDir(preparedDir, liveDir)
			require.NoError(t, err)

			gotLive, err := os.ReadFile(filepath.Join(liveDir, "Local State"))
			require.NoError(t, err)
			require.Equal(t, "incoming", string(gotLive))

			require.Contains(t, filepath.Base(backupDir), OldBackupPrefix)
			gotBackup, err := os.ReadFile(filepath.Join(backupDir, "Local State"))
			require.NoError(t, err)
			require.Equal(t, "previous", string(gotBackup))

			_, err = os.Stat(preparedDir)
			require.True(t, os.IsNotExist(err))
		})
	}

	t.Run("no_existing_live_dir", func(t *testing.T) {
		parent := t.TempDir()
		liveDir := filepath.Join(parent, "user-data")
		preparedDir := filepath.Join(parent, ".user-data-new-1")

		require.NoError(t, os.MkdirAll(preparedDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(preparedDir, "Local State"), []byte("incoming"), 0o644))

		backupDir, err := SwapDir(preparedDir, liveDir)
		require.NoError(t, err)
		require.Empty(t, backupDir)

		gotLive, err := os.ReadFile(filepath.Join(liveDir, "Local State"))
		require.NoError(t, err)
		require.Equal(t, "incoming", string(gotLive))
	})
}

func TestRestoreMissingProfile(t *testing.T) {
	parent := t.TempDir()
	liveDir := filepath.Join(parent, "user-data")
	older := filepath.Join(parent, ".user-data-old-100")
	newest := filepath.Join(parent, ".user-data-old-200")
	staging := filepath.Join(parent, ".user-data-new-300")

	for _, d := range []string{older, newest, staging} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(older, "Local State"), []byte("older"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(newest, "Local State"), []byte("previous"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(staging, "Local State"), []byte("incoming"), 0o644))

	restoredFrom, err := RestoreMissingProfile(liveDir)
	require.NoError(t, err)
	require.Equal(t, newest, restoredFrom)

	got, err := os.ReadFile(filepath.Join(liveDir, "Local State"))
	require.NoError(t, err)
	require.Equal(t, "previous", string(got))

	// Calling again when liveDir already exists is a no-op.
	restoredFrom, err = RestoreMissingProfile(liveDir)
	require.NoError(t, err)
	require.Empty(t, restoredFrom)
}
