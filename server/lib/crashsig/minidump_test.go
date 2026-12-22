package crashsig

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The fixtures are crashpad minidumps from Chrome for Testing 155.0.8059.84,
// the build the images install, run headless with a fresh profile and an empty
// environment: chrome://crash on a static local page served as
// fixture.example, Browser.crashGpuProcess, and Browser.crash.
func fixture(t testing.TB, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name + ".dmp.gz")
	require.NoError(t, err)
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	require.NoError(t, err)
	b, err := io.ReadAll(zr)
	require.NoError(t, err)
	return b
}

const (
	chromiumBuildID = "438939c970b36d1a427af9e9a49d9c139fe24d4b"
	// fixtureHost is the site the renderer fixture's page was served as.
	fixtureHost = "fixture.example"
)

func TestParse(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		processType string
		signal      uint32
		nullDeref   bool
		frames      []string
	}{
		{
			name:        "renderer-segv",
			processType: "renderer",
			signal:      11,
			nullDeref:   true,
			// minidump-stackwalk reports the same frames for this dump.
			frames: []string{"chromium+0x87c22c0", "chromium+0x87bfdbf", "chromium+0xe5ec5ac", "chromium+0x5979d9e", "chromium+0x386e2fa"},
		},
		{
			name:        "gpu-segv",
			processType: "gpu-process",
			signal:      11,
			nullDeref:   true,
			frames:      []string{"chromium+0xc7c8a64", "chromium+0x59607a5", "chromium+0x386e2fa"},
		},
		{
			name:        "browser-trap",
			processType: "browser",
			signal:      5,
			frames:      []string{"chromium+0x93cf3fa", "chromium+0x6baa472", "chromium+0x5106784"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := fixture(t, tc.name)
			s, err := Parse(b)
			require.NoError(t, err)
			assert.Equal(t, tc.processType, s.ProcessType)
			assert.Equal(t, "155.0.8059.84", s.Version)
			assert.Equal(t, tc.signal, s.Signal)
			assert.Equal(t, tc.nullDeref, s.NullDeref)
			assert.Equal(t, chromiumBuildID, s.BuildID)
			assert.Equal(t, len(b), s.MinidumpSize)
			require.GreaterOrEqual(t, len(s.Frames), len(tc.frames))
			assert.Equal(t, tc.frames, s.FrameStrings()[:len(tc.frames)])
			assert.LessOrEqual(t, len(s.Frames), maxFrames)
		})
	}
}

// The renderer fixture crashed on a page served as fixture.example, and its
// annotations carry that site and URL. None of it may reach a Signature.
func TestParseKeepsNoSiteURLOrCommandLine(t *testing.T) {
	t.Parallel()
	b := fixture(t, "renderer-segv")
	require.Contains(t, string(b), fixtureHost, "the fixture records the site it crashed on")
	s, err := Parse(b)
	require.NoError(t, err)
	all := fmt.Sprintf("%+v", *s)
	assert.NotContains(t, all, fixtureHost)
	assert.NotContains(t, all, "http")
	assert.NotContains(t, all, "--")
}

func TestParseRejectsTruncatedOrForeignInput(t *testing.T) {
	t.Parallel()
	_, err := Parse([]byte("not a minidump at all, just text"))
	require.Error(t, err)

	b := fixture(t, "renderer-segv")
	for n := 0; n < len(b); n += 97 {
		require.NotPanics(t, func() { _, _ = Parse(b[:n]) }, "prefix of %d bytes", n)
	}
}

func TestRead64RejectsAddressesThatWrap(t *testing.T) {
	t.Parallel()
	th := thread{stackStart: 0, stack: make([]byte, 16)}
	_, ok := th.read64(^uint64(0) - 3)
	assert.False(t, ok)
	_, ok = th.read64(12)
	assert.False(t, ok)
	_, ok = th.read64(8)
	assert.True(t, ok)
}

func TestStringsAreClipped(t *testing.T) {
	t.Parallel()
	b := make([]byte, 4+2*maxStringBytes)
	binary.LittleEndian.PutUint32(b, 1<<30)
	s, err := reader{b: b}.utf8String(0)
	require.NoError(t, err)
	assert.Len(t, s, maxStringBytes)
}

func TestAnnotationsSkipEmptyModuleEntries(t *testing.T) {
	t.Parallel()
	// CrashpadInfo at 0 with no simple annotations and a module list at 64
	// holding one entry whose info descriptor is empty. Reading that entry
	// as if it pointed at offset 0 would take 0x7fffffff, at offset 24, as an
	// annotation list address.
	b := make([]byte, 128)
	binary.LittleEndian.PutUint32(b, crashpadInfoVersion)
	binary.LittleEndian.PutUint32(b[24:], 0x7fffffff)
	binary.LittleEndian.PutUint32(b[48:], 64)
	binary.LittleEndian.PutUint32(b[64:], 1)
	ann, err := reader{b: b}.annotations(0)
	require.NoError(t, err)
	assert.Empty(t, ann)
}

