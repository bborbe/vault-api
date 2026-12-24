// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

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

var _ = Describe("Lock config", func() {
	DescribeTable("validateLockConfig",
		func(timeout time.Duration, wantErr bool) {
			app := &application{LockTimeout: libtime.Duration(timeout)}
			err := app.validateLockConfig(context.Background())
			if wantErr {
				Expect(err).NotTo(BeNil())
				return
			}
			Expect(err).To(BeNil())
		},
		Entry("rejects a zero timeout", time.Duration(0), true),
		Entry("rejects a negative timeout", -time.Second, true),
		Entry("accepts sixty seconds", 60*time.Second, false),
	)

	// The lock client must be built without the shared write-stall tracker: a
	// take or release lasting up to the lock timeout is expected, not a stall.
	// Three takes slower than a tiny tracker threshold would flip an attached
	// tracker; app.lockClient() must leave it quiet even though writeHealth is
	// set on the application.
	It("builds the lock client without the write-stall tracker", func() {
		server := httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(30 * time.Millisecond)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(
					`{"lock_id":"lock-1","lock_valid_until":"2026-12-23T12:00:00Z",` +
						`"status":"in_progress","phase":"execution","head_sha":"abc123"}`,
				))
			},
		))
		defer server.Close()

		health := gitrest.NewHealthWithBounds(time.Millisecond, time.Minute)
		app := &application{
			GitRestURL:  server.URL,
			LockTimeout: libtime.Duration(60 * time.Second),
			writeHealth: health,
		}
		client := app.lockClient()
		for i := 0; i < 3; i++ {
			result, err := client.TakeLock(
				context.Background(),
				"25 Tasks/Alpha.md",
				gitrest.LockRequest{
					LockCluster:    "nukeprod",
					LockJob:        "job-1",
					LockID:         "lock-1",
					LockValidUntil: "2026-12-23T12:00:00Z",
					LockKeys:       []string{"task/task-1"},
				},
			)
			Expect(err).To(BeNil())
			Expect(result.LockID).To(Equal("lock-1"))
		}
		stalled, reason := health.Stalled()
		Expect(
			stalled,
		).To(BeFalse(), "lockClient must not feed the write-stall tracker: %s", reason)
	})
})
