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

	"github.com/klauspost/compress/zstd"
)

type (
	// readerOnly and writerOnly hide os.File's io.WriterTo / io.ReaderFrom
	// methods so io.CopyBuffer actually reuses copyBuf instead of falling back
	// to os.File's internal 32 KiB allocation when the peer is tar/zstd.
	readerOnly struct{ io.Reader }
	writerOnly struct{ io.Writer }
)

var (
	copyBufPool = sync.Pool{
		New: func() any {
			buf := make([]byte, 32*1024)
			return &buf
		},
	}

	// Pools for single-concurrency zstd encoders (keyed by level) and decoders.
	// Per klauspost/compress/zstd docs, reusing encoders/decoders via Reset avoids
	// allocating multi-megabyte compression tables and history buffers on each call.
	encoderPools = map[zstd.EncoderLevel]*sync.Pool{
		zstd.SpeedFastest:           {},
		zstd.SpeedDefault:           {},
		zstd.SpeedBetterCompression: {},
		zstd.SpeedBestCompression:   {},
	}
	decoderPool sync.Pool
)

func getZstdEncoder(w io.Writer, level zstd.EncoderLevel) (*zstd.Encoder, *sync.Pool, error) {
	pool := encoderPools[level]
	if pool != nil {
		if v := pool.Get(); v != nil {
			enc := v.(*zstd.Encoder)
			enc.Reset(w)
			return enc, pool, nil
		}
	}
	enc, err := zstd.NewWriter(w,
		zstd.WithEncoderLevel(level),
		zstd.WithEncoderConcurrency(1), // Synchronous for predictable streaming
	)
	if err != nil {
		return nil, nil, err
	}
	return enc, pool, nil
}

func getZstdDecoder(r io.Reader) (*zstd.Decoder, error) {
	if v := decoderPool.Get(); v != nil {
		dec := v.(*zstd.Decoder)
		if err := dec.Reset(r); err == nil {
			return dec, nil
		}
		dec.Close()
	}
	return zstd.NewReader(r,
		zstd.WithDecoderConcurrency(1), // Synchronous for predictable streaming and no background goroutines
	)
}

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

	// Acquire pooled zstd encoder
	zw, encPool, err := getZstdEncoder(w, level.ToZstdLevel())
	if err != nil {
		return fmt.Errorf("create zstd encoder: %w", err)
	}
	returnEncoderToPool := false
	defer func() {
		if returnEncoderToPool && encPool != nil {
			zw.Reset(nil)
			encPool.Put(zw)
		} else if !returnEncoderToPool {
			_ = zw.Close()
		}
	}()

	copyBufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(copyBufPtr)
	copyBuf := *copyBufPtr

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

			if _, err := io.CopyBuffer(tw, readerOnly{f}, copyBuf); err != nil {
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
	returnEncoderToPool = true

	return nil
}

// UntarZstd extracts a tar.zst archive from the reader to the destination directory.
// stripComponents specifies the number of leading path components to strip.
func UntarZstd(r io.Reader, destDir string, stripComponents int) error {
	// Acquire pooled zstd decoder
	zr, err := getZstdDecoder(r)
	if err != nil {
		return fmt.Errorf("create zstd decoder: %w", err)
	}
	returnDecoderToPool := false
	defer func() {
		if returnDecoderToPool {
			_ = zr.Reset(nil)
			decoderPool.Put(zr)
		} else {
			zr.Close()
		}
	}()

	copyBufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(copyBufPtr)
	copyBuf := *copyBufPtr

	// Create tar reader on top of zstd
	tr := tar.NewReader(zr)

	// Ensure destination directory exists
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return fmt.Errorf("create dest dir: %w", err)
	}

	// Extract files
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar header: %w", err)
		}

		// Apply strip-components
		name := header.Name
		if stripComponents > 0 {
			parts := strings.Split(name, string(os.PathSeparator))
			if len(parts) <= stripComponents {
				continue // Skip this entry, not enough components
			}
			name = filepath.Join(parts[stripComponents:]...)
		}

		// Skip empty names (can happen after stripping)
		if name == "" || name == "." {
			continue
		}

		// Create full destination path
		destPath := filepath.Join(destDir, name)

		// Security check: prevent path traversal
		if !strings.HasPrefix(filepath.Clean(destPath), filepath.Clean(destDir)+string(os.PathSeparator)) {
			return fmt.Errorf("illegal file path: %s", header.Name)
		}

		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(destPath, os.FileMode(header.Mode)); err != nil {
				return fmt.Errorf("create directory %s: %w", destPath, err)
			}

		case tar.TypeReg:
			// Ensure parent directory exists
			if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
				return fmt.Errorf("create parent dir for %s: %w", destPath, err)
			}

			// Create file
			f, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(header.Mode))
			if err != nil {
				return fmt.Errorf("create file %s: %w", destPath, err)
			}

			if _, err := io.CopyBuffer(writerOnly{f}, tr, copyBuf); err != nil {
				_ = f.Close()
				return fmt.Errorf("extract file %s: %w", destPath, err)
			}
			if err := f.Close(); err != nil {
				return fmt.Errorf("close file %s: %w", destPath, err)
			}

		case tar.TypeSymlink:
			// Security check for relative symlinks: ensure they don't escape destDir
			// Absolute symlinks are allowed (e.g., chromium creates symlinks to /tmp)
			if !filepath.IsAbs(header.Linkname) {
				symlinkDir := filepath.Dir(destPath)
				resolvedTarget := filepath.Clean(filepath.Join(symlinkDir, header.Linkname))
				if !strings.HasPrefix(resolvedTarget, filepath.Clean(destDir)+string(os.PathSeparator)) &&
					resolvedTarget != filepath.Clean(destDir) {
					return fmt.Errorf("illegal symlink target (escapes destination): %s -> %s", header.Name, header.Linkname)
				}
			}

			// Ensure parent directory exists
			if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
				return fmt.Errorf("create parent dir for symlink %s: %w", destPath, err)
			}

			// Remove existing file if present
			os.Remove(destPath)

			if err := os.Symlink(header.Linkname, destPath); err != nil {
				return fmt.Errorf("create symlink %s: %w", destPath, err)
			}

		case tar.TypeLink:
			// Hard link - apply strip-components to link target
			linkName := header.Linkname
			if stripComponents > 0 {
				parts := strings.Split(linkName, string(os.PathSeparator))
				if len(parts) <= stripComponents {
					continue // Skip this hard link, target has insufficient components
				}
				linkName = filepath.Join(parts[stripComponents:]...)
			}
			linkPath := filepath.Join(destDir, linkName)

			// Security check: ensure hard link target is within destDir
			if !strings.HasPrefix(filepath.Clean(linkPath), filepath.Clean(destDir)+string(os.PathSeparator)) {
				return fmt.Errorf("illegal hard link target: %s -> %s", header.Name, header.Linkname)
			}

			// Ensure parent directory exists
			if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
				return fmt.Errorf("create parent dir for link %s: %w", destPath, err)
			}

			// Remove existing file if present
			os.Remove(destPath)

			if err := os.Link(linkPath, destPath); err != nil {
				return fmt.Errorf("create hard link %s: %w", destPath, err)
			}

		default:
			// Skip other types (devices, FIFOs, etc.)
			continue
		}
	}

	returnDecoderToPool = true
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
