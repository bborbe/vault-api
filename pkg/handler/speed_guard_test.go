// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/handler"
)

const (
	// guardTaskCount is the total number of task pages the guard corpus holds.
	// The status-filtered list returns only guardOpenCount of them, so the
	// timed response stays board-sized while the scan still walks every row.
	guardTaskCount = 100000
	// guardOpenCount is how many of those tasks are in_progress. It is the set
	// the status-filtered list must return — non-empty, and exactly this size.
	guardOpenCount = 5000
	// guardGoalCount and guardTopicCount are the goals/topics the guard times.
	guardGoalCount  = 200
	guardTopicCount = 200
	// guardSamples is the number of timed runs whose median is compared to the
	// bound.
	guardSamples = 5
	// guardBound is the wall-clock ceiling for one list call at this corpus
	// size. It is pinned from a measurement rather than left at the task's 1 s
	// contract, so the guard catches a regression well before it reaches 1 s
	// and is not green-by-rerun the way a bound sitting at the measured value
	// would be. Measured on 2026-12-02 on an Apple M5 Max (18-core, arm64,
	// macOS 26.7.3), median of 5 warm runs at 100,000 tasks:
	//   tasks (status-filtered, 5,000 rows)  4.358 ms
	//   goals (200 rows)                   157.542 µs
	//   topics (200 rows)                  172.750 µs
	// 500 ms is ~115x the tasks median and ~3,000x the goals/topics medians,
	// which leaves room for a slower, loaded CI runner without flaking. It is
	// stricter than the 1 s contract, so a call that exceeds 1 s still fails.
	guardBound = 500 * time.Millisecond
)

// guardCorpus writes guardTaskCount task pages (guardOpenCount in_progress,
// the rest completed), plus guardGoalCount goals and guardTopicCount topics,
// under root. It returns nothing; the caller builds the index over root.
func guardCorpus(root string) {
	tasksDir := filepath.Join(root, "25 Tasks")
	goalsDir := filepath.Join(root, "24 Goals")
	topicsDir := filepath.Join(root, "23 Topics")
	for _, dir := range []string{tasksDir, goalsDir, topicsDir} {
		Expect(os.MkdirAll(dir, 0o700)).To(Succeed())
	}

	for i := range guardTaskCount {
		status, phase := "completed", "done"
		if i < guardOpenCount {
			status, phase = "in_progress", "execution"
		}
		writeGuardPage(tasksDir, "GuardTask"+strconv.Itoa(i), fmt.Sprintf(
			"status: %s\nphase: %s\nassignee: bborbe\ntask_identifier: %s\n",
			status,
			phase,
			guardIdentifier(i),
		))
	}
	for i := range guardGoalCount {
		writeGuardPage(goalsDir, "GuardGoal"+strconv.Itoa(i), "status: in_progress\n")
	}
	for i := range guardTopicCount {
		writeGuardPage(topicsDir, "GuardTopic"+strconv.Itoa(i), "status: in_progress\n")
	}
}

// writeGuardPage writes one minimal page whose frontmatter is exactly fields.
func writeGuardPage(dir string, name string, fields string) {
	Expect(os.WriteFile(
		filepath.Join(dir, name+".md"),
		[]byte("---\n"+fields+"---\n\nBody\n"),
		0o600,
	)).To(Succeed())
}

// guardIdentifier returns a UUID-shaped identifier unique to i, so the index's
// by-id map and the response carry distinct ids rather than slug collisions.
func guardIdentifier(i int) string {
	return fmt.Sprintf("%08x-0000-4000-8000-%012x", i, i)
}

// medianDuration returns the middle sample of the sorted durations.
func medianDuration(samples []time.Duration) time.Duration {
	sorted := make([]time.Duration, len(samples))
	copy(sorted, samples)
	slices.Sort(sorted)
	return sorted[len(sorted)/2]
}

// timeMedian warms once, then times guardSamples calls, forcing a GC before
// each sample so the previous response set does not inflate the next one.
func timeMedian(run func() error) time.Duration {
	Expect(run()).To(Succeed())
	samples := make([]time.Duration, guardSamples)
	for i := range samples {
		runtime.GC()
		start := time.Now()
		Expect(run()).To(Succeed())
		samples[i] = time.Since(start)
	}
	return medianDuration(samples)
}

var _ = Describe("Task list speed guard at 100,000 tasks", func() {
	const secret = "test-secret"

	It("serves the status-filtered task list, goals and topics under the pinned bound",
		SpecTimeout(15*time.Minute),
		func(ctx SpecContext) {
			root := GinkgoT().TempDir()
			guardCorpus(root)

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
			clock.SetNow(libtime.NewDateTime(2026, 12, 2, 12, 0, 0, 0, time.UTC))
			router := handler.NewHandler(
				ctx, index, store, secret, root, "25 Tasks", "private-personal",
				&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
			)

			call := func(path string) error {
				request := httptest.NewRequest(http.MethodGet, path, nil)
				request.Header.Set("X-Gateway-Secret", secret)
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, request)
				if recorder.Code != http.StatusOK {
					return fmt.Errorf("GET %s: status %d", path, recorder.Code)
				}
				return nil
			}

			tasksMedian := timeMedian(func() error {
				return call("/api/v1/tasks?status=in_progress")
			})
			goalsMedian := timeMedian(func() error {
				return call("/api/v1/goals")
			})
			topicsMedian := timeMedian(func() error {
				return call("/api/v1/topics")
			})

			GinkgoWriter.Printf(
				"medians: tasks=%s goals=%s topics=%s\n",
				tasksMedian, goalsMedian, topicsMedian,
			)

			Expect(tasksMedian).To(BeNumerically("<", guardBound),
				"status-filtered task list median %s", tasksMedian)
			Expect(goalsMedian).To(BeNumerically("<", guardBound),
				"goals median %s", goalsMedian)
			Expect(topicsMedian).To(BeNumerically("<", guardBound),
				"topics median %s", topicsMedian)

			// The filtered list must return exactly the in_progress set: an empty
			// filter would pass every timing check while guarding nothing.
			request := httptest.NewRequest(http.MethodGet, "/api/v1/tasks?status=in_progress", nil)
			request.Header.Set("X-Gateway-Secret", secret)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			var body struct {
				Items []struct {
					Status string `json:"status"`
				} `json:"items"`
				Total int `json:"total"`
			}
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
			Expect(body.Total).To(Equal(guardOpenCount),
				"the status-filtered list must return exactly the in_progress set")
			for _, item := range body.Items {
				Expect(item.Status).To(Equal("in_progress"))
			}
		})
})
