package scaletozero

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/kernel/kernel-images/server/lib/logger"
)

// TimedHold keeps scale-to-zero disabled until a deadline that every Hold call
// pushes out. All callers share one hold: it takes a single Disable when it
// starts and a single Enable once the deadline passes with no renewal.
type TimedHold struct {
	ctrl     Controller
	mu       sync.Mutex
	holding  bool
	deadline time.Time
}

func NewTimedHold(ctrl Controller) *TimedHold {
	return &TimedHold{ctrl: ctrl}
}

// Hold disables scale-to-zero if no hold is running and keeps it disabled for
// at least d from now.
func (h *TimedHold) Hold(ctx context.Context, d time.Duration) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	deadline := time.Now().Add(d)
	if h.holding {
		if deadline.After(h.deadline) {
			h.deadline = deadline
		}
		return nil
	}
	if err := h.ctrl.Disable(ctx); err != nil {
		return err
	}
	h.holding = true
	h.deadline = deadline
	log := logger.FromContext(ctx)
	time.AfterFunc(d, func() { h.expire(log) })
	return nil
}

// expire releases the hold once its deadline has passed, or waits out the
// rest of a deadline that a renewal extended.
func (h *TimedHold) expire(log *slog.Logger) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if remaining := time.Until(h.deadline); remaining > 0 {
		time.AfterFunc(remaining, func() { h.expire(log) })
		return
	}
	h.holding = false
	if err := h.ctrl.Enable(context.Background()); err != nil {
		log.Error("failed to enable scale-to-zero after timed hold", "err", err)
	}
}
