// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/handler"
)

const (
	// readinessBound is the wall-clock ceiling for one GET /readiness call.
	// Measured on 2026-12-17 on this machine: the healthy endpoint answers in
	// ~2-25 ms (sub-millisecond warm), while the 2026-12-13 degradation
	// answered 8.04 s, 4.38 s and 7.28 s. 500 ms is ~20x the slowest healthy
	// reading, so it leaves room for a loaded CI runner while still failing on
	// the multi-second degradation this bound exists to catch.
	readinessBound = 500 * time.Millisecond
	// readinessGuardTimeout is the resume guard's vault-api request timeout,
	// copied from claude-supervisor/pkg/vaultapi_client.go DefaultVaultAPITimeout
	// (5 * time.Second). vault-api and claude-supervisor are separate Go
	// modules, so the test cannot import the constant; the assertion below
	// pins readinessBound strictly below this literal so the two cannot drift.
	readinessGuardTimeout = 5 * time.Second
)

var _ = Describe("Readiness latency bound", func() {
	const secret = "test-secret"

	It("answers GET /readiness under the pinned bound",
		SpecTimeout(30*time.Second),
		func(ctx SpecContext) {
			// The bound is only meaningful while it sits below the guard's
			// timeout: a bound above it would let /readiness degrade past the
			// point the resume guard gives up and still stay green.
			Expect(readinessBound).To(BeNumerically("<", readinessGuardTimeout),
				"readiness bound %s must stay below the guard's %s timeout",
				readinessBound, readinessGuardTimeout)

			root := GinkgoT().TempDir()
			Expect(os.MkdirAll(filepath.Join(root, "25 Tasks"), 0o700)).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(root, "23 Topics"), 0o700)).To(Succeed())
			Expect(os.WriteFile(
				filepath.Join(root, "25 Tasks", "Ready Task.md"),
				[]byte("---\nstatus: in_progress\n---\n\nBody\n"),
				0o600,
			)).To(Succeed())

			store := storage.NewPageStorage(storage.DefaultConfig())
			index := vaultapi.NewIndex(vaultapi.Config{
				VaultPath: root,
				VaultName: "private-personal",
				TasksDir:  "25 Tasks",
				GoalsDir:  "24 Goals",
				TopicsDir: "23 Topics",
			}, fakeMetrics{})
			Expect(index.Build(ctx, store)).To(Succeed())

			clock := libtime.NewCurrentDateTime()
			clock.SetNow(libtime.NewDateTime(2026, 12, 17, 12, 0, 0, 0, time.UTC))
			router := handler.NewHandler(
				ctx, index, store, secret, root, "25 Tasks", "private-personal",
				&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
			)

			readinessCall := func(h http.Handler) func() error {
				return func() error {
					recorder := httptest.NewRecorder()
					h.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readiness", nil))
					if recorder.Code != http.StatusOK {
						return fmt.Errorf("GET /readiness: status %d", recorder.Code)
					}
					return nil
				}
			}

			median := timeMedian(readinessCall(router))
			GinkgoWriter.Printf("readiness median: %s (bound %s)\n", median, readinessBound)
			Expect(median).To(BeNumerically("<", readinessBound),
				"/readiness median %s", median)

			// Positive control: the same measurement must report a handler that
			// sleeps past the bound as over the bound. A bound check that cannot
			// fail is not a guard.
			slowRouter := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(readinessBound + 50*time.Millisecond)
				router.ServeHTTP(w, r)
			})
			slowMedian := timeMedian(readinessCall(slowRouter))
			Expect(slowMedian).To(BeNumerically(">=", readinessBound),
				"a handler sleeping past the bound must measure over it, got %s", slowMedian)
		})
})
