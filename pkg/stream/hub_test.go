// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package stream_test

import (
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/vault-api/pkg/stream"
)

var _ = Describe("Hub", func() {
	It("assigns increasing sequence numbers", func() {
		hub := stream.NewHub(10)

		Expect(hub.Publish(stream.Event{ID: "a"})).To(Equal(uint64(1)))
		Expect(hub.Publish(stream.Event{ID: "b"})).To(Equal(uint64(2)))
		Expect(hub.CurrentSeq()).To(Equal(uint64(2)))
	})

	It("replays the buffered events after since", func() {
		hub := stream.NewHub(10)
		hub.Publish(stream.Event{ID: "a"})
		hub.Publish(stream.Event{ID: "b"})
		hub.Publish(stream.Event{ID: "c"})

		replay, _, cancel, truncated := hub.Subscribe(1)
		defer cancel()

		Expect(truncated).To(BeFalse())
		Expect(replay).To(HaveLen(2))
		Expect(replay[0].ID).To(Equal("b"))
		Expect(replay[1].ID).To(Equal("c"))
	})

	It("delivers live events to a subscriber", func() {
		hub := stream.NewHub(10)
		replay, ch, cancel, truncated := hub.Subscribe(hub.CurrentSeq())
		defer cancel()
		Expect(truncated).To(BeFalse())
		Expect(replay).To(BeEmpty())

		hub.Publish(stream.Event{ID: "live"})

		Eventually(ch, time.Second).Should(Receive(HaveField("ID", "live")))
	})

	It("marks a subscription truncated when since predates the buffer", func() {
		hub := stream.NewHub(2)
		hub.Publish(stream.Event{ID: "a"})
		hub.Publish(stream.Event{ID: "b"})
		hub.Publish(stream.Event{ID: "c"})

		_, _, cancel, truncated := hub.Subscribe(0)
		defer cancel()

		Expect(truncated).To(BeTrue())
	})

	It("marks a subscription truncated when since is ahead of the hub", func() {
		hub := stream.NewHub(10)
		hub.Publish(stream.Event{ID: "a"})

		_, _, cancel, truncated := hub.Subscribe(5)
		defer cancel()

		Expect(truncated).To(BeTrue())
	})

	It("closes the channel when the subscription is cancelled", func() {
		hub := stream.NewHub(10)
		_, ch, cancel, _ := hub.Subscribe(0)
		cancel()

		_, open := <-ch
		Expect(open).To(BeFalse())
	})

	It("keeps the newest events when the ring overflows", func() {
		hub := stream.NewHub(2)
		hub.Publish(stream.Event{ID: "a"})
		hub.Publish(stream.Event{ID: "b"})
		hub.Publish(stream.Event{ID: "c"})

		_, _, cancelOld, truncated := hub.Subscribe(0)
		defer cancelOld()
		Expect(truncated).To(BeTrue())

		replay, _, cancel, truncated := hub.Subscribe(2)
		defer cancel()
		Expect(truncated).To(BeFalse())
		Expect(replay).To(HaveLen(1))
		Expect(replay[0].ID).To(Equal("c"))
	})

	It("serializes concurrent publishes", func() {
		hub := stream.NewHub(64)
		var wg sync.WaitGroup
		for range 100 {
			wg.Go(func() {
				hub.Publish(stream.Event{ID: "x"})
			})
		}
		wg.Wait()

		Expect(hub.CurrentSeq()).To(Equal(uint64(100)))
	})
})
