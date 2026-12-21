// Package zstdutil provides utilities for creating and extracting tar.zst archives.
package zstdutil

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/klauspost/compress/zstd"
)

// CompressionLevel represents the zstd compression level.
type CompressionLevel string

const (
	LevelFastest CompressionLevel = "fastest"
	LevelDefault CompressionLevel = "default"
	LevelBetter  CompressionLevel = "better"
	LevelBest    CompressionLevel = "best"
)

// ToZstdLevel converts a CompressionLevel to a zstd.EncoderLevel.
func (l CompressionLevel) ToZstdLevel() zstd.EncoderLevel {
	switch l {
	case LevelFastest:
		return zstd.SpeedFastest
	case LevelBetter:
		return zstd.SpeedBetterCompression
	case LevelBest:
		return zstd.SpeedBestCompression
	default:
		return zstd.SpeedDefault
	}
}

// TarZstdDir creates a tar.zst archive from a directory and writes it to the provided writer.
// This is a streaming implementation that doesn't buffer the entire archive in memory.
func TarZstdDir(w io.Writer, sourceDir string, level CompressionLevel) error {
	// filepath.Walk does not descend into a symlinked root, so resolve it first.
	sourceDir, err := filepath.EvalSymlinks(sourceDir)
	if err != nil {
		return fmt.Errorf("resolve source dir: %w", err)
	}

	// Create zstd encoder
	zw, err := zstd.NewWriter(w,
		zstd.WithEncoderLevel(level.ToZstdLevel()),
		zstd.WithEncoderConcurrency(1), // Synchronous for predictable streaming
	)
	if err != nil {
		return fmt.Errorf("create zstd encoder: %w", err)
	}
	defer zw.Close()

	// Create tar writer on top of zstd
	tw := tar.NewWriter(zw)
	defer tw.Close()

	// Walk directory and write to tar
	err = filepath.Walk(sourceDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return fmt.Errorf("walk error at %s: %w", path, err)
		}

		// Create relative path
		relPath, err := filepath.Rel(sourceDir, path)
		if err != nil {
			return fmt.Errorf("rel path for %s: %w", path, err)
		}

		// Skip the root directory itself
		if relPath == "." {
			return nil
		}

		// Create tar header
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return fmt.Errorf("header for %s: %w", path, err)
		}
		header.Name = relPath

		// Handle symlinks
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				return fmt.Errorf("readlink %s: %w", path, err)
			}
			header.Linkname = link
		}

		// Write header
		if err := tw.WriteHeader(header); err != nil {
			return fmt.Errorf("write header for %s: %w", path, err)
		}

		// If it's a regular file, write the content
		if info.Mode().IsRegular() {
			f, err := os.Open(path)
			if err != nil {
				return fmt.Errorf("open file %s: %w", path, err)
			}
			defer f.Close()

			if _, err := io.Copy(tw, f); err != nil {
				return fmt.Errorf("copy file %s: %w", path, err)
			}
		}

		return nil
	})

	if err != nil {
		return err
	}

	// Close tar writer first to flush tar footer
	if err := tw.Close(); err != nil {
		return fmt.Errorf("close tar writer: %w", err)
	}

	// Close zstd writer to flush compression
	if err := zw.Close(); err != nil {
		return fmt.Errorf("close zstd writer: %w", err)
	}

	return nil
}

// UntarOptions configures tar.zst extraction in UntarZstdWithOptions.
type UntarOptions struct {
	// StripComponents specifies the number of leading path components to strip.
	StripComponents int
	// DecoderConcurrency sets the zstd decoder concurrency.
	// Values <= 0 default to 1 (synchronous decoding, so early extraction
	// errors return without waiting on a background stream reader).
	DecoderConcurrency int
	// HasChown enables inline ownership updates on destDir and every created
	// entry. Symlinks are updated with os.Lchown so link targets are never followed.
	HasChown bool
	ChownUID int
	ChownGID int
	// SkipPrefixes lists relative slash-separated path prefixes (evaluated after
	// StripComponents) to skip during extraction.
	SkipPrefixes []string
	// RejectExistingSymlinks rejects traversing or replacing symlinks that
	// already existed in destDir before extraction began. Symlinks created by
	// earlier entries in the same archive are always rejected.
	RejectExistingSymlinks bool
}

