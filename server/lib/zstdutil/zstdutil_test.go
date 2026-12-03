package zstdutil

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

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

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("boom") }

func TestTarUntarZstdPoolingAllLevelsAndErrorRecovery(t *testing.T) {
	sourceDir := t.TempDir()
	for i := 0; i < 40; i++ {
		p := filepath.Join(sourceDir, fmt.Sprintf("dir_%d/file_%02d.txt", i%4, i))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0755))
		require.NoError(t, os.WriteFile(p, []byte(fmt.Sprintf("payload-%02d", i)), 0644))
	}

	levels := []CompressionLevel{LevelFastest, LevelDefault, LevelBetter, LevelBest}

	// Verify writer/reader errors do not poison pooled encoders or decoders.
	for _, level := range levels {
		require.Error(t, TarZstdDir(failingWriter{}, sourceDir, level))
	}
	require.Error(t, UntarZstd(bytes.NewReader([]byte("not a valid zstd stream")), t.TempDir(), 0))

	// Exercise pooled encoders/decoders concurrently across all compression levels.
	var wg sync.WaitGroup
	for _, level := range levels {
		for g := 0; g < 3; g++ {
			wg.Add(1)
			go func(lvl CompressionLevel) {
				defer wg.Done()
				archive, err := TarZstdDirToBytes(sourceDir, lvl)
				if !assert.NoError(t, err) {
					return
				}

				destDir := t.TempDir()
				if !assert.NoError(t, UntarZstd(bytes.NewReader(archive), destDir, 0)) {
					return
				}
				for i := 0; i < 40; i += 7 {
					p := filepath.Join(destDir, fmt.Sprintf("dir_%d/file_%02d.txt", i%4, i))
					data, err := os.ReadFile(p)
					if !assert.NoError(t, err) {
						return
					}
					assert.Equal(t, fmt.Sprintf("payload-%02d", i), string(data))
				}
			}(level)
		}
	}
	wg.Wait()
}

func makeBenchmarkSourceDir(b *testing.B, numFiles, fileSize int) string {
	b.Helper()
	dir := b.TempDir()
	chunk := []byte(`{"id":"item","enabled":true,"url":"https://example.com/path/to/resource","payload":"abcdefghijklmnopqrstuvwxyz0123456789"}` + "\n")
	payload := bytes.Repeat(chunk, (fileSize/len(chunk))+1)[:fileSize]
	for i := 0; i < numFiles; i++ {
		sub := filepath.Join(dir, "dir_"+string(rune('a'+(i%8))))
		if err := os.MkdirAll(sub, 0755); err != nil {
			b.Fatal(err)
		}
		p := filepath.Join(sub, "file_"+string(rune('a'+(i/26)%26))+string(rune('a'+(i%26)))+".json")
		if err := os.WriteFile(p, payload, 0644); err != nil {
			b.Fatal(err)
		}
	}
	return dir
}

func BenchmarkTarZstdDir(b *testing.B) {
	srcDir := makeBenchmarkSourceDir(b, 100, 8*1024)
	for _, level := range []CompressionLevel{LevelFastest, LevelDefault} {
		b.Run(string(level), func(b *testing.B) {
			var buf bytes.Buffer
			b.ReportAllocs()
			for b.Loop() {
				buf.Reset()
				if err := TarZstdDir(&buf, srcDir, level); err != nil {
					b.Fatal(err)
				}
				b.SetBytes(int64(buf.Len()))
			}
		})
	}
}

func BenchmarkUntarZstd(b *testing.B) {
	srcDir := makeBenchmarkSourceDir(b, 100, 8*1024)
	archive, err := TarZstdDirToBytes(srcDir, LevelDefault)
	if err != nil {
		b.Fatal(err)
	}
	destDir := b.TempDir()

	b.SetBytes(int64(len(archive)))
	b.ReportAllocs()
	for b.Loop() {
		if err := UntarZstd(bytes.NewReader(archive), destDir, 0); err != nil {
			b.Fatal(err)
		}
	}
}
