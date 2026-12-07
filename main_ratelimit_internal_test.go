// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The rate limiter's whole job is that two HEAD moves inside one interval produce
// one rebuild rather than two. shouldRebuild is that decision, split out of the
// loop so it can be asserted without waiting out a real ten-minute interval.
var _ = Describe("shouldRebuild", func() {
	var saved time.Duration

	BeforeEach(func() { saved = rebuildInterval })
	AfterEach(func() { rebuildInterval = saved })

	It("skips a move that lands inside the interval", func() {
		rebuildInterval = 10 * time.Minute
		last := time.Now()
		Expect(shouldRebuild(last, last.Add(time.Minute))).To(BeFalse())
		Expect(shouldRebuild(last, last.Add(9*time.Minute))).To(BeFalse())
	})

	It("rebuilds once the interval has elapsed", func() {
		rebuildInterval = 10 * time.Minute
		last := time.Now()
		Expect(shouldRebuild(last, last.Add(10*time.Minute))).To(BeTrue())
		Expect(shouldRebuild(last, last.Add(time.Hour))).To(BeTrue())
	})

	It("turns two moves inside one interval into one rebuild", func() {
		rebuildInterval = 10 * time.Minute
		start := time.Now()
		rebuilds := 0
		last := start.Add(-time.Hour) // a rebuild is due at the start
		for _, at := range []time.Time{
			start,                      // first move: rebuild
			start.Add(2 * time.Minute), // second move: skipped
		} {
			if shouldRebuild(last, at) {
				rebuilds++
				last = at
			}
		}
		Expect(rebuilds).To(Equal(1))
	})
})
