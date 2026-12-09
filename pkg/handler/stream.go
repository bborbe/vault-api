// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/bborbe/vault-api/pkg/stream"
)

// streamHeartbeat is how long an idle SSE connection goes without a byte before
// a comment frame is written. It keeps a proxy or a browser from treating a quiet
// stream as dead; it carries no event and changes no sequence number.
const streamHeartbeat = 15 * time.Second

// handleEvents serves GET /api/v1/events as server-sent events. Each frame is one
// row change with its sequence number. A caller that reconnects passes since=<seq>
// and receives the buffered events after it before the live stream resumes; when
// the buffer no longer reaches back that far the handler sends a resync frame
// instead, so the caller full-loads rather than applying a stream with a hole in
// it.
//
// The stream is the local counterpart of the Kafka change-event topic: same
// changes, no broker, one row per frame.
func handleEvents(hub *stream.Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error": "streaming_unsupported",
			})
			return
		}
		// The server's WriteTimeout bounds the whole response, not one write, so the
		// 30 s default in bborbe/http severs a live stream mid-flight. An SSE
		// response is unbounded by design — it ends when the client disconnects — so
		// clear the deadline for this response only. A writer that cannot carry a
		// deadline (httptest.ResponseRecorder) has none to clear, which is why the
		// error is ignored rather than fatal.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
		since, ok := parseSince(w, r, hub)
		if !ok {
			return
		}
		writeStreamHeaders(w, flusher)

		replay, ch, cancel, truncated := hub.Subscribe(since)
		defer cancel()

		last := writeReplay(w, flusher, hub, replay, truncated, since)
		pumpEvents(r.Context(), w, flusher, hub, ch, last)
	}
}

// writeStreamHeaders starts the SSE response. X-Accel-Buffering stops a reverse
// proxy from holding frames until the connection closes, which would turn a live
// stream into a batch.
func writeStreamHeaders(w http.ResponseWriter, flusher http.Flusher) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
}

// writeReplay writes the catch-up frames and returns the last sequence number the
// caller has now seen. A truncated buffer is replaced by one resync frame, never
// by the partial tail: applying a tail after a hole would leave the caller's model
// silently missing the dropped events.
func writeReplay(
	w http.ResponseWriter,
	flusher http.Flusher,
	hub *stream.Hub,
	replay []stream.Event,
	truncated bool,
	since uint64,
) uint64 {
	if truncated {
		// One read, so the resync cursor and the caller's watermark agree. Two
		// reads let an event published between them land on the live channel with
		// Seq <= the second read, which would look like a gap.
		seq := hub.CurrentSeq()
		writeResync(w, flusher, seq)
		return seq
	}
	last := since
	for _, ev := range replay {
		writeFrame(w, flusher, ev)
		last = ev.Seq
	}
	return last
}

// pumpEvents forwards live events until the client disconnects. A gap in the
// sequence numbers means a subscriber buffer overflowed or a frame was lost, so a
// resync is written before the event to rebuild the caller's model rather than
// patch onto a hole.
func pumpEvents(
	ctx context.Context,
	w http.ResponseWriter,
	flusher http.Flusher,
	hub *stream.Hub,
	ch <-chan stream.Event,
	last uint64,
) {
	heartbeat := time.NewTicker(streamHeartbeat)
	defer heartbeat.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, open := <-ch:
			if !open {
				return
			}
			// An event at or below the watermark is already covered by the replay
			// (it was published between Subscribe and the cursor read). Dropping it
			// here is what keeps that race from looking like a gap.
			if ev.Seq <= last {
				continue
			}
			// A gap means a subscriber buffer overflowed or a frame was lost, so a
			// resync is written before the event. A resync event already carries that
			// instruction, and writing the gap frame too would hand the consumer two
			// cursors with different sequence numbers.
			if last != 0 && ev.Seq != last+1 && !ev.Resync {
				writeResync(w, flusher, hub.CurrentSeq())
			}
			writeFrame(w, flusher, ev)
			last = ev.Seq
		case <-heartbeat.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}

// handleEventSeq serves GET /api/v1/events/seq. A caller reads it after its REST
// load and subscribes from that number, so the events it already has are not
// replayed.
func handleEventSeq(hub *stream.Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]uint64{"seq": hub.CurrentSeq()})
	}
}

// parseSince reads the optional since parameter. Absent means live-only, which is
// the current sequence number: a caller that has not named a starting point has
// no backlog to catch up on. A value that is not a number is refused rather than
// ignored, because a silently dropped since replays the whole buffer over a
// client that asked for a delta.
func parseSince(w http.ResponseWriter, r *http.Request, hub *stream.Hub) (uint64, bool) {
	raw := r.URL.Query().Get("since")
	if raw == "" {
		// A browser EventSource reconnects with Last-Event-ID, not with a query
		// parameter, so the standard header is the resume cursor on that path.
		raw = r.Header.Get("Last-Event-ID")
	}
	if raw == "" {
		return hub.CurrentSeq(), true
	}
	since, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid_filter",
			"filter": "since",
			"reason": "expected an unsigned sequence number",
		})
		return 0, false
	}
	return since, true
}

// writeEvent renders one change frame. The id line carries the sequence number,
// so a browser's EventSource reconnects with Last-Event-ID and the handler can
// resume from it.
func writeEvent(w http.ResponseWriter, flusher http.Flusher, ev stream.Event) {
	data, err := json.Marshal(ev)
	if err != nil {
		// A row that cannot be encoded is skipped rather than closing the stream:
		// one bad frame must not take every later change with it.
		return
	}
	fmt.Fprintf(w, "event: change\nid: %d\ndata: %s\n\n", ev.Seq, data)
	flusher.Flush()
}

// writeFrame renders one published event. A resync event carries no row — it is
// the index saying a change it could not announce was lost before it reached the
// index — so it is written as the same resync frame a truncated buffer produces,
// and the consumer reloads instead of applying a stream with a hole in it.
func writeFrame(w http.ResponseWriter, flusher http.Flusher, ev stream.Event) {
	if ev.Resync {
		writeResync(w, flusher, ev.Seq)
		return
	}
	writeEvent(w, flusher, ev)
}

// writeResync tells the caller to discard its model and full-load the view. It
// carries the current sequence number so the caller can subscribe from it once
// the reload completes.
func writeResync(w http.ResponseWriter, flusher http.Flusher, seq uint64) {
	fmt.Fprintf(w, "event: resync\ndata: {\"seq\":%d}\n\n", seq)
	flusher.Flush()
}
