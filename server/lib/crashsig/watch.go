package crashsig

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
)

// DefaultDirs are the crashpad databases Chromium can use in the images: the
// Chromium build's and Chrome for Testing's, for a browser run as kernel or as
// root. Uploads are off, so every report stays in <dir>/pending until the VM is
// gone.
var DefaultDirs = []string{
	"/home/kernel/.config/chromium/Crash Reports",
	"/home/kernel/.config/google-chrome-for-testing/Crash Reports",
	"/root/.config/chromium/Crash Reports",
	"/root/.config/google-chrome-for-testing/Crash Reports",
}

const (
	// MaxReportBytes skips dumps larger than this without reading them. Real
	// minidumps are 120-420 KiB.
	MaxReportBytes = 4 << 20
	// maxLogged caps signatures logged per process, so a crash loop can't
	// flood the log.
	maxLogged = 64
	// settle is how long a dump must go without filesystem events before it
	// is read. Crashpad finishes a report in new/ and renames it into
	// pending/, so a dump is normally complete when it appears.
	settle = 250 * time.Millisecond
	// maxAttempts retries a dump that fails to parse, in case it was still
	// being written.
	maxAttempts = 3
	// pollInterval is how often the crash directories are looked for until one
	// exists, or while a watched one is missing. A VM runs one browser, so
	// otherwise polling stops once one is watched.
	pollInterval = 5 * time.Second
)

// Identity reports the instance this VM runs as, for joining log lines to the
// session that owns it.
type Identity interface {
	InstanceName() string
	Metro() string
}

// Watcher logs one content-free signature line for each Chrome crash report
// written while it runs.
type Watcher struct {
	dirs     []string
	log      *slog.Logger
	identity Identity

	// now, readFile and pollEvery are replaced in tests.
	now       func() time.Time
	readFile  func(path string) ([]byte, error)
	pollEvery time.Duration

	seen   map[string]struct{}
	logged int
}

// NewWatcher returns a Watcher for the given crashpad database directories.
func NewWatcher(dirs []string, identity Identity, log *slog.Logger) *Watcher {
	return &Watcher{
		dirs:      dirs,
		log:       log,
		identity:  identity,
		now:       time.Now,
		readFile:  readReport,
		pollEvery: pollInterval,
		seen:      make(map[string]struct{}),
	}
}

type queued struct {
	lastEvent time.Time
	attempts  int
}

