// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	stderrors "errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("retryAdopt", func() {
	ctx := context.Background()

	// outcomes answers each attempt with the next outcome and counts the calls.
	outcomes := func(calls *int, list ...adoptOutcome) func() (adoptOutcome, error) {
		return func() (adoptOutcome, error) {
			outcome := list[*calls]
			*calls++
			return outcome, nil
		}
	}
	raced := func(n int) []adoptOutcome {
		return make([]adoptOutcome, n) // adoptRaced is the zero value
	}

	It("repeats a raced attempt until the swap succeeds", func() {
		calls := 0
		outcome, err := retryAdopt(ctx, outcomes(&calls, adoptRaced, adoptRaced, adoptDone))
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(adoptDone))
		Expect(calls).To(Equal(3))
	})

	It("reports a rebuild superseded on the last attempt as superseded, not as a failure", func() {
		calls := 0
		list := append(raced(maxAdoptAttempts-1), adoptSuperseded)
		outcome, err := retryAdopt(ctx, outcomes(&calls, list...))
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(adoptSuperseded))
		Expect(calls).To(Equal(maxAdoptAttempts))
	})

	It("gives up after the last raced attempt", func() {
		calls := 0
		_, err := retryAdopt(ctx, outcomes(&calls, raced(maxAdoptAttempts+1)...))
		Expect(err).To(MatchError(ContainSubstring("not swapped in")))
		Expect(calls).To(Equal(maxAdoptAttempts))
	})

	It("stops on an error and on a cancelled context", func() {
		failure := stderrors.New("git failed")
		_, err := retryAdopt(ctx, func() (adoptOutcome, error) { return adoptRaced, failure })
		Expect(err).To(MatchError(failure))

		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		calls := 0
		_, err = retryAdopt(cancelled, outcomes(&calls, adoptDone))
		Expect(err).To(HaveOccurred())
		Expect(calls).To(BeZero())
	})
})

var _ = Describe("catchUpAndAdopt", func() {
	It("does not touch an index whose rows another build already replaced", func() {
		served := NewIndex(Config{VaultName: "v"}, NewNoopMetrics())
		served.tasks = []TaskItem{{ID: "current"}}

		outcome, err := served.catchUpAndAdopt(
			context.Background(), nil, NewIndex(Config{VaultName: "v"}, NewNoopMetrics()),
		)

		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(adoptSuperseded))
		Expect(served.tasks).To(HaveLen(1))
	})
})
