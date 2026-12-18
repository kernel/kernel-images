// Package crashsig turns Chrome crashpad minidumps into content-free crash
// signatures: which process crashed, the signal, and the crashing thread's
// stack as module+offset frames. Captured memory, registers, the full URL and
// the command line never leave the parser.
package crashsig

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"
)

const (
	minidumpSignature = 0x504d444d // "MDMP"

	streamThreadList   = 3
	streamModuleList   = 4
	streamException    = 6
	streamCrashpadInfo = 0x43500001

	contextAMD64 = 0x00100000

	// crashpadInfoVersion is MinidumpCrashpadInfo's only version.
	crashpadInfoVersion = 1

	maxFrames  = 32
	maxStreams = 256
	maxEntries = 4096
	// maxStringBytes clips every string read from a dump, and
	// maxStringBudget bounds the bytes read across all of them, so crafted
	// lengths and counts can't make one parse read the file many times over.
	// Real dumps read under 4 KiB.
	maxStringBytes  = 4096
	maxStringBudget = 1 << 20
	// A CodeView ELF record is the 4-byte signature and a build ID, 20 bytes
	// for GNU build IDs.
	maxCodeViewBytes = 64
)

// annotations copied into a Signature. Anything else, notably url-chunk (the
// full URL) and switch-N (the command line), is dropped.
var keptAnnotations = map[string]struct{}{
	"ptype":               {},
	"ver":                 {},
	"loaded-origin-0":     {},
	"top-origin":          {},
	"gpu-gl-renderer":     {},
	"renderer_foreground": {},
}

// Signature is the content-free summary of one minidump.
type Signature struct {
	ProcessType        string
	Version            string
	Signal             uint32
	SignalCode         uint32
	NullDeref          bool
	OriginHost         string
	GPURenderer        string
	RendererForeground string
	Frames             []Frame
	BuildID            string
	ThreadCount        int
	MinidumpSize       int
}

// Frame is one stack frame as an offset into a loaded module.
type Frame struct {
	Module string
	Offset uint64
}

func (f Frame) String() string {
	return fmt.Sprintf("%s+0x%x", f.Module, f.Offset)
}

// FrameStrings returns the frames formatted as module+0xoffset.
func (s *Signature) FrameStrings() []string {
	out := make([]string, 0, len(s.Frames))
	for _, f := range s.Frames {
		out = append(out, f.String())
	}
	return out
}

type module struct {
	base    uint64
	size    uint64
	name    string
	buildID string
}

type thread struct {
	id         uint32
	stackStart uint64
	stack      []byte
}

type reader struct {
	b []byte
	// budget is the string bytes left to read, shared by copies of the reader.
	budget *int
}

var errStringBudget = errors.New("minidump strings exceed the read budget")

// spend charges a string read of n bytes, plus its length prefix, to the budget.
func (r reader) spend(n uint64) error {
	if r.budget == nil {
		return nil
	}
	*r.budget -= int(n) + 4
	if *r.budget < 0 {
		return errStringBudget
	}
	return nil
}

var errTruncated = errors.New("minidump truncated")

func (r reader) u16(off uint64) (uint16, error) {
	if off+2 > uint64(len(r.b)) {
		return 0, errTruncated
	}
	return binary.LittleEndian.Uint16(r.b[off:]), nil
}

func (r reader) u32(off uint64) (uint32, error) {
	if off+4 > uint64(len(r.b)) {
		return 0, errTruncated
	}
	return binary.LittleEndian.Uint32(r.b[off:]), nil
}

func (r reader) u64(off uint64) (uint64, error) {
	if off+8 > uint64(len(r.b)) {
		return 0, errTruncated
	}
	return binary.LittleEndian.Uint64(r.b[off:]), nil
}

func (r reader) slice(off, n uint64) ([]byte, error) {
	if off+n < off || off+n > uint64(len(r.b)) {
		return nil, errTruncated
	}
	return r.b[off : off+n], nil
}

// location reads a MINIDUMP_LOCATION_DESCRIPTOR (size, rva).
func (r reader) location(off uint64) (uint64, uint64, error) {
	size, err := r.u32(off)
	if err != nil {
		return 0, 0, err
	}
	rva, err := r.u32(off + 4)
	if err != nil {
		return 0, 0, err
	}
	return uint64(size), uint64(rva), nil
}

