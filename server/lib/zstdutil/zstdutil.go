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
	"sync"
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

// ExtractedEntry records raw archive header metadata for an extracted entry so
// callers can preserve original header semantics if strip_components is applied
// after streaming extraction.
type ExtractedEntry struct {
	RawName     string
	RawLinkname string
	Typeflag    byte
	Mode        os.FileMode
}

// StripPath removes stripComponents leading path components from a raw archive
// header name using UntarZstd's splitting semantics. It returns ("", false)
// when the entry has too few components or resolves to an empty/dot path.
func StripPath(name string, stripComponents int) (string, bool) {
	if stripComponents > 0 {
		parts := strings.Split(name, string(os.PathSeparator))
		if len(parts) <= stripComponents {
			return "", false
		}
		name = filepath.Join(parts[stripComponents:]...)
	}
	if name == "" || name == "." {
		return "", false
	}
	return name, true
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
	// OnEntry, if non-nil, is invoked after each extracted entry with its raw
	// tar header metadata.
	OnEntry func(ExtractedEntry)
}

type asyncChunk struct {
	buf []byte
	n   int
	err error
}

// abortableReader decouples concurrent zstd decoding from the underlying reader
// so cancel() immediately unblocks any in-flight Read inside zstd's background
// goroutine even if r.Read is stalled on an open network stream.
type abortableReader struct {
	readyCh  chan asyncChunk
	freeCh   chan []byte
	done     chan struct{}
	pumpDone chan struct{}
	cancelOp sync.Once

	cur    []byte
	curBuf []byte
	eofErr error
}

func newAbortableReader(r io.Reader) *abortableReader {
	const (
		bufCount = 4
		bufSize  = 64 * 1024
	)
	a := &abortableReader{
		readyCh:  make(chan asyncChunk, bufCount),
		freeCh:   make(chan []byte, bufCount),
		done:     make(chan struct{}),
		pumpDone: make(chan struct{}),
	}
	for range bufCount {
		a.freeCh <- make([]byte, bufSize)
	}
	go func() {
		defer close(a.pumpDone)
		for {
			var buf []byte
			select {
			case <-a.done:
				return
			case buf = <-a.freeCh:
			}
			n, err := r.Read(buf)
			chunk := asyncChunk{buf: buf, n: n, err: err}
			select {
			case <-a.done:
				return
			case a.readyCh <- chunk:
			}
			if err != nil {
				return
			}
		}
	}()
	return a
}

func (a *abortableReader) Read(p []byte) (int, error) {
	for {
		select {
		case <-a.done:
			return 0, io.ErrClosedPipe
		default:
		}
		if len(a.cur) > 0 {
			n := copy(p, a.cur)
			a.cur = a.cur[n:]
			if len(a.cur) == 0 && a.curBuf != nil {
				select {
				case a.freeCh <- a.curBuf:
				case <-a.done:
				}
				a.curBuf = nil
			}
			return n, nil
		}
		if a.eofErr != nil {
			return 0, a.eofErr
		}
		select {
		case <-a.done:
			return 0, io.ErrClosedPipe
		case chunk := <-a.readyCh:
			if chunk.n > 0 {
				a.curBuf = chunk.buf
				a.cur = chunk.buf[:chunk.n]
				a.eofErr = chunk.err
				continue
			}
			if chunk.buf != nil {
				select {
				case a.freeCh <- chunk.buf:
				case <-a.done:
				}
			}
			if chunk.err != nil {
				a.eofErr = chunk.err
				return 0, chunk.err
			}
		}
	}
}

func (a *abortableReader) cancel() {
	a.cancelOp.Do(func() {
		close(a.done)
	})
}

func (a *abortableReader) waitPump() {
	<-a.pumpDone
}

// UntarZstd extracts a tar.zst archive from the reader to the destination directory.
// stripComponents specifies the number of leading path components to strip.
func UntarZstd(r io.Reader, destDir string, stripComponents int) error {
	return UntarZstdWithOptions(r, destDir, UntarOptions{StripComponents: stripComponents})
}

