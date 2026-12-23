// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gitrest

import (
	"context"
	stderrors "errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/golang/glog"
)

// DefaultWriteStallThreshold is how long one git-rest round-trip may take before
// the write path counts it as a stalled call. A healthy claim-ref push takes a
// few seconds; this leaves room for a slow push while still catching a
// saturated git-rest long before the executor's 30-second claim timeout
// expires.
const DefaultWriteStallThreshold = 8 * time.Second

// DefaultWriteStallWindow is the window in which stalled round-trips are
// counted, and how long the sustained-stall signal stays reported after the
// last one. The window is deliberate: a single fast answer (a claim listing
// served from git-rest's mirror) must not clear the signal while the next push
// is still stuck, so only time clears it.
const DefaultWriteStallWindow = 60 * time.Second

// DefaultWriteStallMinStalls is how many stalled round-trips must land inside
// the window before the write path reports stalled. One slow or timed-out call
// is a blip on a busy git-rest, not a stall: a single call used to drain the
// only vault-api replica from its Service endpoints. A sustained stall produces
// several stalled round-trips in the window.
const DefaultWriteStallMinStalls = 3

// Health records the outcome of git-rest round-trips so /readiness can report a
// write stall. The index and tree freshness checks cannot see this failure: the
// tree stays fresh and the index verified while every claim and write blocks on
// a git-rest that is saturated.
//
// A round-trip is stalled when it ended at or above the threshold or with a
// timeout, or while it is still in flight past the threshold. The write path is
// reported stalled only once at least DefaultWriteStallMinStalls stalled
// round-trips fall inside the window (in-flight ones included), so one slow
// call cannot trip the signal. The stall then stays reported for the window
// after the last stalled round-trip, whether or not a later fast answer
// arrives.
type Health struct {
	mu           sync.Mutex
	threshold    time.Duration
	window       time.Duration
	minStalls    int
	now          func() time.Time
	stalledUntil time.Time
	reason       string
	reported     bool
	stalls       []time.Time
	inflight     map[uint64]inflightOp
	nextID       uint64
}

type inflightOp struct {
	op      string
	started time.Time
}

// NewHealth returns a Health with the default threshold, window and minimum
// stalled round-trip count.
func NewHealth() *Health {
	return newHealth(DefaultWriteStallThreshold, DefaultWriteStallWindow, time.Now)
}

// NewHealthWithClock returns a Health whose clock is injected, so a test can
// move time without waiting out the threshold or the window.
func NewHealthWithClock(now func() time.Time) *Health {
	return newHealth(DefaultWriteStallThreshold, DefaultWriteStallWindow, now)
}

// NewHealthWithBounds returns a Health with an explicit threshold and window.
// It exists for tests that need a short bound rather than the production
// defaults.
func NewHealthWithBounds(threshold, window time.Duration) *Health {
	return newHealth(threshold, window, time.Now)
}

func newHealth(threshold, window time.Duration, now func() time.Time) *Health {
	return &Health{
		threshold: threshold,
		window:    window,
		minStalls: DefaultWriteStallMinStalls,
		now:       now,
		inflight:  map[uint64]inflightOp{},
	}
}

// Start records the beginning of one git-rest round-trip and returns the
// function that records its outcome. A nil health is handled by the caller.
func (h *Health) Start(op string) func(error) {
	h.mu.Lock()
	h.nextID++
	id := h.nextID
	h.inflight[id] = inflightOp{op: op, started: h.now()}
	h.mu.Unlock()
	return func(err error) {
		h.mu.Lock()
		started := h.inflight[id].started
		delete(h.inflight, id)
		h.mu.Unlock()
		h.Record(op, h.now().Sub(started), err)
	}
}

// Record records one completed git-rest round-trip. Only a slow or timed-out
// call is a stalled call; a fast answer and a fast error (a 409 conflict, a
// refused request) say git-rest is answering. The write path reports stalled
// once enough stalled round-trips have landed inside the window.
func (h *Health) Record(op string, duration time.Duration, err error) {
	timedOut := isTimeoutError(err)
	if !timedOut && duration < h.threshold {
		return
	}
	reason := fmt.Sprintf("%s took %s", op, duration.Round(time.Millisecond))
	if timedOut {
		reason = fmt.Sprintf("%s timed out after %s", op, duration.Round(time.Millisecond))
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	h.pruneStallsLocked(now)
	h.stalls = append(h.stalls, now)
	if len(h.stalls) < h.minStalls {
		return
	}
	h.stalledUntil = now.Add(h.window)
	h.reason = fmt.Sprintf(
		"%d stalled round-trips within %s; latest: %s",
		len(h.stalls), h.window, reason,
	)
	h.logStalledLocked(h.reason)
}

// Stalled reports whether the write path is currently stalled, with a
// human-readable reason naming the stalled round-trips.
func (h *Health) Stalled() (bool, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	if now.Before(h.stalledUntil) {
		return true, h.reason
	}
	h.reported = false
	h.pruneStallsLocked(now)
	inflightStalled := 0
	var oldestOp string
	var oldestAge time.Duration
	for _, op := range h.inflight {
		age := now.Sub(op.started)
		if age < h.threshold {
			continue
		}
		inflightStalled++
		if age > oldestAge {
			oldestOp = op.op
			oldestAge = age
		}
	}
	if len(h.stalls)+inflightStalled < h.minStalls {
		return false, ""
	}
	reason := fmt.Sprintf(
		"%d stalled round-trips within %s: %s in flight for %s",
		len(h.stalls)+inflightStalled, h.window,
		oldestOp, oldestAge.Round(time.Millisecond),
	)
	h.logStalledLocked(reason)
	return true, reason
}

func (h *Health) pruneStallsLocked(now time.Time) {
	cutoff := now.Add(-h.window)
	kept := h.stalls[:0]
	for _, at := range h.stalls {
		if at.After(cutoff) {
			kept = append(kept, at)
		}
	}
	h.stalls = kept
}

// logStalledLocked logs the crossing into the stalled state once, so a
// sustained stall leaves one warning line instead of one per round-trip.
func (h *Health) logStalledLocked(reason string) {
	if h.reported {
		return
	}
	h.reported = true
	glog.Warningf("git-rest write path stalled: %s", reason)
}

// isTimeoutError reports whether err is a deadline or a network timeout. The
// clients wrap errors, so the check unwraps through errors.Is/errors.As.
func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if stderrors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if stderrors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return false
}