// count reads a u32 list length and rejects lists that could not fit.
func (r reader) count(off uint64) (uint64, error) {
	n, err := r.u32(off)
	if err != nil {
		return 0, err
	}
	if n > maxEntries {
		return 0, fmt.Errorf("minidump list too long: %d", n)
	}
	return uint64(n), nil
}

func (r reader) utf16String(rva uint64) (string, error) {
	n, err := r.u32(rva)
	if err != nil {
		return "", err
	}
	if err := r.spend(min(uint64(n), maxStringBytes)); err != nil {
		return "", err
	}
	raw, err := r.slice(rva+4, min(uint64(n), maxStringBytes))
	if err != nil {
		return "", err
	}
	runes := make([]rune, 0, len(raw)/2)
	for i := 0; i+1 < len(raw); i += 2 {
		runes = append(runes, rune(binary.LittleEndian.Uint16(raw[i:])))
	}
	return string(runes), nil
}

func (r reader) utf8String(rva uint64) (string, error) {
	n, err := r.u32(rva)
	if err != nil {
		return "", err
	}
	if err := r.spend(min(uint64(n), maxStringBytes)); err != nil {
		return "", err
	}
	raw, err := r.slice(rva+4, min(uint64(n), maxStringBytes))
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// Parse extracts a Signature from an x86-64 Linux crashpad minidump. The
// dump comes from the browser VM, so a malformed one is an error, never a
// panic in the caller.
func Parse(b []byte) (sig *Signature, err error) {
	defer func() {
		if p := recover(); p != nil {
			sig, err = nil, fmt.Errorf("malformed minidump: %v", p)
		}
	}()
	budget := maxStringBudget
	return parse(b, &budget)
}

func parse(b []byte, budget *int) (*Signature, error) {
	r := reader{b: b, budget: budget}
	sig, err := r.u32(0)
	if err != nil {
		return nil, err
	}
	if sig != minidumpSignature {
		return nil, errors.New("not a minidump")
	}
	nstreams, err := r.u32(8)
	if err != nil {
		return nil, err
	}
	if nstreams > maxStreams {
		return nil, fmt.Errorf("too many minidump streams: %d", nstreams)
	}
	dir, err := r.u32(12)
	if err != nil {
		return nil, err
	}
	streams := make(map[uint32]uint64, nstreams)
	for i := uint64(0); i < uint64(nstreams); i++ {
		off := uint64(dir) + i*12
		typ, err := r.u32(off)
		if err != nil {
			return nil, err
		}
		size, rva, err := r.location(off + 4)
		if err != nil {
			return nil, err
		}
		if size == 0 || rva == 0 {
			continue
		}
		streams[typ] = rva
	}

	excRVA, ok := streams[streamException]
	if !ok {
		return nil, errors.New("minidump has no exception stream")
	}
	threads, err := r.threads(streams)
	if err != nil {
		return nil, fmt.Errorf("thread list: %w", err)
	}
	modules, err := r.modules(streams)
	if err != nil {
		return nil, fmt.Errorf("module list: %w", err)
	}

	out := &Signature{ThreadCount: len(threads), MinidumpSize: len(b)}
	crashTID, err := r.u32(excRVA)
	if err != nil {
		return nil, err
	}
	if out.Signal, err = r.u32(excRVA + 8); err != nil {
		return nil, err
	}
	if out.SignalCode, err = r.u32(excRVA + 12); err != nil {
		return nil, err
	}
	faultAddr, err := r.u64(excRVA + 24)
	if err != nil {
		return nil, err
	}
	out.NullDeref = faultAddr < 0x1000 && out.Signal == 11

	_, ctxRVA, err := r.location(excRVA + 160)
	if err != nil {
		return nil, err
	}
	frames, err := r.walk(ctxRVA, threads[crashTID], modules)
	if err != nil {
		return nil, fmt.Errorf("stack walk: %w", err)
	}
	out.Frames = frames
	for _, m := range modules {
		if m.name == "chromium" || m.name == "chrome" {
			out.BuildID = m.buildID
			break
		}
	}

	if rva, ok := streams[streamCrashpadInfo]; ok {
		// Annotations are best effort: a bad section keeps the signal and
		// stack already read and leaves the annotation fields it couldn't
		// read empty.
		ann, err := r.annotations(rva)
		out.ProcessType = ann["ptype"]
		if out.ProcessType == "" && err == nil {
			// Crashpad leaves ptype unset for the browser process.
			out.ProcessType = "browser"
		}
		out.Version = ann["ver"]
		out.GPURenderer = ann["gpu-gl-renderer"]
		out.RendererForeground = ann["renderer_foreground"]
		origin := ann["top-origin"]
		if origin == "" {
			origin = ann["loaded-origin-0"]
		}
		out.OriginHost = originHost(origin)
	}
	return out, nil
}

func originHost(origin string) string {
	if origin == "" {
		return ""
	}
	u, err := url.Parse(origin)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func (r reader) threads(streams map[uint32]uint64) (map[uint32]thread, error) {
	rva, ok := streams[streamThreadList]
	if !ok {
		return nil, errors.New("missing")
	}
	n, err := r.count(rva)
	if err != nil {
		return nil, err
	}
	out := make(map[uint32]thread, n)
	for i := uint64(0); i < n; i++ {
		off := rva + 4 + i*48
		id, err := r.u32(off)
		if err != nil {
			return nil, err
		}
		start, err := r.u64(off + 24)
		if err != nil {
			return nil, err
		}
		size, memRVA, err := r.location(off + 32)
		if err != nil {
			return nil, err
		}
		stack, err := r.slice(memRVA, size)
		if err != nil {
			return nil, err
		}
		out[id] = thread{id: id, stackStart: start, stack: stack}
	}
	return out, nil
}

func (r reader) modules(streams map[uint32]uint64) ([]module, error) {
	rva, ok := streams[streamModuleList]
	if !ok {
		return nil, errors.New("missing")
	}
	n, err := r.count(rva)
	if err != nil {
		return nil, err
	}
	out := make([]module, 0, n)
	for i := uint64(0); i < n; i++ {
		off := rva + 4 + i*108
		base, err := r.u64(off)
		if err != nil {
			return nil, err
		}
		size, err := r.u32(off + 8)
		if err != nil {
			return nil, err
		}
		nameRVA, err := r.u32(off + 20)
		if err != nil {
			return nil, err
		}
		name, err := r.utf16String(uint64(nameRVA))
		if err != nil {
			return nil, err
		}
		m := module{base: base, size: uint64(size), name: path.Base(name)}
		cvSize, cvRVA, err := r.location(off + 76)
		if err != nil {
			return nil, err
		}
		// CodeView "BpEL" record: the ELF GNU build ID follows the signature.
		if cvSize <= maxCodeViewBytes {
			if cv, err := r.slice(cvRVA, cvSize); err == nil && len(cv) > 4 && string(cv[:4]) == "LEpB" {
				m.buildID = fmt.Sprintf("%x", cv[4:])
			}
		}
		out = append(out, m)
	}
	return out, nil
}

func (t thread) read64(addr uint64) (uint64, bool) {
	if addr < t.stackStart {
		return 0, false
	}
	off := addr - t.stackStart
	if off >= uint64(len(t.stack)) || uint64(len(t.stack))-off < 8 {
		return 0, false
	}
	return binary.LittleEndian.Uint64(t.stack[off:]), true
}

func lookup(modules []module, addr uint64) (Frame, bool) {
	for _, m := range modules {
		if addr >= m.base && addr-m.base < m.size {
			return Frame{Module: m.name, Offset: addr - m.base}, true
		}
	}
	return Frame{}, false
}

// walk follows the frame-pointer chain of the crashing thread. Kernel's
// Chromium build keeps frame pointers but ships almost no unwind tables, so
// this matches what a symbol-less stackwalker recovers.
func (r reader) walk(ctxRVA uint64, t thread, modules []module) ([]Frame, error) {
	flags, err := r.u32(ctxRVA + 0x30)
	if err != nil {
		return nil, err
	}
	if flags&contextAMD64 == 0 {
		return nil, fmt.Errorf("unsupported cpu context flags %#x", flags)
	}
	rip, err := r.u64(ctxRVA + 0xF8)
	if err != nil {
		return nil, err
	}
	fp, err := r.u64(ctxRVA + 0xA0)
	if err != nil {
		return nil, err
	}
	frames := make([]Frame, 0, maxFrames)
	if f, ok := lookup(modules, rip); ok {
		frames = append(frames, f)
	} else {
		frames = append(frames, Frame{Module: "?", Offset: 0})
	}
	for len(frames) < maxFrames {
		next, ok1 := t.read64(fp)
		ret, ok2 := t.read64(fp + 8)
		if !ok1 || !ok2 || ret == 0 || next <= fp {
			break
		}
		f, ok := lookup(modules, ret)
		if !ok {
			break
		}
		// Report the call instruction rather than the return address, as
		// stackwalkers do, so offsets symbolize to the calling line.
		if f.Offset > 0 {
			f.Offset--
		}
		frames = append(frames, f)
		fp = next
	}
	return frames, nil
}

// annotations reads the process-level simple annotations and every module's
// annotation objects, keeping only keptAnnotations.
func (r reader) annotations(rva uint64) (map[string]string, error) {
	out := make(map[string]string)
	version, err := r.u32(rva)
	if err != nil {
		return out, err
	}
	if version != crashpadInfoVersion {
		return out, fmt.Errorf("unsupported crashpad info version %d", version)
	}
	keep := func(k, v string) {
		if _, ok := keptAnnotations[k]; ok && out[k] == "" {
			out[k] = strings.TrimRight(v, "\x00")
		}
	}

	_, simpleRVA, err := r.location(rva + 36)
	if err != nil {
		return out, err
	}
	if err := r.simpleDict(simpleRVA, keep); err != nil {
		return out, err
	}

	_, listRVA, err := r.location(rva + 44)
	if err != nil {
		return out, err
	}
	if listRVA == 0 {
		return out, nil
	}
	n, err := r.count(listRVA)
	if err != nil {
		return out, err
	}
	for i := uint64(0); i < n; i++ {
		infoSize, infoRVA, err := r.location(listRVA + 4 + i*12 + 4)
		if err != nil {
			return out, err
		}
		if infoSize == 0 || infoRVA == 0 {
			continue
		}
		_, modSimpleRVA, err := r.location(infoRVA + 12)
		if err != nil {
			return out, err
		}
		if err := r.simpleDict(modSimpleRVA, keep); err != nil {
			return out, err
		}
		_, objRVA, err := r.location(infoRVA + 20)
		if err != nil {
			return out, err
		}
		if err := r.annotationObjects(objRVA, keep); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (r reader) simpleDict(rva uint64, keep func(k, v string)) error {
	if rva == 0 {
		return nil
	}
	n, err := r.count(rva)
	if err != nil {
		return err
	}
	for i := uint64(0); i < n; i++ {
		keyRVA, err := r.u32(rva + 4 + i*8)
		if err != nil {
			return err
		}
		valRVA, err := r.u32(rva + 8 + i*8)
		if err != nil {
			return err
		}
		k, err := r.utf8String(uint64(keyRVA))
		if err != nil {
			return err
		}
		if _, ok := keptAnnotations[k]; !ok {
			continue
		}
		v, err := r.utf8String(uint64(valRVA))
		if err != nil {
			return err
		}
		keep(k, v)
	}
	return nil
}

func (r reader) annotationObjects(rva uint64, keep func(k, v string)) error {
	if rva == 0 {
		return nil
	}
	n, err := r.count(rva)
	if err != nil {
		return err
	}
	for i := uint64(0); i < n; i++ {
		off := rva + 4 + i*12
		nameRVA, err := r.u32(off)
		if err != nil {
			return err
		}
		typ, err := r.u16(off + 4)
		if err != nil {
			return err
		}
		valRVA, err := r.u32(off + 8)
		if err != nil {
			return err
		}
		const annotationString = 1
		if typ != annotationString {
			continue
		}
		k, err := r.utf8String(uint64(nameRVA))
		if err != nil {
			return err
		}
		if _, ok := keptAnnotations[k]; !ok {
			continue
		}
		v, err := r.utf8String(uint64(valRVA))
		if err != nil {
			return err
		}
		keep(k, v)
	}
	return nil
}
