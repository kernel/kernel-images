package browserlocation

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStageLocationRecord(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "Local State")
	require.NoError(t, StageRecord(dir, nil))
	_, err := os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	const saved = `{"other":9876543210987654321,"kernel":{"other":{"v":2},"browser_location":{"version":1,"locale":"fr-FR"}}}`
	require.NoError(t, os.WriteFile(path, []byte(saved), 0640))
	want := Record{1, "9007199254740991", "en-GB", "en-GB,en", "Etc/GMT"}
	require.Error(t, VerifyRecord(dir, want))
	require.NoError(t, StageRecord(dir, &want))
	require.NoError(t, VerifyRecord(dir, want))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0640), info.Mode().Perm())
	require.NoError(t, StageRecord(dir, nil))
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(b), "9876543210987654321")
	require.JSONEq(t, `{"kernel":{"other":{"v":2}},"other":9876543210987654321}`, string(b))
	require.Error(t, VerifyRecord(dir, want))
	for _, bad := range []string{"{", "null", `{"kernel":false}`} {
		require.NoError(t, os.WriteFile(path, []byte(bad), 0640))
		require.Error(t, StageRecord(dir, nil))
		b, err = os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, bad, string(b))
	}
	require.NoError(t, os.Remove(path))
	target := filepath.Join(dir, "unrelated")
	require.NoError(t, os.Symlink(target, path))
	require.Error(t, StageRecord(dir, &want))
	_, err = os.Stat(target)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestRestartUsesSavedHostTimezoneBeforeReconciliation(t *testing.T) {
	dir := t.TempDir()
	zone, err := StartupZone(dir, "  Europe/Paris\n")
	require.NoError(t, err)
	require.Equal(t, "Europe/Paris", zone)
	saved := Record{1, "4294967297", "en-GB", "en-GB,en", "Europe/London"}
	require.NoError(t, StageRecord(dir, &saved))
	zone, err = StartupZone(dir, "  Europe/Paris\n")
	require.NoError(t, err)
	require.Equal(t, saved.Timezone, zone)
}

func TestUnreadableLivePreferenceDoesNotPreventChromiumRecovery(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Local State"), []byte("not JSON"), 0600))
	zone, err := StartupZone(dir, "Europe/London\n")
	require.Error(t, err)
	require.Equal(t, "Europe/London", zone)
	require.Error(t, StageRecord(dir, nil))
}

func TestStageRejectsUnreadableArchivedPrefs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "Local State")
	require.NoError(t, os.WriteFile(path, []byte("{}"), 0))
	require.Error(t, StageRecord(dir, nil))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Zero(t, info.Mode().Perm())
}

func TestInvalidSavedZoneUsesBootDefault(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, StageRecord(dir, &Record{1, "2", "en-GB", "en-GB,en", "Unknown/Zone"}))
	zone, err := StartupZone(dir, "Europe/London\n")
	require.Error(t, err)
	require.Equal(t, "Europe/London", zone)
}

func TestReadUsesActualUserDataDirectory(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "actual")
	require.NoError(t, os.MkdirAll(filepath.Join(target, "child"), 0700))
	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(filepath.Join(target, "child"), link))
	r := Record{1, "5", "en-GB", "en-GB,en", "Europe/London"}
	require.NoError(t, StageRecord(target, &r))
	require.NoError(t, VerifyRecord(link+"/..", r))
	require.Error(t, VerifyRecord(root, r))
}
