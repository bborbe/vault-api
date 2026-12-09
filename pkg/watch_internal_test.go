// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"testing"

	"github.com/bborbe/vault-cli/pkg/ops"
)

// A plain Go test rather than a Ginkgo spec: this package's Ginkgo suite is the
// external vaultapi_test package, and a second RunSpecs in the same test binary
// would re-run the suite.

func TestDeliverEventAcceptsWhileTheBufferHasRoom(t *testing.T) {
	changed := make(chan ops.WatchEvent, 2)
	dropped := make(chan struct{}, 1)

	if !deliverEvent(changed, dropped, ops.WatchEvent{Name: "a"}) {
		t.Fatal("a deliver into a non-full buffer must be accepted")
	}
	if !deliverEvent(changed, dropped, ops.WatchEvent{Name: "b"}) {
		t.Fatal("a deliver into a non-full buffer must be accepted")
	}
	select {
	case <-dropped:
		t.Fatal("an accepted event must not be reported as a drop")
	default:
	}
}

// A full buffer must never stall the watcher, and must never lose the change
// silently: the drop is what the loop turns into a resync frame, so a consumer
// reloads instead of applying a stream with a hole in it.
func TestDeliverEventAnnouncesADropOnAFullBuffer(t *testing.T) {
	changed := make(chan ops.WatchEvent, 2)
	dropped := make(chan struct{}, 1)
	deliverEvent(changed, dropped, ops.WatchEvent{Name: "a"})
	deliverEvent(changed, dropped, ops.WatchEvent{Name: "b"})

	if deliverEvent(changed, dropped, ops.WatchEvent{Name: "c"}) {
		t.Fatal("a deliver into a full buffer must report a drop")
	}
	select {
	case <-dropped:
	default:
		t.Fatal("a dropped event must be announced on dropped, never silently discarded")
	}

	// A second drop in the same burst must not block on the already-full signal
	// channel: the loop needs one signal, and the watcher must not wait for it.
	if deliverEvent(changed, dropped, ops.WatchEvent{Name: "d"}) {
		t.Fatal("a deliver into a full buffer must report a drop")
	}
}
