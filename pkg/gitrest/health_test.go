// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gitrest_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/vault-api/pkg/gitrest"
)

var _ = Describe("Health", func() {
	var (
		now    time.Time
		health *gitrest.Health
	)

	BeforeEach(func() {
		now = time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC)
		health = gitrest.NewHealthWithClock(func() time.Time { return now })
	})

	It("is not stalled before any round-trip", func() {
		stalled, reason := health.Stalled()
		Expect(stalled).To(BeFalse())
		Expect(reason).To(BeEmpty())
	})

	It("does not report one slow round-trip as stalled", func() {
		health.Record("put claim ref", gitrest.DefaultWriteStallThreshold, nil)

		stalled, reason := health.Stalled()
		Expect(stalled).To(BeFalse())
		Expect(reason).To(BeEmpty())
	})

	It("does not report one timed-out round-trip as stalled", func() {
		health.Record("list claim refs", time.Millisecond, context.DeadlineExceeded)

		stalled, _ := health.Stalled()
		Expect(stalled).To(BeFalse())
	})

	It(
		"reports stalled once enough slow round-trips land inside the window and clears after the window",
		func() {
			for i := 0; i < gitrest.DefaultWriteStallMinStalls; i++ {
				health.Record("put claim ref", gitrest.DefaultWriteStallThreshold, nil)
			}

			stalled, reason := health.Stalled()
			Expect(stalled).To(BeTrue())
			Expect(reason).To(ContainSubstring("put claim ref"))
			Expect(reason).To(ContainSubstring("stalled round-trips"))

			now = now.Add(gitrest.DefaultWriteStallWindow)
			stalled, _ = health.Stalled()
			Expect(stalled).To(BeFalse())
		},
	)

	It("does not accumulate slow round-trips spread beyond the window", func() {
		health.Record("put claim ref", gitrest.DefaultWriteStallThreshold, nil)
		health.Record("put claim ref", gitrest.DefaultWriteStallThreshold, nil)
		now = now.Add(gitrest.DefaultWriteStallWindow + time.Second)
		health.Record("put claim ref", gitrest.DefaultWriteStallThreshold, nil)

		stalled, _ := health.Stalled()
		Expect(stalled).To(BeFalse())
	})

	It("counts timed-out round-trips toward the sustained stall", func() {
		health.Record("put claim ref", gitrest.DefaultWriteStallThreshold, nil)
		health.Record("list claim refs", time.Millisecond, context.DeadlineExceeded)
		health.Record("put claim ref", time.Millisecond, context.DeadlineExceeded)

		stalled, reason := health.Stalled()
		Expect(stalled).To(BeTrue())
		Expect(reason).To(ContainSubstring("timed out"))
	})

	It("does not report a fast round-trip as stalled", func() {
		health.Record("put claim ref", time.Second, nil)

		stalled, _ := health.Stalled()
		Expect(stalled).To(BeFalse())
	})

	It("keeps the stall reported after a later fast answer until the window expires", func() {
		for i := 0; i < gitrest.DefaultWriteStallMinStalls; i++ {
			health.Record("put claim ref", 10*time.Second, nil)
		}
		health.Record("list claim refs", time.Millisecond, nil)

		stalled, _ := health.Stalled()
		Expect(stalled).To(BeTrue())

		now = now.Add(gitrest.DefaultWriteStallWindow)
		stalled, _ = health.Stalled()
		Expect(stalled).To(BeFalse())
	})

	It("does not report one in-flight round-trip past the threshold as stalled", func() {
		finish := health.Start("put claim ref")
		now = now.Add(gitrest.DefaultWriteStallThreshold)

		stalled, _ := health.Stalled()
		Expect(stalled).To(BeFalse())

		finish(nil)
	})

	It("reports stalled once enough round-trips are in flight past the threshold", func() {
		finishes := make([]func(error), 0, gitrest.DefaultWriteStallMinStalls)
		for i := 0; i < gitrest.DefaultWriteStallMinStalls; i++ {
			finishes = append(finishes, health.Start("put claim ref"))
		}
		now = now.Add(gitrest.DefaultWriteStallThreshold)

		stalled, reason := health.Stalled()
		Expect(stalled).To(BeTrue())
		Expect(reason).To(ContainSubstring("in flight"))

		for _, finish := range finishes {
			finish(nil)
		}
		now = now.Add(gitrest.DefaultWriteStallWindow + time.Second)
		stalled, _ = health.Stalled()
		Expect(stalled).To(BeFalse())
	})

	It("records a slow git-rest round-trip made by the client only after a sustained run", func() {
		server := httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(100 * time.Millisecond)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
			},
		))
		defer server.Close()

		bounded := gitrest.NewHealthWithBounds(50*time.Millisecond, 5*time.Second)
		client := gitrest.NewClient(
			server.URL,
			"",
			server.Client(),
			libtime.NewCurrentDateTime(),
			gitrest.WithHealth(bounded),
		)
		Expect(client.WriteFile(
			context.Background(), "25 Tasks/Alpha Task.md", []byte("x"),
		)).To(Succeed())
		stalled, _ := bounded.Stalled()
		Expect(stalled).To(BeFalse())

		for i := 1; i < gitrest.DefaultWriteStallMinStalls; i++ {
			Expect(client.WriteFile(
				context.Background(), "25 Tasks/Alpha Task.md", []byte("x"),
			)).To(Succeed())
		}
		stalled, reason := bounded.Stalled()
		Expect(stalled).To(BeTrue())
		Expect(reason).To(ContainSubstring("write file"))
	})
})