type cancelableReader struct {
	r        io.Reader
	canceled atomic.Bool
}

func (c *cancelableReader) Read(p []byte) (int, error) {
	if c.canceled.Load() {
		return 0, io.ErrClosedPipe
	}
	return c.r.Read(p)
}

func (c *cancelableReader) cancel() {
	c.canceled.Store(true)
}

// UntarZstd extracts a tar.zst archive from the reader to the destination directory.
// stripComponents specifies the number of leading path components to strip.
func UntarZstd(r io.Reader, destDir string, stripComponents int) error {
	return UntarZstdWithOptions(r, destDir, UntarOptions{StripComponents: stripComponents})
}

// UntarZstdWithOptions extracts a tar.zst archive from r into destDir using the
// provided options (directory creation cache, symlink-safe extraction,
// optional inline Lchown, and prefix filtering).
func UntarZstdWithOptions(r io.Reader, destDir string, opts UntarOptions) error {
	concurrency := opts.DecoderConcurrency
	if concurrency <= 0 {
		concurrency = 1
	}

	var src io.Reader = r
	var cancelSrc *cancelableReader
	if concurrency > 1 {
		cancelSrc = &cancelableReader{r: r}
		src = cancelSrc
	}

	zr, err := zstd.NewReader(src, zstd.WithDecoderConcurrency(concurrency))
	if err != nil {
		return fmt.Errorf("create zstd decoder: %w", err)
	}
	defer func() {
		if cancelSrc != nil {
			cancelSrc.cancel()
		}
		zr.Close()
	}()

	tr := tar.NewReader(zr)

	cleanDest := filepath.Clean(destDir)
	destPrefix := cleanDest + string(os.PathSeparator)

	if err := os.MkdirAll(cleanDest, 0o755); err != nil {
		return fmt.Errorf("create dest dir: %w", err)
	}

	createdDirs := map[string]struct{}{
		cleanDest: {},
	}
	createdSymlinks := make(map[string]struct{})
	existingSymlinkDirs := make(map[string]struct{})

	ensureDir := func(dir string) error {
		dir = filepath.Clean(dir)
		if _, ok := createdDirs[dir]; ok {
			return nil
		}
		var missing []string
		for cur := dir; ; cur = filepath.Dir(cur) {
			if _, ok := createdDirs[cur]; ok {
				break
			}
			missing = append(missing, cur)
			parent := filepath.Dir(cur)
			if parent == cur || !strings.HasPrefix(cur, destPrefix) {
				break
			}
		}
		for i := len(missing) - 1; i >= 0; i-- {
			d := missing[i]
			existed := false
			if err := os.Mkdir(d, 0o755); err != nil {
				if !os.IsExist(err) {
					return err
				}
				existed = true
				fi, lerr := os.Lstat(d)
				if lerr != nil {
					return lerr
				}
				if !fi.IsDir() {
					_, fromArchive := createdSymlinks[d]
					if fi.Mode()&os.ModeSymlink != 0 && !fromArchive && !opts.RejectExistingSymlinks {
						if sfi, serr := os.Stat(d); serr == nil && sfi.IsDir() {
							createdDirs[d] = struct{}{}
							existingSymlinkDirs[d] = struct{}{}
							continue
						}
					}
					return fmt.Errorf("illegal path component (not a directory): %s", d)
				}
			}
			if opts.HasChown && !existed {
				if err := os.Lchown(d, opts.ChownUID, opts.ChownGID); err != nil {
					return err
				}
			}
			createdDirs[d] = struct{}{}
		}
		return nil
	}

	verifyNoSymlinkAncestors := func(target string) error {
		cur := filepath.Clean(filepath.Dir(target))
		for cur != cleanDest && strings.HasPrefix(cur, destPrefix) {
			if _, ok := createdDirs[cur]; ok {
				return nil
			}
			fi, err := os.Lstat(cur)
			if err != nil {
				return err
			}
			if !fi.IsDir() {
				_, fromArchive := createdSymlinks[cur]
				if fi.Mode()&os.ModeSymlink != 0 && !fromArchive && !opts.RejectExistingSymlinks {
					if sfi, serr := os.Stat(cur); serr == nil && sfi.IsDir() {
						cur = filepath.Dir(cur)
						continue
					}
				}
				return fmt.Errorf("illegal path component (not a directory): %s", cur)
			}
			cur = filepath.Dir(cur)
		}
		return nil
	}

	var skipPrefixes []string
	for _, p := range opts.SkipPrefixes {
		p = strings.Trim(filepath.ToSlash(filepath.Clean(p)), "/")
		if p != "" && p != "." {
			skipPrefixes = append(skipPrefixes, p)
		}
	}
	shouldSkip := func(rel string) bool {
		if len(skipPrefixes) == 0 {
			return false
		}
		relSlash := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(rel)), "./")
		for _, prefix := range skipPrefixes {
			if relSlash == prefix || strings.HasPrefix(relSlash, prefix+"/") {
				return true
			}
		}
		return false
	}

	type deferredDirMode struct {
		path string
		mode os.FileMode
	}
	var deferredModes []deferredDirMode
	copyBuf := make([]byte, 32*1024)

	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar header: %w", err)
		}

		name := header.Name
		if opts.StripComponents > 0 {
			parts := strings.Split(name, string(os.PathSeparator))
			if len(parts) <= opts.StripComponents {
				continue
			}
			name = filepath.Join(parts[opts.StripComponents:]...)
		}

		if name == "" || name == "." {
			continue
		}
		if shouldSkip(name) {
			continue
		}

		destPath := filepath.Clean(filepath.Join(cleanDest, name))
		if !strings.HasPrefix(destPath, destPrefix) {
			return fmt.Errorf("illegal file path: %s", header.Name)
		}

		switch header.Typeflag {
		case tar.TypeDir:
			if err := ensureDir(destPath); err != nil {
				return fmt.Errorf("create directory %s: %w", destPath, err)
			}
			if _, isExistingSymlink := existingSymlinkDirs[destPath]; !isExistingSymlink {
				if mode := os.FileMode(header.Mode) & os.ModePerm; mode != 0 && mode != 0o755 {
					if mode&0o200 == 0 {
						deferredModes = append(deferredModes, deferredDirMode{path: destPath, mode: mode})
					} else if err := os.Chmod(destPath, mode); err != nil {
						return fmt.Errorf("chmod directory %s: %w", destPath, err)
					}
				}
			}

		case tar.TypeReg:
			if err := ensureDir(filepath.Dir(destPath)); err != nil {
				return fmt.Errorf("create parent dir for %s: %w", destPath, err)
			}
			if fi, err := os.Lstat(destPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
				if _, fromArchive := createdSymlinks[destPath]; fromArchive || opts.RejectExistingSymlinks {
					return fmt.Errorf("illegal file target (symlink): %s", header.Name)
				}
				if err := os.Remove(destPath); err != nil {
					return fmt.Errorf("remove existing symlink %s: %w", destPath, err)
				}
			}

			f, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, os.FileMode(header.Mode))
			if err != nil {
				return fmt.Errorf("create file %s: %w", destPath, err)
			}
			// Profiles are authenticated/size-bounded upstream and /fs/upload_zstd runs inside an isolated VM.
			if _, err := io.CopyBuffer(f, tr, copyBuf); err != nil { // nosemgrep: go.lang.security.decompression_bomb.potential-dos-via-decompression-bomb
				f.Close()
				return fmt.Errorf("extract file %s: %w", destPath, err)
			}
			if opts.HasChown {
				if err := f.Chown(opts.ChownUID, opts.ChownGID); err != nil {
					f.Close()
					return fmt.Errorf("chown file %s: %w", destPath, err)
				}
			}
			if err := f.Close(); err != nil {
				return fmt.Errorf("close file %s: %w", destPath, err)
			}

		case tar.TypeSymlink:
			// Security check for relative symlinks: ensure they don't escape destDir.
			// Absolute symlinks are allowed (e.g., chromium creates symlinks to /tmp).
			if !filepath.IsAbs(header.Linkname) {
				symlinkDir := filepath.Dir(destPath)
				resolvedTarget := filepath.Clean(filepath.Join(symlinkDir, header.Linkname))
				if !strings.HasPrefix(resolvedTarget, destPrefix) && resolvedTarget != cleanDest {
					return fmt.Errorf("illegal symlink target (escapes destination): %s -> %s", header.Name, header.Linkname)
				}
			}

			if err := ensureDir(filepath.Dir(destPath)); err != nil {
				return fmt.Errorf("create parent dir for symlink %s: %w", destPath, err)
			}

			delete(createdDirs, destPath)
			_ = os.Remove(destPath)

			if err := os.Symlink(header.Linkname, destPath); err != nil {
				return fmt.Errorf("create symlink %s: %w", destPath, err)
			}
			createdSymlinks[destPath] = struct{}{}
			if opts.HasChown {
				if err := os.Lchown(destPath, opts.ChownUID, opts.ChownGID); err != nil {
					return fmt.Errorf("lchown symlink %s: %w", destPath, err)
				}
			}

		case tar.TypeLink:
			linkName := header.Linkname
			if opts.StripComponents > 0 {
				parts := strings.Split(linkName, string(os.PathSeparator))
				if len(parts) <= opts.StripComponents {
					continue
				}
				linkName = filepath.Join(parts[opts.StripComponents:]...)
			}
			if shouldSkip(linkName) {
				continue
			}
			linkPath := filepath.Join(cleanDest, linkName)
			if !strings.HasPrefix(filepath.Clean(linkPath), destPrefix) {
				return fmt.Errorf("illegal hard link target: %s -> %s", header.Name, header.Linkname)
			}
			if err := verifyNoSymlinkAncestors(linkPath); err != nil {
				return fmt.Errorf("illegal hard link target: %s -> %s: %w", header.Name, header.Linkname, err)
			}
			if fi, err := os.Lstat(linkPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("illegal hard link target (symlink): %s -> %s", header.Name, header.Linkname)
			}

			if err := ensureDir(filepath.Dir(destPath)); err != nil {
				return fmt.Errorf("create parent dir for link %s: %w", destPath, err)
			}

			delete(createdDirs, destPath)
			delete(createdSymlinks, destPath)
			_ = os.Remove(destPath)

			if err := os.Link(linkPath, destPath); err != nil {
				return fmt.Errorf("create hard link %s: %w", destPath, err)
			}

		default:
			continue
		}
	}

	// Apply restrictive directory permissions deepest-first so children could be
	// written while directories were still owner-writable. Re-verify each path
	// with Lstat so a later tar entry replacing an empty dir with a symlink can
	// never cause os.Chmod to follow the symlink outside destDir.
	for i := len(deferredModes) - 1; i >= 0; i-- {
		d := deferredModes[i]
		if _, ok := createdDirs[d.path]; !ok {
			continue
		}
		fi, err := os.Lstat(d.path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("stat directory %s: %w", d.path, err)
		}
		if !fi.IsDir() {
			continue
		}
		if err := os.Chmod(d.path, d.mode); err != nil {
			return fmt.Errorf("chmod directory %s: %w", d.path, err)
		}
	}

	// Chown destDir last so a 0700 root-owned staging directory stays
	// inaccessible to the target user while root is still writing and
	// chmodding files inside it.
	if opts.HasChown {
		if err := os.Lchown(cleanDest, opts.ChownUID, opts.ChownGID); err != nil {
			return fmt.Errorf("chown dest dir %s: %w", cleanDest, err)
		}
	}

	return nil
}

// TarZstdDirToBytes creates a tar.zst archive from a directory and returns it as bytes.
// This is a convenience function for smaller directories where buffering is acceptable.
func TarZstdDirToBytes(sourceDir string, level CompressionLevel) ([]byte, error) {
	var buf bytes.Buffer
	if err := TarZstdDir(&buf, sourceDir, level); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
