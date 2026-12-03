// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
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

// The ownership metric reads the task set hourly and cannot tolerate a divergent
// cached set: the index can serve the right number of tasks with the wrong
// membership while its head reads current. fresh=1 makes the read rebuild from
// the working tree, so the metric sees what is on disk now. This spec pins that
// behaviour against a deliberately stale cache.
var _ = Describe("Task list fresh rebuild", func() {
	const secret = "test-secret"

	It("reads the working tree on fresh=1 while the cached path stays stale", func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		tasksDir := filepath.Join(root, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
		taskPath := filepath.Join(tasksDir, "Alpha.md")
		Expect(os.WriteFile(
			taskPath,
			[]byte("---\nstatus: in_progress\nphase: execution\n---\n\nBody\n"),
			0o600,
		)).To(Succeed())

		config := storage.DefaultConfig()
		config.TasksDir = "25 Tasks"
		config.GoalsDir = "24 Goals"
		store := storage.NewPageStorage(config)
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: root,
			VaultName: "private-personal",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, fakeMetrics{})
		Expect(index.Build(ctx, store)).To(Succeed())

		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 2, 12, 0, 0, 0, time.UTC))
		router := handler.NewHandler(
			ctx, index, store, secret, root, "25 Tasks", "private-personal",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)

		call := func(path string) *httptest.ResponseRecorder {
			request := httptest.NewRequest(http.MethodGet, path, bytes.NewBufferString(""))
			request.Header.Set("X-Gateway-Secret", secret)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			return recorder
		}
		titles := func(recorder *httptest.ResponseRecorder) []string {
			Expect(recorder.Code).To(Equal(http.StatusOK))
			var body struct {
				Items []struct {
					Title string `json:"title"`
				} `json:"items"`
			}
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
			out := make([]string, 0, len(body.Items))
			for _, item := range body.Items {
				out = append(out, item.Title)
			}
			return out
		}

		// The cached index sees Alpha as in_progress.
		Expect(titles(call("/api/v1/tasks?status=in_progress"))).To(ConsistOf("Alpha"))

		// Flip Alpha to completed on disk WITHOUT rebuilding the cached index.
		Expect(os.WriteFile(
			taskPath,
			[]byte("---\nstatus: completed\nphase: done\n---\n\nBody\n"),
			0o600,
		)).To(Succeed())

		// The cached path still serves the stale set — the failure the metric hit.
		Expect(titles(call("/api/v1/tasks?status=in_progress"))).To(ConsistOf("Alpha"))
		// fresh=1 rebuilds from the tree and reports the truth.
		Expect(titles(call("/api/v1/tasks?status=in_progress&fresh=1"))).To(BeEmpty())
		Expect(titles(call("/api/v1/tasks?status=completed&fresh=1"))).To(ConsistOf("Alpha"))

		// A truthy spelling is honoured, not silently treated as a cached read.
		Expect(titles(call("/api/v1/tasks?status=completed&fresh=true"))).To(ConsistOf("Alpha"))
		// An unrecognised value is refused rather than silently serving the cache:
		// a caller asking for fresh=2 must not receive a stale 200.
		bad := call("/api/v1/tasks?status=completed&fresh=2")
		Expect(bad.Code).To(Equal(http.StatusBadRequest))
	})
})
