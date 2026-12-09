// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bborbe/vault-cli/pkg/ops"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/vault-api/pkg/stream"
)

// These specs live in the internal package (like merge_test.go) because the
// behaviour they cover is unexported. They run under the external suite's
// RunSpecs, so no second entry point is needed.

// deltaRecordingSink records what the index publishes, so a spec can tell a row
// event from a resync.
type deltaRecordingSink struct {
	mu     sync.Mutex
	events []stream.Event
}

func (s *deltaRecordingSink) Publish(ev stream.Event) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
	return 0
}

func (s *deltaRecordingSink) snapshot() []stream.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]stream.Event(nil), s.events...)
}

var _ = Describe("deliverEvent", func() {
	var changed chan ops.WatchEvent
	var dropped chan struct{}

	BeforeEach(func() {
		changed = make(chan ops.WatchEvent, 2)
		dropped = make(chan struct{}, 1)
	})

	It("accepts an event while the buffer has room and reports no drop", func() {
		Expect(deliverEvent(changed, dropped, ops.WatchEvent{Name: "a"})).To(BeTrue())
		Expect(deliverEvent(changed, dropped, ops.WatchEvent{Name: "b"})).To(BeTrue())
		Consistently(dropped).ShouldNot(Receive())
	})

	// A full buffer must never stall the watcher, and must never lose the change
	// silently: the drop is what the loop turns into a resync frame, so a consumer
	// reloads instead of applying a stream with a hole in it.
	It("announces a drop on a full buffer instead of discarding it silently", func() {
		Expect(deliverEvent(changed, dropped, ops.WatchEvent{Name: "a"})).To(BeTrue())
		Expect(deliverEvent(changed, dropped, ops.WatchEvent{Name: "b"})).To(BeTrue())

		Expect(deliverEvent(changed, dropped, ops.WatchEvent{Name: "c"})).To(BeFalse())
		Eventually(dropped).Should(Receive())

		// A second drop in the same burst must not block on the already-full signal
		// channel: the loop needs one signal, and the watcher must not wait for it.
		Expect(deliverEvent(changed, dropped, ops.WatchEvent{Name: "d"})).To(BeFalse())
	})
})

var _ = Describe("startRebuilder", func() {
	var (
		ctx       context.Context
		cancel    context.CancelFunc
		stop      func()
		vaultPath string
		store     storage.PageStorage
		index     *Index
		sink      *deltaRecordingSink
	)

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-rebuilder-test")
		Expect(err).To(BeNil())
		for _, dir := range []string{"25 Tasks", "24 Goals", "23 Topics"} {
			Expect(os.MkdirAll(filepath.Join(vaultPath, dir), 0o700)).To(Succeed())
		}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		storageConfig.TopicsDir = "23 Topics"
		store = storage.NewPageStorage(storageConfig)
		index = NewIndex(Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}, NewNoopMetrics())
		sink = &deltaRecordingSink{}
		index.SetChangeSink(sink)
		stop = func() {}
	})

	AfterEach(func() {
		cancel()
		stop()
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	It("rebuilds off the caller's goroutine and advances the change-event baseline", func() {
		var headCalls atomic.Int64
		request, _, wait := startRebuilder(ctx, index, store, func(string) {
			headCalls.Add(1)
		})
		stop = wait

		request()
		Eventually(index.Publishes).Should(Equal(uint64(1)))
		Eventually(headCalls.Load).Should(Equal(int64(1)))
	})

	It("coalesces requests made while a rebuild is queued", func() {
		request, _, wait := startRebuilder(ctx, index, store, nil)
		stop = wait

		// Far more requests than the channel can hold: the extra ones must be
		// dropped, not block the caller and not start a rebuild each.
		for i := 0; i < 100; i++ {
			request()
		}
		Eventually(index.Publishes).Should(Equal(uint64(1)))
		Consistently(index.Publishes, 200*time.Millisecond).Should(BeNumerically("<=", uint64(2)))
	})

	It("publishes one resync after a rebuild that actually published", func() {
		_, requestWithResync, wait := startRebuilder(ctx, index, store, nil)
		stop = wait

		requestWithResync()
		Eventually(index.Publishes).Should(Equal(uint64(1)))
		Eventually(func() int {
			resyncs := 0
			for _, ev := range sink.snapshot() {
				if ev.Resync {
					resyncs++
				}
			}
			return resyncs
		}).Should(Equal(1))
	})

	It("does not publish a resync when no rebuild was requested with one", func() {
		request, _, wait := startRebuilder(ctx, index, store, nil)
		stop = wait

		request()
		Eventually(index.Publishes).Should(Equal(uint64(1)))
		Consistently(func() int {
			resyncs := 0
			for _, ev := range sink.snapshot() {
				if ev.Resync {
					resyncs++
				}
			}
			return resyncs
		}, 200*time.Millisecond).Should(Equal(0))
	})

	It("returns from the shutdown wait once ctx is cancelled", func() {
		_, _, wait := startRebuilder(ctx, index, store, nil)
		stop = wait

		cancel()
		done := make(chan struct{})
		go func() {
			wait()
			close(done)
		}()
		Eventually(done, 2*time.Second).Should(BeClosed())
	})
})