func TestParseReportsMalformedDumpsAsErrors(t *testing.T) {
	t.Parallel()
	b := fixture(t, "renderer-segv")
	for off := 0; off < len(b); off += 61 {
		mutated := bytes.Clone(b)
		mutated[off] ^= 0xff
		require.NotPanics(t, func() { _, _ = Parse(mutated) }, "flipped byte %d", off)
	}
}

func TestParseFixturesFitTheStringBudget(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"renderer-segv", "gpu-segv", "browser-trap"} {
		budget := maxStringBudget
		_, err := parse(fixture(t, name), &budget)
		require.NoError(t, err, name)
		assert.Greater(t, budget, maxStringBudget*3/4, "%s used %d bytes", name, maxStringBudget-budget)
	}
}

func TestStringBudgetBoundsRepeatedReads(t *testing.T) {
	t.Parallel()
	// A dictionary at 8 of 4096 entries whose keys all point at one 4 KiB
	// string.
	const dict = 8
	b := make([]byte, dict+4+4096*8+4+maxStringBytes)
	strRVA := uint32(dict + 4 + 4096*8)
	binary.LittleEndian.PutUint32(b[dict:], 4096)
	for i := range 4096 {
		binary.LittleEndian.PutUint32(b[dict+4+i*8:], strRVA)
		binary.LittleEndian.PutUint32(b[dict+8+i*8:], strRVA)
	}
	binary.LittleEndian.PutUint32(b[strRVA:], maxStringBytes)
	budget := maxStringBudget
	err := reader{b: b, budget: &budget}.simpleDict(dict, func(string, string) {})
	require.ErrorIs(t, err, errStringBudget)
}

func TestModulesIgnoreOversizedCodeView(t *testing.T) {
	t.Parallel()
	// One module entry at 8 whose name is empty and whose CodeView record
	// claims the rest of the file.
	b := make([]byte, 4096)
	binary.LittleEndian.PutUint32(b, 4)
	binary.LittleEndian.PutUint32(b[4:], 1)
	binary.LittleEndian.PutUint32(b[8+20:], 200)
	binary.LittleEndian.PutUint32(b[8+76:], uint32(len(b)-300))
	binary.LittleEndian.PutUint32(b[8+80:], 300)
	copy(b[300:], "LEpB")
	mods, err := reader{b: b}.modules(map[uint32]uint64{streamModuleList: 4})
	require.NoError(t, err)
	require.Len(t, mods, 1)
	assert.Empty(t, mods[0].buildID)
}

// streamRVA returns where a stream starts in a dump.
func streamRVA(t *testing.T, b []byte, typ uint32) uint32 {
	t.Helper()
	n := binary.LittleEndian.Uint32(b[8:])
	dir := binary.LittleEndian.Uint32(b[12:])
	for i := range n {
		off := dir + i*12
		if binary.LittleEndian.Uint32(b[off:]) == typ {
			return binary.LittleEndian.Uint32(b[off+8:])
		}
	}
	t.Fatalf("stream %#x not found", typ)
	return 0
}

func TestParseKeepsStackWhenAnnotationsAreBad(t *testing.T) {
	t.Parallel()
	b := bytes.Clone(fixture(t, "renderer-segv"))
	binary.LittleEndian.PutUint32(b[streamRVA(t, b, streamCrashpadInfo):], 99)
	s, err := Parse(b)
	require.NoError(t, err)
	assert.EqualValues(t, 11, s.Signal)
	assert.Equal(t, "chromium+0x87c22c0", s.FrameStrings()[0])
	assert.Empty(t, s.ProcessType, "an unread ptype is not reported as the browser")
}

func TestParseSkipsEmptyStreams(t *testing.T) {
	t.Parallel()
	b := bytes.Clone(fixture(t, "renderer-segv"))
	n := binary.LittleEndian.Uint32(b[8:])
	dir := binary.LittleEndian.Uint32(b[12:])
	for i := range n {
		off := dir + i*12
		if binary.LittleEndian.Uint32(b[off:]) == streamCrashpadInfo {
			binary.LittleEndian.PutUint64(b[off+4:], 0)
		}
	}
	s, err := Parse(b)
	require.NoError(t, err)
	assert.EqualValues(t, 11, s.Signal)
	assert.Empty(t, s.ProcessType)
}