// Run watches until ctx is done. Reports already present when Run starts were
// written before this process (a restart, or a VM restored from a snapshot)
// and are not logged.
func (w *Watcher) Run(ctx context.Context) error {
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("create crash report watcher: %w", err)
	}
	defer fsw.Close()

	watched := make(map[string]bool, len(w.dirs))
	// lost holds watched directories that were removed, looked for again
	// until they come back.
	lost := make(map[string]bool, len(w.dirs))
	baselined := make(map[string]bool, len(w.dirs))
	queue := make(map[string]*queued)

	// tryWatch watches every crash directory that exists and isn't watched
	// yet. At startup its existing reports are baselined; a directory that
	// appears later was created by a Chromium launched after this process, so
	// its reports are all new.
	tryWatch := func(startup bool) {
		for _, dir := range w.dirs {
			pending := filepath.Join(dir, "pending")
			if watched[pending] {
				continue
			}
			if fi, err := os.Stat(pending); err != nil || !fi.IsDir() {
				continue
			}
			if err := fsw.Add(pending); err != nil {
				w.log.Warn("crash signatures: watch crash reports", "dir", pending, "err", err)
				continue
			}
			watched[pending] = true
			delete(lost, pending)
			names, err := dumpNames(pending)
			if err != nil {
				w.log.Warn("crash signatures: list crash reports", "dir", pending, "err", err)
			}
			baseline := startup && !baselined[pending]
			for _, name := range names {
				if baseline {
					w.seen[reportID(name)] = struct{}{}
					continue
				}
				queue[filepath.Join(pending, name)] = &queued{lastEvent: w.now()}
			}
			baselined[pending] = true
			w.log.Info("crash signatures: watching crash reports", "dir", pending, "existing_reports", len(names), "baselined", baseline)
		}
	}

	tryWatch(true)
	if len(watched) == 0 {
		w.log.Info("crash signatures: no crash report directory yet, checking periodically", "dirs", w.dirs)
	}
	poll := time.NewTicker(w.pollEvery)
	defer poll.Stop()
	var drain <-chan time.Time

	for {
		if drain == nil && len(queue) > 0 {
			drain = time.After(settle)
		}
		var pollC <-chan time.Time
		if len(watched) == 0 || len(lost) > 0 {
			pollC = poll.C
		}
		select {
		case <-ctx.Done():
			return nil
		case <-pollC:
			tryWatch(false)
		case ev, ok := <-fsw.Events:
			if !ok {
				return nil
			}
			if watched[ev.Name] && ev.Has(fsnotify.Remove|fsnotify.Rename) {
				_ = fsw.Remove(ev.Name)
				delete(watched, ev.Name)
				lost[ev.Name] = true
				continue
			}
			if ev.Has(fsnotify.Create|fsnotify.Write) && strings.HasSuffix(ev.Name, ".dmp") {
				if q, ok := queue[ev.Name]; ok {
					q.lastEvent = w.now()
				} else {
					queue[ev.Name] = &queued{lastEvent: w.now()}
				}
			}
		case err, ok := <-fsw.Errors:
			if !ok {
				return nil
			}
			w.log.Warn("crash signatures: watcher error", "err", err)
		case <-drain:
			drain = nil
			for path, q := range queue {
				if w.now().Sub(q.lastEvent) < settle {
					continue
				}
				q.attempts++
				if w.handle(path, q.attempts >= maxAttempts) {
					delete(queue, path)
				} else {
					q.lastEvent = w.now()
				}
			}
		}
	}
}

// handle logs one report and reports whether it is done with it. A report
// that fails to parse is retried until final, in case it was still being
// written.
func (w *Watcher) handle(path string, final bool) bool {
	id := reportID(filepath.Base(path))
	if _, ok := w.seen[id]; ok {
		return true
	}
	b, err := w.readFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	var sig *Signature
	if err == nil {
		sig, err = Parse(b)
	}
	if err != nil && !final && !errors.Is(err, errTooLarge) {
		return false
	}
	w.seen[id] = struct{}{}
	if w.logged >= maxLogged {
		if w.logged == maxLogged {
			w.log.Warn("crash signatures: limit reached, not logging more", "limit", maxLogged)
			w.logged++
		}
		return true
	}
	w.logged++

	attrs := []any{"report_id", id}
	if w.identity != nil {
		attrs = append(attrs, "instance_name", w.identity.InstanceName(), "metro", w.identity.Metro())
	}
	if err != nil {
		w.log.Warn("crash signatures: unreadable crash report", append(attrs, "err", err)...)
		return true
	}
	w.log.Info("browser crash signature", append(attrs,
		"process_type", sig.ProcessType,
		"signal", sig.Signal,
		"signal_code", sig.SignalCode,
		"null_deref", sig.NullDeref,
		"origin_host", sig.OriginHost,
		"chrome_version", sig.Version,
		"build_id", sig.BuildID,
		"gpu_renderer", sig.GPURenderer,
		"renderer_foreground", sig.RendererForeground,
		"thread_count", sig.ThreadCount,
		"minidump_bytes", sig.MinidumpSize,
		"frames", strings.Join(sig.FrameStrings(), " "),
	)...)
	return true
}

var errTooLarge = errors.New("crash report too large")

func readReport(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxReportBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxReportBytes {
		return nil, fmt.Errorf("%w: over %d bytes", errTooLarge, MaxReportBytes)
	}
	return b, nil
}

func dumpNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".dmp") {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

func reportID(name string) string {
	return strings.TrimSuffix(name, ".dmp")
}
