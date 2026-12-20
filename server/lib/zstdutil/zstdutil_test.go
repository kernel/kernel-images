package zstdutil

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTarZstdDirFollowsSymlinkedRoot(t *testing.T) {
	realDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(realDir, "file.txt"), []byte("contents"), 0644))
	linkDir := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(realDir, linkDir))

	archive, err := TarZstdDirToBytes(linkDir, LevelFastest)
	require.NoError(t, err)

	destDir := t.TempDir()
	require.NoError(t, UntarZstd(bytes.NewReader(archive), destDir, 0))
	contents, err := os.ReadFile(filepath.Join(destDir, "file.txt"))
	require.NoError(t, err)
	assert.Equal(t, "contents", string(contents))
}

func buildTestTarZstd(t *testing.T, write func(*tar.Writer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	require.NoError(t, err)
	tw := tar.NewWriter(zw)
	write(tw)
	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func TestUntarZstdWithOptions(t *testing.T) {
	t.Run("skips configured prefixes, applies inline Lchown, and handles read-only dirs", func(t *testing.T) {
		archive := buildTestTarZstd(t, func(tw *tar.Writer) {
			entries := []struct {
				hdr  tar.Header
				body string
			}{
				{tar.Header{Name: "Default/readonly", Typeflag: tar.TypeDir, Mode: 0o500}, ""},
				{tar.Header{Name: "Default/readonly/keep.txt", Typeflag: tar.TypeReg, Mode: 0o644}, "kept"},
				{tar.Header{Name: "Default/Local Extension Settings/skipme/000003.log", Typeflag: tar.TypeReg, Mode: 0o644}, "drop"},
				{tar.Header{Name: "Default/Local Extension Settings/keepme/000003.log", Typeflag: tar.TypeReg, Mode: 0o644}, "ok"},
				{tar.Header{Name: "Default/Sessions/Tabs_1", Typeflag: tar.TypeReg, Mode: 0o644}, "tabs"},
				{tar.Header{Name: "Default/link", Typeflag: tar.TypeSymlink, Linkname: "readonly/keep.txt", Mode: 0o777}, ""},
			}
			for _, e := range entries {
				e.hdr.Size = int64(len(e.body))
				require.NoError(t, tw.WriteHeader(&e.hdr))
				if len(e.body) > 0 {
					_, err := tw.Write([]byte(e.body))
					require.NoError(t, err)
				}
			}
		})

		destDir := t.TempDir()
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(destDir, "Default", "readonly"), 0o700) })

		uid := os.Geteuid()
		gid := os.Getegid()
		err := UntarZstdWithOptions(bytes.NewReader(archive), destDir, UntarOptions{
			HasChown: true,
			ChownUID: uid,
			ChownGID: gid,
			SkipPrefixes: []string{
				"Default/Local Extension Settings/skipme",
				"Default/Sessions",
			},
		})
		require.NoError(t, err)

		got, err := os.ReadFile(filepath.Join(destDir, "Default", "readonly", "keep.txt"))
		require.NoError(t, err)
		assert.Equal(t, "kept", string(got))

		got, err = os.ReadFile(filepath.Join(destDir, "Default", "Local Extension Settings", "keepme", "000003.log"))
		require.NoError(t, err)
		assert.Equal(t, "ok", string(got))

		_, err = os.Stat(filepath.Join(destDir, "Default", "Local Extension Settings", "skipme"))
		assert.True(t, os.IsNotExist(err))
		_, err = os.Stat(filepath.Join(destDir, "Default", "Sessions"))
		assert.True(t, os.IsNotExist(err))

		roInfo, err := os.Lstat(filepath.Join(destDir, "Default", "readonly"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o500), roInfo.Mode().Perm())
		assert.Equal(t, uint32(uid), roInfo.Sys().(*syscall.Stat_t).Uid)

		linkInfo, err := os.Lstat(filepath.Join(destDir, "Default", "link"))
		require.NoError(t, err)
		assert.NotZero(t, linkInfo.Mode()&os.ModeSymlink)
		assert.Equal(t, uint32(uid), linkInfo.Sys().(*syscall.Stat_t).Uid)
	})

	t.Run("rejects path traversal and escaping relative symlinks", func(t *testing.T) {
		badPath := buildTestTarZstd(t, func(tw *tar.Writer) {
			hdr := tar.Header{Name: "../escape.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}
			require.NoError(t, tw.WriteHeader(&hdr))
			_, err := tw.Write([]byte("x"))
			require.NoError(t, err)
		})
		require.ErrorContains(t, UntarZstdWithOptions(bytes.NewReader(badPath), t.TempDir(), UntarOptions{}), "illegal file path")

		badLink := buildTestTarZstd(t, func(tw *tar.Writer) {
			hdr := tar.Header{Name: "sub/link", Typeflag: tar.TypeSymlink, Linkname: "../../outside", Mode: 0o777}
			require.NoError(t, tw.WriteHeader(&hdr))
		})
		require.ErrorContains(t, UntarZstdWithOptions(bytes.NewReader(badLink), t.TempDir(), UntarOptions{}), "illegal symlink target")
	})

	t.Run("rejects extracting files through earlier archive symlinks", func(t *testing.T) {
		outsideDir := t.TempDir()
		outsideFile := filepath.Join(outsideDir, "sentinel.txt")
		require.NoError(t, os.WriteFile(outsideFile, []byte("untouched"), 0o644))

		// Case 1: absolute symlink directory followed by a regular file through it.
		viaDirSymlink := buildTestTarZstd(t, func(tw *tar.Writer) {
			require.NoError(t, tw.WriteHeader(&tar.Header{
				Name: "escape", Typeflag: tar.TypeSymlink, Linkname: outsideDir, Mode: 0o777,
			}))
			body := []byte("pwned")
			require.NoError(t, tw.WriteHeader(&tar.Header{
				Name: "escape/pwned.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body)),
			}))
			_, err := tw.Write(body)
			require.NoError(t, err)
		})
		err := UntarZstdWithOptions(bytes.NewReader(viaDirSymlink), t.TempDir(), UntarOptions{})
		require.Error(t, err)
		_, statErr := os.Stat(filepath.Join(outsideDir, "pwned.txt"))
		assert.True(t, os.IsNotExist(statErr), "must not create files outside destDir")

		// Case 2: absolute symlink to file followed by a regular file at the same path.
		viaFileSymlink := buildTestTarZstd(t, func(tw *tar.Writer) {
			require.NoError(t, tw.WriteHeader(&tar.Header{
				Name: "target", Typeflag: tar.TypeSymlink, Linkname: outsideFile, Mode: 0o777,
			}))
			body := []byte("overwritten")
			require.NoError(t, tw.WriteHeader(&tar.Header{
				Name: "target", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body)),
			}))
			_, err := tw.Write(body)
			require.NoError(t, err)
		})
		err = UntarZstdWithOptions(bytes.NewReader(viaFileSymlink), t.TempDir(), UntarOptions{})
		require.Error(t, err)
		got, readErr := os.ReadFile(outsideFile)
		require.NoError(t, readErr)
		assert.Equal(t, "untouched", string(got), "must not overwrite symlink targets outside destDir")
	})

	t.Run("does not chmod symlink target when empty read-only dir is replaced by symlink", func(t *testing.T) {
		outsideDir := t.TempDir()
		require.NoError(t, os.Chmod(outsideDir, 0o755))

		archive := buildTestTarZstd(t, func(tw *tar.Writer) {
			require.NoError(t, tw.WriteHeader(&tar.Header{
				Name: "a", Typeflag: tar.TypeDir, Mode: 0o500,
			}))
			require.NoError(t, tw.WriteHeader(&tar.Header{
				Name: "a", Typeflag: tar.TypeSymlink, Linkname: outsideDir, Mode: 0o777,
			}))
		})

		destDir := t.TempDir()
		require.NoError(t, UntarZstdWithOptions(bytes.NewReader(archive), destDir, UntarOptions{}))

		info, err := os.Stat(outsideDir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "deferred chmod must not follow replacement symlink")
	})

	t.Run("returns promptly on early error without draining stalled stream", func(t *testing.T) {
		pr, pw := io.Pipe()
		t.Cleanup(func() {
			_ = pr.Close()
			_ = pw.Close()
		})

		// Write a zstd frame containing one illegal tar entry and flush it so
		// the tar reader sees the illegal header while the pipe stays open.
		go func() {
			zw, err := zstd.NewWriter(pw, zstd.WithEncoderConcurrency(1))
			if err != nil {
				return
			}
			tw := tar.NewWriter(zw)
			_ = tw.WriteHeader(&tar.Header{
				Name: "../escape.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 4,
			})
			_, _ = tw.Write([]byte("boom"))
			_ = zw.Flush()
			// Deliberately keep pw open and write nothing more to simulate a
			// stalled or unclosed multipart upload.
		}()

		errCh := make(chan error, 1)
		go func() {
			errCh <- UntarZstdWithOptions(pr, t.TempDir(), UntarOptions{})
		}()

		select {
		case err := <-errCh:
			require.ErrorContains(t, err, "illegal file path")
		case <-time.After(2 * time.Second):
			t.Fatal("UntarZstdWithOptions blocked in Close waiting on stalled stream")
		}
	})
}
