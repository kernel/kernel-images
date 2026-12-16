package events

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
)

// S2StorageWriter reads from an EventStream and forwards each event after
// afterSeq to the storage open returns. Call Start to begin, Stop to drain and
// shut down.
type S2StorageWriter struct {
	es       *EventStream
	open     func(ctx context.Context) (Storage, error)
	afterSeq uint64
	log      *slog.Logger

	mu      sync.Mutex
	started bool
	storage Storage
	writer  *StorageWriter
	done    chan struct{}
}

// Start opens the storage and begins reading from the event stream. ctx
// governs the Run loop — cancel it (e.g. on SIGTERM) to stop reading. The
// storage itself outlives ctx and is closed by Stop after flushing.
func (w *S2StorageWriter) Start(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started {
		return fmt.Errorf("s2storagewriter: Start called more than once")
	}
	storage, err := w.open(ctx)
	if err != nil {
		return err
	}
	w.startLocked(ctx, storage)
	return nil
}

// startLocked begins forwarding to an opened storage. Requires w.mu.
func (w *S2StorageWriter) startLocked(ctx context.Context, storage Storage) {
	w.storage = storage
	w.writer = NewStorageWriterAfter(w.es, storage, w.log, w.afterSeq)
	w.done = make(chan struct{})
	w.started = true
	go func() {
		defer close(w.done)
		if err := w.writer.Run(ctx); err != nil && ctx.Err() == nil {
			w.log.Error("s2 storage writer failed", "err", err)
		}
	}()
}

// Stop waits for the Run goroutine to exit, drains any remaining ring events,
// then closes the storage. ctx bounds the total shutdown time.
func (w *S2StorageWriter) Stop(ctx context.Context) error {
	w.mu.Lock()
	if !w.started {
		w.mu.Unlock()
		return nil
	}
	w.mu.Unlock()

	select {
	case <-w.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := w.writer.Drain(ctx); err != nil {
		w.log.Warn("s2 storage writer: drain incomplete", "err", err)
	}
	return w.storage.Close(ctx)
}

// S2StorageController opens at most one writer because StorageWriter is
// single-use and an append session is bound to one stream. The writer posts to
// the metro-api relay, which appends to the instance's stream on the VM's
// behalf.
type S2StorageController struct {
	es       *EventStream
	streamFn func() string
	// open builds the storage for a resolved stream.
	open    func(ctx context.Context, stream string) (Storage, error)
	logAttr []any
	log     *slog.Logger

	mu          sync.Mutex
	writer      *S2StorageWriter
	cancel      context.CancelFunc
	start       *s2ControllerStart
	stopDone    chan struct{}
	everStarted bool
}

type s2ControllerStart struct {
	done chan struct{}
	err  error
}

// Start opens the writer, which stores only events published after afterSeq:
// the ring still holds whatever was captured before storage was wanted, and
// that must not be persisted. afterSeq applies to the call that opens the
// writer; once one has, later calls are no-ops.
func (c *S2StorageController) Start(parent context.Context, afterSeq uint64) (err error) {
	c.mu.Lock()
	if c.everStarted {
		c.mu.Unlock()
		return nil
	}
	if c.start != nil {
		start := c.start
		c.mu.Unlock()
		if err := waitForS2ControllerOperation(parent, start.done); err != nil {
			return err
		}
		return start.err
	}
	start := &s2ControllerStart{done: make(chan struct{})}
	c.start = start
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		start.err = err
		c.start = nil
		close(start.done)
		c.mu.Unlock()
	}()

	stream := c.streamFn()
	if stream == "" {
		return nil
	}
	runCtx, cancel := context.WithCancel(parent)
	w := &S2StorageWriter{
		es:       c.es,
		open:     func(ctx context.Context) (Storage, error) { return c.open(ctx, stream) },
		afterSeq: afterSeq,
		log:      c.log,
	}
	if err = w.Start(runCtx); err != nil {
		cancel()
		return err
	}
	c.log.Info("S2 storage enabled", append(slices.Clone(c.logAttr), "stream", stream)...)
	c.mu.Lock()
	c.writer, c.cancel, c.everStarted = w, cancel, true
	c.mu.Unlock()
	return nil
}

func (c *S2StorageController) Stop(ctx context.Context) error {
	for {
		c.mu.Lock()
		if c.start != nil {
			start := c.start
			c.mu.Unlock()
			if err := waitForS2ControllerOperation(ctx, start.done); err != nil {
				return err
			}
			continue
		}
		if c.stopDone != nil {
			stopDone := c.stopDone
			c.mu.Unlock()
			if err := waitForS2ControllerOperation(ctx, stopDone); err != nil {
				return err
			}
			continue
		}
		if c.writer == nil {
			c.mu.Unlock()
			return nil
		}
		writer, cancel := c.writer, c.cancel
		stopDone := make(chan struct{})
		c.stopDone = stopDone
		c.mu.Unlock()

		cancel()
		err := writer.Stop(ctx)

		c.mu.Lock()
		if err == nil {
			c.writer, c.cancel = nil, nil
		}
		c.stopDone = nil
		close(stopDone)
		c.mu.Unlock()
		return err
	}
}

func waitForS2ControllerOperation(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *S2StorageController) Running() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writer != nil
}

// EverStarted remains true after Stop so callers can tell whether anything
// could have been persisted.
func (c *S2StorageController) EverStarted() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.everStarted
}
