//go:build linux

package zstdutil

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

func testArchive(t *testing.T, entries ...tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf, zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	tw := tar.NewWriter(zw)
	for _, h := range entries {
		h.Uid, h.Gid = 12345, 12346
		require.NoError(t, tw.WriteHeader(&h))
		_, err := tw.Write(bytes.Repeat([]byte("x"), int(h.Size)))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func stagingDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp(t.TempDir(), "stage-*")
	require.NoError(t, err)
	return dir
}

func TestUntarZstdOwned(t *testing.T) {
	outside := t.TempDir()
	archive := testArchive(t,
		tar.Header{Name: "profile", Typeflag: tar.TypeDir, Mode: 0755},
		tar.Header{Name: "profile/a/b", Typeflag: tar.TypeDir, Mode: 0711},
		tar.Header{Name: "profile/a/b/c/file", Typeflag: tar.TypeReg, Mode: 0640, Size: 2},
		tar.Header{Name: "profile/a/b/c", Typeflag: tar.TypeDir, Mode: 0700},
		tar.Header{Name: "profile/d/hard", Typeflag: tar.TypeLink, Linkname: "profile/a/b/c/file"},
		tar.Header{Name: "profile/e/relative", Typeflag: tar.TypeSymlink, Linkname: "../d/hard"},
		tar.Header{Name: "profile/absolute", Typeflag: tar.TypeSymlink, Linkname: outside},
	)
	uid, gid := os.Geteuid(), os.Getegid()
	if uid == 0 {
		uid, gid = 1001, 1002
	}
	plain, owned := stagingDir(t), stagingDir(t)
	require.NoError(t, UntarZstd(bytes.NewReader(archive), plain, 1))
	require.NoError(t, UntarZstdOwned(bytes.NewReader(archive), owned, 1, uid, gid))
	for _, name := range []string{".", "a", "a/b", "a/b/c", "a/b/c/file", "d", "d/hard", "e", "e/relative", "absolute"} {
		want, err := os.Lstat(filepath.Join(plain, name))
		require.NoError(t, err)
		got, err := os.Lstat(filepath.Join(owned, name))
		require.NoError(t, err)
		require.Equal(t, want.Mode(), got.Mode(), name)
		require.Equal(t, os.Geteuid(), int(want.Sys().(*syscall.Stat_t).Uid), name)
		stat := got.Sys().(*syscall.Stat_t)
		require.Equal(t, uid, int(stat.Uid), name)
		require.Equal(t, gid, int(stat.Gid), name)
	}
	file, err := os.Stat(filepath.Join(owned, "a/b/c/file"))
	require.NoError(t, err)
	link, err := os.Stat(filepath.Join(owned, "e/relative"))
	require.NoError(t, err)
	require.True(t, os.SameFile(file, link))
	require.EqualValues(t, 2, link.Size())
	target, err := os.Stat(outside)
	require.NoError(t, err)
	require.Equal(t, os.Geteuid(), int(target.Sys().(*syscall.Stat_t).Uid))
}

func TestUntarZstdOwnedRejectsEscapes(t *testing.T) {
	outside := t.TempDir()
	file := filepath.Join(outside, "file")
	require.NoError(t, os.WriteFile(file, []byte("original"), 0600))
	symlink := tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: outside}
	for name, entries := range map[string][]tar.Header{
		"path":                  {{Name: "../bad", Typeflag: tar.TypeReg}},
		"relative target":       {{Name: "bad", Typeflag: tar.TypeSymlink, Linkname: "../outside"}},
		"hard target":           {{Name: "bad", Typeflag: tar.TypeLink, Linkname: "../outside"}},
		"symlink leaf":          {{Name: "leaf", Typeflag: tar.TypeSymlink, Linkname: file}, {Name: "leaf", Typeflag: tar.TypeReg}},
		"replaced directory":    {{Name: "link", Typeflag: tar.TypeDir, Mode: 0700}, symlink, {Name: "link/file", Typeflag: tar.TypeReg}},
		"hard link via symlink": {symlink, {Name: "bad", Typeflag: tar.TypeLink, Linkname: "link/file"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := stagingDir(t)
			err := UntarZstdOwned(bytes.NewReader(testArchive(t, entries...)), root, 0, os.Geteuid(), os.Getegid())
			require.Error(t, err)
			data, err := os.ReadFile(file)
			require.NoError(t, err)
			require.Equal(t, "original", string(data))
		})
	}
}

func TestUntarZstdOwnedRequiresPrivateStaging(t *testing.T) {
	archive := testArchive(t, tar.Header{Name: "file", Typeflag: tar.TypeReg, Mode: 0600})
	dir := stagingDir(t)
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(dir, link))
	require.Error(t, UntarZstdOwned(bytes.NewReader(archive), link, 0, os.Geteuid(), os.Getegid()))
	require.NoError(t, os.Chmod(dir, 0755))
	require.Error(t, UntarZstdOwned(bytes.NewReader(archive), dir, 0, os.Geteuid(), os.Getegid()))
	require.NoError(t, os.Chmod(dir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "existing"), nil, 0600))
	require.Error(t, UntarZstdOwned(bytes.NewReader(archive), dir, 0, os.Geteuid(), os.Getegid()))
	require.NoFileExists(t, filepath.Join(dir, "file"))
}

func TestUntarZstdOwnedKeepsRootPrivateOnFailure(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("changing file ownership requires root")
	}
	archive := testArchive(t,
		tar.Header{Name: "partial", Typeflag: tar.TypeReg, Mode: 0600},
		tar.Header{Name: "../bad", Typeflag: tar.TypeReg},
	)
	dir := stagingDir(t)
	require.ErrorContains(t, UntarZstdOwned(bytes.NewReader(archive), dir, 0, 1001, 1002), "illegal file path")
	root, err := os.Stat(dir)
	require.NoError(t, err)
	require.Zero(t, root.Sys().(*syscall.Stat_t).Uid)
	require.Equal(t, os.FileMode(0700), root.Mode().Perm())
}