// UntarZstdWithOptions extracts a tar.zst archive from r into destDir using the
// provided options (directory creation cache, symlink-safe extraction,
// optional inline Lchown, and prefix filtering).
func UntarZstdWithOptions(r io.Reader, destDir string, opts UntarOptions) (retErr error) {
	concurrency := opts.DecoderConcurrency
	if concurrency <= 0 {
		concurrency = 1
	}

	var src io.Reader = r
	var abortSrc *abortableReader
	if concurrency > 1 {
		abortSrc = newAbortableReader(r)
		src = abortSrc
	}

	zr, err := zstd.NewReader(src, zstd.WithDecoderConcurrency(concurrency))
	if err != nil {
		if abortSrc != nil {
			abortSrc.cancel()
		}
		return fmt.Errorf("create zstd decoder: %w", err)
	}
	defer func() {
		if abortSrc != nil {
			abortSrc.cancel()
		}
		zr.Close()
		// On success, ensure the pump goroutine has finished touching r before
		// returning so callers (e.g. multipart.Reader.NextPart) cannot race on r.
		if abortSrc != nil && retErr == nil {
			abortSrc.waitPump()
		}
	}()

	tr := tar.NewReader(zr)

	cleanDest := filepath.Clean(destDir)
	destPrefix := cleanDest + string(os.PathSeparator)

	if err := os.MkdirAll(cleanDest, 0o755); err != nil {
		return fmt.Errorf("create dest dir: %w", err)
	}

	verifiedDirs := map[string]struct{}{
		cleanDest: {},
	}
	newlyCreatedDirs := make(map[string]struct{})
	createdSymlinks := make(map[string]struct{})

	ensureDir := func(dir string) error {
		dir = filepath.Clean(dir)
		if _, ok := verifiedDirs[dir]; ok {
			return nil
		}
		var missing []string
		for cur := dir; ; cur = filepath.Dir(cur) {
			if _, ok := verifiedDirs[cur]; ok {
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
							verifiedDirs[d] = struct{}{}
							continue
						}
					}
					return fmt.Errorf("illegal path component (not a directory): %s", d)
				}
			}
			if !existed {
				if opts.HasChown {
					if err := os.Lchown(d, opts.ChownUID, opts.ChownGID); err != nil {
						return err
					}
				}
				newlyCreatedDirs[d] = struct{}{}
			}
			verifiedDirs[d] = struct{}{}
		}
		return nil
	}

	verifyNoSymlinkAncestors := func(target string) error {
		cur := filepath.Clean(filepath.Dir(target))
		for cur != cleanDest && strings.HasPrefix(cur, destPrefix) {
			if _, ok := verifiedDirs[cur]; ok {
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

		name, ok := StripPath(header.Name, opts.StripComponents)
		if !ok {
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
			if _, isNew := newlyCreatedDirs[destPath]; isNew {
				mode := os.FileMode(header.Mode) & os.ModePerm
				if mode&0o300 != 0o300 {
					deferredModes = append(deferredModes, deferredDirMode{path: destPath, mode: mode})
				} else if mode != 0o755 {
					if err := os.Chmod(destPath, mode); err != nil {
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

			delete(verifiedDirs, destPath)
			delete(newlyCreatedDirs, destPath)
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
			linkName, ok := StripPath(header.Linkname, opts.StripComponents)
			if !ok {
				continue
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

			delete(verifiedDirs, destPath)
			delete(newlyCreatedDirs, destPath)
			delete(createdSymlinks, destPath)
			_ = os.Remove(destPath)

			if err := os.Link(linkPath, destPath); err != nil {
				return fmt.Errorf("create hard link %s: %w", destPath, err)
			}

		default:
			continue
		}

		if opts.OnEntry != nil {
			opts.OnEntry(ExtractedEntry{
				RawName:     header.Name,
				RawLinkname: header.Linkname,
				Typeflag:    header.Typeflag,
				Mode:        os.FileMode(header.Mode),
			})
		}
	}

	// Apply restrictive directory permissions deepest-first so children could be
	// written while directories were still owner-writable. Re-verify each path
	// with Lstat so a later tar entry replacing an empty dir with a symlink can
	// never cause os.Chmod to follow the symlink outside destDir.
	for i := len(deferredModes) - 1; i >= 0; i-- {
		d := deferredModes[i]
		if _, ok := newlyCreatedDirs[d.path]; !ok {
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
