// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package stream carries indexed vault changes from the index to local
// consumers. It is the local, broker-free counterpart of the Kafka change-event
// publisher: the same change is announced here as a row delta, so a browser can
// patch one card instead of reloading a view.
package stream

import (
	"sync"
)

// Event is one indexed change: a row was created or updated (Deleted false), or
// removed (Deleted true). Seq is assigned by the Hub on publish and increases by
// one per event, so a consumer that sees a gap knows it missed events and must
// resync rather than apply a partial stream.
//
// Resync marks an event that carries no row: it tells every consumer to discard
// its model and reload, because a change it would otherwise have applied was lost
// before it could be published (a watcher buffer overflow). It consumes a sequence
// number like any other event, so the numbering stays contiguous across it.
type Event struct {
	Seq     uint64 `json:"seq"`
	Vault   string `json:"vault"`
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Path    string `json:"path"`
	Deleted bool   `json:"deleted"`
	Resync  bool   `json:"resync,omitempty"`
	Item    any    `json:"item,omitempty"`
}

// Sink is what the index calls after a change has been applied. It exists so the
// index depends on a one-method interface rather than on the Hub, which keeps the
// index testable with a recording fake.
//
//counterfeiter:generate -o ../../mocks/change_sink.go --fake-name ChangeSink . Sink
type Sink interface {
	Publish(Event) uint64
}

// Hub is the in-process fan-out. It keeps the last capacity events so a
// reconnecting consumer can catch up from a sequence number, and broadcasts each
// new event to every subscriber. A subscriber that falls behind loses events;
// the gap is visible in Seq, which is what tells its consumer to resync.
type Hub struct {
	mu     sync.Mutex
	next   uint64
	buffer []Event
	// start is the index of the oldest buffered event once the ring is full. It
	// stays 0 while the buffer is growing, so replay iterates from it in both
	// states without a branch.
	start    int
	capacity int
	subs     map[chan Event]struct{}
}

// NewHub creates a hub that remembers the last capacity events. A capacity <= 0
// falls back to 4096, which is far more than a reconnect needs and still small
// enough that the buffer costs a few hundred kilobytes.
func NewHub(capacity int) *Hub {
	if capacity <= 0 {
		capacity = 4096
	}
	return &Hub{
		buffer:   make([]Event, 0, capacity),
		capacity: capacity,
		subs:     make(map[chan Event]struct{}),
	}
}

// Publish assigns the next sequence number, records the event in the catch-up
// buffer and broadcasts it. It never blocks: a subscriber whose buffer is full
// drops this event, and the gap in Seq is what makes it resync.
func (h *Hub) Publish(ev Event) uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.next++
	ev.Seq = h.next
	if len(h.buffer) < h.capacity {
		h.buffer = append(h.buffer, ev)
	} else {
		// A ring overwrite is O(1); copying the slice on every event would make
		// publishing O(capacity) for a buffer that is full most of the time.
		h.buffer[h.start] = ev
		h.start = (h.start + 1) % h.capacity
	}
	for ch := range h.subs {
		select {
		case ch <- ev:
		default:
		}
	}
	return ev.Seq
}

// CurrentSeq is the sequence number of the last published event, 0 before any.
func (h *Hub) CurrentSeq() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.next
}

// Subscribe returns every buffered event after since, a channel for live events,
// a cancel function and whether the buffer no longer reaches back to since. When
// truncated is true the caller must send a resync instead of replaying the
// partial buffer: applying the surviving tail after a gap would leave the
// consumer's model silently missing the events the buffer dropped.
//
// since may legitimately be ahead of the hub — a consumer holding a sequence
// number from before a process restart. That is also a resync, never a wait for
// numbers that will never be published.
func (h *Hub) Subscribe(
	since uint64,
) (replay []Event, ch <-chan Event, cancel func(), truncated bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	oldest := uint64(0)
	if len(h.buffer) > 0 {
		oldest = h.buffer[h.start].Seq
	}
	if since > h.next {
		truncated = true
	} else if len(h.buffer) > 0 && since+1 < oldest {
		truncated = true
	}

	if !truncated {
		replay = make([]Event, 0, len(h.buffer))
		for n := 0; n < len(h.buffer); n++ {
			ev := h.buffer[(h.start+n)%len(h.buffer)]
			if ev.Seq > since {
				replay = append(replay, ev)
			}
		}
	}

	sub := make(chan Event, 256)
	h.subs[sub] = struct{}{}
	cancel = func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if _, present := h.subs[sub]; present {
			delete(h.subs, sub)
			close(sub)
		}
	}
	return replay, sub, cancel, truncated
}
